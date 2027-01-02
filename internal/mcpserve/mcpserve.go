// Package mcpserve exposes the workspace database over the Model
// Context Protocol (streamable HTTP, or stdio) — the only query surface of
// whatskept. Read-only by construction: the database is opened with
// mode=ro and PRAGMA query_only per tool call, and never held open, so
// a re-import can replace the file mid-serve without a restart.
//
// The server is deliberately schema-agnostic: get_schema hands the
// agent the real CREATE statements, query runs arbitrary read-only
// SQL, and search is a convenience wrapper over messages_fts.
//
// send, archive, read and list are the tools that are not queries: they
// hand a message, an archive, read or list change to the `whatskept
// live` process running beside the database, which makes it. check_credit
// has it fetch the OpenRouter balance. The server
// itself still never writes.
package mcpserve

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"

	"whatskept/internal/live"
)

// What the agent is told sits where it needs it: instructions.md holds
// only the rules for every conversation, because some clients cut it
// short; get_schema returns schema_guide.md; each tool's description
// covers that tool; and a file to send that whatskept cannot find gets
// upload.md.
//
//go:embed instructions.md
var instructions string

//go:embed schema_guide.md
var schemaGuide string

const (
	queryTimeout  = 15 * time.Second
	defaultRowCap = 200
	maxRowCap     = 500
	cellByteCap   = 4_000
	resultByteCap = 256 * 1024
	defaultHits   = 25
	maxHits       = 100
)

type server struct {
	// dbPath is re-checked on every open so the file may be replaced
	// by a re-import while the server runs.
	dbPath string
	// oauth signs upload addresses; nil over stdio, which has none.
	oauth *oauth
}

// Serve runs the MCP server over streamable HTTP on addr until ctx is
// cancelled. dbPath is the workspace's ChatStorage.sqlite; it may be
// absent (tools report "run whatskept import first"). The token is
// required — the endpoint is /mcp and every request must carry it as
// `Authorization: Bearer <token>`, or an access token from the OAuth
// flow that token approves. One mode, dev and production alike.
func Serve(ctx context.Context, dbPath, addr, token string) error {
	if token == "" {
		return errors.New("set " + TokenEnv + " — every request to the MCP endpoint must carry it as a bearer token")
	}
	if len(token) < minTokenLen {
		return fmt.Errorf("%s is too short — use at least %d characters, e.g. `openssl rand -hex 16`", TokenEnv, minTokenLen)
	}
	// Startup probe: report state but serve regardless — the workspace
	// may simply not be imported yet.
	dbState := dbPath
	s := &server{dbPath: dbPath}
	if db, err := s.openDB(); err != nil {
		dbState = fmt.Sprintf("NOT available (%v) — serving anyway", err)
	} else {
		db.Close()
	}

	httpServer := &http.Server{
		Addr:    addr,
		Handler: newHandler(dbPath, token, time.Now),
		// No WriteTimeout: streamable HTTP holds SSE streams open.
		ReadHeaderTimeout: 10 * time.Second,
	}

	go watchReleases(ctx)
	go live.SweepUploads(ctx, filepath.Dir(dbPath))
	errCh := make(chan error, 1)
	go func() { errCh <- httpServer.ListenAndServe() }()
	// The token is never printed — logs are not a place for secrets.
	fmt.Printf("MCP endpoint:  http://%s/mcp (send header `Authorization: Bearer $%s`, or connect with OAuth and approve with it)\n", addr, TokenEnv)
	fmt.Printf("Database:      %s\n", dbState)
	fmt.Printf("Version:       %s\n", Version)

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

// ServeStdio runs the same MCP server over stdin/stdout until the
// client disconnects or ctx is cancelled — for clients that launch the
// server themselves. No listener, so no token: only the parent process
// can talk to it. stdout carries the protocol, so the startup notes go
// to stderr.
func ServeStdio(ctx context.Context, dbPath string) error {
	dbState := dbPath
	if db, err := (&server{dbPath: dbPath}).openDB(); err != nil {
		dbState = fmt.Sprintf("NOT available (%v) — serving anyway", err)
	} else {
		db.Close()
	}
	fmt.Fprintln(os.Stderr, "MCP over stdio")
	fmt.Fprintf(os.Stderr, "Database:      %s\n", dbState)
	fmt.Fprintf(os.Stderr, "Version:       %s\n", Version)
	go watchReleases(ctx)
	go live.SweepUploads(ctx, filepath.Dir(dbPath))
	return newMCPServer(dbPath, nil).Run(ctx, &mcp.StdioTransport{})
}

// TokenEnv is where Serve's callers read the auth token from.
const TokenEnv = "WHATSKEPT_MCP_TOKEN"

// minTokenLen is the shortest token Serve accepts — 32 hex characters
// is 128 bits.
const minTokenLen = 32

// newHandler routes the MCP endpoint at /mcp behind the bearer token
// or an OAuth access token (oauth.go) — the Authorization header is the
// sole credential, so the URL itself is not a secret.
func newHandler(dbPath, token string, now func() time.Time) http.Handler {
	o := newOAuth(token, now)
	mcpServer := newMCPServer(dbPath, o)
	// The SDK's DNS-rebinding protection 403s requests that arrive on a
	// localhost address with a non-localhost Host header — which is
	// exactly how every tunnel (cloudflared, ssh -R) delivers traffic.
	// The token is the gate, so lift it.
	//
	// Stateless: every tool call stands alone (the database is opened per
	// call), and the SDK serves protocol 2026-07-28 — which ChatGPT
	// requires — only on stateless servers. Older clients still connect.
	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return mcpServer },
		&mcp.StreamableHTTPOptions{DisableLocalhostProtection: true, Stateless: true},
	)
	return o.routes(handler, filepath.Dir(dbPath))
}

