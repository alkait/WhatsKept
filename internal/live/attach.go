package live

// Sending images, videos and GIFs. A file goes out with its content
// untouched but without the metadata that travels with it — a phone's
// photos and videos carry the place they were taken, which the app
// strips too. Nothing is converted: what WhatsApp can't show is
// refused, saying what to do about it.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"golang.org/x/image/draw"
	"google.golang.org/protobuf/proto"
)

const (
	imageMaxPixels = 50_000_000 // decoding takes about 4 bytes for each
	thumbSide      = 100        // longest side of the still shown before the download
)

var (
	errMediaFormat = errors.New("not a JPEG or PNG image, or an MP4 video — convert the file first")
	errGIFFile     = errors.New("WhatsApp can't play .gif files — convert it to a silent MP4 (ffmpeg -i in.gif -an -c:v libx264 -pix_fmt yuv420p -vf \"scale=trunc(iw/2)*2:trunc(ih/2)*2\" -movflags +faststart out.mp4) and send that as a GIF")
)

// uploadFunc encrypts and uploads a file to WhatsApp's media servers.
type uploadFunc func(ctx context.Context, file io.Reader, mt whatsmeow.MediaType) (whatsmeow.UploadResponse, error)

// Media is an image, video or GIF to send. The files are names that
// TakeMedia returned.
type Media struct {
	File     string // JPEG, PNG or MP4
	GIF      bool   // play the (silent) MP4 as a GIF
	Preview  string // the still shown before a video is downloaded: JPEG or PNG, optional
	Caption  string
	ReplyTo  string   // stanza ID of a message in the chat to quote
	Mentions []string // as in Send; each must appear in Caption
}

func isJPEG(b []byte) bool { return bytes.HasPrefix(b, []byte("\xff\xd8\xff")) }
func isPNG(b []byte) bool  { return bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) }
func isGIF(b []byte) bool  { return bytes.HasPrefix(b, []byte("GIF8")) }
func isMP4(b []byte) bool  { return len(b) >= 12 && string(b[4:8]) == "ftyp" && !isHEIF(b) }

// isHEIF tells an iPhone photo, which has the container of an MP4.
func isHEIF(b []byte) bool {
	switch string(b[8:12]) {
	case "heic", "heix", "heim", "heis", "hevc", "mif1", "msf1", "avif", "avis":
		return true
	}
	return false
}

// attachment is a file ready to upload, with what its message says
// about it.
type attachment struct {
	body          io.ReadSeeker
	size          int64
	kind          whatsmeow.MediaType
	mime          string
	gif           bool
	width, height uint32
	seconds       uint32
	thumb         []byte // JPEG
	name          string // a document's filename
	pages         uint32 // a PDF's
}

// prepareMedia checks a file and strips its metadata — a video's in
// place, so f must be a copy of ours. preview may be nil.
func prepareMedia(f *os.File, gif bool, preview []byte) (attachment, error) {
	head := make([]byte, 12)
	n, err := f.ReadAt(head, 0)
	if err != nil && err != io.EOF {
		return attachment{}, err
	}
	switch head = head[:n]; {
	case isGIF(head):
		return attachment{}, errGIFFile
	case isMP4(head):
		return prepareVideo(f, gif, preview)
	case gif:
		return attachment{}, errors.New("a GIF is sent from a silent MP4, not an image")
	case preview != nil:
		return attachment{}, errors.New("a preview goes with a video — an image makes its own")
	}
	b, err := readSmall(f)
	if err != nil {
		return attachment{}, err
	}
	return prepareImage(b)
}

func prepareVideo(f *os.File, gif bool, preview []byte) (attachment, error) {
	fi, err := f.Stat()
	if err != nil {
		return attachment{}, err
	}
	if fi.Size() > VideoMaxBytes {
		return attachment{}, errOver("the video", VideoMaxBytes)
	}
	if gif && fi.Size() > SendMaxBytes {
		return attachment{}, errOver("the GIF", SendMaxBytes)
	}
	v, err := readMP4(f, fi.Size())
	if err != nil {
		return attachment{}, err
	}
	if gif && v.sound {
		return attachment{}, errors.New("a GIF has no sound — remove the audio track first (ffmpeg -i in.mp4 -an -c:v copy out.mp4)")
	}
	a := attachment{body: f, size: fi.Size(), kind: whatsmeow.MediaVideo, mime: "video/mp4", gif: gif,
		width: v.width, height: v.height, seconds: v.seconds}
	if preview != nil {
		p, err := prepareImage(preview)
		if err != nil {
			return attachment{}, fmt.Errorf("preview: %w", err)
		}
		a.thumb = p.thumb
	}
	return a, nil
}

