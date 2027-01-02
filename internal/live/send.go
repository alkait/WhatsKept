package live

// Sending. The linked session allows one connection and `whatskept
// live` owns it, so nothing else can put a message on the wire: `send`
// and the MCP send tool hand the text to the running live process over
// a loopback HTTP endpoint — as do `archive`, `read` and `list` and
// their MCP tools, with an archive, read or list change. The address and a random token are
// advertised in .whatskept/live.json while live runs — the token is
// the credential, because any local process can reach a loopback port.
//
// WhatsApp never echoes a device's own sends back to it, so a sent
// message is recorded here, through the same decide → Apply path every
// captured message takes.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"whatskept/internal/backup"
	"whatskept/internal/enrich"
	"whatskept/internal/workspace"
)

// Generous for a forward, which may wait on the phone to re-upload an
// attachment and then download it. A file's upload gets transferTime on
// top.
const sendTimeout = 60 * time.Second

// errUnconfirmed is a send WhatsApp didn't answer in time.
var errUnconfirmed = errors.New("WhatsApp did not confirm the message, so it may have been sent: do NOT send it again before the user has checked the chat on their phone")

// ErrNotRunning is what Send returns when no live process is listening
// in the workspace.
var ErrNotRunning = errors.New("`whatskept live` is not running in this workspace — start it, then send again")

// Sent describes a delivered message.
type Sent struct {
	ID   string `json:"id" jsonschema:"the message's stanza ID (ZSTANZAID in the database)"`
	Chat string `json:"chat" jsonschema:"the chat JID the message went to"`
	Ts   string `json:"ts" jsonschema:"send time, UTC ISO"`
	// Warning is set when the message went out but could not be written
	// to the database. Never retry on it — the recipient has the message.
	Warning string `json:"warning,omitempty" jsonschema:"set when the message was sent but not recorded in the database; do not resend"`
}

type sendRequest struct {
	To      string `json:"to"`
	Text    string `json:"text"`
	ReplyTo string `json:"reply_to,omitempty"` // stanza ID of the message to quote
	Forward string `json:"forward,omitempty"`  // stanza ID of the message to forward
	// Mentions are the people the text @-mentions (phone numbers or
	// user JIDs); each must appear in the text as @<number>.
	Mentions []string `json:"mentions,omitempty"`
	// Files are named as in the workspace's uploads (uploads.go).
	// Voice is audio to send as a voice note instead of text.
	Voice string `json:"voice_upload,omitempty"`
	// Media is an image, video or GIF; Text is then its caption.
	Media   string `json:"media_upload,omitempty"`
	GIF     bool   `json:"gif,omitempty"`
	Preview string `json:"preview_upload,omitempty"`
	// Document is a file to send as a document called FileName; Text is
	// then its caption.
	Document string `json:"document_upload,omitempty"`
	FileName string `json:"file_name,omitempty"`
}

type sendReply struct {
	Sent
	Error string `json:"error,omitempty"`
}

type archiveRequest struct {
	Chat    string `json:"chat"`
	Archive bool   `json:"archive"` // false unarchives
}

type archiveReply struct {
	Archived
	Error string `json:"error,omitempty"`
}

type readRequest struct {
	Chat string `json:"chat"`
	Read bool   `json:"read"` // false marks the chat unread
}

type readReply struct {
	MarkedRead
	Error string `json:"error,omitempty"`
}

// chatOps is what the endpoint changes a chat's app state with: find it
// in the database, put the archive or read change on the wire, record
// it. The wire halves are injected so the endpoint is testable without
// a WhatsApp connection.
type chatOps struct {
	target     func(ctx context.Context, to types.JID) (archiveTarget, error)
	archive    func(ctx context.Context, t archiveTarget, archive bool) error
	record     func(ctx context.Context, t archiveTarget, archive bool) error
	read       func(ctx context.Context, t archiveTarget, read bool) error
	recordRead func(ctx context.Context, t archiveTarget, read bool) error
	lists      *listOps
	credit     func(ctx context.Context) (Credit, error) // nil when enrichment is off
}

type endpoint struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
}

// deliverFunc puts a message on the wire and returns the stanza ID and
// timestamp WhatsApp assigned. Injected so the endpoint is testable
// without a WhatsApp connection.
type deliverFunc func(ctx context.Context, to types.JID, msg *waE2E.Message) (types.MessageID, time.Time, error)

