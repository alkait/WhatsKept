package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"whatskept/internal/backup"
	"whatskept/internal/mcpserve"
)

const uploadToken = "0123456789abcdef0123456789abcdef"

type withToken struct{}

func (withToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+uploadToken)
	return http.DefaultTransport.RoundTrip(r)
}

// The served MCP takes a file from another machine and sends it.
func TestCLIMCPUpload(t *testing.T) {
	dir := sendWorkspace(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	cmd := exec.Command(binPath, "mcp", "--database", filepath.Join(dir, backup.ChatStorageName), "--addr", addr)
	cmd.Env = append(os.Environ(), mcpserve.TokenEnv+"="+uploadToken)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	for i := 0; ; i++ {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			c.Close()
			break
		}
		if i == 100 {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	ctx := context.Background()
	sess, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: "http://" + addr + "/mcp", HTTPClient: &http.Client{Transport: withToken{}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	send := func(file string) (string, bool) {
		t.Helper()
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "send",
			Arguments: map[string]any{"to": "+971500000001", "voice_file": file, "tools_version": "dev"}})
		if err != nil {
			t.Fatal(err)
		}
		return res.Content[0].(*mcp.TextContent).Text, !res.IsError
	}

	steps, ok := send("/elsewhere/note.ogg")
	m := regexp.MustCompile(`'(http://` + regexp.QuoteMeta(addr) + `/mcp/upload/\S+)'(?s:.*)"(upload:\w+)"`).FindStringSubmatch(steps)
	if ok || m == nil {
		t.Fatalf("no upload address in %q", steps)
	}
	note, err := os.ReadFile(filepath.Join("..", "..", "e2e-test", "testdata", "voice.opus"))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("PUT", m[1], bytes.NewReader(note))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload: %s", resp.Status)
	}
	if out, ok := send(m[2]); !ok || !strings.Contains(out, "FAKE1") {
		t.Errorf("send: %q", out)
	}
	if left, err := os.ReadDir(filepath.Join(dir, ".whatskept", "uploads")); err != nil || len(left) != 0 {
		t.Errorf("uploads: %v, %v", left, err)
	}
}
