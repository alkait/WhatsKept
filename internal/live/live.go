// Package live links to the user's WhatsApp account as a companion
// device (like WhatsApp Web) and captures new messages as they arrive,
// appending them to the workspace's ChatStorage.sqlite in the phone's
// own schema. Media lands in the .unenriched/ queue, exactly as import
// leaves it.
//
// Deliberately silent on the wire: no presence, no read receipts, no
// typing indicators. whatsmeow sends none of these unless asked, and
// nothing here asks — the user's chats are never marked read behind
// their back. The one thing live does send is a message, an archive
// change or a read change it was explicitly handed (see send.go).
package live

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	_ "github.com/mattn/go-sqlite3" // whatsmeow's session store; our own DB code stays on modernc
	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"

	"whatskept/internal/backup"
	"whatskept/internal/workspace"
)

const heartbeatEvery = 15 * time.Minute

// openSession opens the companion device's session store. Its writes
// wait for each other the way openRW's do.
func openSession(ctx context.Context, path string, log waLog.Logger) (*sqlstore.Container, error) {
	return sqlstore.New(ctx, "sqlite3", fmt.Sprintf("file:%s?_foreign_keys=on&_busy_timeout=5000&_txlock=immediate", path), log)
}

func newClient(device *store.Device, log waLog.Logger) *whatsmeow.Client {
	client := whatsmeow.NewClient(device, log)
	// A message can be decrypted once. Keeping the result until it is
	// stored lets one that WhatsApp delivers again be read (keeper.go).
	client.EnableDecryptedEventBuffer = true
	return client
}