// quoteFunc builds the reply context for answering the message with the
// given stanza ID in chat `to` (see Writer.quote).
type quoteFunc func(ctx context.Context, to types.JID, stanzaID string) (*waE2E.ContextInfo, error)

// ParseChat turns what a caller typed into a chat JID: a phone number
// ("+971 50 000 0001") or a full JID (…@s.whatsapp.net, …@g.us, …@lid).
func ParseChat(s string) (types.JID, error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "@") {
		jid, err := types.ParseJID(s)
		if err != nil || jid.User == "" {
			return types.JID{}, fmt.Errorf("invalid chat JID %q", s)
		}
		switch jid.Server {
		case types.DefaultUserServer, types.GroupServer, types.HiddenUserServer:
			return jid.ToNonAD(), nil
		}
		return types.JID{}, fmt.Errorf("%q is not a chat — want @%s, @%s or @%s",
			s, types.DefaultUserServer, types.GroupServer, types.HiddenUserServer)
	}
	digits := strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(strings.TrimPrefix(s, "+"))
	if len(digits) < 7 || len(digits) > 15 || strings.Trim(digits, "0123456789") != "" {
		return types.JID{}, fmt.Errorf("invalid chat %q — want a phone number in international format or a full JID", s)
	}
	return types.NewJID(digits, types.DefaultUserServer), nil
}

// mentionPeople is what a send resolves its mentions against: a
// group's members, and whether a bare number is a LID whatsmeow knows.
// Injected so the endpoint is testable without a WhatsApp connection.
type mentionPeople struct {
	members func(ctx context.Context, group types.JID) ([]types.GroupParticipant, error)
	isLID   func(ctx context.Context, lid types.JID) bool
}

// resolveMentions turns the people a text mentions into the JIDs
// WhatsApp carries in ContextInfo.MentionedJID, and returns the text
// with each person's @<number> token in the form sent.
//
// A person may be named by phone number, by the digits of their LID
// (the @<number> a LID-addressed group shows in text) or by full JID.
// In a group each must be a member, and is mentioned the way the group
// addresses them — by LID in a LID group — so the app finds the name;
// a bare number that is neither a member's phone nor LID is refused
// rather than sent as a phone number nobody has. Elsewhere bare digits
// are a LID when whatsmeow knows that LID, else a phone number.
//
// The text must carry @<number> for each, in any of the person's forms
// known here; another form is rewritten to the one sent, as the app
// replaces exactly that token with the name.
func resolveMentions(ctx context.Context, people mentionPeople, to types.JID, text string, mentions []string) (string, []string, error) {
	var members []types.GroupParticipant
	var out []string
	seen := map[string]bool{}
	for _, m := range mentions {
		given, err := ParseChat(m)
		if err != nil {
			return "", nil, fmt.Errorf("mention: %w", err)
		}
		if given.Server == types.GroupServer {
			return "", nil, fmt.Errorf("mention %q is a group — mention a person", m)
		}
		// Bare digits may be a phone number or a LID's digits.
		cands := []types.JID{given}
		if !strings.Contains(m, "@") {
			cands = append(cands, types.NewJID(given.User, types.HiddenUserServer))
		}
		jid, forms := given, []string{given.User}
		if to.Server == types.GroupServer {
			if members == nil {
				if members, err = people.members(ctx, to); err != nil {
					return "", nil, fmt.Errorf("mention: cannot read the group's members: %w", err)
				}
			}
			p, ok := findMember(members, cands)
			if !ok {
				return "", nil, fmt.Errorf("mention %s is not a member of this group — mention a member by phone number or v_messages.sender_jid", m)
			}
			jid = p.JID.ToNonAD()
			forms = nil
			for _, f := range []types.JID{p.JID, p.PhoneNumber, p.LID} {
				if !f.IsEmpty() {
					forms = append(forms, f.User)
				}
			}
		} else if len(cands) > 1 && people.isLID != nil && people.isLID(ctx, cands[1]) {
			jid = cands[1]
		}
		if !strings.Contains(text, "@"+jid.User) {
			found := false
			for _, f := range forms {
				if f != jid.User && strings.Contains(text, "@"+f) {
					text, found = strings.ReplaceAll(text, "@"+f, "@"+jid.User), true
					break
				}
			}
			if !found {
				return "", nil, fmt.Errorf("mention %s: the text must contain @%s where the name should appear", m, jid.User)
			}
		}
		if !seen[jid.String()] {
			seen[jid.String()] = true
			out = append(out, jid.String())
		}
	}
	return text, out, nil
}

