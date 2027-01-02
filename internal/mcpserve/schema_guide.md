# Querying this database

The DDL in `schema` is the truth; trust it over anything written here.

## Key views (prefer them over raw Z* tables)

- `v_chats` — one row per chat: `chat_id`, `jid`, `title`, `kind`
  ('dm'/'group'), `message_count`, `last_message_at`, `archived`,
  `unread` (see below).
- `v_messages` — flattened messages: `rowid`, `chat_id`, `chat_title`,
  `ts` (UTC ISO, **already epoch-converted**), `is_from_me`,
  `sender_name`, `sender_jid`, `message_type_name`, `text`,
  `reply_to_id`, `link_url`, `link_title`.
- `v_reactions` — one row per person per message: `emoji`, `ts`,
  `is_from_me`, `sender_name`, `sender_jid`, and the message reacted to:
  `rowid`, `stanza_id`, `chat_id`, `chat_title`, `message_ts`,
  `message_sender`, `message_type_name`, `message_text`. `rowid` and the
  message columns are NULL when the message isn't stored.
- `v_lists` — the user's chat lists (the filters atop their chat list):
  `id`, `name`, `kind` ('custom' for the user's own; 'favorites',
  'unread', 'groups', 'community' for WhatsApp's built-ins), `shown`,
  `position` (0 first), `chats`. Unread and Groups are rules and hold no
  chats.
- `v_list_chats` — one row per chat in a list: `list_id`, `list`,
  `chat_id` (joins `v_chats`; NULL for a chat with no history here),
  `jid`, `title`. Both follow changes made on the phone while live runs.
- `messages_fts` — FTS5; `rowid` joins to `v_messages.rowid`.
  Diacritics folded. Syntax: `"exact phrase"`, `AND`, `OR`, `NOT`,
  `NEAR/3`, prefix `pizz*`.
- Side tables by `rowid` (present once populated): `wa_document(filename,
  ext, file_size)` (always), `wa_contact(jid, display_name)`,
  `wa_image_text(description, ocr_text)`, `wa_voice_text(transcript,
  duration_sec)`, `wa_document_text(text)`.

The views handle Cocoa-epoch conversion, SAVED→PUSH→JID sender
resolution, and the LID↔phone bridge for you.

## Media text

For media `v_messages.text` is NULL; `search` already folds the matching
side-table text into its `text` field. In your own SQL, LEFT JOIN the
side tables — only the ones the schema shows (SQLite errors on missing
tables) — or match `messages_fts`, which indexes every text surface.

**A NULL `text` says nothing about what is in a sticker, GIF or
video.** Whenever a media row is part of the
answer — including "what's the latest thing posted" — LEFT JOIN
`wa_image_text` and `wa_voice_text` before describing it:

- Sticker or GIF: `wa_image_text` (`description`, `ocr_text`).
- Video: `wa_image_text` (`description`, on-screen `ocr_text`) **and**
  `wa_voice_text` (`transcript`, the speech). Read both.

Coverage is partial. Only say a message's content is unknown after
checking both tables, and then say why:

- Videos are turned into text when live captures them, up to 15 MB and 2
  minutes. Longer ones and those from the backup have no text, only a
  caption if there is one.
- Stickers and GIFs from the backup have text only once they have been
  processed after an import.
- An animated sticker is described from its first frame.

## Unread chats

`v_chats.unread` is the chat's unread count; 0 means read. It counts
incoming messages since the user last read the chat on any of their
devices, and is at least 1 for a chat marked unread. Tracking began
when the workspace was imported or first ran a live with this feature:
chats unread before then count as read until their next message. If live
was down a long time, a count can be off until the chat is next read —
treat it as approximate. Do not read raw `ZWACHATSESSION.ZUNREADCOUNT`:
it is the backup's snapshot, never updated.

## Pitfalls

1. **Timestamps are UTC — convert at both ends.** `v_messages.ts` and
   `v_chats.last_message_at` are UTC ISO strings, comparable directly
   with SQLite's `datetime('now')`.
   - **Querying**: use the user's local wall clock — "today", "last
     night", "this week" mean the user's frame, so shift explicitly in
     SQL — e.g. for UTC+4:
     `WHERE date(ts, '+4 hours') = date('now', '+4 hours')`.
   - **Answering**: never quote a raw UTC timestamp back. Convert to
     the user's local time and say so ("at 00:26 your time"). Times
     near midnight can fall on a different calendar day locally — get
     the day right in the user's frame, not UTC's.
   - If you don't know the user's timezone, ask once — or label times
     explicitly as UTC until you do.

   Raw `ZWAMESSAGE.ZMESSAGEDATE` is Cocoa epoch and untouched by any of
   this — avoid it; the views convert for you.
2. **`sender_name`** is best-effort (iOS Contacts → push name → raw
   JID). Use `sender_jid` as the canonical identifier; a raw phone JID
   in results just means no saved name existed.
   Do **not** read `ZWAMESSAGE.ZPUSHNAME` — it holds protobuf bytes.
3. **System noise**: filter out `message_type_name IN ('system','call')`
   for "what was said" questions. `'deleted'` rows have NULL text.
4. **Result discipline**: aggregate first, then drill down with LIMIT.
   Survey images via `description` (compact); pull full `ocr_text` only
   for a single rowid. The server caps rows and clips long cells —
   a `truncated: true` response means narrow the query, not retry it.
5. **Reply chains**: `reply_to_id` is a self-FK on `v_messages.rowid`;
   walk it with a recursive CTE.
6. **Reactions are not messages.** They never appear in `v_messages`
   or `messages_fts`, and emoji can't be searched with `search` or FTS.
   For "who reacted", "what did people like", or a given emoji, query
   `v_reactions`. `search` hits list a message's emoji in `reactions`.
   A withdrawn reaction leaves no row.

## Transcript slices

For "summarize what we discussed" questions, slice the conversation
with all surfaces folded in:

```sql
SELECT m.ts, m.sender_name, m.message_type_name,
       COALESCE(NULLIF(m.text,''),
                NULLIF(t.description,'') || ' — ' || NULLIF(v.transcript,''),
                NULLIF(t.description,''), NULLIF(v.transcript,''),
                '<' || m.message_type_name || '>') AS content
FROM   v_messages m
LEFT JOIN wa_image_text t ON t.rowid = m.rowid
LEFT JOIN wa_voice_text v ON v.rowid = m.rowid
WHERE  m.chat_title = :chat AND m.ts BETWEEN :from AND :to
ORDER  BY m.ts LIMIT 500;
```

(Drop LEFT JOINs for side tables the schema doesn't show.)

## Escape hatch

If a view query fails or looks wrong (missing column, suspicious zero
rows), the schema may have drifted between WhatsApp versions: verify
column names against the real DDL, and rewrite
against raw tables (`ZWAMESSAGE`, `ZWACHATSESSION`, `ZWAMEDIAITEM`,
`ZWAPROFILEPUSHNAME`) applying the pitfalls above. Tell the user the
views may need updating.
