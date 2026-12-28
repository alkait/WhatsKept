package live

// Reading an MP4: enough of its box structure to say how the video is
// shown, refuse what phones can't play, and blank its metadata.

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
)

var errVideoFormat = errors.New("a video must be an MP4 with H.264 video (8-bit 4:2:0) and AAC audio, which every phone plays — convert it first (ffmpeg -i in -c:v libx264 -pix_fmt yuv420p -c:a aac -movflags +faststart out.mp4)")

type mp4Video struct {
	width, height uint32 // as shown, after rotation
	seconds       uint32
	sound         bool
}

// mp4Box is one box's place in the file.
type mp4Box struct {
	typ              string
	start, body, end int
}

// mp4Boxes lists the boxes that fill b[from:to].
func mp4Boxes(b []byte, from, to int) ([]mp4Box, error) {
	var out []mp4Box
	for i := from; i < to; {
		if to-i < 8 {
			return nil, errCutShort
		}
		size, body := uint64(binary.BigEndian.Uint32(b[i:])), i+8
		switch size {
		case 0: // runs to the end
			size = uint64(to - i)
		case 1: // a 64-bit size follows
			if to-i < 16 {
				return nil, errCutShort
			}
			size, body = binary.BigEndian.Uint64(b[i+8:]), i+16
		}
		if size < uint64(body-i) || size > uint64(to-i) {
			return nil, errCutShort
		}
		out = append(out, mp4Box{string(b[i+4 : i+8]), i, body, i + int(size)})
		i += int(size)
	}
	return out, nil
}

// mp4Find follows a path of box types down from box, taking the first
// of each, and returns the last one's body — nil when there is none.
func mp4Find(b []byte, box mp4Box, path ...string) []byte {
	for _, typ := range path {
		kids, err := mp4Boxes(b, box.body, box.end)
		if err != nil {
			return nil
		}
		found := false
		for _, k := range kids {
			if k.typ == typ {
				box, found = k, true
				break
			}
		}
		if !found {
			return nil
		}
	}
	return b[box.body:box.end]
}

// mp4Top lists the file's outermost boxes, reading only their headers:
// nearly all of a video is the inside of one of them.
func mp4Top(f *os.File, size int64) ([]mp4Box, error) {
	var out []mp4Box
	for i := int64(0); i < size; {
		h := make([]byte, 16)
		n, err := f.ReadAt(h, i)
		if err != nil && err != io.EOF {
			return nil, err
		}
		if n < 8 {
			return nil, errCutShort
		}
		length, body := uint64(binary.BigEndian.Uint32(h)), i+8
		switch length {
		case 0: // runs to the end
			length = uint64(size - i)
		case 1: // a 64-bit size follows
			if n < 16 {
				return nil, errCutShort
			}
			length, body = binary.BigEndian.Uint64(h[8:]), i+16
		}
		if length < uint64(body-i) || length > uint64(size-i) {
			return nil, errCutShort
		}
		if len(out) == 1000 { // a real file has a handful
			return nil, errVideoFormat
		}
		out = append(out, mp4Box{string(h[4:8]), int(i), int(body), int(i) + int(length)})
		i += int64(length)
	}
	return out, nil
}

