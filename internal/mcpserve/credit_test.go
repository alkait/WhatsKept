package mcpserve

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"whatskept/internal/live"
	"whatskept/internal/workspace"
)

// TestCreditNotice: results warn of low credit and of media that is not
// being made searchable — from the file live keeps, and only while it
// runs. check_credit refreshes the file.
func TestCreditNotice(t *testing.T) {
	path := writeSendWorkspace(t)
	root := filepath.Dir(path)
	sess := connect(t, path)
	save := func(body string) {
		t.Helper()
		if err := os.WriteFile(workspace.CreditPath(root), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	text := func() string {
		t.Helper()
		return errText(call(t, sess, "query", map[string]any{"sql": "SELECT 1", "tools_version": Version}, nil))
	}
	at := time.Now().Add(-30*time.Minute - time.Second).UTC().Format(time.RFC3339)
	low := fmt.Sprintf(`{"balance_usd":0.6,"checked_at":%q}`, at)

	// live is down: no warning, and the check says so with the last balance.
	save(low)
	if got := text(); strings.Contains(got, "NOTICE") {
		t.Errorf("warned with live down: %q", got)
	}
	res := call(t, sess, "check_credit", nil, nil)
	if got := errText(res); !res.IsError || !strings.Contains(got, "`whatskept live` is not running") ||
		!strings.Contains(got, "Last known balance: $0.60, checked 30 minutes ago") {
		t.Errorf("check with live down: %q", got)
	}

	stop, err := live.StartFakeSend(root)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if got := text(); !strings.Contains(got, "NOTICE: OpenRouter credit is low: $0.60 left, last checked 30 minutes ago") {
		t.Errorf("low: %q", got)
	}
	save(fmt.Sprintf(`{"balance_usd":1,"checked_at":%q}`, at))
	if got := text(); strings.Contains(got, "NOTICE") {
		t.Errorf("warned at $1: %q", got)
	}
	save(`{"stopped":"openrouter http 402: no credits","waiting":"2 photos, 1 PDF"}`)
	got := text()
	if !strings.Contains(got, `Error: "openrouter http 402: no credits". Waiting: 2 photos, 1 PDF.`) ||
		strings.Contains(strings.ToLower(got), "enrich") {
		t.Errorf("stopped: %q", got)
	}

	// Topped up: the check answers, and the warning is gone everywhere.
	save(low)
	var out creditOut
	res = call(t, sess, "check_credit", map[string]any{"tools_version": Version}, &out)
	if res.IsError || out.BalanceUSD != 5 || strings.Contains(errText(res), "NOTICE") {
		t.Errorf("check = %+v, %q", out, errText(res))
	}
	if got := text(); strings.Contains(got, "NOTICE") {
		t.Errorf("still warned after the top-up: %q", got)
	}
}

func TestAgo(t *testing.T) {
	for d, want := range map[time.Duration]string{
		20 * time.Second: "just now", time.Minute: "1 minute ago", 59 * time.Minute: "59 minutes ago",
		61 * time.Minute: "1 hour ago", 30 * time.Hour: "30 hours ago", 72 * time.Hour: "3 days ago",
	} {
		if got := ago(d); got != want {
			t.Errorf("ago(%s) = %q, want %q", d, got, want)
		}
	}
}
