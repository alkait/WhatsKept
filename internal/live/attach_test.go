package live

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "e2e-test", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// prepared is prepareMedia over file, with the bytes it makes of it.
type prepared struct {
	attachment
	data []byte
}

// scratch is reused by every prepare of a test: there are thousands.
func scratch(t *testing.T) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "file"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func prepare(t *testing.T, f *os.File, file []byte, gif bool, preview []byte) (p prepared, err error) {
	t.Helper()
	if err := f.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(file, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if p.attachment, err = prepareMedia(f, gif, preview); err != nil {
		return p, err
	}
	p.data, err = io.ReadAll(p.body)
	if err == nil && int64(len(p.data)) != p.size {
		t.Errorf("size says %d, body has %d", p.size, len(p.data))
	}
	return p, err
}

// photo is a w×h JPEG, its left half red and right half blue, with a
// phone's metadata: EXIF carrying the orientation and a place, XMP, a
// comment, and another picture's worth of bytes after its end.
func photo(t *testing.T, w, h int, orientation byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.RGBA{R: 255, A: 255}
			if x >= w/2 {
				c = color.RGBA{B: 255, A: 255}
			}
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	seg := func(marker byte, body string) string {
		n := len(body) + 2
		return string([]byte{0xff, marker, byte(n >> 8), byte(n)}) + body
	}
	exif := "Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00" + string(orientation) + "\x00\x00\x00\x00\x00\x00\x00GPSPLACE"
	b := buf.Bytes()
	return []byte(string(b[:2]) + seg(0xe1, exif) + seg(0xe1, "http://ns.adobe.com/xap/1.0/\x00GPSPLACE") +
		seg(0xe2, "ICC_PROFILE\x00\x01\x01COLOURS") + seg(0xfe, "GPSPLACE") + string(b[2:]) + "GPSPLACE")
}

func TestPrepareImage(t *testing.T) {
	f := scratch(t)
	// Upright: the picture's own bytes, less the metadata.
	a, err := prepare(t, f, photo(t, 400, 200, 1), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a.mime != "image/jpeg" || a.width != 400 || a.height != 200 || a.kind != whatsmeow.MediaImage {
		t.Errorf("%s %d×%d", a.mime, a.width, a.height)
	}
	if bytes.Contains(a.data, []byte("GPSPLACE")) || !bytes.Contains(a.data, []byte("COLOURS")) {
		t.Error("want the place gone and the colour profile kept")
	}
	thumb, err := jpeg.DecodeConfig(bytes.NewReader(a.thumb))
	if err != nil || thumb.Width != 100 || thumb.Height != 50 {
		t.Errorf("thumbnail %+v, %v", thumb, err)
	}

	// Each orientation: where the stored left (red) half is shown.
	for o, red := range map[byte]image.Point{2: {90, 50}, 3: {90, 50}, 4: {10, 50},
		5: {50, 10}, 6: {50, 10}, 7: {50, 90}, 8: {50, 90}} {
		a, err := prepare(t, f, photo(t, 400, 200, o), false, nil)
		if err != nil {
			t.Fatal(err)
		}
		img, err := jpeg.Decode(bytes.NewReader(a.data))
		if err != nil {
			t.Fatal(err)
		}
		size := img.Bounds().Size()
		if turned := o >= 5; turned != (size.Y > size.X) || int(a.width) != size.X || int(a.height) != size.Y {
			t.Errorf("orientation %d: %v, says %d×%d", o, size, a.width, a.height)
		}
		at := func(p image.Point) (r, b uint32) {
			r, _, b, _ = img.At(p.X*size.X/100, p.Y*size.Y/100).RGBA()
			return
		}
		r1, b1 := at(red)
		r2, b2 := at(image.Pt(100-red.X, 100-red.Y))
		if r1 < b1 || r2 > b2 {
			t.Errorf("orientation %d: red is not at %v", o, red)
		}
		if bytes.Contains(a.data, []byte("GPSPLACE")) || !bytes.Contains(a.data, []byte("COLOURS")) {
			t.Errorf("orientation %d: want the place gone and the colour profile kept", o)
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 30, 20))); err != nil {
		t.Fatal(err)
	}
	chunk := []byte("\x00\x00\x00\x08tEXtGPSPLACE")
	chunk = binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(chunk[4:]))
	b := buf.Bytes()
	tagged := append(append(append([]byte{}, b[:33]...), chunk...), b[33:]...) // after the header chunk
	a, err = prepare(t, f, append(tagged, "GPSPLACE"...), false, nil)
	if err != nil || a.mime != "image/png" || a.width != 30 || a.height != 20 || !bytes.Equal(a.data, b) {
		t.Errorf("png: %s %d×%d, %d bytes, %v", a.mime, a.width, a.height, len(a.data), err)
	}
}

