package live

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
)

func (f *fakeWire) upload(ctx context.Context, file io.Reader, mt whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	data, err := io.ReadAll(file)
	if err != nil {
		return whatsmeow.UploadResponse{}, err
	}
	f.uploads = append(f.uploads, data)
	f.uploadTypes = append(f.uploadTypes, mt)
	if f.onUpload != nil {
		f.onUpload()
	}
	return fakeUpload(ctx, bytes.NewReader(data), mt)
}

// voiceFixture is a real 3-second mono Ogg Opus voice note.
func voiceFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "e2e-test", "testdata", "voice.opus"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// oggPage is one Ogg page carrying a single packet.
func oggPage(granule uint64, packet []byte) []byte {
	b := append([]byte("OggS\x00\x00"), make([]byte, 21)...)
	binary.LittleEndian.PutUint64(b[6:], granule)
	b[26] = 1
	return append(append(b, byte(len(packet))), packet...)
}

// opusHead is the stream's first packet.
func opusHead(channels byte, preSkip uint16) []byte {
	b := append([]byte("OpusHead\x01"), channels, 0, 0, 0x80, 0xbb, 0, 0, 0, 0, 0)
	binary.LittleEndian.PutUint16(b[10:], preSkip)
	return b
}

// A voice note goes out as a PTT audio message, the file untouched, and
// is recorded — file queued for transcription — like one received.
func TestSendVoice(t *testing.T) {
	w, root, wire := sendFixture(t)
	if _, err := w.Apply(context.Background(), decide(dmEvent("IN1", "call me?"), nil)); err != nil {
		t.Fatal(err)
	}
	audio := voiceFixture(t)
	sent, err := SendVoice(context.Background(), root, "+971500000001", putUpload(t, root, audio), "IN1")
	if err != nil {
		t.Fatal(err)
	}
	if len(wire.uploads) != 1 || !bytes.Equal(wire.uploads[0], audio) {
		t.Fatalf("uploads = %d", len(wire.uploads))
	}
	aud := wire.msgs[0].GetAudioMessage()
	if !aud.GetPTT() || aud.GetMimetype() != voiceMime || aud.GetSeconds() != 3 || aud.GetDirectPath() == "" ||
		aud.GetFileLength() != uint64(len(audio)) || aud.GetContextInfo().GetStanzaID() != "IN1" {
		t.Errorf("audio message = %v", aud)
	}

	var typ int
	var parent sql.NullInt64
	var local string
	var duration, size int64
	if err := queryDB(t, w, `SELECT m.ZMESSAGETYPE, m.ZPARENTMESSAGE, mi.ZMEDIALOCALPATH, mi.ZMOVIEDURATION, mi.ZFILESIZE
		FROM ZWAMESSAGE m JOIN ZWAMEDIAITEM mi ON mi.ZMESSAGE = m.Z_PK
		WHERE m.ZSTANZAID = ?`, sent.ID).Scan(&typ, &parent, &local, &duration, &size); err != nil {
		t.Fatal(err)
	}
	if typ != 3 || !parent.Valid || !strings.HasSuffix(local, ".opus") || duration != 3 || size != int64(len(audio)) {
		t.Errorf("row: type=%d parent=%v local=%q duration=%d size=%d", typ, parent, local, duration, size)
	}
	var pk int64
	if err := queryDB(t, w, `SELECT Z_PK FROM ZWAMESSAGE WHERE ZSTANZAID = ?`, sent.ID).Scan(&pk); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, mediaPathFor(pk, 3, local)))
	if err != nil || !bytes.Equal(got, audio) {
		t.Errorf("queued file: %d bytes, %v", len(got), err)
	}
}

func TestSendVoiceRejects(t *testing.T) {
	_, root, wire := sendFixture(t)
	ctx := context.Background()
	audio := putUpload(t, root, voiceFixture(t))
	for _, c := range []struct {
		req  sendRequest
		want string
	}{
		{sendRequest{To: "+971500000001", Voice: audio, Text: "hi"}, "a voice note goes alone"},
		{sendRequest{To: "+971500000001", Voice: audio, Forward: "X"}, "a voice note goes alone"},
		{sendRequest{To: "+971500000001", Voice: audio, Mentions: []string{"+971500000002"}}, "a voice note goes alone"},
		{sendRequest{To: "+971500000001", Voice: putUpload(t, root, make([]byte, SendMaxBytes+1))}, "the file is over 16 MiB"},
		{sendRequest{To: "+971500000001", Voice: putUpload(t, root, []byte("ID3 an mp3"))}, "a voice note must be an Ogg Opus file, mono"},
		{sendRequest{To: "+971500000001", Voice: "GONE"}, "already sent"},
		{sendRequest{To: "+971500000001", Voice: "../settings.json"}, "not an uploaded file"},
		{sendRequest{To: "+971500000001", Voice: ".."}, "not an uploaded file"},
	} {
		if _, err := post[sendReply](ctx, root, "send", c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("want %q, got %v", c.want, err)
		}
	}
	if len(wire.uploads) != 0 || len(wire.msgs) != 0 {
		t.Errorf("sent something: uploads=%d msgs=%d", len(wire.uploads), len(wire.msgs))
	}
}

func TestVoiceSeconds(t *testing.T) {
	if s, err := voiceSeconds(voiceFixture(t)); err != nil || s != 3 {
		t.Errorf("fixture: %d, %v", s, err)
	}
	mono := oggPage(0, opusHead(1, 312))
	none := ^uint64(0) // a page no packet ends on
	for _, c := range []struct {
		name    string
		audio   []byte
		seconds uint32
		want    string
	}{
		{"ten seconds", append(append(append([]byte{}, mono...), oggPage(480312, []byte("x"))...), oggPage(none, []byte("x"))...), 10, ""},
		{"under a second", append(append([]byte{}, mono...), oggPage(5000, []byte("x"))...), 1, ""},
		{"stereo", append(oggPage(0, opusHead(2, 312)), oggPage(480312, []byte("x"))...), 0, "Ogg Opus file, mono"},
		{"ogg vorbis", oggPage(0, []byte("\x01vorbis and the rest of it")), 0, "Ogg Opus file, mono"},
		{"mp3", []byte("ID3\x04 not ogg at all, but long enough to hold a page header"), 0, "Ogg Opus file, mono"},
		{"cut short", append(append([]byte{}, mono...), oggPage(480312, []byte("x"))[:20]...), 0, "Ogg Opus file, mono"},
		{"headers only", mono, 0, "no sound"},
	} {
		s, err := voiceSeconds(c.audio)
		if c.want == "" && (err != nil || s != c.seconds) {
			t.Errorf("%s: %d, %v, want %d", c.name, s, err, c.seconds)
		}
		if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}