// newMCPServer builds the server with its tools registered —
// split from Serve so tests can run it over an in-memory transport. o
// is nil when there is no HTTP to upload over.
func newMCPServer(dbPath string, o *oauth) *mcp.Server {
	s := &server{dbPath: dbPath, oauth: o}

	mcpServer := mcp.NewServer(
		&mcp.Implementation{Name: "whatskept", Title: "WhatsKept", Version: Version},
		&mcp.ServerOptions{Instructions: versionedInstructions()},
	)
	mcpServer.AddReceivingMiddleware(s.versionMiddleware)
	addTool(mcpServer, &mcp.Tool{
		Name: "get_schema",
		Description: "Return the database schema: every CREATE TABLE / CREATE VIEW / " +
			"CREATE VIRTUAL TABLE statement, and a guide to querying it. Call this once before writing SQL — the " +
			"views (v_messages, v_chats, v_lists, messages_fts, ...) are the intended query surface.",
	}, s.getSchema)
	addTool(mcpServer, &mcp.Tool{
		Name: "query",
		Description: "Run a read-only SQL statement against the WhatsApp workspace database " +
			"and return rows as JSON. Call get_schema first: its guide explains the views and their pitfalls. " +
			"Timestamps are UTC; `text` is NULL for media, whose text is in side tables. Writes are blocked. Always " +
			"aggregate or LIMIT; results are capped at " + fmt.Sprint(maxRowCap) + " rows.",
	}, s.query)
	addTool(mcpServer, &mcp.Tool{
		Name: "search",
		Description: "Full-text search across ALL surfaces — typed messages, image OCR and " +
			"descriptions, voice-note transcripts, document filenames and PDF body text. " +
			"FTS5 syntax: \"exact phrase\", AND, OR, NOT, NEAR/3, prefix*. Use this first " +
			"for any 'did anyone mention X' question; fall back to query for joins and aggregates.",
	}, s.search)
	addTool(mcpServer, &mcp.Tool{
		Name: "send",
		Description: "Send a WhatsApp text, image, video, GIF, document or voice note from the user's own account, or forward a message. " +
			"Irreversible and seen by real people: send only what the user explicitly asked for, to the chat they " +
			"named; ask if the wording or recipient is ambiguous. `to` is a phone number in international format " +
			"or a chat JID (v_chats.jid — the only way to address a group). Give exactly one of: `text`, optionally " +
			"with `reply_to` (the message must be in that chat and not deleted) and `mentions` (WhatsApp shows each " +
			"name where the text has @<number>, and notifies them); `media_file` — a JPEG or PNG image or an MP4 " +
			"video, shown in the chat as such, with `text` as its caption and the same options (place and device " +
			"metadata is removed); `document_file` — any file, shown as a document to download, with the same options " +
			"(sent exactly as it is, metadata included); `forward`, alone — text, link, image, video, " +
			"GIF, sticker, voice note or document, from any chat, only when the user named both the message and the " +
			"destination (an expired attachment takes a few seconds more); or `voice_file`, optionally with `reply_to` — " +
			"played in the chat like a note recorded in the app, and sent as it is, so convert other audio first. " +
			"The sent message is in the history at once. A `warning` means it was sent but not stored: do not " +
			"resend. If a call ends without an answer, the message may still go out: query the chat before " +
			"sending it again. Needs `whatskept live` running.",
	}, s.send)
	addTool(mcpServer, &mcp.Tool{
		Name: "archive",
		Description: "Archive a WhatsApp chat in the user's own account, or with `undo` unarchive it — " +
			"on their phone and every linked device. `chat` is a phone number in international format " +
			"or a chat JID (v_chats.jid — the only way to address a group); it must be a chat in " +
			"v_chats. Seen by nobody else and reversible, but it changes the user's chat list: archive " +
			"only the chats the user asked for. v_chats.archived reflects the change at once. A `warning` means it " +
			"was made but not stored: do not repeat it. Needs `whatskept live` running.",
	}, s.archive)
	addTool(mcpServer, &mcp.Tool{
		Name: "read",
		Description: "Mark a WhatsApp chat as read in the user's own account, or with `undo` as unread — " +
			"clears (or sets) the unread badge on their phone and every linked device. No read receipts " +
			"are sent: senders see no blue ticks. `chat` is a phone number in international format or a " +
			"chat JID (v_chats.jid — the only way to address a group); it must be a chat in v_chats. " +
			"v_chats.unread reflects the change at once. " +
			"Mark only the chats the user asked for. A `warning` means it was made but not stored: do not repeat it. Needs `whatskept live` running.",
	}, s.read)
	addTool(mcpServer, &mcp.Tool{
		Name: "list",
		Description: "Change the user's chat lists — the filters at the top of their WhatsApp chat list — " +
			"on their phone and every linked device. `op` is create (`name`), rename (`list`, `name`), " +
			"delete (`list`), add or remove (`list`, `chat`). `list` is a v_lists.id or name; only the " +
			"user's own lists (v_lists.kind = 'custom') can be changed, not WhatsApp's built-in filters. " +
			"`chat` is a phone number in international format or a chat JID; it must be a chat in v_chats. " +
			"v_lists and v_list_chats reflect the change at once. Seen by nobody else, but it changes " +
			"the user's lists: change only what the user asked for. Deleting a list leaves its chats untouched; " +
			"confirm before deleting one that has chats. A `warning` means the change was made but not stored: do not repeat it. Needs `whatskept live` running.",
	}, s.list)
	addTool(mcpServer, &mcp.Tool{
		Name: "check_credit",
		Description: "Get the user's current OpenRouter balance, which pays for making photos, videos, voice notes " +
			"and PDFs searchable. Use it whenever they ask about their balance or say they've added credit; anything " +
			"waiting for credit is then tried again within seconds. If it fails, explain why in plain everyday words. Needs `whatskept live` running.",
	}, s.checkCredit)

	return mcpServer
}