// findMember returns the member any of cands names, by the JID the
// group addresses them with, their phone number or their LID.
func findMember(members []types.GroupParticipant, cands []types.JID) (types.GroupParticipant, bool) {
	for _, p := range members {
		for _, c := range cands {
			for _, f := range []types.JID{p.JID, p.PhoneNumber, p.LID} {
				if !f.IsEmpty() && f.ToNonAD() == c {
					return p, true
				}
			}
		}
	}
	return types.GroupParticipant{}, false
}

// sentEvent is the message event WhatsApp would have delivered had the
// send come from another of the user's devices.
func sentEvent(to types.JID, id types.MessageID, ts time.Time, msg *waE2E.Message) *events.Message {
	// As it does, take a captioned document out of its wrapper.
	if inner := msg.GetDocumentWithCaptionMessage().GetMessage(); inner != nil {
		msg = inner
	}
	v := &events.Message{Message: msg}
	v.Info.ID = id
	v.Info.Chat = to
	v.Info.IsFromMe = true
	v.Info.IsGroup = to.Server == types.GroupServer
	v.Info.Timestamp = ts
	return v
}

// recordFunc stores a sent message. forwardOf is the Z_PK of the
// original when the message is a forward, else 0; data is the bytes of
// an attachment we uploaded ourselves, stored instead of downloaded.
type recordFunc func(v *events.Message, forwardOf int64, data []byte) error

// Operations of their own, so a live from before them refuses the request
// rather than sending the caption without the file.
const (
	sendFileOp     = "send-file"
	sendDocumentOp = "send-document"
)

// prepareFile readies the file a request names, if it names one: the
// zero attachment has no body. done closes it.
func prepareFile(root string, req sendRequest) (a attachment, done func(), err error) {
	done = func() {}
	if req.Voice != "" {
		b, err := readUpload(root, req.Voice)
		if err == nil {
			a, err = prepareVoice(b)
		}
		return a, done, err
	}
	if req.Document != "" {
		f, err := openUpload(root, req.Document)
		if err != nil {
			return a, done, err
		}
		if a, err = prepareDocument(f, req.FileName); err != nil {
			f.Close()
			return a, done, err
		}
		return a, func() { f.Close() }, nil
	}
	if req.Media == "" {
		return a, done, nil
	}
	var preview []byte
	if req.Preview != "" {
		if preview, err = readUpload(root, req.Preview); err != nil {
			return a, done, fmt.Errorf("preview: %w", err)
		}
	}
	f, err := openUpload(root, req.Media)
	if err != nil {
		return a, done, err
	}
	if a, err = prepareMedia(f, req.GIF, preview); err != nil {
		f.Close()
		return a, done, err
	}
	return a, func() { f.Close() }, nil
}

