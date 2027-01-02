# whatskept

One lean Go repo, one binary, consolidating whatskept, whatskept-mcp and
whatskept-live. No GUI. No backup/restore features. No deployment concerns.

## Shape

Everything lives in a workspace — a directory marked by a `.whatskept/`
directory, created with `whatskept init [dir]`. Every command works
inside one, except `mcp`, which addresses the database file explicitly.
`.whatskept/` contains `settings.json` — portable configuration,
including the device/account binding — and, once `live` has linked,
`session.db` (the companion-device session), plus `live.json` while
`live` runs, `openrouter_credit.json` once it has run with an OpenRouter
key, and `uploads/`, where a file being sent waits: a private copy,
dropped after the send and swept after 10 minutes regardless.
All other state (the shared SQLite database, etc.) sits at the
workspace root. Secrets come from `.env` or the environment, never from
settings:

- `whatskept import <ios-backup-path>` — seed history from an iOS backup,
  enrich everything, resumable. First import binds the workspace to that
  device and WhatsApp account; a different device's or account's backup is
  refused thereafter.
- `whatskept live` — capture new messages as they arrive, enriched through
  the same pipeline. One the database can't take is retried, named in
  the log, and left unconfirmed so WhatsApp delivers it again.
  With an OpenRouter key it checks the balance at start and hourly. An
  error no file gets past stops enrichment, not capture; it tries one
  again every 5 minutes and resumes by itself. Both are kept in
  `.whatskept/openrouter_credit.json`.
- `whatskept send <chat> <text> [--reply-to <stanza-id>] [--mention <phone|jid>]…` — send a text
  through the running `live`, which owns the connection and records the
  message; `--reply-to` quotes an earlier message in that chat;
  each `--mention` @-mentions a person, whose `@<number>` the text must carry;
  in a group the person must be a member and is mentioned the way the
  group addresses them (by LID in a LID group).
  `whatskept send <chat> --voice <audio-file|https-url> [--reply-to <stanza-id>]`
  sends mono Ogg Opus audio as a voice note (PTT), exactly as given —
  a URL is downloaded first, from public addresses only;
  preparing the audio is the caller's job, anything else is refused —
  and queues it for transcription like a received one.
  `whatskept send <chat> --media <file|https-url> [--caption <text>] [--gif] [--preview <image>]`
  (plus `--reply-to` and `--mention`) sends a JPEG or PNG image or an
  H.264 MP4, the same way: not converted (only a JPEG relying on EXIF
  to be upright is turned), anything else refused. Videos may be up to
  90 MiB, everything else 16 MiB; one too long or big to enrich is
  recorded without its file.
  Place and device metadata is stripped first; `--gif` plays a silent
  MP4 as a GIF, which is what WhatsApp's GIFs are; `--preview` is the
  still shown before a video is downloaded.
  `whatskept send <chat> --document <file|https-url> [--name <filename>] [--caption <text>]`
  (plus `--reply-to` and `--mention`) sends any file up to 90 MiB as a
  document, byte for byte, metadata included, under the filename given
  or its own; a URL that gives a web page is refused unless it is named
  `.html`. Only a PDF's text is enriched: any other document, sent or
  received, is recorded without its file.
  `whatskept send <chat> --forward <stanza-id>` forwards a message from
  any chat instead — attachments by their stored download details, the
  phone re-uploading any the CDN has dropped. The hand-off is a
  loopback endpoint advertised in `.whatskept/live.json` while live runs.
- `whatskept archive <chat> [--undo]` — archive (or unarchive) a chat
  through the running `live`, the same hand-off; `live` also records
  archiving done on the phone.
- `whatskept read <chat> [--undo]` — mark a chat read (or unread) on the
  user's own devices through the running `live`, the same hand-off; no
  read receipts are sent. `live` also records reading done on the
  user's devices, so `v_chats.unread` holds each chat's unread count.
- `whatskept list create|rename|delete|add|remove …` — change the user's
  own chat lists (the filters atop the chat list) through the running
  `live`, the same hand-off, written the way the phone writes them.
  `live` keeps a replica of every list in `v_lists` / `v_list_chats`,
  rebuilt from WhatsApp at each connect and following changes after.