// openDB opens the database read-only for a single tool call. The
// caller must Close it.
func (s *server) openDB() (*sql.DB, error) {
	if info, err := os.Stat(s.dbPath); err != nil {
		return nil, errors.New("the workspace has no database yet — run `whatskept import <ios-backup-path>` first")
	} else if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory, not a database", s.dbPath)
	}
	dsn := "file:" + s.dbPath + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	return db, nil
}

// existingTables reports which of the named tables/views exist, so
// search can adapt to a workspace whose enrichment hasn't run yet.
// Checked per call: a re-import or enrichment run may add tables and
// the server should pick that up without a restart.
func existingTables(ctx context.Context, db *sql.DB, names []string) (map[string]bool, error) {
	placeholders := strings.TrimRight(strings.Repeat("?,", len(names)), ",")
	args := make([]any, len(names))
	for i, n := range names {
		args[i] = n
	}
	rows, err := db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type IN ('table','view') AND name IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

// --- get_schema ---------------------------------------------------------

type schemaOut struct {
	Guide  string `json:"guide" jsonschema:"how to query this database: views, media text, pitfalls — read it before writing SQL"`
	Schema string `json:"schema" jsonschema:"the full DDL: CREATE TABLE / VIEW / VIRTUAL TABLE statements, semicolon-separated"`
}

func (s *server) getSchema(ctx context.Context, _ *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, schemaOut, error) {
	db, err := s.openDB()
	if err != nil {
		return nil, schemaOut{}, err
	}
	defer db.Close()

	rows, err := db.QueryContext(ctx,
		`SELECT sql FROM sqlite_master WHERE sql IS NOT NULL
		 ORDER BY CASE type WHEN 'table' THEN 0 WHEN 'view' THEN 1 ELSE 2 END, name`)
	if err != nil {
		return nil, schemaOut{}, err
	}
	defer rows.Close()

	var b strings.Builder
	for rows.Next() {
		var ddl string
		if err := rows.Scan(&ddl); err != nil {
			return nil, schemaOut{}, err
		}
		b.WriteString(ddl)
		b.WriteString(";\n\n")
	}
	return nil, schemaOut{Guide: schemaGuide, Schema: b.String()}, rows.Err()
}

// --- query --------------------------------------------------------------

type queryIn struct {
	SQL   string `json:"sql" jsonschema:"a single read-only SQL statement (SELECT / WITH); always aggregate or LIMIT"`
	Limit int    `json:"limit,omitempty" jsonschema:"maximum rows to return, default 200, max 500"`
}

type queryOut struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated,omitempty" jsonschema:"true when the row or byte cap cut the result short — narrow the query"`
}