// toQueue reads the file for the enrichment queue; nil for a video or
// document that is recorded without it.
func (a attachment) toQueue() ([]byte, error) {
	if a.kind == whatsmeow.MediaDocument && !isPDFDocument(a.name, a.mime) {
		return nil, nil
	}
	if a.kind == whatsmeow.MediaVideo && !a.gif && videoTooBig(uint64(a.size), a.seconds) {
		return nil, nil
	}
	if _, err := a.body.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(a.body)
}

// prepareImage strips an image's metadata and makes its thumbnail. A
// JPEG relying on metadata to be shown upright is turned instead.
func prepareImage(b []byte) (attachment, error) {
	a := attachment{kind: whatsmeow.MediaImage}
	orientation := 1
	var data, profile []byte
	var err error
	switch {
	case isJPEG(b):
		a.mime = "image/jpeg"
		data, profile, orientation, err = cleanJPEG(b)
	case isPNG(b):
		a.mime = "image/png"
		data, err = cleanPNG(b)
	default:
		return a, errMediaFormat
	}
	if err != nil {
		return a, err
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return a, fmt.Errorf("the image cannot be read: %w", err)
	}
	if cfg.Width*cfg.Height > imageMaxPixels {
		return a, fmt.Errorf("the image is %d×%d — resize it to at most %d megapixels", cfg.Width, cfg.Height, imageMaxPixels/1_000_000)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return a, fmt.Errorf("the image cannot be read: %w", err)
	}
	if orientation != 1 {
		img = upright(img, orientation)
		var out bytes.Buffer
		if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 92}); err != nil {
			return a, err
		}
		// The colour profile goes back in, right after the start marker.
		data = append(append(append([]byte{}, out.Bytes()[:2]...), profile...), out.Bytes()[2:]...)
	}
	a.body, a.size = bytes.NewReader(data), int64(len(data))
	size := img.Bounds().Size()
	a.width, a.height = uint32(size.X), uint32(size.Y)
	a.thumb, err = thumbnail(img)
	return a, err
}

// thumbnail is a small JPEG of img, on white where img is transparent.
func thumbnail(img image.Image) ([]byte, error) {
	size := img.Bounds().Size()
	w, h := size.X, size.Y
	if side := max(w, h); side > thumbSide {
		w, h = max(w*thumbSide/side, 1), max(h*thumbSide/side, 1)
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Over, nil)
	var out bytes.Buffer
	err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 60})
	return out.Bytes(), err
}

// upright turns img the way its EXIF orientation (2–8) says to show it.
func upright(img image.Image, orientation int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	dw, dh := w, h
	if orientation >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	ycc, _ := img.(*image.YCbCr) // what nearly every JPEG is
	for y := range h {
		for x := range w {
			var dx, dy int
			switch orientation {
			case 2:
				dx, dy = w-1-x, y
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			}
			if ycc != nil {
				c := ycc.YCbCrAt(b.Min.X+x, b.Min.Y+y)
				r, g, bl := color.YCbCrToRGB(c.Y, c.Cb, c.Cr)
				dst.SetRGBA(dx, dy, color.RGBA{R: r, G: g, B: bl, A: 255})
			} else {
				dst.Set(dx, dy, img.At(b.Min.X+x, b.Min.Y+y))
			}
		}
	}
	return dst
}

var errCutShort = errors.New("the file is damaged or cut short")

