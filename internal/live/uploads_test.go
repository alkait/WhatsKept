package live

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"

	"whatskept/internal/workspace"
)

// putUpload places a file among the workspace's uploads, unchecked.
func putUpload(t *testing.T, root string, data []byte) string {
	t.Helper()
	name := rand.Text()
	err := storeUpload(root, name, "file", bytes.NewReader(data), FileKind{
		func([]byte) (int64, error) { return 128 << 20, nil }, func(*os.File) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func uploadsIn(t *testing.T, root string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(workspace.UploadsDir(root))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// longVideo is the video fixture with media data padded to size bytes.
func longVideo(t *testing.T, size int) []byte {
	t.Helper()
	b := fixture(t, "video.mp4")
	pad := make([]byte, size-len(b))
	binary.BigEndian.PutUint32(pad, uint32(len(pad)))
	copy(pad[4:], "mdat")
	return append(b, pad...)
}

func TestTake(t *testing.T) {
	_, root, _ := sendFixture(t)
	ctx, dir := context.Background(), t.TempDir()
	video := fixture(t, "video.mp4")
	big := append(photo(t, 16, 8, 1), make([]byte, SendMaxBytes)...)
	for name, c := range map[string]struct {
		data []byte
		take func(context.Context, string, string) (string, error)
		want string
	}{
		"ok.jpg":     {photo(t, 16, 8, 1), TakeMedia, ""},
		"ok.mp4":     {video, TakeMedia, ""},
		"long.mp4":   {longVideo(t, SendMaxBytes+1), TakeMedia, ""},
		"ok.ogg":     {voiceFixture(t), TakeVoice, ""},
		"a.gif":      {[]byte("GIF89a"), TakeMedia, "a.gif: WhatsApp can't play"},
		"a.txt":      {[]byte("hello"), TakeMedia, "a.txt: not a JPEG"},
		"empty":      {nil, TakeMedia, "empty: not a JPEG"},
		"cut.ogg":    {voiceFixture(t)[:5000], TakeVoice, "cut.ogg: a voice note must be"},
		"cut.jpg":    {photo(t, 16, 8, 1)[:200], TakeMedia, "cut.jpg: the file is damaged"},
		"song.mp3":   {[]byte("ID3 a song in another format"), TakeVoice, "song.mp3: a voice note must be"},
		"big.jpg":    {big, TakeMedia, "big.jpg is over 16 MiB"},
		"huge.mp4":   {longVideo(t, VideoMaxBytes+1), TakeMedia, "huge.mp4 is over 90 MiB"},
		"no-such":    {nil, TakeMedia, "no such file"},
		"not-a-file": {nil, TakeMedia, "is not a file"},
	} {
		path := filepath.Join(dir, name)
		switch name {
		case "no-such":
		case "not-a-file":
			path = dir
		default:
			if err := os.WriteFile(path, c.data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		up, err := c.take(ctx, root, path)
		if c.want != "" {
			if err == nil || !strings.Contains(err.Error(), c.want) || len(uploadsIn(t, root)) != 0 {
				t.Errorf("%s: err = %v, want %q; left %v", name, err, c.want, uploadsIn(t, root))
			}
			continue
		}
		copied := filepath.Join(workspace.UploadsDir(root), up)
		got, rerr := os.ReadFile(copied)
		if strings.HasSuffix(name, ".mp4") { // cleaned on the way in
			if bytes.Contains(got, []byte("+25.2048")) {
				t.Errorf("%s: the place is still there", name)
			}
			got = c.data[:len(got)]
		}
		if err != nil || rerr != nil || !bytes.Equal(got, c.data) {
			t.Fatalf("%s: %v, %v, %d bytes", name, err, rerr, len(got))
		}
		if fi, _ := os.Stat(copied); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v, want private", name, fi.Mode())
		}
		Drop(root, up)
	}

	// Full: refused, and what waits is kept.
	full := filepath.Join(workspace.UploadsDir(root), "FULL")
	if err := os.WriteFile(full, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(full, uploadsMaxBytes-SendMaxBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := TakeMedia(ctx, root, filepath.Join(dir, "ok.jpg")); err == nil || !strings.Contains(err.Error(), "too many files") {
		t.Errorf("full: %v", err)
	}
	if got := uploadsIn(t, root); len(got) != 1 {
		t.Errorf("uploads = %v", got)
	}

	// Without live nothing is copied, and no workspace appears.
	bare := t.TempDir()
	if _, err := TakeMedia(ctx, bare, filepath.Join(dir, "ok.jpg")); !errors.Is(err, ErrNotRunning) {
		t.Errorf("no live: %v", err)
	}
	if entries, _ := os.ReadDir(bare); len(entries) != 0 {
		t.Errorf("created %v", entries)
	}
}

func TestSweepUploads(t *testing.T) {
	root := initWorkspace(t)
	sweepUploads(root, time.Now()) // no uploads yet
	old, fresh := putUpload(t, root, []byte("old")), putUpload(t, root, []byte("fresh"))
	at := time.Now().Add(-uploadKeep - time.Second)
	if err := os.Chtimes(filepath.Join(workspace.UploadsDir(root), old), at, at); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	SweepUploads(ctx, root) // one sweep at the start, then it ends
	if got := uploadsIn(t, root); len(got) != 1 || got[0] != fresh {
		t.Errorf("left %v, want only %s", got, fresh)
	}
}

// A video past what enrichment takes goes out whole, cleaned, and is
// recorded without its file.
func TestSendLongVideo(t *testing.T) {
	w, root, wire := sendFixture(t)
	in := longVideo(t, SendMaxBytes+5_000_000)
	sent, err := SendMedia(context.Background(), root, "+971500000001", Media{File: putUpload(t, root, in), Caption: "the trip"})
	if err != nil || sent.Warning != "" {
		t.Fatalf("%+v, %v", sent, err)
	}
	if out := wire.uploads[0]; len(out) != len(in) || bytes.Contains(out, []byte("+25.2048")) || wire.uploadTypes[0] != whatsmeow.MediaVideo {
		t.Errorf("uploaded %d of %d bytes as %s", len(out), len(in), wire.uploadTypes[0])
	}
	if n := wire.msgs[0].GetVideoMessage().GetFileLength(); n != uint64(len(in)) {
		t.Errorf("message says %d bytes", n)
	}
	var typ, size int
	var title string
	if err := queryDB(t, w, `SELECT m.ZMESSAGETYPE, mi.ZFILESIZE, mi.ZTITLE FROM ZWAMESSAGE m
		JOIN ZWAMEDIAITEM mi ON mi.ZMESSAGE = m.Z_PK WHERE m.ZSTANZAID = ?`, sent.ID).Scan(&typ, &size, &title); err != nil {
		t.Fatal(err)
	}
	if typ != 2 || size != len(in) || title != "the trip" {
		t.Errorf("row: type=%d size=%d title=%q", typ, size, title)
	}
	if n := queueSize(root); n != 0 {
		t.Errorf("%d files queued", n)
	}
}

// A caller that gives up during the upload gets nothing sent; one that
// gives up later doesn't stop the message or its recording. A send
// WhatsApp doesn't answer says it may have gone out.
func TestSendInterrupted(t *testing.T) {
	w, root, wire := sendFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	wire.onUpload = func() {
		cancel()
		time.Sleep(200 * time.Millisecond) // for live to notice
		close(served)
	}
	if _, err := SendMedia(ctx, root, "+971500000001", Media{File: putUpload(t, root, photo(t, 16, 8, 1))}); err == nil {
		t.Error("cancelled send succeeded")
	}
	<-served
	wire.onUpload = nil

	wire.err = whatsmeow.ErrMessageTimedOut
	if _, err := Send(context.Background(), root, "+971500000001", "hi", ""); err == nil || err.Error() != errUnconfirmed.Error() {
		t.Errorf("unanswered: %v", err)
	}
	wire.err = nil

	ctx, cancel = context.WithCancel(context.Background())
	wire.onDeliver = func(dctx context.Context) {
		cancel()
		time.Sleep(200 * time.Millisecond)
		if dctx.Err() != nil {
			t.Error("the caller's leaving cancelled a message on its way out")
		}
	}
	Send(ctx, root, "+971500000001", "on its way", "")
	wait := time.Now().Add(5 * time.Second)
	for {
		var n int
		if err := queryDB(t, w, `SELECT COUNT(*) FROM ZWAMESSAGE WHERE ZTEXT = 'on its way'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			break
		}
		if time.Now().After(wait) {
			t.Fatal("never recorded")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(wire.msgs) != 1 {
		t.Errorf("sent %d messages, want 1", len(wire.msgs))
	}
}