// startSend serves the send endpoint for the workspace at root and
// advertises it in .whatskept/live.json. The returned stop closes the
// listener and removes the advertisement.
func startSend(root string, deliver deliverFunc, quote quoteFunc, source sourceFunc, fetch fetchFunc, upload uploadFunc, record recordFunc, people mentionPeople, ops chatOps) (stop func(), err error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(raw)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen for sends: %w", err)
	}

	mux := http.NewServeMux()
	send := func(rw http.ResponseWriter, r *http.Request) {
		reply := func(status int, v sendReply) { writeJSON(rw, status, v) }
		var req sendRequest
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 1<<20)).Decode(&req); err != nil {
			reply(http.StatusBadRequest, sendReply{Error: "bad request: " + err.Error()})
			return
		}
		to, err := ParseChat(req.To)
		if err != nil {
			reply(http.StatusBadRequest, sendReply{Error: err.Error()})
			return
		}
		if req.Forward != "" && (req.Text != "" || req.ReplyTo != "" || len(req.Mentions) > 0) {
			reply(http.StatusBadRequest, sendReply{Error: "a forward sends the original as it is — no text, reply_to or mentions with it"})
			return
		}
		if req.Voice != "" && (req.Text != "" || req.Forward != "" || req.Media != "" || len(req.Mentions) > 0) {
			reply(http.StatusBadRequest, sendReply{Error: "a voice note goes alone — no text, forward or mentions with it (reply_to is fine)"})
			return
		}
		if req.Document != "" && (req.Media != "" || req.Voice != "") {
			reply(http.StatusBadRequest, sendReply{Error: "send one file at a time"})
			return
		}
		if (req.Media != "" || req.Document != "") && req.Forward != "" {
			reply(http.StatusBadRequest, sendReply{Error: "send a file or forward a message, not both"})
			return
		}
		if req.Media == "" && req.Document == "" && req.Forward == "" && req.Voice == "" && strings.TrimSpace(req.Text) == "" {
			reply(http.StatusBadRequest, sendReply{Error: "empty message text"})
			return
		}

		file, done, err := prepareFile(root, req)
		if err != nil {
			reply(http.StatusBadRequest, sendReply{Error: err.Error()})
			return
		}
		used := false // sent, or perhaps sent: not to be sent again
		defer func() {
			done()
			if used {
				Drop(root, req.Voice, req.Media, req.Preview, req.Document)
			}
		}()

		ctx, cancel := context.WithTimeout(r.Context(), sendTimeout+transferTime(file.size))
		defer cancel()
		text, mentioned, err := resolveMentions(ctx, people, to, req.Text, req.Mentions)
		if err != nil {
			reply(http.StatusBadRequest, sendReply{Error: err.Error()})
			return
		}
		// A reply is the same text carrying a quote of its target — the
		// shape textOf reads back, so recording links ZPARENTMESSAGE. A
		// mention rides in the same context.
		msg := &waE2E.Message{Conversation: proto.String(text)}
		var info *waE2E.ContextInfo
		var forwardOf int64
		if req.Forward != "" {
			src, err := source(ctx, req.Forward)
			if err != nil {
				reply(http.StatusBadRequest, sendReply{Error: "cannot forward: " + err.Error()})
				return
			}
			var path string
			var sum []byte
			if src.Media != nil {
				if path, sum, err = fetch(ctx, src); err != nil {
					logf("forward of %s FAILED: %v", req.Forward, err)
					reply(http.StatusBadGateway, sendReply{Error: "cannot forward: " + err.Error()})
					return
				}
			}
			msg, forwardOf = forwardMessage(src, path, sum), src.PK
		} else if req.ReplyTo != "" {
			quoted, err := quote(ctx, to, req.ReplyTo)
			if err != nil {
				reply(http.StatusBadRequest, sendReply{Error: "cannot reply: " + err.Error()})
				return
			}
			info = quoted
		}
		if len(mentioned) > 0 {
			if info == nil {
				info = &waE2E.ContextInfo{}
			}
			info.MentionedJID = mentioned
		}
		if info != nil {
			msg = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text: proto.String(text), ContextInfo: info}}
		}
		var uploaded []byte
		if file.body != nil {
			up, err := upload(ctx, file.body, file.kind)
			if err == nil {
				uploaded, err = file.toQueue()
			}
			if err != nil {
				logf("upload for %s FAILED: %v", to, err)
				reply(http.StatusBadGateway, sendReply{Error: "upload failed, nothing was sent: " + err.Error()})
				return
			}
			msg = file.message(text, up, info)
		}
		// The caller may have given up during a long upload. Past this
		// point its leaving no longer matters: a message on its way out
		// is seen through and recorded.
		if err := ctx.Err(); err != nil {
			logf("send to %s abandoned before sending: %v", to, err)
			reply(http.StatusBadGateway, sendReply{Error: "nothing was sent: " + err.Error()})
			return
		}
		outCtx, outCancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
		defer outCancel()
		id, ts, err := deliver(outCtx, to, msg)
		if err != nil {
			logf("send to %s FAILED: %v", to, err)
			if errors.Is(err, whatsmeow.ErrMessageTimedOut) || errors.Is(err, context.DeadlineExceeded) {
				used = true
				reply(http.StatusBadGateway, sendReply{Error: errUnconfirmed.Error()})
				return
			}
			reply(http.StatusBadGateway, sendReply{Error: "send failed: " + err.Error()})
			return
		}
		used = true
		out := sendReply{Sent: Sent{ID: string(id), Chat: to.String(), Ts: ts.UTC().Format(time.RFC3339)}}
		if err := record(sentEvent(to, id, ts, msg), forwardOf, uploaded); err != nil {
			out.Warning = "sent, but not recorded in the database: " + err.Error()
		}
		reply(http.StatusOK, out)
	}
	mux.HandleFunc("POST /"+token+"/send", send)
	mux.HandleFunc("POST /"+token+"/"+sendFileOp, send)
	mux.HandleFunc("POST /"+token+"/"+sendDocumentOp, send)
	mux.HandleFunc("POST /"+token+"/archive", func(rw http.ResponseWriter, r *http.Request) {
		reply := func(status int, v archiveReply) { writeJSON(rw, status, v) }
		var req archiveRequest
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 1<<20)).Decode(&req); err != nil {
			reply(http.StatusBadRequest, archiveReply{Error: "bad request: " + err.Error()})
			return
		}
		verb := "unarchive"
		if req.Archive {
			verb = "archive"
		}
		to, err := ParseChat(req.Chat)
		if err != nil {
			reply(http.StatusBadRequest, archiveReply{Error: err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), sendTimeout)
		defer cancel()
		t, err := ops.target(ctx, to)
		if err != nil {
			reply(http.StatusBadRequest, archiveReply{Error: "cannot " + verb + ": " + err.Error()})
			return
		}
		if err := ops.archive(ctx, t, req.Archive); err != nil {
			logf("%s %s FAILED: %v", verb, t.JID, err)
			reply(http.StatusBadGateway, archiveReply{Error: verb + " failed: " + err.Error()})
			return
		}
		out := archiveReply{Archived: Archived{Chat: t.JID.String(), Archived: req.Archive}}
		if err := ops.record(ctx, t, req.Archive); err != nil {
			out.Warning = "changed on WhatsApp, but not recorded in the database: " + err.Error()
		}
		reply(http.StatusOK, out)
	})
	mux.HandleFunc("POST /"+token+"/read", func(rw http.ResponseWriter, r *http.Request) {
		reply := func(status int, v readReply) { writeJSON(rw, status, v) }
		var req readRequest
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 1<<20)).Decode(&req); err != nil {
			reply(http.StatusBadRequest, readReply{Error: "bad request: " + err.Error()})
			return
		}
		verb := "mark unread"
		if req.Read {
			verb = "mark read"
		}
		to, err := ParseChat(req.Chat)
		if err != nil {
			reply(http.StatusBadRequest, readReply{Error: err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), sendTimeout)
		defer cancel()
		t, err := ops.target(ctx, to)
		if err != nil {
			reply(http.StatusBadRequest, readReply{Error: "cannot " + verb + ": " + err.Error()})
			return
		}
		if err := ops.read(ctx, t, req.Read); err != nil {
			logf("%s %s FAILED: %v", verb, t.JID, err)
			reply(http.StatusBadGateway, readReply{Error: verb + " failed: " + err.Error()})
			return
		}
		out := readReply{MarkedRead: MarkedRead{Chat: t.JID.String(), Read: req.Read}}
		if err := ops.recordRead(ctx, t, req.Read); err != nil {
			out.Warning = "changed on WhatsApp, but not recorded in the database: " + err.Error()
		}
		reply(http.StatusOK, out)
	})

	mux.HandleFunc("POST /"+token+"/list", func(rw http.ResponseWriter, r *http.Request) {
		var req listRequest
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSON(rw, http.StatusBadRequest, listReply{Error: "bad request: " + err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), sendTimeout)
		defer cancel()
		out, status, err := ops.lists.do(ctx, req)
		if err != nil {
			writeJSON(rw, status, listReply{Error: err.Error()})
			return
		}
		writeJSON(rw, status, listReply{ListChange: out})
	})

	mux.HandleFunc("POST /"+token+"/credit", func(rw http.ResponseWriter, r *http.Request) {
		if ops.credit == nil {
			writeJSON(rw, http.StatusBadRequest, creditReply{Error: "`whatskept live` is running without an " +
				"OpenRouter API key (" + enrich.APIKeyEnv + "), so there is no balance to check"})
			return
		}
		c, err := ops.credit(r.Context())
		if err != nil {
			writeJSON(rw, http.StatusBadGateway, creditReply{Error: "the balance check failed: " + err.Error()})
			return
		}
		writeJSON(rw, http.StatusOK, creditReply{Credit: c})
	})

	data, err := json.Marshal(endpoint{Addr: ln.Addr().String(), Token: token})
	if err != nil {
		ln.Close()
		return nil, err
	}
	// Removed first: WriteFile keeps the mode of a file left by a crash.
	path := workspace.LiveEndpointPath(root)
	os.Remove(path)
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("advertise send endpoint: %w", err)
	}

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	return func() {
		// Close the listener too: srv.Close misses it if Serve has not
		// started yet, leaving the port accepting after stop returns.
		srv.Close()
		ln.Close()
		os.Remove(path)
	}, nil
}