func (s *server) query(ctx context.Context, _ *mcp.CallToolRequest, in queryIn) (*mcp.CallToolResult, queryOut, error) {
	db, err := s.openDB()
	if err != nil {
		return nil, queryOut{}, err
	}
	defer db.Close()

	limit := in.Limit
	if limit <= 0 {
		limit = defaultRowCap
	}
	if limit > maxRowCap {
		limit = maxRowCap
	}

	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	rows, err := db.QueryContext(ctx, in.SQL)
	if err != nil {
		return nil, queryOut{}, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, queryOut{}, err
	}

	out := queryOut{Columns: cols, Rows: [][]any{}}
	scan := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range scan {
		ptrs[i] = &scan[i]
	}
	sizeBudget := resultByteCap
	for rows.Next() {
		if len(out.Rows) >= limit {
			out.Truncated = true
			break
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, queryOut{}, err
		}
		row := make([]any, len(cols))
		for i, v := range scan {
			cell, n := normalizeCell(v)
			row[i] = cell
			sizeBudget -= n
		}
		out.Rows = append(out.Rows, row)
		if sizeBudget <= 0 {
			out.Truncated = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, queryOut{}, err
	}
	return nil, out, nil
}

// normalizeCell makes a driver value JSON-friendly and returns an
// approximate encoded size for the result byte cap. Long text cells are
// clipped so one verbatim OCR blob can't eat the whole budget.
func normalizeCell(v any) (any, int) {
	switch t := v.(type) {
	case nil:
		return nil, 4
	case []byte:
		return clipString(string(t))
	case string:
		return clipString(t)
	case time.Time:
		s := t.UTC().Format(time.RFC3339)
		return s, len(s)
	default:
		return t, 20
	}
}

func clipString(s string) (string, int) {
	if len(s) > cellByteCap {
		return s[:cellByteCap] + "…[clipped]", cellByteCap
	}
	return s, len(s)
}

// --- send ---------------------------------------------------------------

type sendIn struct {
	To   string `json:"to" jsonschema:"phone number in international format (+971501234567) or a chat JID from v_chats.jid"`
	Text string `json:"text,omitempty" jsonschema:"the message text; omit when forwarding"`
	// ReplyTo quotes an earlier message, the way a reply does in the app.
	ReplyTo string `json:"reply_to,omitempty" jsonschema:"optional: v_messages.stanza_id of a message in the same chat to reply to (quote)"`
	// Mentions @-mention people; each must appear in Text as @<number>.
	Mentions []string `json:"mentions,omitempty" jsonschema:"optional: people to @-mention — v_messages.sender_jid values exactly as stored (often …@lid), or phone numbers; in a group, members only; the text must contain @<number> (the JID's part before the @) for each"`
	// Forward sends an existing message on, marked forwarded.
	Forward string `json:"forward,omitempty" jsonschema:"optional: v_messages.stanza_id of a message (any chat) to forward to 'to' — instead of text"`
	// VoiceFile sends audio, from a file or an https URL, as a voice note.
	VoiceFile string `json:"voice_file,omitempty" jsonschema:"optional: an Ogg Opus file (mono, at most 16 MiB; other formats are refused) to send as a voice note — instead of text: its absolute path on the machine running whatskept, or a public https URL that downloads it directly. If whatskept runs on another machine, pass your local path anyway: the error gives a command that uploads it"`
	// MediaFile sends an image or video, Text being its caption.
	MediaFile   string `json:"media_file,omitempty" jsonschema:"optional: an image (JPEG or PNG, at most 16 MiB) or video (MP4: H.264 8-bit 4:2:0 + AAC, at most 90 MiB) to send, with text as its caption; other formats are refused. Its absolute path on the machine running whatskept, or a public https URL that downloads it directly. If whatskept runs on another machine, pass your local path anyway: the error gives a command that uploads it"`
	GIF         bool   `json:"gif,omitempty" jsonschema:"optional, with media_file: play the MP4 as a looping GIF. It must have no audio track and be at most 16 MiB; convert a .gif file to such an MP4 first"`
	PreviewFile string `json:"preview_file,omitempty" jsonschema:"optional, with a video media_file: a JPEG or PNG frame of it, given as above, shown in the chat until the video is downloaded. Recommended: without it the preview is blank"`
	// DocumentFile sends any file as a document, Text being its caption.
	DocumentFile string `json:"document_file,omitempty" jsonschema:"optional: a file of any type, at most 90 MiB, to send as a document, with text as its caption. For images and videos prefer media_file unless the user wants the file itself. Given as media_file is: an absolute path, or a public https URL that downloads it directly; if whatskept runs on another machine, pass your local path anyway"`
	FileName     string `json:"file_name,omitempty" jsonschema:"optional, with document_file: the filename the recipient sees, with its extension. Default: the one in the path or URL"`
}

// send hands the message to the live process of the workspace the
// database sits in; live owns the WhatsApp connection.
func (s *server) send(ctx context.Context, req *mcp.CallToolRequest, in sendIn) (*mcp.CallToolResult, live.Sent, error) {
	root := filepath.Dir(s.dbPath)
	if in.MediaFile == "" && (in.GIF || in.PreviewFile != "") {
		return nil, live.Sent{}, errors.New("gif and preview_file go with media_file")
	}
	if in.DocumentFile == "" && in.FileName != "" {
		return nil, live.Sent{}, errors.New("file_name goes with document_file")
	}
	if in.DocumentFile != "" {
		if in.Forward != "" || in.MediaFile != "" || in.VoiceFile != "" {
			return nil, live.Sent{}, errors.New("send one file, or forward a message — give only one of document_file, media_file, voice_file and forward")
		}
		d := live.Document{Name: in.FileName, Caption: in.Text, ReplyTo: in.ReplyTo, Mentions: in.Mentions}
		src := in.DocumentFile
		if ref, name, ok := strings.Cut(src, "/"); ok && strings.HasPrefix(ref, uploadPrefix) {
			src = ref
			if d.Name == "" {
				d.Name = name
			}
		}
		file, done, err := s.takeFile(ctx, req, "document_file", src, func(ctx context.Context, root, src string) (up string, err error) {
			up, d.Name, err = live.TakeDocument(ctx, root, src, d.Name)
			return up, err
		})
		if err != nil {
			return nil, live.Sent{}, err
		}
		defer done()
		d.File = file
		sent, err := live.SendDocument(ctx, root, in.To, d)
		return nil, sent, err
	}
	if in.VoiceFile != "" {
		if in.Text != "" || in.Forward != "" || in.MediaFile != "" || len(in.Mentions) > 0 {
			return nil, live.Sent{}, errors.New("a voice note goes alone — leave text, media_file, forward and mentions empty (reply_to is fine)")
		}
		audio, done, err := s.takeFile(ctx, req, "voice_file", in.VoiceFile, live.TakeVoice)
		if err != nil {
			return nil, live.Sent{}, err
		}
		defer done()
		sent, err := live.SendVoice(ctx, root, in.To, audio, in.ReplyTo)
		return nil, sent, err
	}
	if in.MediaFile != "" {
		if in.Forward != "" {
			return nil, live.Sent{}, errors.New("send a file or forward a message, not both")
		}
		m := live.Media{GIF: in.GIF, Caption: in.Text, ReplyTo: in.ReplyTo, Mentions: in.Mentions}
		file, done, err := s.takeFile(ctx, req, "media_file", in.MediaFile, live.TakeMedia)
		if err != nil {
			return nil, live.Sent{}, err
		}
		defer done()
		m.File = file
		if in.PreviewFile != "" {
			preview, done, err := s.takeFile(ctx, req, "preview_file", in.PreviewFile, live.TakeMedia)
			if err != nil {
				return nil, live.Sent{}, err
			}
			defer done()
			m.Preview = preview
		}
		sent, err := live.SendMedia(ctx, root, in.To, m)
		return nil, sent, err
	}
	if in.Forward == "" {
		sent, err := live.Send(ctx, root, in.To, in.Text, in.ReplyTo, in.Mentions...)
		return nil, sent, err
	}
	if in.Text != "" || in.ReplyTo != "" || len(in.Mentions) > 0 {
		return nil, live.Sent{}, errors.New("a forward sends the original as it is — leave text, reply_to and mentions empty")
	}
	sent, err := live.Forward(ctx, root, in.To, in.Forward)
	return nil, sent, err
}

// takeFile takes in a file argument and returns its name among the
// uploads. One that isn't here is likely on the agent's own machine, so
// the error says how to get it across. done drops the copy made here; a
// file the agent uploaded stays for a retry until live has sent it.
func (s *server) takeFile(ctx context.Context, req *mcp.CallToolRequest, arg, src string,
	take func(ctx context.Context, root, src string) (string, error)) (name string, done func(), err error) {
	if id, ok := strings.CutPrefix(src, uploadPrefix); ok {
		return id, func() {}, nil
	}
	if !live.IsURL(src) && !filepath.IsAbs(src) {
		return "", nil, fmt.Errorf("%s must be an absolute path, an https URL or an upload. %s", arg, s.uploadHelp(req, arg, src))
	}
	root := filepath.Dir(s.dbPath)
	name, err = take(ctx, root, src)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, fmt.Errorf("%w. %s", err, s.uploadHelp(req, arg, src))
	}
	return name, func() { live.Drop(root, name) }, err
}