func TestPrepareVideo(t *testing.T) {
	f := scratch(t)
	in := fixture(t, "video.mp4")
	if !bytes.Contains(in, []byte("+25.2048")) {
		t.Fatal("the fixture carries no place")
	}
	a, err := prepare(t, f, in, false, photo(t, 400, 200, 6))
	if err != nil {
		t.Fatal(err)
	}
	if a.kind != whatsmeow.MediaVideo || a.gif || a.width != 320 || a.height != 180 || a.seconds != 2 || len(a.data) != len(in) {
		t.Errorf("%d×%d, %ds, %d bytes", a.width, a.height, a.seconds, len(a.data))
	}
	if bytes.Contains(a.data, []byte("+25.2048")) || bytes.Contains(a.data, []byte("SECRETTITLE")) {
		t.Error("the metadata is still there")
	}
	// The picture and sound are untouched.
	at := bytes.Index(in, []byte("mdat"))
	if !bytes.Equal(a.data[at:], in[at:]) {
		t.Error("the media data changed")
	}
	if th, err := jpeg.DecodeConfig(bytes.NewReader(a.thumb)); err != nil || th.Width != 50 || th.Height != 100 {
		t.Errorf("preview %+v, %v", th, err)
	}
	if a, err := prepare(t, f, fixture(t, "gif.mp4"), true, nil); err != nil || !a.gif || a.seconds != 1 || a.thumb != nil {
		t.Errorf("gif: %+v, %v", a.gif, err)
	}

	// A quarter turn swaps the sides.
	turned := append([]byte{}, in...)
	m := bytes.Index(turned, []byte("tkhd")) + 4 + 40
	copy(turned[m:], make([]byte, 20))
	binary.BigEndian.PutUint32(turned[m+4:], 1<<16)
	binary.BigEndian.PutUint32(turned[m+12:], 0xffff0000)
	if a, err := prepare(t, f, turned, false, nil); err != nil || a.width != 180 || a.height != 320 {
		t.Errorf("turned: %d×%d, %v", a.width, a.height, err)
	}
}