func writeJSON(rw http.ResponseWriter, status int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	json.NewEncoder(rw).Encode(v)
}

// StartFakeSend runs the real send endpoint for root with a stand-in
// for WhatsApp: nothing reaches the wire, stanza IDs are FAKE1, FAKE2…,
// and messages and archive changes are recorded in the workspace
// database as usual. A forwarded attachment is taken as still on the
// CDN, with a fixed plaintext hash, and every balance check finds $5.
// Test support for the packages that drive sends from outside — the CLI
// and the MCP server.
func StartFakeSend(root string) (stop func(), err error) {
	w := &Writer{dbPath: filepath.Join(root, backup.ChatStorageName), root: root}
	if err := w.EnsureReady(context.Background()); err != nil {
		return nil, err
	}
	var n atomic.Int64
	ops := w.chatOps(func(context.Context, archiveTarget, bool) error { return nil },
		func(context.Context, archiveTarget, bool) error { return nil },
		&listOps{
			state:  w.replicaState,
			target: w.archiveTarget,
			forms:  w.chatForms,
			write:  func(context.Context, appstate.PatchInfo) error { return nil },
			record: w.recordList,
		})
	ops.credit = func(context.Context) (Credit, error) {
		c, balance := SavedCredit(root), 5.0
		c.BalanceUSD, c.CheckedAt = &balance, time.Now().UTC()
		return c, saveCredit(root, c)
	}
	return startSend(root,
		func(context.Context, types.JID, *waE2E.Message) (types.MessageID, time.Time, error) {
			return types.MessageID(fmt.Sprintf("FAKE%d", n.Add(1))), time.Now(), nil
		},
		w.quote,
		w.forwardSource,
		func(_ context.Context, src forwardSource) (string, []byte, error) {
			return src.Media.DirectPath, make([]byte, 32), nil
		},
		fakeUpload,
		func(v *events.Message, forwardOf int64, data []byte) error {
			_, err := w.Apply(context.Background(), sentPlan(decide(v, nil), forwardOf, data))
			return err
		},
		mentionPeople{members: func(context.Context, types.JID) ([]types.GroupParticipant, error) {
			// Every fake group has the same two phone-addressed members.
			return []types.GroupParticipant{
				{JID: types.NewJID("971500000001", types.DefaultUserServer)},
				{JID: types.NewJID("971500000002", types.DefaultUserServer)},
			}, nil
		}},
		ops)
}

