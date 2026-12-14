package live

// Voice notes. A voice note is an AudioMessage with PTT set, carrying
// Ogg Opus; without PTT WhatsApp shows the audio as a shared file. Any
// audio ffmpeg can read is accepted and re-encoded, and the duration
// and the 64-bar waveform the app draws are taken from the decoded
// sound, so the note looks like one recorded in the app.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// VoiceMaxBytes caps the audio file a send takes.
const VoiceMaxBytes = 16 << 20

const (
	voiceMime     = "audio/ogg; codecs=opus"
	waveformBars  = 64
	waveformRate  = 8000 // Hz of the mono PCM the waveform and duration are read from
	waveformScale = 100  // the app's bar heights run 0–100
)

// voiceNote is audio ready to upload: Ogg Opus plus what the message
// declares about it.
type voiceNote struct {
	Ogg      []byte
	Seconds  uint32
	Waveform []byte
}

// encodeFunc turns an audio file's bytes into a voice note.
type encodeFunc func(ctx context.Context, audio []byte) (voiceNote, error)

// uploadFunc encrypts and uploads a voice note's bytes to WhatsApp's
// media servers.
type uploadFunc func(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error)

// voiceOps is how the endpoint makes and uploads voice notes, injected
// so it is testable without ffmpeg or a WhatsApp connection.
type voiceOps struct {
	encode encodeFunc
	upload uploadFunc
}

// ReadVoice reads an audio file to send as a voice note, refusing one
// past the limit before reading it all.
func ReadVoice(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a file", path)
	}
	if fi.Size() > VoiceMaxBytes {
		return nil, fmt.Errorf("%s is over %d MiB", path, VoiceMaxBytes>>20)
	}
	return os.ReadFile(path)
}

// encodeVoice converts audio to a voice note with ffmpeg. The bytes go
// in on stdin and ffmpeg may open nothing else, so a file naming other
// inputs (a playlist, a concat list) cannot make it read from disk or
// the network.
func encodeVoice(ctx context.Context, audio []byte) (voiceNote, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return voiceNote{}, errors.New("voice notes need ffmpeg on the host running `whatskept live` — install it")
	}
	ogg, err := ffmpeg(ctx, audio, "-ac", "1", "-ar", "48000",
		"-c:a", "libopus", "-b:a", "32k", "-application", "voip", "-f", "ogg")
	if err != nil {
		return voiceNote{}, err
	}
	pcm, err := ffmpeg(ctx, ogg, "-ac", "1", "-ar", fmt.Sprint(waveformRate), "-f", "s16le")
	if err != nil {
		return voiceNote{}, err
	}
	samples := len(pcm) / 2
	if samples == 0 {
		return voiceNote{}, errors.New("the audio is empty")
	}
	seconds := uint32(math.Round(float64(samples) / waveformRate))
	if seconds == 0 {
		seconds = 1
	}
	return voiceNote{Ogg: ogg, Seconds: seconds, Waveform: waveform(pcm)}, nil
}

// ffmpeg runs one conversion of in, with the output options given,
// to stdout.
func ffmpeg(ctx context.Context, in []byte, outOpts ...string) ([]byte, error) {
	args := append([]string{"-hide_banner", "-loglevel", "error", "-nostdin",
		"-protocol_whitelist", "pipe", "-i", "pipe:0", "-vn", "-sn", "-dn", "-map_metadata", "-1"},
		outOpts...)
	cmd := exec.CommandContext(ctx, "ffmpeg", append(args, "pipe:1")...)
	cmd.Stdin = bytes.NewReader(in)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
			msg = msg[i+1:]
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("cannot read the audio: %s", msg)
	}
	return out.Bytes(), nil
}

// waveform reduces signed 16-bit little-endian mono PCM to the app's
// bars: the mean loudness of each of 64 equal stretches, scaled so the
// loudest is 100.
func waveform(pcm []byte) []byte {
	samples := len(pcm) / 2
	means := make([]float64, waveformBars)
	var peak float64
	for i := range waveformBars {
		from, to := samples*i/waveformBars, samples*(i+1)/waveformBars
		var sum float64
		for j := from; j < to; j++ {
			sum += math.Abs(float64(int16(binary.LittleEndian.Uint16(pcm[2*j:]))))
		}
		if to > from {
			means[i] = sum / float64(to-from)
		}
		peak = max(peak, means[i])
	}
	bars := make([]byte, waveformBars)
	if peak > 0 {
		for i, m := range means {
			bars[i] = byte(math.Round(m / peak * waveformScale))
		}
	}
	return bars
}

// voiceMessage is the message that sends an uploaded voice note.
func voiceMessage(v voiceNote, up whatsmeow.UploadResponse, info *waE2E.ContextInfo) *waE2E.Message {
	return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		PTT:           proto.Bool(true),
		Mimetype:      proto.String(voiceMime),
		Seconds:       proto.Uint32(v.Seconds),
		Waveform:      v.Waveform,
		URL:           proto.String(up.URL),
		DirectPath:    proto.String(up.DirectPath),
		MediaKey:      up.MediaKey,
		FileEncSHA256: up.FileEncSHA256,
		FileSHA256:    up.FileSHA256,
		FileLength:    proto.Uint64(uint64(len(v.Ogg))),
		ContextInfo:   info,
	}}
}
