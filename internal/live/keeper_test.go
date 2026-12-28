package live

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mau.fi/libsignal/ecc"
	"go.mau.fi/libsignal/keys/identity"
	"go.mau.fi/libsignal/keys/prekey"
	"go.mau.fi/libsignal/util/optional"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"whatskept/internal/chatdb"
)

// holdLock takes the database's write lock from another connection.
func holdLock(t *testing.T, w *Writer) (release func()) {
	t.Helper()
	ctx := context.Background()
	db, err := chatdb.Open(w.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	return func() { tx.Rollback(); db.Close() }
}

// Every change waits for another writer instead of failing.
func TestApplyWaitsForLock(t *testing.T) {
	for _, wal := range []bool{true, false} {
		w, _ := newTestWriter(t)
		if !wal {
			var mode string
			if err := queryDB(t, w, `PRAGMA journal_mode = DELETE`).Scan(&mode); err != nil || mode != "delete" {
				t.Fatalf("journal mode %q, %v", mode, err)
			}
		}
		ctx := context.Background()
		if _, err := w.Apply(ctx, decide(dmEvent("M", "hello"), nil)); err != nil {
			t.Fatal(err)
		}
		for name, p := range map[string]plan{
			"insert":   decide(dmEvent("M2", "hi"), nil),
			"edit":     {Action: actionEdit, TargetID: "M", Text: "edited"},
			"reaction": decide(reactionEvent("R", "M", "👍"), nil),
			"revoke":   {Action: actionRevoke, TargetID: "M2"},
		} {
			release := holdLock(t, w)
			time.AfterFunc(100*time.Millisecond, release)
			start := time.Now()
			if _, err := w.Apply(ctx, p); err != nil {
				t.Errorf("wal=%v %s: %v", wal, name, err)
			} else if d := time.Since(start); d < 80*time.Millisecond {
				t.Errorf("wal=%v %s: done after %v, under the lock", wal, name, d)
			}
		}
	}
}

// Messages arriving while live enriches are each stored, once.
func TestCaptureDuringEnrichment(t *testing.T) {
	w, e, _ := enrichFixture(t)
	ctx := context.Background()
	for i := range 100 {
		if _, err := w.Apply(ctx, decide(imageEvent(fmt.Sprintf("IMG%d", i), "pic"), nil)); err != nil {
			t.Fatal(err)
		}
	}
	e.c, _ = fakeOpenRouter(t, 200, imageOK)
	done := make(chan struct{})
	go func() { e.sweep(ctx); close(done) }()
	n := 0
	for running := true; running; n++ {
		select {
		case <-done:
			running = false
		case <-time.After(2 * time.Millisecond):
		}
		id := fmt.Sprintf("T%d", n)
		for _, p := range []plan{decide(dmEvent(id, "hello"), nil), {Action: actionEdit, TargetID: id, Text: "edited"},
			decide(reactionEvent("R"+id, id, "👍"), nil)} {
			if _, err := w.Apply(ctx, p); err != nil {
				t.Errorf("%s action %d: %v", id, p.Action, err)
			}
		}
	}
	var rows, reacted int
	if err := queryDB(t, w, `SELECT COUNT(*) FROM ZWAMESSAGE WHERE ZSTANZAID LIKE 'T%' AND ZTEXT = 'edited'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := queryDB(t, w, `SELECT COUNT(*) FROM wa_reaction`).Scan(&reacted); err != nil {
		t.Fatal(err)
	}
	if rows != n || reacted != n || e.enriched != 101 || e.failed != 0 {
		t.Errorf("%d messages: %d rows, %d reactions; enriched %d, failed %d", n, rows, reacted, e.enriched, e.failed)
	}
}

// busyError is SQLite's own.
func busyError(t *testing.T, w *Writer) error {
	t.Helper()
	defer holdLock(t, w)()
	db, err := sql.Open("sqlite", "file:"+w.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO wa_live_pk (pk) VALUES (-1)`)
	if !chatdb.Locked(err) {
		t.Fatalf("err = %v, want a locked database", err)
	}
	return err
}

func TestKeeper(t *testing.T) {
	w, _ := newTestWriter(t)
	ctx := context.Background()
	busy := busyError(t, w)
	var fail error
	bad := ""
	var late []string
	k := newKeeper(w, func(what string, res Result) { late = append(late, what) })
	k.wait, k.pause = 20*time.Millisecond, time.Millisecond
	k.apply = func(ctx context.Context, p plan) (Result, error) {
		if fail != nil {
			return Result{}, fmt.Errorf("insert message: %w", fail)
		}
		if p.StanzaID == bad && bad != "" {
			return Result{}, errors.New("malformed")
		}
		return w.Apply(ctx, p)
	}
	put := func(id string, p plan) error { _, err := k.store(ctx, id, id, p); return err }
	text := func(id string) (s string) {
		queryDB(t, w, `SELECT ZTEXT FROM ZWAMESSAGE WHERE ZSTANZAID = ?`, id).Scan(&s)
		return s
	}
	edit := func(to string, at int64) plan {
		return plan{Action: actionEdit, TargetID: "A", Text: to, Timestamp: time.Unix(at, 0)}
	}

	// The normal case: nothing is set aside.
	if err := put("A", decide(dmEvent("A", "one"), nil)); err != nil || k.heartbeat() != "" {
		t.Fatalf("%v, %q", err, k.heartbeat())
	}

	// One that doesn't: reported, named once however often delivered,
	// and tried again in order.
	fail = busy
	for _, id := range []string{"B", "B", "C"} {
		if err := put(id, decide(dmEvent(id, id), nil)); !chatdb.Locked(err) {
			t.Errorf("%s: %v", id, err)
		}
	}
	if err := put("E1", edit("two", 1)); err == nil {
		t.Error("edit stored")
	}
	if got := k.heartbeat(); got != " | NOT STORED=3: B; C; E1" {
		t.Errorf("heartbeat %q", got)
	}
	fail = nil
	if err := put("E2", edit("three", 2)); err != nil { // the newer edit lands last
		t.Error(err)
	}
	if !slices.Equal(late, []string{"B", "C", "E1"}) || k.heartbeat() != "" || text("A") != "three" || text("B") != "B" {
		t.Errorf("late %v, heartbeat %q, A=%q B=%q", late, k.heartbeat(), text("A"), text("B"))
	}

	// Delivered again after all: confirmed, and the old edit stays undone.
	if put("B", decide(dmEvent("B", "B"), nil)) != nil || put("E1", edit("two", 1)) != nil || text("A") != "three" {
		t.Errorf("redelivery: A=%q", text("A"))
	}
	var n int
	if err := queryDB(t, w, `SELECT COUNT(*) FROM ZWAMESSAGE`).Scan(&n); err != nil || n != 3 {
		t.Errorf("%d rows, %v", n, err)
	}

	// One that can't be stored for another reason doesn't block others.
	bad = "BAD"
	if err := put("BAD", decide(dmEvent("BAD", "x"), nil)); err == nil || chatdb.Locked(err) {
		t.Errorf("bad: %v", err)
	}
	if err := put("D", decide(dmEvent("D", "D"), nil)); err != nil || text("D") != "D" || !strings.Contains(k.heartbeat(), "=1: BAD") {
		t.Errorf("after bad: %v, %q", err, k.heartbeat())
	}
}

// Attachments past the limit aren't kept in memory, but stay listed
// until WhatsApp has delivered them again.
func TestKeeperTooManyAttachments(t *testing.T) {
	w, _ := newTestWriter(t)
	ctx := context.Background()
	full := true
	k := newKeeper(w, func(string, Result) {})
	k.apply = func(context.Context, plan) (Result, error) {
		if full {
			return Result{}, errors.New("disk full")
		}
		return Result{Action: actionInsert}, nil
	}
	put := func(n int) { id := fmt.Sprintf("P%d.", n); k.store(ctx, id, id, decide(imageEvent(id, "x"), nil)) }
	for n := range maxFiles + 2 {
		put(n)
	}
	k.store(ctx, "TEXT", "TEXT", decide(dmEvent("TEXT", "x"), nil)) // no file: always kept
	if h := k.heartbeat(); !strings.Contains(h, "NOT STORED=103:") || !strings.Contains(h, "P101.") {
		t.Errorf("heartbeat %q", h)
	}
	full = false
	k.flush(ctx)
	if h := k.heartbeat(); h != " | NOT STORED=2: P100.; P101." {
		t.Errorf("after recovery: %q", h)
	}
	put(100)
	put(101)
	if h := k.heartbeat(); h != "" {
		t.Errorf("after redelivery: %q", h)
	}
}

// A message left unconfirmed can be read when WhatsApp delivers it
// again; one that was stored is not handled twice.
func TestRedelivery(t *testing.T) {
	ctx := context.Background()
	device := func(user string) *store.Device {
		c, err := openSession(ctx, filepath.Join(t.TempDir(), "session.db"), waLog.Noop)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		d := c.NewDevice()
		d.ID = &types.JID{User: user, Server: types.DefaultUserServer}
		d.Account = &waAdv.ADVSignedDeviceIdentity{
			Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64),
		}
		if err := c.PutDevice(ctx, d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	alice, bob := device("971500000001"), device("971500000000")
	pre, err := bob.PreKeys.GenOnePreKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bundle := prekey.NewBundle(bob.RegistrationID, 0, optional.NewOptionalUint32(pre.KeyID), bob.SignedPreKey.KeyID,
		ecc.NewDjbECPublicKey(*pre.Pub), ecc.NewDjbECPublicKey(*bob.SignedPreKey.Pub), *bob.SignedPreKey.Signature,
		identity.NewKey(ecc.NewDjbECPublicKey(*bob.IdentityKey.Pub)))
	sender, receiver := newClient(alice, waLog.Noop), newClient(bob, waLog.Noop)
	var got []string
	ok := true
	receiver.AddEventHandlerWithSuccessStatus(func(evt any) bool {
		if v, is := evt.(*events.Message); is {
			got = append(got, v.Message.GetConversation())
			return ok
		}
		return true
	})
	for i, text := range []string{"first", "second"} { // a new session, and an established one
		plain, err := proto.Marshal(&waE2E.Message{Conversation: proto.String(text)})
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			bundle = nil
		}
		enc, _, err := sender.DangerousInternals().EncryptMessageForDevice(ctx, plain, *bob.ID, bundle, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		deliver := func() {
			info := &types.MessageInfo{ID: types.MessageID(text), Timestamp: time.Unix(1_800_000_000, 0),
				MessageSource: types.MessageSource{Chat: *alice.ID, Sender: *alice.ID}}
			receiver.DangerousInternals().DecryptMessages(ctx, info, &waBinary.Node{Tag: "message", Content: []waBinary.Node{*enc}})
		}
		got, ok = nil, false
		deliver() // not stored
		deliver() // still not
		ok = true
		deliver() // stored
		deliver() // a repeat, ignored
		if !slices.Equal(got, []string{text, text, text}) {
			t.Errorf("handled %q, want %s three times", got, text)
		}
	}
}