// Run links (or re-connects) the workspace's companion device and logs
// incoming messages until ctx is cancelled.
func Run(ctx context.Context, root string) error {
	s, err := workspace.Load(root)
	if err != nil {
		return err
	}

	// The name shown in WhatsApp → Linked Devices. Stable on purpose —
	// a changing name looks like a new device each time.
	store.SetOSInfo("whatskept", [3]uint32{0, 1, 0})

	sessionPath := workspace.SessionDBPath(root)
	container, err := openSession(ctx, sessionPath, waLog.Stdout("store", "WARN", false))
	if err != nil {
		return fmt.Errorf("open session store %s: %w", sessionPath, err)
	}
	defer container.Close()

	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return fmt.Errorf("read device from session store: %w", err)
	}
	client := newClient(device, waLog.Stdout("client", "WARN", false))

	var (
		msgCount    atomic.Int64
		connects    atomic.Int64
		disconnects atomic.Int64
		loggedOut   atomic.Bool
		connectedAt atomic.Int64 // unix seconds; 0 when not connected

		inserted  atomic.Int64
		edited    atomic.Int64
		revoked   atomic.Int64
		reactions atomic.Int64
		skipped   atomic.Int64
		writeErrs atomic.Int64
	)

	// Import usually seeds the database; a workspace going straight to
	// live without a backup starts from an empty one instead. A later
	// import replaces it with the phone's full history as usual.
	dbPath := filepath.Join(root, backup.ChatStorageName)
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		if err := backup.CreateEmpty(dbPath); err != nil {
			return err
		}
		logf("no %s — created an empty one; history starts now (`whatskept import` any time adds the older messages)", backup.ChatStorageName)
	} else if err != nil {
		return err
	}
	w := &Writer{
		dbPath: dbPath,
		root:   root,
		// Consulted when an event arrives without a phone JID; whatsmeow
		// keeps this map locally, so it is a store read and not a
		// network round trip.
		self: func() types.JID {
			if id := client.Store.ID; id != nil {
				return id.ToNonAD()
			}
			return types.JID{}
		},
		resolvePN: func(ctx context.Context, lid types.JID) (types.JID, bool) {
			pn, err := client.Store.LIDs.GetPNForLID(ctx, lid)
			return pn, err == nil && !pn.IsEmpty()
		},
		resolveLID: func(ctx context.Context, pn types.JID) (types.JID, bool) {
			lid, err := client.Store.LIDs.GetLIDForPN(ctx, pn)
			return lid, err == nil && !lid.IsEmpty()
		},
		groupSubject: func(ctx context.Context, jid types.JID) (string, bool) {
			info, err := client.GetGroupInfo(ctx, jid)
			if err != nil {
				logf("group subject lookup failed for %s: %v", jid, err)
				return "", false
			}
			return info.Name, info.Name != ""
		},
		// Attachments are fetched on receipt: WhatsApp's CDN blobs
		// expire, so there is no second chance at these bytes short of
		// the next backup. `downloadable` has the same method set as
		// whatsmeow.DownloadableMessage, so it passes straight through.
		download: func(ctx context.Context, msg downloadable) ([]byte, error) {
			return client.Download(ctx, msg)
		},
	}
	if err := w.EnsureReady(ctx); err != nil {
		return err
	}

	// Trickle enrichment: on only when the key is present; strictly
	// this session's captures. Starting live with the key IS the
	// consent — the backlog stays untouched regardless.
	enr, err := startEnricher(ctx, root, dbPath)
	if err != nil {
		return err
	}

	// counted tallies a stored change and returns a log suffix saying
	// what happened.
	counted := func(res Result) string {
		switch res.Action {
		case actionInsert:
			inserted.Add(1)
			s := fmt.Sprintf(" write=insert pk=%d chat=%d", res.PK, res.ChatPK)
			if res.MediaPath != "" {
				s += " file=" + res.MediaPath
				// Enrich now rather than at the next backstop tick.
				// Non-blocking: the event handler never waits on a
				// model call.
				enr.Nudge()
			}
			if res.NewChat {
				// Worth seeing: a new session per message would mean
				// chat resolution is forking threads.
				s += " NEW-CHAT"
			}
			return s
		case actionEdit:
			edited.Add(1)
			return fmt.Sprintf(" write=edit pk=%d", res.PK)
		case actionRevoke:
			revoked.Add(1)
			return fmt.Sprintf(" write=revoke pk=%d", res.PK)
		case actionReaction:
			reactions.Add(1)
			return " write=reaction"
		default:
			skipped.Add(1)
			return " write=skip(" + res.Reason + ")"
		}
	}
	keep := newKeeper(w, func(what string, res Result) {
		logf("stored late: %s%s", what, counted(res))
	})
	go keep.run(ctx)

	// applyMsg writes one message event and returns counted's suffix,
	// plus the write error if there was one. forwardOf is the original's
	// Z_PK when v is a forward we sent, else 0; data is an attachment we
	// uploaded ourselves.
	applyMsg := func(v *events.Message, forwardOf int64, data []byte) (string, error) {
		ctx := context.Background()
		what := fmt.Sprintf("msg id=%s chat=%s sender=%s ts=%s", v.Info.ID, v.Info.Chat, v.Info.Sender,
			v.Info.Timestamp.UTC().Format(time.RFC3339))
		res, err := keep.store(ctx, string(v.Info.ID), what, sentPlan(decide(v, decryptSecret(ctx, client, v)), forwardOf, data))
		if err != nil {
			writeErrs.Add(1)
			return fmt.Sprintf(" write=ERROR(%v)", err), err
		}
		return counted(res), nil
	}

	// Auto-reconnect is on by default; the hook makes failures visible
	// and keeps retrying forever rather than giving up after a bad
	// network patch. A dead (logged-out) session is the one lost cause.
	client.EnableAutoReconnect = true
	client.AutoReconnectHook = func(err error) bool {
		if loggedOut.Load() {
			return false
		}
		logf("reconnect attempt failed (retry %d): %v — will keep trying",
			client.AutoReconnectErrors, err)
		return true
	}

	// Forwards may need the phone to re-upload an attachment; its answer
	// arrives as an event.
	fetcher := newMediaFetcher(client)

	// A collection that stops syncing is downloaded whole (see appstate.go).
	// Full syncs emit no per-record events, so settings changed while a
	// collection was stuck are not replayed into the database.
	healer := newAppStateHealer(func(ctx context.Context, name appstate.WAPatchName, full bool) error {
		return client.FetchAppState(ctx, name, full, false)
	})

	// The user's chat lists, replicated from WhatsApp (see lists.go).
	lists := &listSync{w: w, decode: decodeLists(client)}
	healer.afterFull = func(ctx context.Context, name appstate.WAPatchName) {
		if name == appstate.WAPatchRegular || name == appstate.WAPatchRegularHigh {
			lists.rebuild(ctx)
		}
	}

	// A handler answering false leaves a message unconfirmed: WhatsApp
	// delivers it again at the next connect.
	client.AddEventHandlerWithSuccessStatus(func(evt any) (stored bool) {
		stored = true
		switch v := evt.(type) {
		case *events.MediaRetry:
			fetcher.handle(v)
		case *events.Message:
			msgCount.Add(1)
			outcome, err := applyMsg(v, 0, nil)
			logMessage(v, outcome)
			stored = err == nil
		case *events.DeleteForMe:
			// "Delete for me" does NOT travel as a revoke — WhatsApp
			// syncs it to the user's own devices as an app-state
			// mutation, so nothing on the message path ever sees it.
			// Treated exactly like a revoke: the row is tombstoned, the
			// file and any derived text removed. The phone deletes its
			// copy entirely; a tombstone is the conservative choice for
			// a destructive action, and the next import reconciles it.
			res, err := keep.store(context.Background(), string(v.MessageID), "delete-for-me "+string(v.MessageID),
				plan{Action: actionRevoke, TargetID: string(v.MessageID)})
			if err != nil {
				writeErrs.Add(1)
				logf("delete-for-me %s: ERROR %v", v.MessageID, err)
				break
			}
			if res.Action != actionRevoke {
				// Not present is the normal case: the phone deleted it
				// long ago, so no backup ever carried it.
				break
			}
			revoked.Add(1)
			s := fmt.Sprintf("delete-for-me %s: pk=%d removed", v.MessageID, res.PK)
			if res.MediaPath != "" {
				s += " file=" + res.MediaPath
			}
			logf("%s", s)
		case *events.Archive:
			// Archiving on the phone — or by `whatskept archive`, whose
			// change WhatsApp hands back — arrives as an app-state
			// mutation. Changes from the initial sync at pairing are not
			// emitted, so chats untouched since keep their imported state.
			if isNoiseJID(v.JID) {
				break
			}
			archived := v.Action.GetArchived()
			pk, ok, err := w.SetArchived(context.Background(), v.JID.ToNonAD(), archived)
			switch {
			case err != nil:
				writeErrs.Add(1)
				logf("archive chat=%s archived=%v: ERROR %v", v.JID, archived, err)
			case !ok:
				logf("archive chat=%s archived=%v: chat not in the database", v.JID, archived)
			default:
				logf("archive chat=%s archived=%v: chat=%d", v.JID, archived, pk)
			}
		case *events.Receipt, *events.MarkChatAsRead:
			// Reading on another device: the user's own read receipts,
			// or "Mark as read/unread". Receipts from other people
			// (blue ticks on the user's messages) are not recorded.
			c, ok := readChangeOf(evt)
			if !ok {
				break
			}
			pk, found, err := w.SetRead(context.Background(), c.Chat, c.Read, c.At)
			switch {
			case err != nil:
				writeErrs.Add(1)
				logf("read chat=%s read=%v via=%s: ERROR %v", c.Chat, c.Read, c.Via, err)
			case !found:
				logf("read chat=%s read=%v via=%s: chat not in the database", c.Chat, c.Read, c.Via)
			default:
				logf("read chat=%s read=%v via=%s: chat=%d", c.Chat, c.Read, c.Via, pk)
			}
		case *events.Connected:
			connects.Add(1)
			connectedAt.Store(time.Now().Unix())
			logf("connected as %s (connection #%d)", client.Store.ID, connects.Load())
			go func() {
				healer.syncAll(ctx)
				lists.rebuild(ctx)
			}()
		case *events.AppState:
			// Changes to lists, from any device or live's own writes.
			if isListRecord(v.Index) {
				lists.apply(context.Background(), v.Index, v.SyncActionValue)
			}
		case *events.AppStateSyncError:
			if !v.FullSync {
				go healer.heal(ctx, v.Name, v.Error)
			}
		case *events.Disconnected:
			disconnects.Add(1)
			connectedAt.Store(0)
			logf("disconnected (#%d) — auto-reconnect will retry", disconnects.Load())
		case *events.KeepAliveTimeout:
			logf("keepalive timeout (%d in a row, last success %s ago)",
				v.ErrorCount, time.Since(v.LastSuccess).Round(time.Second))
		case *events.KeepAliveRestored:
			logf("keepalive restored")
		case *events.LoggedOut:
			loggedOut.Store(true)
			connectedAt.Store(0)
			logf("LOGGED OUT (reason=%s) — the session is dead", v.Reason)
			logf("re-pair: delete %s and run `whatskept live` again to scan a new QR", sessionPath)
		case *events.StreamReplaced:
			logf("stream replaced — another client connected with these credentials")
		case *events.TemporaryBan:
			logf("TEMPORARY BAN: %s (expires in %s)", v.Code, v.Expire)
		case *events.ClientOutdated:
			logf("server says this client is outdated — a newer whatskept release is needed")
		case *events.ConnectFailure:
			logf("connect failure: reason=%s message=%q", v.Reason, v.Message)
		case *events.PairSuccess:
			logf("paired: id=%s platform=%s", v.ID, v.Platform)
		case *events.PairError:
			logf("pair error: id=%s: %v", v.ID, v.Error)
		case *events.HistorySync:
			// History comes from backups via import; linking backfill is
			// counted for visibility but not stored.
			n := 0
			for _, conv := range v.Data.GetConversations() {
				n += len(conv.GetMessages())
			}
			logf("history sync: type=%s conversations=%d messages=%d (not stored — import owns history)",
				v.Data.GetSyncType(), len(v.Data.GetConversations()), n)
		}
		return stored
	})

	if client.Store.ID == nil {
		logf("no session found — pairing required")
		if err := pair(ctx, client); err != nil {
			return err
		}
		if client.Store.ID == nil {
			return errors.New("pairing finished without a device identity")
		}
		if err := bindNumber(root, &s, client.Store.ID.User); err != nil {
			// The wrong phone scanned the QR: unlink the device from that
			// account before bailing, so no stray "whatskept" stays in
			// their Linked Devices.
			if lerr := client.Logout(ctx); lerr != nil {
				logf("could not unlink the mismatched device: %v", lerr)
			}
			return err
		}
	} else {
		// Verify the stored session before spending a connect on it.
		if err := bindNumber(root, &s, client.Store.ID.User); err != nil {
			return fmt.Errorf("%w (the session at %s belongs to a different account — delete it to re-pair)", err, sessionPath)
		}
		logf("existing session for %s — connecting", client.Store.ID)
		if err := client.Connect(); err != nil {
			return fmt.Errorf("connect: %w", err)
		}
	}

	// Archive changes are handed over by `whatskept archive` and the
	// MCP archive tool. whatsmeow fetches the collection back after
	// sending, so the change also returns as an *events.Archive.
	ops := w.chatOps(
		func(ctx context.Context, t archiveTarget, archive bool) error {
			return client.SendAppState(ctx, appstate.BuildArchive(t.JID, archive, t.LastTs, t.Last))
		},
		// Read changes come from `whatskept read` and the MCP read tool.
		// An app-state patch only: no read receipts reach the sender.
		func(ctx context.Context, t archiveTarget, read bool) error {
			err := client.SendAppState(ctx, appstate.BuildMarkChatAsRead(t.JID, read, t.LastTs, t.Last))
			if err == nil {
				logf("read chat=%s read=%v: sent, chat=%d", t.JID, read, t.PK)
			}
			return err
		},
		// List changes come from `whatskept list` and the MCP list tool,
		// planned from the lists as WhatsApp holds them right now.
		&listOps{
			state: func(ctx context.Context) (listState, error) {
				muts, err := decodeLists(client)(ctx)
				return listStateOf(muts), err
			},
			target: w.archiveTarget,
			forms:  w.chatForms,
			write: func(ctx context.Context, p appstate.PatchInfo) error {
				err := client.SendAppState(ctx, p)
				if err == nil {
					logf("list change sent: %s", strings.Join(p.Mutations[0].Index, " "))
				}
				return err
			},
			record: lists.record,
		})
	recordRead := ops.recordRead
	ops.recordRead = func(ctx context.Context, t archiveTarget, read bool) error {
		err := recordRead(ctx, t, read)
		if err != nil {
			writeErrs.Add(1)
			logf("read chat=%s read=%v: sent, but write=ERROR(%v)", t.JID, read, err)
		}
		return err
	}
	if enr != nil {
		ops.credit = enr.checkCredit
	}
	record := ops.record
	ops.record = func(ctx context.Context, t archiveTarget, archive bool) error {
		err := record(ctx, t, archive)
		if err != nil {
			writeErrs.Add(1)
			logf("archive chat=%s archived=%v: sent, but write=ERROR(%v)", t.JID, archive, err)
		} else {
			logf("archive chat=%s archived=%v: sent, chat=%d", t.JID, archive, t.PK)
		}
		return err
	}

	// Sends are handed over by `whatskept send` and the MCP send tool;
	// recording goes through applyMsg like any captured message.
	stopSend, err := startSend(root,
		func(ctx context.Context, to types.JID, msg *waE2E.Message) (types.MessageID, time.Time, error) {
			resp, err := client.SendMessage(ctx, to, msg)
			return resp.ID, resp.Timestamp, err
		},
		w.quote,
		w.forwardSource,
		fetcher.fetch,
		func(ctx context.Context, file io.Reader, mt whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
			// The encrypted copy sits among the uploads, for the sweep to
			// find should we crash.
			tmp, err := os.CreateTemp(workspace.UploadsDir(root), "encrypted-")
			if err != nil {
				return whatsmeow.UploadResponse{}, err
			}
			defer os.Remove(tmp.Name())
			defer tmp.Close()
			return client.UploadReader(ctx, file, tmp, mt)
		},
		func(v *events.Message, forwardOf int64, data []byte) error {
			if id := client.Store.ID; id != nil {
				v.Info.Sender = id.ToNonAD()
			}
			outcome, err := applyMsg(v, forwardOf, data)
			logMessage(v, outcome)
			return err
		},
		mentionPeople{
			members: func(ctx context.Context, group types.JID) ([]types.GroupParticipant, error) {
				info, err := client.GetGroupInfo(ctx, group)
				if err != nil {
					return nil, err
				}
				return info.Participants, nil
			},
			isLID: func(ctx context.Context, lid types.JID) bool {
				_, ok := w.resolvePN(ctx, lid)
				return ok
			},
		},
		ops)
	if err != nil {
		return err
	}
	defer stopSend()
	go SweepUploads(ctx, root)

	logf("capturing into %s; media queued in %s; Ctrl-C to stop",
		backup.ChatStorageName, backup.UnenrichedDir)

	go func() {
		t := time.NewTicker(heartbeatEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				state := "DISCONNECTED"
				if loggedOut.Load() {
					state = "LOGGED OUT — re-pairing needed"
				} else if since := connectedAt.Load(); since > 0 {
					state = fmt.Sprintf("connected for %s", time.Since(time.Unix(since, 0)).Round(time.Second))
				}
				logf("heartbeat: %s | messages=%d connects=%d disconnects=%d | wrote=%d edits=%d revokes=%d reactions=%d skipped=%d errors=%d | queued=%d%s%s",
					state, msgCount.Load(), connects.Load(), disconnects.Load(),
					inserted.Load(), edited.Load(), revoked.Load(), reactions.Load(), skipped.Load(), writeErrs.Load(),
					queueSize(root), enr.status(), keep.heartbeat())
			}
		}
	}()

	<-ctx.Done()
	logf("shutting down")
	client.Disconnect()
	return nil
}