// --- archive ------------------------------------------------------------

type archiveIn struct {
	Chat string `json:"chat" jsonschema:"phone number in international format (+971501234567) or a chat JID from v_chats.jid"`
	Undo bool   `json:"undo,omitempty" jsonschema:"optional: true unarchives the chat instead"`
}

// archive hands the change to the live process of the workspace the
// database sits in; live owns the WhatsApp connection.
func (s *server) archive(ctx context.Context, _ *mcp.CallToolRequest, in archiveIn) (*mcp.CallToolResult, live.Archived, error) {
	got, err := live.Archive(ctx, filepath.Dir(s.dbPath), in.Chat, !in.Undo)
	return nil, got, err
}

// --- read ---------------------------------------------------------------

type readIn struct {
	Chat string `json:"chat" jsonschema:"phone number in international format (+971501234567) or a chat JID from v_chats.jid"`
	Undo bool   `json:"undo,omitempty" jsonschema:"optional: true marks the chat unread instead"`
}

// read hands the change to the live process of the workspace the
// database sits in; live owns the WhatsApp connection.
func (s *server) read(ctx context.Context, _ *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, live.MarkedRead, error) {
	got, err := live.MarkRead(ctx, filepath.Dir(s.dbPath), in.Chat, !in.Undo)
	return nil, got, err
}

