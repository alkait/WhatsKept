package live

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"

	"whatskept/internal/workspace"
)

func TestTakeDocument(t *testing.T) {
	_, root, _ := sendFixture(t)
	ctx, dir := context.Background(), t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	img := photo(t, 16, 8, 6) // its EXIF must survive
	for _, c := range []struct {
		src, name, want string
		data            []byte
	}{
		{"photo.jpg", "", "photo.jpg", img},
		{"عقد الإيجار.docx", "", "عقد الإيجار.docx", []byte("PK\x03\x04")},
		{"tmp123", "Lease 2027.pdf", "Lease 2027.pdf", []byte("x")},
		{"page.txt", "", "page.txt", []byte("<html>a local page is the user's own</html>")},
	} {
		up, name, err := TakeDocument(ctx, root, write(c.src, c.data), c.name)
		if err != nil || name != c.want {
			t.Fatalf("%s: name %q, %v", c.src, name, err)
		}
		if got, err := readUpload(root, up); err != nil || !bytes.Equal(got, c.data) {
			t.Errorf("%s: changed on the way in: %v", c.src, err)
		}
		Drop(root, up)
	}

	huge := write("huge.zip", []byte("PK"))
	if err := os.Truncate(huge, VideoMaxBytes+1); err != nil {
		t.Fatal(err)
	}
	ok := write("ok.txt", []byte("hi"))
	for _, c := range []struct{ src, name, want string }{
		{write("empty.txt", nil), "", "the file is empty"},
		{huge, "", "is over 90 MiB"},
		{dir, "", "is not a file"},
		{filepath.Join(dir, "missing.txt"), "", "no such file"},
		{ok, "../x.txt", "needs a filename"},
		{ok, `a\b.txt`, "needs a filename"},
		{ok, "a\nb.txt", "needs a filename"},
		{ok, "..", "needs a filename"},
		{ok, strings.Repeat("x", 256), "needs a filename"},
		{"https://example.com/?id=1", "", "needs a filename"},
		{"https://127.0.0.1:1/a.pdf", "", "not a public address"},
	} {
		if _, _, err := TakeDocument(ctx, root, c.src, c.name); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s as %q: err = %v, want %q", c.src, c.name, err, c.want)
		}
	}
	if left := uploadsIn(t, root); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// A link that gives a web page in place of the file is refused, unless
// a page is what was asked for.
func TestTakeDocumentURL(t *testing.T) {
	_, root, _ := sendFixture(t)
	const page = "\n <!DOCTYPE html><html>sign in to download</html>"
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "page") {
			w.Write([]byte(page))
			return
		}
		w.Write([]byte("%PDF-1.4"))
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	real := urlClient
	urlClient = srv.Client()
	defer func() { urlClient = real }()

	for _, c := range []struct{ path, name, want, err string }{
		{"/files/Lease%20A.pdf?sig=SECRET", "", "Lease A.pdf", ""},
		{"/download", "Lease.pdf", "Lease.pdf", ""},
		{"/page.html", "", "page.html", ""},
		{"/page", "saved.HTM", "saved.HTM", ""},
		{"/page.pdf?sig=SECRET", "", "", "gives a web page"},
	} {
		up, name, err := TakeDocument(context.Background(), root, srv.URL+c.path, c.name)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) || strings.Contains(err.Error(), "SECRET") {
				t.Errorf("%s: err = %v, want %q", c.path, err, c.err)
			}
			continue
		}
		if err != nil || name != c.want {
			t.Errorf("%s: name %q, %v", c.path, name, err)
		}
		Drop(root, up)
	}
	if left := uploadsIn(t, root); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

