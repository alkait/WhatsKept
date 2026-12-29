package live

// Sending a file as a document: any type, exactly as it is, under the
// filename the recipient sees.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"whatskept/internal/enrich"
)

var (
	errEmptyFile    = errors.New("the file is empty")
	errWebPage      = errors.New("the URL gives a web page, not a file — use a link that downloads the file directly, or name it .html if the page is what to send")
	errDocumentName = errors.New("the document needs a filename for the recipient to see, with its extension: at most 255 bytes, no slashes or control characters")
)

// Document is a file to send as a document. File is a name that
// TakeDocument returned.
type Document struct {
	File     string
	Name     string // the filename the recipient sees
	Caption  string
	ReplyTo  string   // stanza ID of a message in the chat to quote
	Mentions []string // as in Send; each must appear in Caption
}

// TakeDocument takes in any file, as TakeMedia does, and returns the
// filename to send it under too: name, or else the one src ends in.
func TakeDocument(ctx context.Context, root, src, name string) (upload, filename string, err error) {
	if name == "" {
		name = filepath.Base(src)
		if IsURL(src) {
			name = ""
			if u, err := url.Parse(src); err == nil {
				name = path.Base(u.Path)
			}
		}
	}
	if err := checkDocumentName(name); err != nil {
		return "", "", err
	}
	kind := DocumentKind
	if ext := strings.ToLower(filepath.Ext(name)); IsURL(src) && ext != ".html" && ext != ".htm" {
		kind.limit = downloadLimit
	}
	upload, err = take(ctx, root, src, kind)
	return upload, name, err
}

func documentLimit(head []byte) (int64, error) {
	if len(head) == 0 {
		return 0, errEmptyFile
	}
	return VideoMaxBytes, nil
}

// downloadLimit also refuses a web page: what a link to a login or
// share page gives in place of the file.
func downloadLimit(head []byte) (int64, error) {
	page := bytes.TrimPrefix(head, []byte("\xef\xbb\xbf"))
	if strings.HasPrefix(http.DetectContentType(page), "text/html") {
		return 0, errWebPage
	}
	return documentLimit(head)
}

func checkDocumentName(name string) error {
	if strings.Trim(name, ". ") == "" || len(name) > 255 || !utf8.ValidString(name) ||
		strings.ContainsAny(name, `/\`) || strings.ContainsFunc(name, unicode.IsControl) {
		return errDocumentName
	}
	return nil
}

// prepareDocument readies f to be sent as a document called name.
func prepareDocument(f *os.File, name string) (attachment, error) {
	if err := checkDocumentName(name); err != nil {
		return attachment{}, err
	}
	fi, err := f.Stat()
	if err != nil {
		return attachment{}, err
	}
	a := attachment{body: f, size: fi.Size(), kind: whatsmeow.MediaDocument, name: name, mime: documentMime(name)}
	head := make([]byte, 4)
	if n, _ := f.ReadAt(head, 0); string(head[:n]) == "%PDF" {
		a.mime = "application/pdf"
		a.pages = uint32(enrich.PageCount(f))
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return attachment{}, err
		}
	}
	return a, nil
}

// officeTypes are common types Go only knows where the system lists them.
var officeTypes = map[string]string{
	".doc":  "application/msword",
	".xls":  "application/vnd.ms-excel",
	".ppt":  "application/vnd.ms-powerpoint",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".csv":  "text/csv",
	".txt":  "text/plain",
	".zip":  "application/zip",
}

func documentMime(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if t := officeTypes[ext]; t != "" {
		return t
	}
	if t, _, err := mime.ParseMediaType(mime.TypeByExtension(ext)); err == nil {
		return t
	}
	return "application/octet-stream"
}

// documentMessage is the message that sends an uploaded document.
func documentMessage(a attachment, caption string, up whatsmeow.UploadResponse, info *waE2E.ContextInfo) *waE2E.Message {
	doc := &waE2E.DocumentMessage{
		URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
		FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: proto.Uint64(uint64(a.size)),
		Mimetype: &a.mime, FileName: &a.name, Title: &a.name,
		Caption: nilIfEmpty(caption), ContextInfo: info}
	if a.pages > 0 {
		doc.PageCount = &a.pages
	}
	return wrapDocument(doc)
}

// wrapDocument is the message carrying doc. One with a caption travels
// in a wrapper, as the app sends it.
func wrapDocument(doc *waE2E.DocumentMessage) *waE2E.Message {
	msg := &waE2E.Message{DocumentMessage: doc}
	if doc.GetCaption() != "" {
		msg = &waE2E.Message{DocumentWithCaptionMessage: &waE2E.FutureProofMessage{Message: msg}}
	}
	return msg
}