// --- list ---------------------------------------------------------------

type listIn struct {
	Op   string `json:"op" jsonschema:"create, rename, delete, add or remove"`
	List string `json:"list,omitempty" jsonschema:"the list to change: its v_lists.id or name (not for create)"`
	Name string `json:"name,omitempty" jsonschema:"create and rename: the list's (new) name"`
	Chat string `json:"chat,omitempty" jsonschema:"add and remove: phone number in international format (+971501234567) or a chat JID from v_chats.jid"`
}

// list hands the change to the live process of the workspace the
// database sits in; live owns the WhatsApp connection.
func (s *server) list(ctx context.Context, _ *mcp.CallToolRequest, in listIn) (*mcp.CallToolResult, live.ListChange, error) {
	got, err := live.ManageList(ctx, filepath.Dir(s.dbPath), in.Op, in.List, in.Name, in.Chat)
	return nil, got, err
}

// --- search -------------------------------------------------------------

type searchIn struct {
	Query string `json:"query" jsonschema:"FTS5 match expression, e.g. 'kitchen AND budget', '\"exact phrase\"', 'pizz*'"`
	Limit int    `json:"limit,omitempty" jsonschema:"maximum hits, default 25, max 100"`
}

type searchHit struct {
	Rowid   int64  `json:"rowid"`
	Ts      string `json:"ts"`
	Chat    string `json:"chat"`
	Sender  string `json:"sender"`
	Type    string `json:"type" jsonschema:"message type: text, image, audio, document, link, ..."`
	Text    string `json:"text" jsonschema:"the matched surface: typed text, image description/OCR, voice transcript, document text, or filename"`
	Snippet string `json:"snippet" jsonschema:"FTS snippet with [[ ]] around matched terms"`

	Reactions string `json:"reactions,omitempty" jsonschema:"emoji reactions to this message, space-separated; v_reactions says who"`
}