func TestSendDocument(t *testing.T) {
	w, root, wire := sendFixture(t)
	ctx := context.Background()
	if _, err := w.Apply(ctx, decide(dmEvent("IN1", "send it over"), nil)); err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct {
		name, caption, mime string
		data                []byte
		pages               uint32
		queued              bool
	}{
		{"Lease.pdf", "signed @971500000002", "application/pdf", fixture(t, "doc.pdf"), 1, true},
		{"no extension", "", "application/pdf", fixture(t, "doc.pdf"), 1, true},
		{"damaged.pdf", "", "application/pdf", []byte("%PDF-1.4 cut"), 0, true},
		{"budget.xlsx", "the numbers @971500000002", officeTypes[".xlsx"], []byte("PK\x03\x04"), 0, false},
		{"photo.jpg", "", "image/jpeg", photo(t, 16, 8, 6), 0, false},
		{"data.whatisthis", "", "application/octet-stream", []byte("??"), 0, false},
	} {
		d := Document{File: putUpload(t, root, c.data), Name: c.name, Caption: c.caption, ReplyTo: "IN1"}
		if c.caption != "" {
			d.Mentions = []string{"+971500000002"}
		}
		sent, err := SendDocument(ctx, root, "+971500000001", d)
		if err != nil || sent.Warning != "" {
			t.Fatalf("%s: %+v, %v", c.name, sent, err)
		}
		if !bytes.Equal(wire.uploads[i], c.data) || wire.uploadTypes[i] != whatsmeow.MediaDocument {
			t.Errorf("%s: uploaded %d of %d bytes as %s", c.name, len(wire.uploads[i]), len(c.data), wire.uploadTypes[i])
		}
		msg := wire.msgs[i]
		if inner := msg.GetDocumentWithCaptionMessage().GetMessage(); (inner != nil) != (c.caption != "") {
			t.Errorf("%s: caption wrapper = %v", c.name, inner != nil)
		} else if inner != nil {
			msg = inner
		}
		doc := msg.GetDocumentMessage()
		if doc.GetFileName() != c.name || doc.GetMimetype() != c.mime || doc.GetPageCount() != c.pages ||
			doc.GetFileLength() != uint64(len(c.data)) || doc.GetCaption() != c.caption ||
			doc.GetContextInfo().GetStanzaID() != "IN1" || len(doc.GetContextInfo().GetMentionedJID()) != len(d.Mentions) {
			t.Errorf("%s: message = %v", c.name, doc)
		}

		var pk int64
		var typ, size int
		var parent sql.NullInt64
		var local, name, title string
		if err := queryDB(t, w, `SELECT m.Z_PK, m.ZMESSAGETYPE, m.ZPARENTMESSAGE, mi.ZMEDIALOCALPATH, mi.ZAUTHORNAME,
			COALESCE(mi.ZTITLE,''), mi.ZFILESIZE FROM ZWAMESSAGE m JOIN ZWAMEDIAITEM mi ON mi.ZMESSAGE = m.Z_PK
			WHERE m.ZSTANZAID = ?`, sent.ID).Scan(&pk, &typ, &parent, &local, &name, &title, &size); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if typ != 8 || !parent.Valid || name != c.name || title != c.caption || size != len(c.data) {
			t.Errorf("%s: row type=%d parent=%v name=%q title=%q size=%d", c.name, typ, parent, name, title, size)
		}
		got, err := os.ReadFile(filepath.Join(root, mediaPathFor(pk, typ, local)))
		if (err == nil) != c.queued || c.queued && !bytes.Equal(got, c.data) {
			t.Errorf("%s: queued file %d bytes, %v, want queued %v", c.name, len(got), err, c.queued)
		}
		var hits int
		if err := queryDB(t, w, `SELECT COUNT(*) FROM messages_fts WHERE rowid = ? AND messages_fts MATCH ?`,
			pk, `"`+c.name+`"`).Scan(&hits); err != nil || hits != 1 {
			t.Errorf("%s: %d search hits, %v", c.name, hits, err)
		}
	}
	if left := uploadsIn(t, root); len(left) != 0 {
		t.Errorf("left %v", left)
	}

	n := len(wire.msgs)
	up := putUpload(t, root, []byte("x"))
	for _, r := range []sendRequest{
		{Document: up}, {Document: up, FileName: "a/b"}, {Document: "GONE", FileName: "a.txt"},
		{Document: up, FileName: "a.txt", Forward: "IN1"}, {Document: up, FileName: "a.txt", Media: up},
		{Document: up, FileName: "a.txt", Voice: up},
	} {
		r.To = "+971500000001"
		if _, err := post[sendReply](ctx, root, sendDocumentOp, r); err == nil {
			t.Errorf("%+v: sent", r)
		}
	}
	if len(wire.msgs) != n {
		t.Errorf("sent %d messages, want %d", len(wire.msgs), n)
	}
}

// A live from before documents refuses one rather than sending its
// caption alone.
func TestSendDocumentOldLive(t *testing.T) {
	root := initWorkspace(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tok/"+sendFileOp, func(http.ResponseWriter, *http.Request) { t.Error("reached an older operation") })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ad := `{"addr":"` + strings.TrimPrefix(srv.URL, "http://") + `","token":"tok"}`
	if err := os.WriteFile(workspace.LiveEndpointPath(root), []byte(ad), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := SendDocument(context.Background(), root, "+971500000001", Document{File: "ABC", Name: "a.pdf", Caption: "hi"})
	if err == nil || !strings.Contains(err.Error(), "restart it") {
		t.Errorf("err = %v", err)
	}
}