// readMP4 checks that a phone can play f and makes it ready to send.
// Metadata boxes — place, device, tags — become blank free space of the
// same size, so nothing the file points at moves.
func readMP4(f *os.File, size int64) (mp4Video, error) {
	var v mp4Video
	top, err := mp4Top(f, size)
	if err != nil {
		return v, err
	}
	brand := make([]byte, 4)
	if len(top) == 0 || top[0].typ != "ftyp" || top[0].end < 12 {
		return v, errVideoFormat
	}
	if _, err := f.ReadAt(brand, 8); err != nil {
		return v, err
	}
	if string(brand) == "qt  " {
		return v, errVideoFormat
	}
	var moov *mp4Box
	for i, x := range top {
		switch x.typ {
		case "moov":
			moov = &top[i]
		case "moof":
			return v, errors.New("the MP4 is fragmented — rewrite it first (ffmpeg -i in.mp4 -c copy -movflags +faststart out.mp4)")
		case "ftyp", "mdat":
		default:
			if _, err := f.WriteAt([]byte("free"), int64(x.start+4)); err != nil {
				return v, err
			}
			if _, err := io.Copy(io.NewOffsetWriter(f, int64(x.body)), io.LimitReader(zeros{}, int64(x.end-x.body))); err != nil {
				return v, err
			}
		}
	}
	if moov == nil {
		return v, errCutShort
	}
	// The index is the one box worth having in memory.
	if moov.end-moov.start > SendMaxBytes {
		return v, errVideoFormat
	}
	b := make([]byte, moov.end-moov.start)
	at := int64(moov.start)
	if _, err := f.ReadAt(b, at); err != nil {
		return v, err
	}
	*moov = mp4Box{"moov", 0, moov.body - moov.start, len(b)}
	blank := func(x mp4Box) {
		copy(b[x.start+4:], "free")
		clear(b[x.body:x.end])
	}
	kids, err := mp4Boxes(b, moov.body, moov.end)
	if err != nil {
		return v, err
	}
	for _, x := range kids {
		switch x.typ {
		case "udta", "meta", "uuid":
			blank(x)
		case "trak":
			if err := v.track(b, x, blank); err != nil {
				return v, err
			}
		}
	}
	if v.width == 0 || v.height == 0 {
		return v, errVideoFormat
	}
	// Version 1 headers hold 64-bit times.
	var scale, length uint64
	if h := mp4Find(b, *moov, "mvhd"); len(h) >= 32 && h[0] == 1 {
		scale, length = uint64(binary.BigEndian.Uint32(h[20:])), binary.BigEndian.Uint64(h[24:])
	} else if len(h) >= 20 {
		scale, length = uint64(binary.BigEndian.Uint32(h[12:])), uint64(binary.BigEndian.Uint32(h[16:]))
	}
	if scale == 0 || length == 0 || length/scale > 24*60*60 {
		return v, errors.New("the MP4 doesn't say how long it is — rewrite it first (ffmpeg -i in.mp4 -c copy -movflags +faststart out.mp4)")
	}
	v.seconds = uint32(max((length+scale/2)/scale, 1))
	_, err = f.WriteAt(b, at)
	return v, err
}

// zeros reads as zero bytes without end.
type zeros struct{}

func (zeros) Read(b []byte) (int, error) {
	clear(b)
	return len(b), nil
}

// track takes in one track: the picture's size, or that there is sound.
func (v *mp4Video) track(b []byte, trak mp4Box, blank func(mp4Box)) error {
	kids, err := mp4Boxes(b, trak.body, trak.end)
	if err != nil {
		return err
	}
	for _, x := range kids {
		if x.typ == "udta" || x.typ == "meta" || x.typ == "uuid" {
			blank(x)
		}
	}
	kind := mp4Find(b, trak, "mdia", "hdlr")
	if len(kind) < 12 {
		return errCutShort
	}
	handler := string(kind[8:12])
	if handler != "vide" && handler != "soun" {
		return nil
	}
	// The sample description: a count, then entries of size and codec.
	desc := mp4Find(b, trak, "mdia", "minf", "stbl", "stsd")
	if len(desc) < 16 {
		return errCutShort
	}
	codec := string(desc[12:16])
	if handler == "soun" {
		v.sound = true
		if codec != "mp4a" {
			return errVideoFormat
		}
		return nil
	}
	// An H.264 entry has 78 bytes of its own before the avcC box, whose
	// second byte is the profile: Baseline, Main, Extended or High.
	if codec != "avc1" && codec != "avc3" || len(desc) < 16+78 {
		return errVideoFormat
	}
	avcc := mp4Find(desc, mp4Box{body: 16 + 78, end: min(len(desc), 8+int(binary.BigEndian.Uint32(desc[8:])))}, "avcC")
	if len(avcc) < 2 || avcc[1] != 66 && avcc[1] != 77 && avcc[1] != 88 && avcc[1] != 100 {
		return errVideoFormat
	}
	head := mp4Find(b, trak, "tkhd")
	matrix := 40
	if len(head) > 0 && head[0] == 1 {
		matrix = 52
	}
	if len(head) < matrix+44 {
		return errCutShort
	}
	u32 := func(at int) uint32 { return binary.BigEndian.Uint32(head[at:]) }
	w, h := u32(matrix+36)>>16, u32(matrix+40)>>16 // 16.16 fixed point
	if u32(matrix) == 0 && u32(matrix+16) == 0 {   // turned a quarter
		w, h = h, w
	}
	if v.width == 0 {
		v.width, v.height = w, h
	}
	return nil
}
