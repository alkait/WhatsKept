package mcpserve

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"whatskept/internal/live"
)

type withHeader struct{ http.Header }

func (h withHeader) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.Header {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

var uploadCommand = regexp.MustCompile(`curl -sS -T '(.*)' '(.*)'\n(?s:.*)with (\w+): "(upload:[^"]+)"`)

// An agent on another machine: it asks to send a file whatskept doesn't
// have, uploads it to the address in the error, and sends it.
func TestUpload(t *testing.T) {
	path := writeSendWorkspace(t)
	root := filepath.Dir(path)
	stop, err := live.StartFakeSend(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { stop() }()
	var skew atomic.Int64
	ts := httptest.NewServer(newHandler(path, testToken, func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }))
	defer ts.Close()
	sess, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: &http.Client{Transport: withHeader{http.Header{
			"Authorization": {"Bearer " + testToken}, "X-Forwarded-Proto": {"https"}, baseHeader: {"https://evil.example"}}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// ask returns the address and reference the error offers.
	ask := func(arg, file string) (url, ref string) {
		t.Helper()
		res := call(t, sess, "send", map[string]any{"to": "+971501111111", arg: file}, nil)
		m := uploadCommand.FindStringSubmatch(errText(res))
		if !res.IsError || m == nil || m[3] != arg {
			t.Fatalf("no upload command for %s in %q", arg, errText(res))
		}
		if want := strings.ReplaceAll(file, "'", `'\''`); m[1] != want {
			t.Errorf("path %q, want %q", m[1], want)
		}
		// As reached through a tunnel that ends TLS, whatever the client claims.
		https := "https" + strings.TrimPrefix(ts.URL, "http")
		if !strings.HasPrefix(m[2], https+uploadPath) {
			t.Fatalf("address %q, want one at %s", m[2], https)
		}
		return ts.URL + strings.TrimPrefix(m[2], https), m[4]
	}
	put := func(url string, body []byte) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("PUT", url, bytes.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	fixture := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "..", "e2e-test", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	waiting := func() int {
		entries, _ := os.ReadDir(filepath.Join(root, ".whatskept", "uploads"))
		return len(entries)
	}

	for arg, file := range map[string]string{"voice_file": "voice.opus", "media_file": "image.jpg"} {
		url, ref := ask(arg, "/home/agent/it's here/"+file)
		// Refused, then fixed, on the same address.
		if code, body := put(url, []byte("ID3 not something to send")); code != 422 || !strings.Contains(body, "refused: the file: ") || waiting() != 0 {
			t.Errorf("%s: wrong format: %d %q, %d waiting", arg, code, body, waiting())
		}
		if code, body := put(url, fixture(file)); code != 200 || !strings.Contains(body, ref) || waiting() != 1 {
			t.Fatalf("%s: %d %q, %d waiting", arg, code, body, waiting())
		}
		if code, body := put(url, fixture(file)); code != 409 || !strings.Contains(body, "already used") {
			t.Errorf("%s: second use: %d %q", arg, code, body)
		}
		// A send that fails keeps the file for the next try.
		if res := call(t, sess, "send", map[string]any{"to": "Sarah", arg: ref}, nil); !res.IsError || waiting() != 1 {
			t.Errorf("%s: bad chat: %q, %d waiting", arg, errText(res), waiting())
		}
		var sent live.Sent
		if res := call(t, sess, "send", map[string]any{"to": "+971501111111", arg: ref}, &sent); res.IsError || sent.Warning != "" || waiting() != 0 {
			t.Fatalf("%s: %q %+v, %d waiting", arg, errText(res), sent, waiting())
		}
		if res := call(t, sess, "send", map[string]any{"to": "+971501111111", arg: ref}, nil); !strings.Contains(errText(res), "already sent") {
			t.Errorf("%s: sent twice: %q", arg, errText(res))
		}
	}

	// A video with its preview takes two uploads.
	vurl, video := ask("media_file", "/a/v.mp4")
	put(vurl, fixture("video.mp4"))
	res := call(t, sess, "send", map[string]any{"to": "+971501111111", "media_file": video, "preview_file": "/a/p.jpg"}, nil)
	m := uploadCommand.FindStringSubmatch(errText(res))
	if m == nil || m[3] != "preview_file" {
		t.Fatalf("preview: %q", errText(res))
	}
	put(ts.URL+m[2][strings.Index(m[2], uploadPath):], fixture("image.jpg"))
	if res := call(t, sess, "send", map[string]any{"to": "+971501111111", "media_file": video, "preview_file": m[4]}, nil); res.IsError || waiting() != 0 {
		t.Errorf("with preview: %q, %d waiting", errText(res), waiting())
	}

	// A document's reference carries its filename; without it, one must be given.
	for _, keep := range []bool{true, false} {
		durl, ref := ask("document_file", "/home/agent/the budget.xlsx")
		id, name, _ := strings.Cut(ref, "/")
		if name != "the budget.xlsx" {
			t.Fatalf("reference %q", ref)
		}
		if code, body := put(durl, nil); code != 422 || !strings.Contains(body, "empty") {
			t.Errorf("empty document: %d %q", code, body)
		}
		if code, body := put(durl, []byte("PK")); code != 200 || !strings.Contains(body, id+"/<filename>") {
			t.Fatalf("document: %d %q", code, body)
		}
		args := map[string]any{"to": "+971501111111", "document_file": ref}
		if !keep {
			args["document_file"] = id
			if res := call(t, sess, "send", args, nil); !strings.Contains(errText(res), "needs a filename") || waiting() != 1 {
				t.Errorf("no filename: %q, %d waiting", errText(res), waiting())
			}
			args["file_name"] = "b.xlsx"
		}
		if res := call(t, sess, "send", args, nil); res.IsError || waiting() != 0 {
			t.Errorf("document: %q, %d waiting", errText(res), waiting())
		}
	}

	// What must not work.
	url, ref := ask("voice_file", "/a/n.ogg")
	o := newOAuth(testToken, time.Now)
	for name, bad := range map[string]string{
		"forged":        ts.URL + uploadPath + "abc.def",
		"other ticket":  ts.URL + uploadPath + o.sign(claims{Kind: kindAccess, Name: "ABC"}),
		"the token":     ts.URL + uploadPath + testToken,
		"tampered name": url + "x",
	} {
		if code, _ := put(bad, fixture("voice.opus")); code != 403 {
			t.Errorf("%s: %d, want 403", name, code)
		}
	}
	if resp, err := http.Get(url); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET: %v, %v", resp.StatusCode, err)
	}
	if resp, err := http.Post(ts.URL+"/mcp", "application/json", nil); err != nil || resp.StatusCode != 401 {
		t.Errorf("/mcp without the token: %v, %v", resp.StatusCode, err)
	}
	if res := call(t, sess, "send", map[string]any{"to": "+971501111111", "voice_file": "upload:../settings.json"}, nil); !strings.Contains(errText(res), "not an uploaded file") {
		t.Errorf("a path as an upload: %q", errText(res))
	}
	if res := call(t, sess, "send", map[string]any{"to": "+971501111111", "voice_file": ref}, nil); !res.IsError {
		t.Error("sent a file never uploaded")
	}
	skew.Store(int64(uploadTTL + time.Second))
	if code, body := put(url, fixture("voice.opus")); code != 403 || !strings.Contains(body, "expired") {
		t.Errorf("late: %d %q", code, body)
	}
	skew.Store(0)
	stop()
	stop = func() {}
	if code, body := put(url, fixture("voice.opus")); code != 503 || !strings.Contains(body, "not running") {
		t.Errorf("no live: %d %q", code, body)
	}
	if waiting() != 0 {
		t.Errorf("%d files left", waiting())
	}
}
