package live

// OpenRouter credit. While live enriches, it checks the balance at
// start and hourly, and keeps the last answer — and what stopped the
// enrichment, if something did — in .whatskept/openrouter_credit.json,
// where the MCP server finds what to warn the user about. A failed
// check is logged and leaves the last answer in place.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"whatskept/internal/enrich"
	"whatskept/internal/workspace"
)

const creditEvery = time.Hour

// Credit is what live last knew about paying for enrichment.
type Credit struct {
	BalanceUSD *float64  `json:"balance_usd,omitempty"` // nil until a check succeeds
	CheckedAt  time.Time `json:"checked_at,omitzero"`
	// Stopped is the error that no file gets past, "" while enrichment
	// works; Waiting then counts live's queued files, by kind.
	Stopped string `json:"stopped,omitempty"`
	Waiting string `json:"waiting,omitempty"`
}

// SavedCredit returns what live last saved for the workspace at root;
// the zero Credit when there is nothing.
func SavedCredit(root string) Credit {
	var c Credit
	data, err := os.ReadFile(workspace.CreditPath(root))
	if err != nil || json.Unmarshal(data, &c) != nil {
		return Credit{}
	}
	return c
}

// saveCredit writes atomically: the MCP server reads at any moment.
func saveCredit(root string, c Credit) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	dst := workspace.CreditPath(root)
	if err := os.WriteFile(dst+".tmp", append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(dst+".tmp", dst)
}

// Running reports whether a live answers in the workspace at root — a
// crash leaves live.json behind, so its presence is not enough.
func Running(root string) bool {
	data, err := os.ReadFile(workspace.LiveEndpointPath(root))
	if err != nil {
		return false
	}
	var ep endpoint
	if json.Unmarshal(data, &ep) != nil {
		return false
	}
	conn, err := net.DialTimeout("tcp", ep.Addr, time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

type creditReply struct {
	Credit
	Error string `json:"error,omitempty"`
}

func (r creditReply) errText() string { return r.Error }

// CheckCredit asks the running live to fetch the OpenRouter balance now.
func CheckCredit(ctx context.Context, root string) (Credit, error) {
	r, err := post[creditReply](ctx, root, "credit", struct{}{})
	if err == nil && r.BalanceUSD == nil {
		err = errors.New("live answered without a balance")
	}
	return r.Credit, err
}

// watchCredit checks the balance now and every hour until ctx is done.
func (e *enricher) watchCredit(ctx context.Context) {
	t := time.NewTicker(creditEvery)
	defer t.Stop()
	for {
		_, _ = e.checkCredit(ctx) // logged there
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// checkCredit fetches the balance and saves it. If enrichment is
// stopped it is also tried again now, whatever the check finds: some
// keys may spend credit but not read the balance.
func (e *enricher) checkCredit(ctx context.Context) (Credit, error) {
	if e.stoppedOn() != "" {
		defer e.Nudge()
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	balance, err := e.c.Balance(ctx)
	if err != nil {
		logf("OpenRouter balance check failed: %v", err)
		return Credit{}, err
	}
	logf("OpenRouter balance usd=%.2f", balance)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.credit.BalanceUSD, e.credit.CheckedAt = &balance, time.Now().UTC()
	e.saveCredit()
	return e.credit, nil
}

// setStopped records what enrichment is stuck on and how much waits
// for it, or with "" that it works. Both are logged as they change.
func (e *enricher) setStopped(reason, waiting string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.credit.Stopped == reason && e.credit.Waiting == waiting {
		return
	}
	if e.credit.Stopped != reason {
		if reason == "" {
			logf("enrichment working again")
		} else {
			logf("enrichment STOPPED: %s — capture continues; retrying every %s", reason, enrichBackstop)
		}
	}
	e.credit.Stopped, e.credit.Waiting = reason, waiting
	e.saveCredit()
}

// stoppedOn returns the error enrichment is stuck on, or "".
func (e *enricher) stoppedOn() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.credit.Stopped
}

// saveCredit writes e.credit out; e.mu is held.
func (e *enricher) saveCredit() {
	if err := saveCredit(e.root, e.credit); err != nil {
		logf("save OpenRouter credit: %v", err)
	}
}

// describeQueue counts files the way a person would: "2 photos, 1 video".
func describeQueue(items []enrich.QueueItem) string {
	kinds := []string{"photo", "video", "GIF", "sticker", "voice note", "PDF"}
	n := map[string]int{}
	for _, it := range items {
		kind := "photo"
		switch {
		case it.Kind == "voice":
			kind = "voice note"
		case it.Kind == "documents":
			kind = "PDF"
		case filepath.Ext(it.Path) == ".m4v":
			kind = "video"
		case filepath.Ext(it.Path) == ".mp4":
			kind = "GIF"
		case filepath.Ext(it.Path) == ".webp":
			kind = "sticker"
		}
		n[kind]++
	}
	var parts []string
	for _, kind := range kinds {
		switch {
		case n[kind] == 1:
			parts = append(parts, "1 "+kind)
		case n[kind] > 1:
			parts = append(parts, fmt.Sprintf("%d %ss", n[kind], kind))
		}
	}
	return strings.Join(parts, ", ")
}