- `whatskept mcp --database <file>` — the only query surface; serves the
  unified DB over HTTP at `/mcp`, behind a bearer token (or over stdio with
  `--stdio`, for clients that launch it). Read-only, plus `send`,
  `archive`, `read` and `list` tools that hand off to the live running
  beside the database. To send a file from another machine, `send`
  answers a path it can't find with a one-time address
  (`/mcp/upload/<ticket>`, signed, 10 minutes, one file, checked on
  arrival); the agent PUTs the file there and names it `upload:<id>`
  (`upload:<id>/<filename>` for a document).
  `check_credit` has live fetch the OpenRouter balance now, and retry at
  once if enrichment has stopped. While live
  runs, results carry a notice when the balance is under $1 or
  enrichment has stopped, with what waits. What the agent reads never
  says "enrichment": it means nothing to users.
  Every tool result ends with the serving version, plus a notice for
  the agent to pass on when the call came from an older tool list
  (each tool carries a required `tools_version` argument naming the
  release) or when GitHub lists a newer release (checked at start and
  hourly; release builds only).

Enrichment (image descriptions/OCR, voice transcripts, PDF text) runs via
OpenRouter on both import and live paths. Media, PDFs and voice files are
deleted once enriched — the text in the DB is the record.

whatsmeow is vendored in `third_party/whatsmeow` (wired in by `replace`
in `go.mod`) with two patches: an app-state write first removes the
record's copy under an older key, as the phone does; and app-state sync
tolerates a hash that cannot add up — the phone folds in records it
never uploads — as long as every record and patch verifies on its own,
like WhatsApp's own linked devices (patches: upstream #1319; snapshots:
ours). Re-apply both when bumping whatsmeow; `TestArchiveAfterKeyRotation`
and `TestToleratesUncountedRecords` fail without them.

## Philosophy

- **Less is more.** Minimal code, minimal commands, minimal README.
- **Small increments.** Build one small, agreed slice at a time; after every
  change, run `go test ./...` and `go build` so the tests and the binary at
  the repo root always reflect the current code.
- **No implementation without explicit approval.** A question, a design
  discussion, or an invitation to suggest options is never a green light to
  write code. Answer, propose, and wait for an explicit go-ahead.
- **Agent-first.** The CLI is operated by AI agents: non-interactive, clear
  parseable logs, honest exit codes, resumable. No interactive prompts.
- **Always on main.** All work happens directly on `main` — no branches,
  no PRs. Releases are cut manually from the Actions tab. Never commit
  or push without the user asking for it.
- **One DB, one truth.** Import seeds it, live appends to it, mcp reads it.
  Several processes write it at once: every write goes through
  `internal/chatdb`, which waits for the others, and is one transaction.
- **Tested for real.** `whatsapp-tester` (in-repo dev tool at
  `cmd/whatsapp-tester`, paired to a second WhatsApp number, never released)
  drives end-to-end tests against the real account — no asking a human to
  send messages.

## Testing pattern

Every feature is covered the same way, all under one `go test ./...`:

- **Function tests** — call the Go functions directly against temp dirs.
- **Binary tests** — build the real binary once (in `TestMain`), run it as
  a subprocess, assert exit codes, output wording, and disk state.
- **Fake the external world** — features that depend on it get fakes:
  fixture backups in `testdata/`, a local `httptest` stand-in for the
  enrichment API. No test needs a phone, a key, or the network.
- **Real e2e is gated** — the suite in `e2e-test/` sits behind the `e2e`
  build tag and runs only on explicit request:
  `go test -tags e2e ./e2e-test -workspace <dir>`. It needs the tester's
  paired session (`e2e-test/session.db`, gitignored) and `whatskept live`
  running in that workspace; the destination number is derived from the
  workspace binding — e2e traffic is strictly between the tester number
  and the workspace account, in chats the suite creates. Plain
  `go test ./...` never touches it and stays green on any machine.