type searchOut struct {
	Hits []searchHit `json:"hits"`
}

func (s *server) search(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, searchOut, error) {
	db, err := s.openDB()
	if err != nil {
		return nil, searchOut{}, err
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	has, err := existingTables(ctx, db, []string{
		"messages_fts", "v_messages", "wa_image_text", "wa_voice_text", "wa_document", "wa_document_text", "wa_reaction",
	})
	if err != nil {
		return nil, searchOut{}, err
	}
	if !has["v_messages"] || !has["messages_fts"] {
		return nil, searchOut{}, errors.New("this database has no v_messages/messages_fts — re-run `whatskept import`")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultHits
	}
	if limit > maxHits {
		limit = maxHits
	}

	// The COALESCE chain surfaces whichever text layer produced the FTS
	// hit; the optional enrichment joins are included only when the
	// tables exist (SQLite errors on a missing table, it does not null it).
	sel := []string{"NULLIF(m.text, '')"}
	joins := []string{}
	if has["wa_image_text"] && has["wa_voice_text"] {
		// A video has both; one alone would hide the other.
		sel = append(sel, "NULLIF(t.description, '') || char(10) || NULLIF(v.transcript, '')")
	}
	if has["wa_image_text"] {
		sel = append(sel, "NULLIF(t.description, '')", "NULLIF(t.ocr_text, '')")
		joins = append(joins, "LEFT JOIN wa_image_text t ON t.rowid = m.rowid")
	}
	if has["wa_voice_text"] {
		sel = append(sel, "NULLIF(v.transcript, '')")
		joins = append(joins, "LEFT JOIN wa_voice_text v ON v.rowid = m.rowid")
	}
	if has["wa_document_text"] {
		sel = append(sel, "NULLIF(dt.text, '')")
		joins = append(joins, "LEFT JOIN wa_document_text dt ON dt.rowid = m.rowid")
	}
	if has["wa_document"] {
		sel = append(sel, "d.filename")
		joins = append(joins, "LEFT JOIN wa_document d ON d.rowid = m.rowid")
	}
	sel = append(sel, "m.link_title", "''")

	// A database no live or import has touched since reactions landed
	// has no table yet.
	reactions := "NULL"
	if has["wa_reaction"] {
		reactions = "(SELECT group_concat(r.emoji, ' ') FROM wa_reaction r WHERE r.target_stanza = m.stanza_id)"
	}

	q := fmt.Sprintf(`
		SELECT m.rowid, m.ts, m.chat_title, m.sender_name, m.message_type_name,
		       COALESCE(%s) AS hit_text,
		       snippet(messages_fts, 0, '[[', ']]', '…', 12) AS hit_snippet,
		       %s AS reactions
		FROM   messages_fts f
		JOIN   v_messages m ON m.rowid = f.rowid
		%s
		WHERE  messages_fts MATCH ?
		ORDER  BY m.ts DESC
		LIMIT  ?`, strings.Join(sel, ",\n"), reactions, strings.Join(joins, "\n"))

	rows, err := db.QueryContext(ctx, q, in.Query, limit)
	if err != nil {
		return nil, searchOut{}, err
	}
	defer rows.Close()

	out := searchOut{Hits: []searchHit{}}
	for rows.Next() {
		var h searchHit
		var ts, chat, sender, typ, text, snip, react sql.NullString
		if err := rows.Scan(&h.Rowid, &ts, &chat, &sender, &typ, &text, &snip, &react); err != nil {
			return nil, searchOut{}, err
		}
		h.Ts, h.Chat, h.Sender, h.Type = ts.String, chat.String, sender.String, typ.String
		h.Text, _ = clipString(text.String)
		h.Snippet = snip.String
		h.Reactions = react.String
		out.Hits = append(out.Hits, h)
	}
	return nil, out, rows.Err()
}
