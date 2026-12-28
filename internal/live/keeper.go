package live

// Never losing a received message to a database that can't be written
// right now. A change waits its turn (chatdb); one that outlasts even
// that is retried here, then set aside in memory and tried again every
// minute, in order. Until it is stored WhatsApp is not told we have it,
// so should live stop first, it delivers the message again.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"whatskept/internal/chatdb"
)

const (
	storeWait = chatdb.Wait // how long a change holds up the ones behind it
	maxFiles  = 100         // attachments kept in memory at most; WhatsApp still has the rest
)

type keeper struct {
	apply func(context.Context, plan) (Result, error)
	// late is told of a change stored after being set aside.
	late        func(what string, res Result)
	wait, pause time.Duration

	mu      sync.Mutex
	pending []unstored
	// settled holds what was stored late: delivered again, an old edit
	// would undo a newer one.
	settled map[string]bool

	statusMu sync.Mutex
	status   string
}

type unstored struct {
	key, what string
	p         plan
	// dropped is one of too many attachments to keep: it stays listed
	// until WhatsApp delivers it again.
	dropped bool
}

func newKeeper(w *Writer, late func(what string, res Result)) *keeper {
	return &keeper{apply: w.Apply, late: late, wait: storeWait, pause: 250 * time.Millisecond, settled: map[string]bool{}}
}

// store applies p, waiting out a locked database. id is the stanza that
// carried it and what names it in the log. On an error it has been set
// aside, and must not be confirmed to WhatsApp.
func (k *keeper) store(ctx context.Context, id, what string, p plan) (res Result, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	key := fmt.Sprint(id, " ", p.Action, " ", p.Timestamp.Unix())
	if k.settled[key] {
		return Result{Action: actionSkip, Reason: "already stored, late"}, nil
	}
	for deadline := time.Now().Add(k.wait); ; time.Sleep(k.pause) {
		if err = k.flush(ctx); err == nil {
			res, err = k.apply(ctx, p)
		}
		if !chatdb.Locked(err) || time.Now().After(deadline) {
			break
		}
	}
	at, files := -1, 0
	for i, u := range k.pending {
		if u.key == key {
			at = i
		}
		if u.p.Media != nil {
			files++
		}
	}
	if err == nil || k.settled[key] {
		if at >= 0 { // a dropped one, delivered again
			k.pending = slices.Delete(k.pending, at, at+1)
			k.setStatus()
		}
		return res, nil
	}
	u := unstored{key: key, what: what, p: p}
	next := "trying again every minute"
	if p.Media != nil && files >= maxFiles && (at < 0 || k.pending[at].dropped) {
		u.p, u.dropped = plan{}, true
		next = "too many waiting; WhatsApp delivers it again at the next connect"
	}
	logf("NOT STORED %s: %v — %s", what, err, next)
	if at < 0 {
		k.pending = append(k.pending, u)
	} else if k.pending[at].dropped {
		k.pending[at] = u
	}
	k.setStatus()
	return res, err
}

// flush tries what was set aside, oldest first. The error is a locked
// database; a change that fails otherwise doesn't hold up the rest.
func (k *keeper) flush(ctx context.Context) error {
	if len(k.pending) == 0 {
		return nil
	}
	defer k.setStatus()
	var left []unstored
	for i, u := range k.pending {
		if u.dropped {
			left = append(left, u)
			continue
		}
		res, err := k.apply(ctx, u.p)
		if chatdb.Locked(err) {
			k.pending = append(left, k.pending[i:]...)
			return err
		}
		if err != nil {
			left = append(left, u)
			continue
		}
		k.settled[u.key] = true
		k.late(u.what, res)
	}
	k.pending = left
	return nil
}

// run retries what was set aside every minute until ctx ends.
func (k *keeper) run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			k.mu.Lock()
			_ = k.flush(context.Background())
			k.mu.Unlock()
		}
	}
}

func (k *keeper) setStatus() {
	var s string
	if len(k.pending) > 0 {
		var names []string
		for _, u := range k.pending {
			names = append(names, u.what)
		}
		s = fmt.Sprintf(" | NOT STORED=%d: %s", len(names), strings.Join(names, "; "))
	}
	k.statusMu.Lock()
	k.status = s
	k.statusMu.Unlock()
}

// heartbeat names what is still not stored; empty when nothing is. It
// never waits on a store in progress.
func (k *keeper) heartbeat() string {
	k.statusMu.Lock()
	defer k.statusMu.Unlock()
	return k.status
}
