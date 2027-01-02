package mcpserve

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"whatskept/internal/live"
)

// lowCreditUSD is the OpenRouter balance below which the user is warned.
const lowCreditUSD = 1.0

// creditNotice is the notice every result ends with while OpenRouter
// credit is low or new media is not being made searchable; "" otherwise,
// and while live is not running, when neither is happening.
func creditNotice(root string) string {
	c := live.SavedCredit(root)
	low := c.BalanceUSD != nil && *c.BalanceUSD < lowCreditUSD
	if c.Stopped == "" && !low || !live.Running(root) {
		return ""
	}
	if c.Stopped != "" {
		return fmt.Sprintf("\nNOTICE: new photos, videos, voice notes and PDFs are not being made searchable right now. "+
			"Error: %q. Waiting: %s. Tell the user, once in this conversation, in plain everyday words: what went wrong, "+
			"how many of each can't be searched yet, and that nothing is lost: they're saved and will become searchable "+
			"automatically once the problem is fixed. Don't quote the error unless asked. If they say they've fixed it, call check_credit: it also "+
			"tries again right away.", c.Stopped, c.Waiting)
	}
	return fmt.Sprintf("\nNOTICE: OpenRouter credit is low: %s left, last checked %s. Tell the user, once in this "+
		"conversation, in plain everyday words, and that when it runs out, new photos, videos, voice notes and PDFs "+
		"won't be searchable until they add credit. If they ask for their balance or say they've added credit, call "+
		"check_credit.", dollars(*c.BalanceUSD), ago(time.Since(c.CheckedAt)))
}

type creditOut struct {
	BalanceUSD float64 `json:"balance_usd" jsonschema:"the OpenRouter balance right now, in US dollars"`
}

// checkCredit has the live beside the database fetch the balance; live
// holds the key.
func (s *server) checkCredit(ctx context.Context, _ *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, creditOut, error) {
	root := filepath.Dir(s.dbPath)
	c, err := live.CheckCredit(ctx, root)
	if err != nil {
		if last := live.SavedCredit(root); last.BalanceUSD != nil {
			err = fmt.Errorf("%w. Last known balance: %s, checked %s", err, dollars(*last.BalanceUSD), ago(time.Since(last.CheckedAt)))
		}
		return nil, creditOut{}, err
	}
	return nil, creditOut{BalanceUSD: *c.BalanceUSD}, nil
}

func dollars(v float64) string {
	if v < 0 {
		return fmt.Sprintf("-$%.2f", -v)
	}
	return fmt.Sprintf("$%.2f", v)
}

// ago puts an age in words.
func ago(d time.Duration) string {
	n, unit := int(d.Minutes()), "minute"
	switch {
	case n < 1:
		return "just now"
	case n >= 48*60:
		n, unit = n/(24*60), "day"
	case n >= 60:
		n, unit = n/60, "hour"
	}
	if n > 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s ago", n, unit)
}