func TestPrepareRejects(t *testing.T) {
	video, gif, jpg := fixture(t, "video.mp4"), fixture(t, "gif.mp4"), photo(t, 40, 20, 1)
	swap := func(b []byte, old, new string) []byte { return bytes.Replace(b, []byte(old), []byte(new), -1) }
	profile := append([]byte{}, video...)
	profile[bytes.Index(profile, []byte("avcC"))+5] = 244 // 4:4:4
	huge := append([]byte{}, jpg...)
	sof := bytes.Index(huge, []byte{0xff, 0xc0})
	copy(huge[sof+5:], []byte{0xff, 0xff, 0xff, 0xff})
	type media struct {
		File, Preview []byte
		GIF           bool
	}
	f := scratch(t)
	for name, c := range map[string]struct {
		m    media
		want string
	}{
		"gif file":        {media{File: []byte("GIF89a...........")}, "can't play .gif"},
		"a page":          {media{File: []byte("<html>a share page</html>")}, "not a JPEG or PNG image, or an MP4"},
		"iphone photo":    {media{File: []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic")}, "not a JPEG or PNG"},
		"hevc":            {media{File: swap(video, "avc1", "hvc1")}, "H.264"},
		"mov":             {media{File: swap(video, "ftypisom", "ftypqt  ")}, "H.264"},
		"4:4:4":           {media{File: profile}, "H.264"},
		"other sound":     {media{File: swap(video, "mp4a", "ac-3")}, "AAC"},
		"fragmented":      {media{File: append(append([]byte{}, video...), "\x00\x00\x00\x08moof"...)}, "fragmented"},
		"cut video":       {media{File: video[:len(video)-10]}, "cut short"},
		"cut image":       {media{File: jpg[:200]}, "cut short"},
		"huge image":      {media{File: huge}, "resize it"},
		"gif with sound":  {media{File: video, GIF: true}, "no sound"},
		"gif from image":  {media{File: jpg, GIF: true}, "silent MP4"},
		"image + preview": {media{File: jpg, Preview: jpg}, "goes with a video"},
		"video preview":   {media{File: gif, Preview: gif}, "preview: not a JPEG"},
		"big image":       {media{File: append(append([]byte{}, jpg...), make([]byte, SendMaxBytes)...)}, "over 16 MiB"},
		"big gif":         {media{File: append(append([]byte{}, gif...), make([]byte, SendMaxBytes)...), GIF: true}, "GIF is over 16 MiB"},
		"big video":       {media{File: append(append([]byte{}, video...), make([]byte, VideoMaxBytes)...)}, "over 90 MiB"},
		"endless boxes":   {media{File: append(append([]byte{}, video...), bytes.Repeat([]byte("\x00\x00\x00\x08free"), 2000)...)}, "H.264"},
	} {
		if _, err := prepare(t, f, c.m.File, c.m.GIF, c.m.Preview); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

// Damaged files are refused or sent, never a crash: every cut, and
// every byte of the structure overwritten.
func TestPrepareDamaged(t *testing.T) {
	f := scratch(t)
	for _, in := range [][]byte{photo(t, 16, 8, 6), fixture(t, "gif.mp4")} {
		for i := range min(len(in), 3000) {
			prepare(t, f, in[:i], false, nil)
			for _, v := range []byte{0x00, 0x7f, 0xff} {
				b := append([]byte{}, in...)
				b[i] = v
				prepare(t, f, b, false, nil)
			}
		}
	}
}

// Each kind goes out as its own message type, caption, reply and
// mention included, and is recorded and queued like one received.
func TestSendMedia(t *testing.T) {
	w, root, wire := sendFixture(t)
	ctx := context.Background()
	if _, err := w.Apply(ctx, decide(dmEvent("IN1", "show me"), nil)); err != nil {
		t.Fatal(err)
	}
	jpg := photo(t, 400, 200, 1)
	for i, c := range []struct {
		m    Media
		typ  int
		kind whatsmeow.MediaType
	}{
		{Media{File: putUpload(t, root, jpg)}, 1, whatsmeow.MediaImage},
		{Media{File: putUpload(t, root, fixture(t, "video.mp4")), Preview: putUpload(t, root, jpg)}, 2, whatsmeow.MediaVideo},
		{Media{File: putUpload(t, root, fixture(t, "gif.mp4")), GIF: true}, 11, whatsmeow.MediaVideo},
	} {
		c.m.Caption, c.m.ReplyTo, c.m.Mentions = "look @971500000002", "IN1", []string{"+971500000002"}
		sent, err := SendMedia(ctx, root, "+971500000001", c.m)
		if err != nil || sent.Warning != "" {
			t.Fatalf("type %d: %+v, %v", c.typ, sent, err)
		}
		if wire.uploadTypes[i] != c.kind {
			t.Errorf("type %d uploaded as %s", c.typ, wire.uploadTypes[i])
		}
		img, vid := wire.msgs[i].GetImageMessage(), wire.msgs[i].GetVideoMessage()
		info, caption := img.GetContextInfo(), img.GetCaption()
		if c.typ == 1 {
			if img.GetWidth() != 400 || img.GetJPEGThumbnail() == nil || img.GetMimetype() != "image/jpeg" {
				t.Errorf("image message = %v", img)
			}
		} else {
			info, caption = vid.GetContextInfo(), vid.GetCaption()
			if vid.GetGifPlayback() != (c.typ == 11) || vid.GetSeconds() == 0 || vid.GetWidth() == 0 ||
				(vid.GetJPEGThumbnail() != nil) != (c.typ == 2) {
				t.Errorf("type %d: video message = %v", c.typ, vid)
			}
		}
		if caption != "look @971500000002" || info.GetStanzaID() != "IN1" || len(info.GetMentionedJID()) != 1 {
			t.Errorf("type %d: caption %q, context %v", c.typ, caption, info)
		}

		var pk int64
		var typ int
		var parent sql.NullInt64
		var local, title string
		if err := queryDB(t, w, `SELECT m.Z_PK, m.ZMESSAGETYPE, m.ZPARENTMESSAGE, mi.ZMEDIALOCALPATH, mi.ZTITLE
			FROM ZWAMESSAGE m JOIN ZWAMEDIAITEM mi ON mi.ZMESSAGE = m.Z_PK
			WHERE m.ZSTANZAID = ?`, sent.ID).Scan(&pk, &typ, &parent, &local, &title); err != nil {
			t.Fatal(err)
		}
		if typ != c.typ || !parent.Valid || title != "look @971500000002" {
			t.Errorf("row: type=%d parent=%v title=%q", typ, parent, title)
		}
		got, err := os.ReadFile(filepath.Join(root, mediaPathFor(pk, typ, local)))
		if err != nil || !bytes.Equal(got, wire.uploads[i]) {
			t.Errorf("type %d: queued file %d bytes, %v", c.typ, len(got), err)
		}
	}

	if _, err := SendMedia(ctx, root, "+971500000001", Media{}); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("no file: %v", err)
	}
	junk := putUpload(t, root, []byte("x"))
	for _, r := range []sendRequest{{To: "+971500000001", Media: junk, Forward: "IN1"},
		{To: "+971500000001", Media: junk, Voice: junk}, {To: "+971500000001", Media: junk}} {
		if _, err := post[sendReply](ctx, root, sendFileOp, r); err == nil {
			t.Errorf("%+v: sent", r)
		}
	}
	if len(wire.msgs) != 3 {
		t.Errorf("sent %d messages", len(wire.msgs))
	}
}
