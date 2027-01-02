package live

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"whatskept/internal/backup"
	"whatskept/internal/chatdb"
	"whatskept/internal/enrich"
	"whatskept/internal/workspace"
)

func makeMarker(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".whatskept"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestCheckCredit: a check saves the balance; a failed one reports the
// error and leaves the saved balance and its time alone.
func TestCheckCredit(t *testing.T) {
	root := t.TempDir()
	makeMarker(t, root)
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/credits" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, `{"data":{"total_credits":10,"total_usage":9.4}}`)
	}))
	defer srv.Close()
	e := &enricher{root: root, c: &enrich.Client{APIKey: "k", BaseURL: srv.URL}}

	stop, err := startSend(root, nil, nil, nil, nil, nil, nil, mentionPeople{}, chatOps{credit: e.checkCredit})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	got, err := CheckCredit(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	saved := SavedCredit(root)
	if *got.BalanceUSD < 0.59 || *got.BalanceUSD > 0.61 || saved.BalanceUSD == nil ||
		*saved.BalanceUSD != *got.BalanceUSD || time.Since(saved.CheckedAt) > time.Minute {
		t.Errorf("got %+v, saved %+v", got, saved)
	}

	status = http.StatusForbidden
	if _, err := CheckCredit(context.Background(), root); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("refused check: err = %v", err)
	}
	after := SavedCredit(root)
	if after.BalanceUSD == nil || *after.BalanceUSD != *saved.BalanceUSD || !after.CheckedAt.Equal(saved.CheckedAt) {
		t.Errorf("a failed check changed the saved balance: %+v", after)
	}
}

// TestCheckCreditWithoutKey: with no key there is nothing to check, and
// what an earlier run saved is gone.
func TestCheckCreditWithoutKey(t *testing.T) {
	root := t.TempDir()
	makeMarker(t, root)
	if err := saveCredit(root, Credit{Stopped: "x"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(enrich.APIKeyEnv, "")
	if e, err := startEnricher(context.Background(), root, ""); e != nil || err != nil {
		t.Fatalf("enricher = %v, %v", e, err)
	}
	if _, err := os.Stat(workspace.CreditPath(root)); !os.IsNotExist(err) {
		t.Errorf("credit file still there: %v", err)
	}
	stop, err := startSend(root, nil, nil, nil, nil, nil, nil, mentionPeople{}, chatOps{})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if _, err := CheckCredit(context.Background(), root); err == nil || !strings.Contains(err.Error(), enrich.APIKeyEnv) {
		t.Errorf("err = %v, want the missing key", err)
	}
}

// TestEnrichmentResumes: a hard error is saved with what waits for it —
// live's own captures only — one file is tried per sweep, and the first
// that gets through clears it and lets the rest follow.
func TestEnrichmentResumes(t *testing.T) {
	w, e, root := enrichFixture(t)
	makeMarker(t, root)
	if _, err := w.Apply(context.Background(), decide(imageEvent("LIVE2", "moon"), nil)); err != nil {
		t.Fatal(err)
	}
	client, calls := fakeOpenRouter(t, 402, `{"error":{"code":402,"message":"insufficient credits"}}`)
	e.c = client
	e.sweep(context.Background())
	e.sweep(context.Background())
	c := SavedCredit(root)
	if !strings.Contains(c.Stopped, "insufficient credits") || c.Waiting != "2 photos" {
		t.Errorf("saved = %+v", c)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want one per sweep", calls.Load())
	}

	e.c, _ = fakeOpenRouter(t, 200, imageOK)
	e.sweep(context.Background())
	if c := SavedCredit(root); c.Stopped != "" || c.Waiting != "" {
		t.Errorf("after recovery: %+v", c)
	}
	if e.enriched != 2 {
		t.Errorf("enriched = %d, want 2", e.enriched)
	}
}

// TestCheckCreditRetries: asking for the balance while stopped tries the
// waiting files at once, not at the next backstop.
func TestCheckCreditRetries(t *testing.T) {
	_, e, root := enrichFixture(t)
	makeMarker(t, root)
	e.c, _ = fakeOpenRouter(t, 402, `{}`)
	e.sweep(context.Background())
	if SavedCredit(root).Stopped == "" {
		t.Fatal("not stopped")
	}
	e.c, _ = fakeOpenRouter(t, 200, imageOK)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.loop(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	if _, err := e.checkCredit(ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); SavedCredit(root).Stopped != ""; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("still stopped after the check")
		}
	}
}

// TestStopClearsWithQueue: once nothing waits, nothing is stuck.
func TestStopClearsWithQueue(t *testing.T) {
	w, e, root := enrichFixture(t)
	makeMarker(t, root)
	e.c, _ = fakeOpenRouter(t, 402, `{}`)
	e.sweep(context.Background())
	if SavedCredit(root).Stopped == "" {
		t.Fatal("not stopped")
	}
	db, err := chatdb.Open(w.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM ZWAMESSAGE WHERE Z_PK = 1`); err != nil {
		t.Fatal(err)
	}
	e.sweep(context.Background())
	if c := SavedCredit(root); c.Stopped != "" {
		t.Errorf("still stopped with an empty queue: %+v", c)
	}
}

func TestDescribeQueue(t *testing.T) {
	var items []enrich.QueueItem
	for _, f := range []struct{ kind, name string }{
		{"documents", "1.pdf"}, {"images", "2.jpg"}, {"images", "3.jpg"}, {"images", "4.m4v"},
		{"images", "5.mp4"}, {"images", "6.webp"}, {"voice", "7.opus"}, {"voice", "8.opus"},
	} {
		items = append(items, enrich.QueueItem{Kind: f.kind, Path: filepath.Join(backup.UnenrichedDir, f.name)})
	}
	if got, want := describeQueue(items), "2 photos, 1 video, 1 GIF, 1 sticker, 2 voice notes, 1 PDF"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