// chatOps is the endpoint's chatOps over this writer, with archive and
// read putting each change on WhatsApp.
func (w *Writer) chatOps(archive, read func(context.Context, archiveTarget, bool) error, lists *listOps) chatOps {
	return chatOps{
		lists:   lists,
		target:  w.archiveTarget,
		archive: archive,
		record: func(ctx context.Context, t archiveTarget, archive bool) error {
			return w.recordArchived(ctx, t.PK, archive)
		},
		read: read,
		recordRead: func(ctx context.Context, t archiveTarget, read bool) error {
			return w.recordRead(ctx, t.PK, read, time.Now())
		},
	}
}

// Send asks the live process running in the workspace at root to send
// text to a chat (see ParseChat for the accepted forms). A non-empty
// replyTo is the stanza ID of a message in that chat to quote. Each of
// mentions (phone number or user JID) is @-mentioned, and must appear
// in text as @<number>.
func Send(ctx context.Context, root, to, text, replyTo string, mentions ...string) (Sent, error) {
	r, err := post[sendReply](ctx, root, "send", sendRequest{To: to, Text: text, ReplyTo: replyTo, Mentions: mentions})
	return r.Sent, err
}

// SendVoice asks the running live to send audio, a name TakeVoice
// returned, to chat `to` as a voice note. A non-empty replyTo is the
// stanza ID of a message in that chat to quote.
func SendVoice(ctx context.Context, root, to, audio, replyTo string) (Sent, error) {
	r, err := post[sendReply](ctx, root, sendFileOp, sendRequest{To: to, Voice: audio, ReplyTo: replyTo})
	return r.Sent, err
}

