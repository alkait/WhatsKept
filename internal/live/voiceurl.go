package live

// Downloading a voice note. The URL may come from a remote MCP client,
// so it must not become a way to reach this machine's own network: only
// https, and only public addresses, checked on every connection — after
// DNS, and again on each redirect.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const voiceFetchTimeout = 60 * time.Second

var errVoiceHTTPS = errors.New("a voice note URL must be https")

// voiceClient never goes through a proxy, which would hide the address
// really being reached.
var voiceClient = &http.Client{
	Transport: &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 15 * time.Second, Control: publicOnly}).DialContext,
		TLSHandshakeTimeout: 15 * time.Second,
		ForceAttemptHTTP2:   true,
	},
	CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if r.URL.Scheme != "https" {
			return errVoiceHTTPS
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

// IsURL tells a URL from a file path.
func IsURL(s string) bool { return strings.Contains(s, "://") }

// publicOnly refuses a connection to an address that is not public.
func publicOnly(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	if !publicAddr(ap.Addr()) {
		return fmt.Errorf("%s is not a public address", ap.Addr())
	}
	return nil
}

var (
	sharedNet = netip.MustParsePrefix("100.64.0.0/10") // carrier NAT, Tailscale
	nat64Net  = netip.MustParsePrefix("64:ff9b::/96")  // an IPv4 address in its last 4 bytes
)

func publicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if nat64Net.Contains(a) {
		b := a.As16()
		a = netip.AddrFrom4([4]byte(b[12:]))
	}
	return a.IsGlobalUnicast() && !a.IsPrivate() && !sharedNet.Contains(a)
}

// fetchVoice downloads a voice note into memory. Errors name the URL
// without its query string, which may carry a signature.
func fetchVoice(ctx context.Context, client *http.Client, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, errors.New("the voice note URL is not valid")
	}
	if u.Scheme != "https" {
		return nil, errVoiceHTTPS
	}
	name := "https://" + u.Host + u.EscapedPath()
	ctx, cancel := context.WithTimeout(ctx, voiceFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("the voice note URL is not valid")
	}
	resp, err := client.Do(req)
	if err != nil {
		// url.Error repeats the whole URL; keep only its cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: HTTP %d", name, resp.StatusCode)
	}
	audio, err := io.ReadAll(io.LimitReader(resp.Body, VoiceMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	if len(audio) > VoiceMaxBytes {
		return nil, fmt.Errorf("%s is over %d MiB", name, VoiceMaxBytes>>20)
	}
	if _, err := voiceSeconds(audio); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return audio, nil
}