// pair renders the QR code in the terminal and blocks until the phone
// scans it. GetQRChannel must be called BEFORE Connect, or whatsmeow
// refuses (the channel is fed by the pairing handshake).
func pair(ctx context.Context, client *whatsmeow.Client) error {
	qrChan, err := client.GetQRChannel(ctx)
	if err != nil {
		return fmt.Errorf("open QR channel: %w", err)
	}
	if err := client.Connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	for item := range qrChan {
		switch item.Event {
		case whatsmeow.QRChannelEventCode:
			fmt.Println()
			fmt.Println("── Scan with WhatsApp → Settings → Linked Devices → Link a Device ──")
			qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, os.Stdout)
			// The raw payload too: if the block rendering is mangled by
			// the terminal, it can be turned into a QR elsewhere.
			fmt.Printf("\nraw: %s\n(expires in %s)\n\n", item.Code, item.Timeout.Round(time.Second))
		case "success":
			logf("pairing succeeded")
			return nil
		case "timeout":
			return errors.New("QR expired before it was scanned — run `whatskept live` again for a fresh code")
		case "err-client-outdated":
			return errors.New("WhatsApp rejected this client version — a newer whatskept release is needed")
		default:
			if item.Error != nil {
				return fmt.Errorf("pairing failed (%s): %w", item.Event, item.Error)
			}
			logf("pairing event: %s", item.Event)
		}
	}
	return nil
}