// SendMedia asks the running live to send an image, video or GIF to
// chat `to`.
func SendMedia(ctx context.Context, root, to string, m Media) (Sent, error) {
	r, err := post[sendReply](ctx, root, sendFileOp, sendRequest{To: to, Text: m.Caption, ReplyTo: m.ReplyTo,
		Mentions: m.Mentions, Media: m.File, GIF: m.GIF, Preview: m.Preview})
	return r.Sent, err
}

// SendDocument asks the running live to send a file to chat `to` as a
// document.
func SendDocument(ctx context.Context, root, to string, d Document) (Sent, error) {
	r, err := post[sendReply](ctx, root, sendDocumentOp, sendRequest{To: to, Text: d.Caption, ReplyTo: d.ReplyTo,
		Mentions: d.Mentions, Document: d.File, FileName: d.Name})
	return r.Sent, err
}

// Forward asks the running live to forward the message with the given
// stanza ID, from any chat, to chat `to`.
func Forward(ctx context.Context, root, to, stanzaID string) (Sent, error) {
	r, err := post[sendReply](ctx, root, "send", sendRequest{To: to, Forward: stanzaID})
	return r.Sent, err
}

// Archive asks the running live to archive chat `to` (see ParseChat),
// or with archive false to unarchive it. The chat must be one the
// database holds.
func Archive(ctx context.Context, root, to string, archive bool) (Archived, error) {
	r, err := post[archiveReply](ctx, root, "archive", archiveRequest{Chat: to, Archive: archive})
	return r.Archived, err
}

// MarkRead asks the running live to mark chat `to` (see ParseChat) as
// read, or with read false as unread, on the user's own devices, and
// records it in v_chats.unread. No read receipts are sent. The chat
// must be one the database holds.
func MarkRead(ctx context.Context, root, to string, read bool) (MarkedRead, error) {
	r, err := post[readReply](ctx, root, "read", readRequest{Chat: to, Read: read})
	return r.MarkedRead, err
}

// post hands one request to the live process running in the workspace
// at root and returns its reply. R is a reply type carrying Error.
func post[R interface{ errText() string }](ctx context.Context, root, op string, r any) (R, error) {
	var zero R
	data, err := os.ReadFile(workspace.LiveEndpointPath(root))
	if err != nil {
		return zero, ErrNotRunning
	}
	var ep endpoint
	if err := json.Unmarshal(data, &ep); err != nil {
		return zero, fmt.Errorf("parse %s: %w", workspace.LiveEndpointPath(root), err)
	}
	body, err := json.Marshal(r)
	if err != nil {
		return zero, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+ep.Addr+"/"+ep.Token+"/"+op, bytes.NewReader(body))
	if err != nil {
		return zero, err
	}
	req.Header.Set("Content-Type", "application/json")
	// live answers sooner: it limits the preparation, the send, and the
	// recording, which may wait behind another message's.
	timeout := 2*sendTimeout + 2*storeWait + 20*time.Second
	if op == sendFileOp || op == sendDocumentOp {
		timeout += transferTime(VideoMaxBytes)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		// A refused dial is a live.json left behind by a crash.
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Op == "dial" {
			return zero, ErrNotRunning
		}
		return zero, err
	}
	defer resp.Body.Close()
	var reply R
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		if resp.StatusCode == http.StatusNotFound {
			// A live started from a release that predates this request.
			return zero, fmt.Errorf("the running `whatskept live` does not support %s — restart it with this release", op)
		}
		return zero, fmt.Errorf("live answered %s", resp.Status)
	}
	if msg := reply.errText(); msg != "" {
		return zero, errors.New(msg)
	}
	return reply, nil
}

func (r sendReply) errText() string    { return r.Error }
func (r archiveReply) errText() string { return r.Error }
func (r readReply) errText() string    { return r.Error }

// fakeUpload stands in for WhatsApp's media servers: nothing leaves the
// machine, and the download details are made up.
func fakeUpload(_ context.Context, file io.Reader, _ whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	data, err := io.ReadAll(file)
	if err != nil {
		return whatsmeow.UploadResponse{}, err
	}
	sum := sha256.Sum256(data)
	return whatsmeow.UploadResponse{
		URL:           "https://mmg.whatsapp.net/fake",
		DirectPath:    "/fake/" + hex.EncodeToString(sum[:8]),
		MediaKey:      make([]byte, 32),
		FileEncSHA256: sum[:],
		FileSHA256:    sum[:],
		FileLength:    uint64(len(data)),
	}, nil
}
