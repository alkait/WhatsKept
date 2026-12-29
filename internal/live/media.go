package live

// Media capture.
//
// A live-captured attachment has to be indistinguishable from one a
// backup produced, because the views, queue selection and enrichment
// read the backup's shape and nothing written here gets to be a special
// case. Every rule below was read off a real workspace, not assumed:
//
//   - ZTEXT is NOT the caption. It is NULL on every image row in the
//     workspace. The caption lives in ZWAMEDIAITEM.ZTITLE, which the
//     FTS rebuild folds into messages_fts — so writing it anywhere
//     else makes it unsearchable.
//   - ZMEDIALOCALPATH's EXTENSION is load-bearing. It is the phone's
//     own path, and the queue selection filters on it
//     (`ZMEDIALOCALPATH LIKE '%.opus'`). A voice note whose media item
//     carries the wrong suffix is invisible even with the file sitting
//     in the queue.
//   - ZAUTHORNAME is the document's original filename. views.sql turns
//     it into the searchable wa_document table.
//   - Files land at .unenriched/<dir>/<Z_PK><ext>, the layout import's
//     extractors write and enrichment reads.
//
// Stickers and GIFs are small and go through image enrichment. A GIF is
// a video message with GifPlayback set, which a backup records as
// ZMESSAGETYPE 11. Video is the storage hog, so one is only downloaded
// when enrichment can take it; a longer one gets a row and no file, as
// does a document that isn't a PDF.

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"

	"whatskept/internal/backup"
)

// Core Data entity ID for WAMediaItem, read from a real workspace's
// Z_PRIMARYKEY alongside the three in writer.go.
const entMediaItem = 8

// Videos past either limit are recorded but not downloaded. The size is
// what fits the provider's 20 MB request once base64-encoded.
const (
	videoMaxBytes   = 15_000_000
	videoMaxSeconds = 120
)

// videoTooBig tells a video enrichment can't take.
func videoTooBig(size uint64, seconds uint32) bool {
	return size > videoMaxBytes || seconds > videoMaxSeconds
}

// downloadable mirrors whatsmeow.DownloadableMessage. Redeclared here so
// classification stays a pure function over the protobuf types, and so
// tests can drive the writer without a WhatsApp connection. The method
// set is identical, so a value of this type satisfies whatsmeow's
// interface directly.
type downloadable interface {
	GetDirectPath() string
	GetMediaKey() []byte
	GetFileSHA256() []byte
	GetFileEncSHA256() []byte
}

// mediaPlan is everything needed to store one attachment. Produced by
// classifyMedia (pure), then completed by the writer, which fills Data
// before the transaction opens.
type mediaPlan struct {
	Source      downloadable
	MessageType int    // ZMESSAGETYPE: 1 image, 2 video, 3 audio, 8 document, 11 GIF, 15 sticker
	Dir         string // queue subdirectory: media / voice / documents
	Ext         string // file extension, including the dot
	LocalPath   string // synthesized ZMEDIALOCALPATH
	Caption     string // ZWAMEDIAITEM.ZTITLE
	FileName    string // ZWAMEDIAITEM.ZAUTHORNAME (documents)
	Mimetype    string // ZWAMEDIAITEM.ZVCARDSTRING
	KeyTime     int64  // media key timestamp, stored in ZMEDIAKEY
	Duration    uint32 // ZWAMEDIAITEM.ZMOVIEDURATION (voice notes)
	Size        uint64 // ZWAMEDIAITEM.ZFILESIZE
	RowOnly     bool   // record the message but download nothing

	// CopyFrom is set on a forward we sent: the Z_PK of the original.
	// Nothing is downloaded; the original's derived text is copied.
	CopyFrom int64

	Data []byte // downloaded bytes; filled by Writer.Apply
}

