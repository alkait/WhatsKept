package live

// Files on their way out. `send` and the MCP server copy a file to send
// into .whatskept/uploads and hand live its name, so a large video is
// never held in memory, and stripping its metadata touches only the
// copy. live drops a file it has sent; whoever copied one from a path or
// URL drops it regardless, while one an agent uploaded stays for a
// retry. A sweep, judging by nothing but age, removes what is left.

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"whatskept/internal/workspace"
)

const (
	// SendMaxBytes caps an image, GIF or voice note.
	SendMaxBytes = 16 << 20
	// VideoMaxBytes caps a video or document: within the 100 MB a request may carry
	// through common tunnels.
	VideoMaxBytes = 90 << 20

	uploadsMaxBytes = 500_000_000 // all files waiting, together
	uploadKeep      = 10 * time.Minute
	uploadSweep     = time.Minute
	headBytes       = 512 // what tells a file's type
)

// transferTime is how long moving a file may take: over the slowest
// connection worth waiting for, 2 Mbit/s.
func transferTime(size int64) time.Duration {
	return time.Duration(size/250_000) * time.Second
}

func errOver(what string, limit int64) error {
	return fmt.Errorf("%s is over %d MiB — compress it first", what, limit>>20)
}

// FileKind is a kind of file that may be taken in: limit looks at a file's first bytes
// and returns the size it may have, or refuses it; check looks at the
// whole file.
type FileKind struct {
	limit func(head []byte) (int64, error)
	check func(f *os.File) error
}

var (
	VoiceKind = FileKind{voiceLimit, func(f *os.File) error {
		b, err := readSmall(f)
		if err == nil {
			_, err = prepareVoice(b)
		}
		return err
	}}
	MediaKind = FileKind{mediaLimit, func(f *os.File) error {
		_, err := prepareMedia(f, false, nil)
		return err
	}}
	DocumentKind = FileKind{documentLimit, func(*os.File) error { return nil }}
)

// TakeVoice copies the audio to send as a voice note, from a file or an
// https URL, into the workspace's uploads and returns its name there.
func TakeVoice(ctx context.Context, root, src string) (string, error) {
	return take(ctx, root, src, VoiceKind)
}

// TakeMedia does the same for an image, a video or a video's preview.
func TakeMedia(ctx context.Context, root, src string) (string, error) {
	return take(ctx, root, src, MediaKind)
}

func voiceLimit(head []byte) (int64, error) {
	if !bytes.HasPrefix(head, []byte("OggS")) {
		return 0, errVoiceFormat
	}
	return SendMaxBytes, nil
}

func mediaLimit(head []byte) (int64, error) {
	switch {
	case isGIF(head):
		return 0, errGIFFile
	case isJPEG(head), isPNG(head):
		return SendMaxBytes, nil
	case isMP4(head):
		return VideoMaxBytes, nil
	}
	return 0, errMediaFormat
}

// TakeUpload does the same for a file an agent uploads: r, to be named
// name.
func TakeUpload(root, name string, r io.Reader, kind FileKind) error {
	if _, err := os.Stat(workspace.LiveEndpointPath(root)); err != nil {
		return ErrNotRunning
	}
	return storeUpload(root, name, "the file", r, kind)
}

func take(ctx context.Context, root, src string, kind FileKind) (name string, err error) {
	// Without live there is no use downloading or copying anything.
	if _, err := os.Stat(workspace.LiveEndpointPath(root)); err != nil {
		return "", ErrNotRunning
	}
	name = rand.Text()
	if IsURL(src) {
		return name, fetchURL(ctx, urlClient, src, func(what string, r io.Reader) error {
			return storeUpload(root, name, what, r, kind)
		})
	}
	f, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a file", src)
	}
	return name, storeUpload(root, name, src, f, kind)
}

// storeUpload writes r, which errors call what, to a new upload. It
// appears under its name only once whole and checked.
func storeUpload(root, name, what string, r io.Reader, kind FileKind) error {
	if !uploadName(name) {
		return errNotUpload
	}
	head := make([]byte, headBytes)
	n, err := io.ReadFull(r, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return fmt.Errorf("%s: %w", what, err)
	}
	head = head[:n]
	limit, err := kind.limit(head)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	dir := workspace.UploadsDir(root)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if uploadsSize(dir)+limit > uploadsMaxBytes {
		return errors.New("too many files are waiting to be sent — try again in a few minutes")
	}
	final := filepath.Join(dir, name)
	part := final + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(part) // gone already when all went well
	defer f.Close()
	size, err := io.Copy(f, io.LimitReader(io.MultiReader(bytes.NewReader(head), r), limit+1))
	if err == nil && size > limit {
		return errOver(what, limit)
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err == nil {
		err = kind.check(f)
	}
	if err == nil {
		err = f.Close()
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return os.Rename(part, final)
}

var errNotUpload = errors.New("not an uploaded file")

// uploadName guards against a name that leads elsewhere: names come with
// requests, and are otherwise what rand.Text makes.
func uploadName(name string) bool {
	return name != "" && strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == ""
}

// openUpload opens a file taken in.
func openUpload(root, name string) (*os.File, error) {
	if !uploadName(name) {
		return nil, errNotUpload
	}
	f, err := os.OpenFile(filepath.Join(workspace.UploadsDir(root), name), os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("the uploaded file is gone: it was already sent, or waited over 10 minutes — check the chat before uploading it again")
	}
	return f, err
}

// readUpload reads a whole upload no larger than SendMaxBytes.
func readUpload(root, name string) ([]byte, error) {
	f, err := openUpload(root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readSmall(f)
}

func readSmall(f *os.File) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(f, SendMaxBytes+1))
	if err == nil && len(b) > SendMaxBytes {
		err = errOver("the file", SendMaxBytes)
	}
	return b, err
}

// Drop deletes files taken in; anything else is ignored.
func Drop(root string, names ...string) {
	for _, name := range names {
		if uploadName(name) {
			_ = os.Remove(filepath.Join(workspace.UploadsDir(root), name))
		}
	}
}

func uploadsSize(dir string) (total int64) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if fi, err := e.Info(); err == nil {
			total += fi.Size()
		}
	}
	return total
}

// SweepUploads deletes uploads older than uploadKeep, now and every
// minute until ctx ends. live and the MCP server both run it, so either
// cleans up after the other. A file being sent is already open, which
// keeps it readable.
func SweepUploads(ctx context.Context, root string) {
	t := time.NewTicker(uploadSweep)
	defer t.Stop()
	for {
		sweepUploads(root, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func sweepUploads(root string, now time.Time) {
	dir := workspace.UploadsDir(root)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) > uploadKeep {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
