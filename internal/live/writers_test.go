package live

// Several writers on one database: what each does while another is at it.

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"whatskept/internal/backup"
	"whatskept/internal/chatdb"
	"whatskept/internal/enrich"
	"whatskept/internal/views"
)

// duringCall is an OpenRouter that runs hook while the call is under way.
func duringCall(t *testing.T, hook func()) (*enrich.Client, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		hook()
		fmt.Fprint(w, imageOK)
	}))
	t.Cleanup(srv.Close)
	return &enrich.Client{APIKey: "k", BaseURL: srv.URL, HTTPClient: srv.Client(), MaxRetries: 1}, &calls
}

func TestDeletedDuringEnrichment(t *testing.T) {
	w, e, _ := enrichFixture(t)
	ctx := context.Background()
	e.c, _ = duringCall(t, func() {
		if _, err := w.Apply(ctx, plan{Action: actionRevoke, TargetID: "LIVE1"}); err != nil {
			t.Error(err)
		}
	})
	e.sweep(ctx)
	var texts, indexed int
	if err := queryDB(t, w, `SELECT (SELECT COUNT(*) FROM wa_image_text), (SELECT COUNT(*) FROM messages_fts WHERE rowid = 1)`).
		Scan(&texts, &indexed); err != nil || texts != 0 || indexed != 0 || e.failed != 0 {
		t.Errorf("texts %d, indexed %d, failed %d, %v", texts, indexed, e.failed, err)
	}
	if mine, _, err := e.pending(nil); err != nil || len(mine) != 0 {
		t.Errorf("still queued: %v, %v", mine, err)
	}
}

// A lock held past SQLite's own 5 seconds of waiting costs nothing: not
// a read, archive or list change, and not a result already paid for.
func TestLongLock(t *testing.T) {
	t.Parallel()
	w, e, _ := enrichFixture(t)
	ctx := context.Background()
	chat := dmEvent("M", "hi").Info.Chat
	label := &waSyncAction.SyncActionValue{LabelEditAction: &waSyncAction.LabelEditAction{Name: proto.String("Work")}}
	var release func()
	var wg sync.WaitGroup
	try := func(what string, f func(w *Writer) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f(&Writer{dbPath: w.dbPath, root: w.root}); err != nil { // its own, not to queue behind the others
				t.Errorf("%s: %v", what, err)
			}
		}()
	}
	var calls *atomic.Int64
	e.c, calls = duringCall(t, func() {
		release = holdLock(t, w)
		time.AfterFunc(5400*time.Millisecond, release)
		try("read", func(w *Writer) error { _, _, err := w.SetRead(ctx, chat, false, time.Now()); return err })
		try("archive", func(w *Writer) error { _, _, err := w.SetArchived(ctx, chat, true); return err })
		try("list", func(w *Writer) error {
			_, err := w.ApplyListRecord(ctx, []string{"label_edit", "7"}, label)
			return err
		})
		// Looking something up needs no lock at all.
		start := time.Now()
		if _, err := w.quote(ctx, chat, "LIVE1"); err != nil || time.Since(start) > time.Second {
			t.Errorf("quote: %v after %v", err, time.Since(start))
		}
		if _, err := w.archiveTarget(ctx, chat); err != nil || time.Since(start) > time.Second {
			t.Errorf("archive target: %v after %v", err, time.Since(start))
		}
	})
	e.sweep(ctx)
	wg.Wait()
	var texts, archived, lists int
	var unread sql.NullFloat64
	if err := queryDB(t, w, `SELECT (SELECT COUNT(*) FROM wa_image_text), (SELECT ZARCHIVED FROM ZWACHATSESSION LIMIT 1),
		(SELECT COUNT(*) FROM wa_list), (SELECT MAX(unread_marked) FROM wa_chat_read)`).Scan(&texts, &archived, &lists, &unread); err != nil {
		t.Fatal(err)
	}
	if texts != 1 || archived != 1 || lists != 1 || !unread.Valid || calls.Load() != 1 {
		t.Errorf("texts %d, archived %d, lists %d, marked unread %v, %d paid calls", texts, archived, lists, unread.Valid, calls.Load())
	}
}