// bindNumber holds live to the same contract as import: the first link
// binds the workspace to the account, and any other account is refused
// thereafter. user is the linked JID's user part — bare digits.
func bindNumber(root string, s *workspace.Settings, user string) error {
	number := "+" + user
	switch {
	case s.WhatsAppNumber == "":
		s.WhatsAppNumber = number
		if err := workspace.Save(root, *s); err != nil {
			return err
		}
		logf("workspace bound to WhatsApp number %s", number)
	case s.WhatsAppNumber == number:
		logf("linked account matches workspace WhatsApp number %s", number)
	default:
		return fmt.Errorf("linked WhatsApp account is %s but this workspace is bound to %s", number, s.WhatsAppNumber)
	}
	return nil
}

// decryptSecret opens a secretEncryptedMessage envelope when one is
// present. Returns nil for ordinary messages and when decryption fails
// — the caller then records a skip with the reason rather than guessing
// at the contents.
func decryptSecret(ctx context.Context, client *whatsmeow.Client, v *events.Message) *secretPayload {
	enc := v.Message.GetSecretEncryptedMessage()
	if enc == nil {
		return nil
	}
	msg, err := client.DecryptSecretEncryptedMessage(ctx, v)
	if err != nil {
		logf("decrypt secret payload for %s failed: %v", v.Info.ID, err)
		return nil
	}
	return &secretPayload{
		Msg:      msg,
		TargetID: enc.GetTargetMessageKey().GetID(),
		Kind:     enc.GetSecretEncType(),
	}
}

