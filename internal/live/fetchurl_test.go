package live

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"whatskept/internal/workspace"
)

func TestFetchURL(t *testing.T) {
	audio := voiceFixture(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/note", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sig") != "SECRET" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Write(audio)
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/note?sig=SECRET", http.StatusFound)
	})
	mux.HandleFunc("/downgrade", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/note?sig=SECRET", http.StatusFound)
	})
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("<html>a share page</html>")) })
	// Flushed in pieces, so no Content-Length announces the size.
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("OggS"))
		for range SendMaxBytes >> 20 {
			w.Write(make([]byte, 1<<20))
			w.(http.Flusher).Flush()
		}
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	// The real client's redirect rule, with a transport that trusts the
	// test server and may reach loopback.
	client := srv.Client()
	client.CheckRedirect = urlClient.CheckRedirect
	root := t.TempDir()
	if _, err := workspace.Init(root); err != nil {
		t.Fatal(err)
	}
	fetch := func(ctx context.Context, url string) (got []byte, err error) {
		err = fetchURL(ctx, client, url, func(name string, r io.Reader) error {
			const up = "NOTE"
			if err := storeUpload(root, up, name, r, voiceKind); err != nil {
				return err
			}
			defer Drop(root, up)
			var err error
			got, err = readUpload(root, up)
			return err
		})
		return got, err
	}

	for _, path := range []string{"/note?sig=SECRET", "/moved"} {
		got, err := fetch(context.Background(), srv.URL+path)
		if err != nil || !bytes.Equal(got, audio) {
			t.Errorf("%s: %d bytes, %v", path, len(got), err)
		}
	}
	for _, c := range []struct{ url, want string }{
		{srv.URL + "/note?sig=SECRETWRONG", "/note: HTTP 403"},
		{srv.URL + "/missing?sig=SECRET", "HTTP 404"},
		{srv.URL + "/page?sig=SECRET", "a voice note must be an Ogg Opus file, mono"},
		{srv.URL + "/big?sig=SECRET", "is over 16 MiB"},
		{srv.URL + "/downgrade?sig=SECRET", "must be https"},
		{srv.URL + "/slow?sig=SECRET", "deadline exceeded"},
		{"http://example.com/note?sig=SECRET", "must be https"},
		{"file:///etc/passwd", "not valid"},
		{"https://%zz/?sig=SECRET", "not valid"},
	} {
		ctx := context.Background()
		if strings.Contains(c.url, "/slow") {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancel()
		}
		_, err := fetch(ctx, c.url)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.url, err, c.want)
		} else if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: error leaks the query: %v", c.url, err)
		}
	}

	if left := uploadsSize(workspace.UploadsDir(root)); left != 0 {
		t.Errorf("%d bytes left behind", left)
	}

	// The client TakeVoice uses refuses the same server: it is loopback.
	if err := os.WriteFile(workspace.LiveEndpointPath(root), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := TakeVoice(context.Background(), root, srv.URL+"/note?sig=SECRET"); err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Errorf("loopback: err = %v", err)
	}
}

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true, "64:ff9b::808:808": true,
		"127.0.0.1": false, "::1": false, "0.0.0.0": false, "::": false,
		"10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false, "fd00::1": false,
		"169.254.169.254": false, "fe80::1": false, "100.100.1.1": false,
		"::ffff:127.0.0.1": false, "64:ff9b::7f00:1": false, "224.0.0.1": false,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s: public = %v, want %v", addr, got, want)
		}
	}
}
