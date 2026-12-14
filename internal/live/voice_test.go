package live

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
)

func (f *fakeWire) encode(_ context.Context, audio []byte) (voiceNote, error) {
	if f.encodeErr != nil {
		return voiceNote{}, f.encodeErr
	}
	return voiceNote{Ogg: audio, Seconds: 7, Waveform: bytes.Repeat([]byte{50}, waveformBars)}, nil
}

func (f *fakeWire) upload(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error) {
	f.uploads = append(f.uploads, data)
	return fakeUpload(ctx, data)
}

// A voice note goes out as a PTT audio message, and is recorded — file
// queued for transcription — like one received.
func TestSendVoice(t *testing.T) {
	w, root, wire := sendFixture(t)
	if _, err := w.Apply(context.Background(), decide(dmEvent("IN1", "call me?"), nil)); err != nil {
		t.Fatal(err)
	}
	audio := []byte("OggS fake opus bytes")
	sent, err := SendVoice(context.Background(), root, "+971500000001", audio, "IN1")
	if err != nil {
		t.Fatal(err)
	}
	if len(wire.uploads) != 1 || !bytes.Equal(wire.uploads[0], audio) {
		t.Fatalf("uploads = %q", wire.uploads)
	}
	aud := wire.msgs[0].GetAudioMessage()
	if !aud.GetPTT() || aud.GetMimetype() != voiceMime || aud.GetSeconds() != 7 ||
		len(aud.GetWaveform()) != waveformBars || aud.GetDirectPath() == "" ||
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
	if typ != 3 || !parent.Valid || !strings.HasSuffix(local, ".opus") || duration != 7 || size != int64(len(audio)) {
		t.Errorf("row: type=%d parent=%v local=%q duration=%d size=%d", typ, parent, local, duration, size)
	}
	var pk int64
	if err := queryDB(t, w, `SELECT Z_PK FROM ZWAMESSAGE WHERE ZSTANZAID = ?`, sent.ID).Scan(&pk); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, mediaPathFor(pk, 3, local)))
	if err != nil || !bytes.Equal(got, audio) {
		t.Errorf("queued file = %q, %v", got, err)
	}
}

func TestSendVoiceRejects(t *testing.T) {
	_, root, wire := sendFixture(t)
	ctx := context.Background()
	for _, c := range []struct {
		req  sendRequest
		want string
	}{
		{sendRequest{To: "+971500000001", Voice: []byte("x"), Text: "hi"}, "a voice note goes alone"},
		{sendRequest{To: "+971500000001", Voice: []byte("x"), Forward: "X"}, "a voice note goes alone"},
		{sendRequest{To: "+971500000001", Voice: []byte("x"), Mentions: []string{"+971500000002"}}, "a voice note goes alone"},
		{sendRequest{To: "+971500000001", Voice: make([]byte, VoiceMaxBytes+1)}, "the audio is over 16 MiB"},
	} {
		if _, err := post[sendReply](ctx, root, "send", c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: err = %v, want %q", c.req.Text, err, c.want)
		}
	}
	if _, err := SendVoice(ctx, root, "+971500000001", nil, ""); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty audio: err = %v", err)
	}
	wire.encodeErr = errors.New("cannot read the audio: Invalid data found")
	if _, err := SendVoice(ctx, root, "+971500000001", []byte("not audio"), ""); err == nil ||
		!strings.Contains(err.Error(), "cannot send the voice note: cannot read the audio") {
		t.Errorf("bad audio: err = %v", err)
	}
	if len(wire.uploads) != 0 || len(wire.msgs) != 0 {
		t.Errorf("sent something: uploads=%d msgs=%d", len(wire.uploads), len(wire.msgs))
	}
}

func TestWaveform(t *testing.T) {
	// Silence for the first half, a constant level for the second.
	pcm := make([]byte, 2*6400)
	for i := 3200; i < 6400; i++ {
		v := int16(-1000)
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
	}
	bars := waveform(pcm)
	if len(bars) != waveformBars || bars[0] != 0 || bars[31] != 0 || bars[32] != 100 || bars[63] != 100 {
		t.Errorf("bars = %v", bars)
	}
	if got := waveform(make([]byte, 2*640)); !bytes.Equal(got, make([]byte, waveformBars)) {
		t.Errorf("silence = %v", got)
	}
}

// encodeVoice against the real ffmpeg, when the machine has one.
func TestEncodeVoice(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	note, err := encodeVoice(context.Background(), sineWAV(3, 16000))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(note.Ogg, []byte("OggS")) || !bytes.Contains(note.Ogg[:100], []byte("OpusHead")) {
		t.Errorf("not Ogg Opus: % x", note.Ogg[:min(40, len(note.Ogg))])
	}
	if note.Seconds != 3 || len(note.Waveform) != waveformBars || note.Waveform[10] < 90 {
		t.Errorf("seconds=%d waveform=%v", note.Seconds, note.Waveform)
	}
	if _, err := encodeVoice(context.Background(), []byte("not audio at all")); err == nil ||
		!strings.HasPrefix(err.Error(), "cannot read the audio: ") {
		t.Errorf("garbage: err = %v", err)
	}
}

// sineWAV is a mono 16-bit WAV of a 440 Hz tone.
func sineWAV(seconds, rate int) []byte {
	n := seconds * rate
	var b bytes.Buffer
	le := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	le(uint32(36 + 2*n))
	b.WriteString("WAVEfmt ")
	le(uint32(16))
	le(uint16(1))
	le(uint16(1))
	le(uint32(rate))
	le(uint32(2 * rate))
	le(uint16(2))
	le(uint16(16))
	b.WriteString("data")
	le(uint32(2 * n))
	for i := range n {
		le(int16(8000 * math.Sin(2*math.Pi*440*float64(i)/float64(rate))))
	}
	return b.Bytes()
}