func logMessage(v *events.Message, outcome string) {
	info := v.Info
	direction := "recv"
	if info.IsFromMe {
		direction = "sent" // from another of the user's devices, or by `send`
	}
	scope := "dm"
	if info.IsGroup {
		scope = "group"
	}
	sender := info.Sender.String()
	if !info.SenderAlt.IsEmpty() {
		sender = fmt.Sprintf("%s (alt %s)", sender, info.SenderAlt)
	}
	kind, detail := describeContent(v)
	// Who a text @-mentions: the database does not keep it, so the log
	// is where a mention that did not resolve can be traced.
	if m := v.Message.GetExtendedTextMessage().GetContextInfo().GetMentionedJID(); len(m) > 0 {
		detail += " mentions=" + strings.Join(m, ",")
	}
	logf("msg id=%s %s %s chat=%s sender=%s push=%q ts=%s type=%s%s%s",
		info.ID, direction, scope, info.Chat, sender, info.PushName,
		info.Timestamp.UTC().Format(time.RFC3339), kind, detail, outcome)
}

// describeContent returns a coarse type label and a short, hard-clipped
// preview — these lines run to a terminal the user reads.
func describeContent(v *events.Message) (kind string, detail string) {
	m := v.Message
	switch {
	case m == nil:
		return "empty", ""
	case m.GetConversation() != "":
		return "text", " text=" + clip(m.GetConversation())
	case m.GetExtendedTextMessage() != nil:
		return "text", " text=" + clip(m.GetExtendedTextMessage().GetText())
	case m.GetImageMessage() != nil:
		return "image", captionOf(m.GetImageMessage().GetCaption())
	case m.GetVideoMessage() != nil:
		return "video", captionOf(m.GetVideoMessage().GetCaption())
	case m.GetAudioMessage() != nil:
		a := m.GetAudioMessage()
		return "audio", fmt.Sprintf(" ptt=%v seconds=%d", a.GetPTT(), a.GetSeconds())
	case m.GetDocumentMessage() != nil:
		d := m.GetDocumentMessage()
		return "document", fmt.Sprintf(" filename=%q pages=%d", d.GetFileName(), d.GetPageCount())
	case m.GetStickerMessage() != nil:
		return "sticker", ""
	case m.GetLocationMessage() != nil:
		return "location", ""
	case m.GetContactMessage() != nil:
		return "contact", ""
	case m.GetReactionMessage() != nil:
		r := m.GetReactionMessage()
		return "reaction", fmt.Sprintf(" emoji=%q target=%s", r.GetText(), r.GetKey().GetID())
	case m.GetSecretEncryptedMessage() != nil:
		return "secret:" + m.GetSecretEncryptedMessage().GetSecretEncType().String(), ""
	case m.GetProtocolMessage() != nil:
		return "protocol", fmt.Sprintf(" subtype=%s", m.GetProtocolMessage().GetType())
	case m.GetPollCreationMessageV3() != nil:
		return "poll", ""
	case m.GetTemplateMessage() != nil, m.GetInteractiveMessage() != nil, m.GetButtonsMessage() != nil:
		text, header := businessContent(m)
		kind = "business"
		if header != nil {
			kind = "business+media"
		}
		return kind, " text=" + clip(text)
	default:
		return "other", ""
	}
}

func captionOf(c string) string {
	if c == "" {
		return ""
	}
	return " caption=" + clip(c)
}

func clip(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", "⏎")
	const max = 80
	if len([]rune(s)) <= max {
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprintf("%q…", string([]rune(s)[:max]))
}

func logf(format string, args ...any) {
	fmt.Printf("%s [live] %s\n", time.Now().UTC().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}