// classifyMedia returns a plan for the attachments worth capturing, or
// nil for a message carrying none we store.
func classifyMedia(msg *waE2E.Message, chat types.JID) *mediaPlan {
	switch {
	case msg.GetImageMessage() != nil:
		img := msg.GetImageMessage()
		// Always .jpg: WhatsApp stores the path that way regardless of
		// the actual encoding, and import's image extractor mirrors it.
		return newMediaPlan(img, chat, 1, "media", ".jpg", &mediaPlan{
			Caption:  img.GetCaption(),
			Size:     img.GetFileLength(),
			Mimetype: img.GetMimetype(),
			KeyTime:  img.GetMediaKeyTimestamp(),
		})

	case msg.GetStickerMessage() != nil:
		st := msg.GetStickerMessage()
		return newMediaPlan(st, chat, 15, "media", ".webp", &mediaPlan{
			Size:     st.GetFileLength(),
			Mimetype: st.GetMimetype(),
			KeyTime:  st.GetMediaKeyTimestamp(),
		})

	case msg.GetVideoMessage().GetGifPlayback():
		gif := msg.GetVideoMessage()
		return newMediaPlan(gif, chat, 11, "media", ".mp4", &mediaPlan{
			Caption:  gif.GetCaption(),
			Duration: gif.GetSeconds(),
			Size:     gif.GetFileLength(),
			Mimetype: gif.GetMimetype(),
			KeyTime:  gif.GetMediaKeyTimestamp(),
		})

	case msg.GetVideoMessage() != nil:
		vid := msg.GetVideoMessage()
		// .m4v only in the queue: it tells enrichment this is a video,
		// not a GIF. The local path stays .mp4, as a backup records it.
		p := newMediaPlan(vid, chat, 2, "media", ".m4v", &mediaPlan{
			Caption:  vid.GetCaption(),
			Duration: vid.GetSeconds(),
			Size:     vid.GetFileLength(),
			Mimetype: vid.GetMimetype(),
			KeyTime:  vid.GetMediaKeyTimestamp(),
			RowOnly:  videoTooBig(vid.GetFileLength(), vid.GetSeconds()),
		})
		if p != nil {
			p.LocalPath = mediaLocalPath(chat, ".mp4")
		}
		return p

	case msg.GetAudioMessage() != nil:
		aud := msg.GetAudioMessage()
		// Voice notes only. A non-PTT audio message is a shared music or
		// sound file, which the voice pipeline does not transcribe.
		if !aud.GetPTT() {
			return nil
		}
		return newMediaPlan(aud, chat, 3, "voice", ".opus", &mediaPlan{
			Duration: aud.GetSeconds(),
			Size:     aud.GetFileLength(),
			Mimetype: aud.GetMimetype(),
			KeyTime:  aud.GetMediaKeyTimestamp(),
		})

	case msg.GetDocumentMessage() != nil:
		doc := msg.GetDocumentMessage()
		// The extension comes from the sender's own filename so
		// ZMEDIALOCALPATH — and therefore wa_document.ext — matches what
		// a backup would record. Only PDFs get text extracted, so only
		// they are downloaded.
		ext := strings.ToLower(filepath.Ext(doc.GetFileName()))
		if ext == "" {
			ext = ".bin"
		}
		return newMediaPlan(doc, chat, 8, "documents", ext, &mediaPlan{
			Caption:  doc.GetCaption(),
			FileName: doc.GetFileName(),
			Size:     doc.GetFileLength(),
			Mimetype: doc.GetMimetype(),
			KeyTime:  doc.GetMediaKeyTimestamp(),
			RowOnly:  !isPDFDocument(doc.GetFileName(), doc.GetMimetype()),
		})
	}
	return nil
}

// isPDFDocument tells the documents enrichment can read; some come
// without a filename.
func isPDFDocument(name, mime string) bool {
	return strings.EqualFold(filepath.Ext(name), ".pdf") || mime == "application/pdf"
}

// newMediaPlan fills in the fields common to every kind, so each case
// above states only what is specific to it.
func newMediaPlan(src downloadable, chat types.JID, msgType int, dir, ext string, p *mediaPlan) *mediaPlan {
	// No direct path means nothing to fetch — an attachment we could
	// record but never download, which is the half-row this avoids.
	if src.GetDirectPath() == "" {
		return nil
	}
	p.Source = src
	p.MessageType = msgType
	p.Dir = dir
	p.Ext = ext
	p.LocalPath = mediaLocalPath(chat, ext)
	return p
}

// mediaLocalPath synthesizes the path the phone itself would have
// stored: Media/<chat jid>/<u0>/<u1>/<uuid><ext>, where the two
// single-character directories are the first two characters of the
// UUID. Verified against every sampled row in a real workspace
// (…/c/a/caf0dab2-….jpg, …/9/8/985c8a90-….opus).
func mediaLocalPath(chat types.JID, ext string) string {
	u := uuid.NewString()
	return fmt.Sprintf("Media/%s/%c/%c/%s%s", chat.String(), u[0], u[1], u, ext)
}

// mediaPathFor rebuilds where capture stored a message's attachment,
// relative to the workspace root, from the message type and the media
// item's local path. Returns "" for a message carrying no attachment.
//
// The extension has to come from ZMEDIALOCALPATH for documents, because
// that is the only place the sender's original suffix survives — the
// file on disk is named <Z_PK><ext>, not <Z_PK>.pdf.
func mediaPathFor(pk int64, msgType int, localPath string) string {
	var dir, ext string
	switch msgType {
	case 1:
		dir, ext = "media", ".jpg"
	case 15:
		dir, ext = "media", ".webp"
	case 11:
		dir, ext = "media", ".mp4"
	case 2:
		dir, ext = "media", ".m4v"
	case 3:
		dir, ext = "voice", ".opus"
	case 8:
		dir, ext = "documents", strings.ToLower(filepath.Ext(localPath))
		if ext == "" {
			ext = ".pdf"
		}
	default:
		return ""
	}
	return filepath.Join(backup.UnenrichedDir, dir, fmt.Sprintf("%d%s", pk, ext))
}

// quotedIDOf pulls the quoted stanza ID off a media message, so a reply
// carrying an attachment resolves its ZPARENTMESSAGE the same way a
// text reply does.
func quotedIDOf(msg *waE2E.Message) string {
	switch {
	case msg.GetImageMessage() != nil:
		return msg.GetImageMessage().GetContextInfo().GetStanzaID()
	case msg.GetStickerMessage() != nil:
		return msg.GetStickerMessage().GetContextInfo().GetStanzaID()
	case msg.GetVideoMessage() != nil:
		return msg.GetVideoMessage().GetContextInfo().GetStanzaID()
	case msg.GetAudioMessage() != nil:
		return msg.GetAudioMessage().GetContextInfo().GetStanzaID()
	case msg.GetDocumentMessage() != nil:
		return msg.GetDocumentMessage().GetContextInfo().GetStanzaID()
	}
	return ""
}
