package live

// Voice notes. A voice note is an AudioMessage with PTT set, carrying
// Ogg Opus; without PTT WhatsApp shows the audio as a shared file. The
// audio is taken exactly as given — mono Ogg Opus, the format the app
// records — and never converted: preparing it is the caller's job.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// VoiceMaxBytes caps the audio file a send takes.
const VoiceMaxBytes = 16 << 20

const voiceMime = "audio/ogg; codecs=opus"

// errVoiceFormat says what a voice note must be.
var errVoiceFormat = errors.New("a voice note must be an Ogg Opus file, mono (.ogg / .opus) — convert the audio first")

// uploadFunc encrypts and uploads a voice note's bytes to WhatsApp's
// media servers.
type uploadFunc func(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error)

// ReadVoice reads the audio to send as a voice note from a file or an
// https URL, refusing one past the limit before reading it all, or one
// that is not mono Ogg Opus.
func ReadVoice(ctx context.Context, src string) ([]byte, error) {
	if IsURL(src) {
		return fetchVoice(ctx, voiceClient, src)
	}
	return readVoiceFile(src)
}

func readVoiceFile(path string) ([]byte, error) {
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
	audio, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if _, err := voiceSeconds(audio); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return audio, nil
}

// voiceSeconds checks that audio is mono Ogg Opus and returns its
// length, read off the Ogg pages: the stream's first packet is the
// OpusHead (channel count, pre-skip), and each page's granule position
// counts the 48 kHz samples played by its end.
func voiceSeconds(audio []byte) (uint32, error) {
	var last uint64
	var preSkip uint16
	pages := 0
	for b := audio; len(b) > 0; pages++ {
		// Page header: "OggS", version, flags, granule (8), serial (4),
		// sequence (4), checksum (4), segment count, segment sizes.
		if len(b) < 27 || !bytes.HasPrefix(b, []byte("OggS")) || len(b) < 27+int(b[26]) {
			return 0, errVoiceFormat
		}
		size := 27 + int(b[26])
		for _, seg := range b[27:size] {
			size += int(seg)
		}
		if len(b) < size {
			return 0, errVoiceFormat
		}
		if pages == 0 {
			head := b[27+int(b[26]) : size]
			// OpusHead: magic (8), version, channels, pre-skip (2), …
			if len(head) < 19 || !bytes.HasPrefix(head, []byte("OpusHead")) || head[9] != 1 {
				return 0, errVoiceFormat
			}
			preSkip = binary.LittleEndian.Uint16(head[10:])
		}
		// All ones marks a page on which no packet ends.
		if g := binary.LittleEndian.Uint64(b[6:]); g != ^uint64(0) {
			last = max(last, g)
		}
		b = b[size:]
	}
	if last <= uint64(preSkip) {
		return 0, errors.New("the voice note has no sound in it")
	}
	return uint32(max((last-uint64(preSkip)+24000)/48000, 1)), nil
}

// voiceMessage is the message that sends an uploaded voice note.
func voiceMessage(ogg []byte, seconds uint32, up whatsmeow.UploadResponse, info *waE2E.ContextInfo) *waE2E.Message {
	return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		PTT:           proto.Bool(true),
		Mimetype:      proto.String(voiceMime),
		Seconds:       proto.Uint32(seconds),
		URL:           proto.String(up.URL),
		DirectPath:    proto.String(up.DirectPath),
		MediaKey:      up.MediaKey,
		FileEncSHA256: up.FileEncSHA256,
		FileSHA256:    up.FileSHA256,
		FileLength:    proto.Uint64(uint64(len(ogg))),
		ContextInfo:   info,
	}}
}