// `whatskept enrich` rebuilds the views and the index while live
// stores messages and mcp searches: none trips over another.
func TestCaptureDuringRebuild(t *testing.T) {
	t.Parallel()
	w, _ := newTestWriter(t)
	ctx := context.Background()
	if _, err := w.Apply(ctx, decide(dmEvent("FIRST", "hello"), nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := views.Apply(w.dbPath); err != nil {
		t.Fatal(err)
	}
	stop, done, searched := make(chan struct{}), make(chan int), make(chan struct{})
	reader, err := chatdb.Open(w.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	go func() {
		defer close(searched)
		for {
			select {
			case <-stop:
				return
			default:
			}
			var found int
			if err := reader.QueryRow(`SELECT COUNT(*) FROM messages_fts, sqlite_master v
				WHERE messages_fts MATCH 'hello' AND v.name = 'v_messages'`).Scan(&found); err != nil || found == 0 {
				t.Errorf("search during a rebuild: %d found, %v", found, err)
				return
			}
		}
	}()
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				done <- n
				return
			case <-time.After(time.Millisecond):
			}
			if _, err := w.Apply(ctx, decide(dmEvent(fmt.Sprintf("N%d", n), "hello"), nil)); err != nil {
				t.Errorf("message %d: %v", n, err)
			}
			n++
		}
	}()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if _, err := views.Apply(w.dbPath); err != nil {
			t.Errorf("rebuild: %v", err)
		}
	}
	close(stop)
	n := <-done + 1
	<-searched
	var indexed int
	if err := queryDB(t, w, `SELECT COUNT(*) FROM messages_fts`).Scan(&indexed); err != nil || indexed != n || n < 5 {
		t.Errorf("%d messages, %d indexed, %v", n, indexed, err)
	}
}

// A caption edit reaches the caption, and what enrichment read in the
// picture stays searchable.
func TestCaptionEdit(t *testing.T) {
	w, e, _ := enrichFixture(t)
	ctx := context.Background()
	e.c, _ = fakeOpenRouter(t, 200, imageOK)
	e.sweep(ctx)

	edited := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("sunrise")}}
	v := dmEvent("E1", "")
	v.Info.Edit = types.EditAttributeMessageEdit
	v.Message = &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("LIVE1")}, EditedMessage: edited}}
	sealed := dmEvent("E2", "")
	sealed.Message = &waE2E.Message{SecretEncryptedMessage: &waE2E.SecretEncryptedMessage{}}
	for name, p := range map[string]plan{
		"plain":  decide(v, nil),
		"sealed": decide(sealed, &secretPayload{Msg: edited, Kind: waE2E.SecretEncryptedMessage_MESSAGE_EDIT, TargetID: "LIVE1"}),
	} {
		if p.Action != actionEdit || p.TargetID != "LIVE1" || p.Text != "sunrise" {
			t.Fatalf("%s: plan %+v", name, p)
		}
		if _, err := w.Apply(ctx, p); err != nil {
			t.Fatal(err)
		}
		var title, indexed string
		var text sql.NullString
		if err := queryDB(t, w, `SELECT m.ZTEXT, mi.ZTITLE, f.text FROM ZWAMESSAGE m JOIN ZWAMEDIAITEM mi ON mi.ZMESSAGE = m.Z_PK
			JOIN messages_fts f ON f.rowid = m.Z_PK WHERE m.Z_PK = 1`).Scan(&text, &title, &indexed); err != nil {
			t.Fatal(err)
		}
		if text.Valid || title != "sunrise" || indexed != "total 45 a receipt sunrise" {
			t.Errorf("%s: text %q, caption %q, index %q", name, text.String, title, indexed)
		}
	}
}

// A workspace live started empty: a query mcp has open doesn't block
// writes, and mcp can read it with live stopped.
func TestEmptyWorkspaceIsWAL(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), backup.ChatStorageName)
	if err := backup.CreateEmpty(path); err != nil {
		t.Fatal(err)
	}
	w := &Writer{dbPath: path, root: filepath.Dir(path)}
	if err := w.EnsureReady(ctx); err != nil {
		t.Fatal(err)
	}
	reader, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=query_only(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	rows, err := reader.Query(`SELECT name FROM sqlite_master`)
	if err != nil || !rows.Next() {
		t.Fatalf("read with live stopped: %v", err)
	}
	defer rows.Close()
	start := time.Now()
	if _, err := w.Apply(ctx, decide(dmEvent("M", "hi"), nil)); err != nil || time.Since(start) > time.Second {
		t.Errorf("write during a query: %v after %v", err, time.Since(start))
	}
}