// cleanJPEG returns b with only the parts that make the picture: no
// EXIF, XMP, IPTC, comments, or anything after its end. The colour
// profile's segments and the EXIF orientation come back separately too,
// for a picture that has to be re-encoded.
func cleanJPEG(b []byte) (out, profile []byte, orientation int, err error) {
	out, orientation = append(out, b[:2]...), 1
	for i := 2; ; {
		for i+1 < len(b) && b[i] == 0xff && b[i+1] == 0xff { // padding
			i++
		}
		if i+2 > len(b) || b[i] != 0xff {
			return nil, nil, 0, errCutShort
		}
		marker := b[i+1]
		if marker == 0xd9 { // end of image
			return append(out, 0xff, 0xd9), profile, orientation, nil
		}
		if i+4 > len(b) {
			return nil, nil, 0, errCutShort
		}
		end := i + 2 + int(binary.BigEndian.Uint16(b[i+2:]))
		if end < i+4 || end > len(b) {
			return nil, nil, 0, errCutShort
		}
		seg, body := b[i:end], b[i+4:end]
		i = end
		switch {
		case marker == 0xe1 && bytes.HasPrefix(body, []byte("Exif\x00\x00")):
			orientation = exifOrientation(body[6:])
			continue
		case marker == 0xe2 && bytes.HasPrefix(body, []byte("ICC_PROFILE\x00")):
			profile = append(profile, seg...)
		case marker == 0xe0 && bytes.HasPrefix(body, []byte("JFIF\x00")), marker == 0xee:
			// kept: how to read the colours
		case marker >= 0xe0 && marker <= 0xef, marker == 0xfe:
			continue
		}
		out = append(out, seg...)
		if marker == 0xda { // the scan's data runs to the next real marker
			start := i
			for ; ; i++ {
				if i+1 >= len(b) {
					return nil, nil, 0, errCutShort
				}
				if n := b[i+1]; b[i] == 0xff && n != 0 && n != 0xff && (n < 0xd0 || n > 0xd7) {
					break
				}
			}
			out = append(out, b[start:i]...)
		}
	}
}

// exifOrientation reads the orientation (1–8) from a TIFF block's first
// directory; 1, upright, when it has none.
func exifOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var bo binary.ByteOrder = binary.BigEndian
	if t[0] == 'I' {
		bo = binary.LittleEndian
	}
	at := uint64(bo.Uint32(t[4:]))
	if at+2 > uint64(len(t)) {
		return 1
	}
	n := int(bo.Uint16(t[at:]))
	for e := t[at+2:]; n > 0 && len(e) >= 12; n, e = n-1, e[12:] {
		if bo.Uint16(e) == 0x0112 {
			if v := int(bo.Uint16(e[8:])); v >= 1 && v <= 8 {
				return v
			}
		}
	}
	return 1
}

// cleanPNG returns b without its text, time and EXIF chunks, or
// anything after its end.
func cleanPNG(b []byte) ([]byte, error) {
	out := append([]byte{}, b[:8]...)
	for i := 8; ; {
		if i+12 > len(b) {
			return nil, errCutShort
		}
		end := uint64(i) + 12 + uint64(binary.BigEndian.Uint32(b[i:]))
		if end > uint64(len(b)) {
			return nil, errCutShort
		}
		typ := string(b[i+4 : i+8])
		switch typ {
		case "eXIf", "tEXt", "zTXt", "iTXt", "tIME":
		default:
			out = append(out, b[i:end]...)
		}
		if typ == "IEND" {
			return out, nil
		}
		i = int(end)
	}
}

// message is the message that sends an uploaded attachment; a voice note
// has no caption.
func (a attachment) message(caption string, up whatsmeow.UploadResponse, info *waE2E.ContextInfo) *waE2E.Message {
	size := proto.Uint64(uint64(a.size))
	switch a.kind {
	case whatsmeow.MediaAudio:
		return voiceMessage(a, up, info)
	case whatsmeow.MediaDocument:
		return documentMessage(a, caption, up, info)
	case whatsmeow.MediaVideo:
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: size,
			Mimetype: &a.mime, Width: &a.width, Height: &a.height, Seconds: &a.seconds,
			GifPlayback: proto.Bool(a.gif), JPEGThumbnail: a.thumb,
			Caption: nilIfEmpty(caption), ContextInfo: info}}
	}
	return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
		FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: size,
		Mimetype: &a.mime, Width: &a.width, Height: &a.height, JPEGThumbnail: a.thumb,
		Caption: nilIfEmpty(caption), ContextInfo: info}}
}
