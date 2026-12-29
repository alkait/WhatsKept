// whatsapp-tester — dev tool driving the real end-to-end tests.
//
// It pairs to a SECOND WhatsApp number (never the workspace's own
// account) and sends real messages that `whatskept live` must capture;
// the e2e suite (go test -tags e2e ./e2e-test) drives it and asserts
// against the workspace database. Not part of any release: releases
// build only ./cmd/whatskept.
//
// Every send prints the message's stanza ID — that is the key the e2e
// tests (and later edit/revoke scenarios) use to find the row.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

const usage = `whatsapp-tester — send real WhatsApp messages for e2e tests.

Usage:
  whatsapp-tester pair                          link the tester's (second) number via QR
  whatsapp-tester send-text <jid> <text>        send a text message, print its stanza ID
  whatsapp-tester reply <jid> <target> <text>   reply to an earlier message
  whatsapp-tester edit <jid> <target> <text>    rewrite an earlier message's text
  whatsapp-tester react <jid> <target> <emoji>  react to a message the tester sent; "" withdraws
  whatsapp-tester revoke <jid> <target>         delete an earlier message for everyone
  whatsapp-tester send-image <jid> <file> [caption]   send an image
  whatsapp-tester send-video <jid> <file> [caption]   send an MP4 video
  whatsapp-tester send-voice <jid> <file>       send a voice note (ogg opus)
  whatsapp-tester send-pdf <jid> <file>         send a PDF document
  whatsapp-tester await <id>                    wait (60s) for a message to arrive, print its mentions

<target> is the stanza ID a previous send printed.

Flags:
  --store <file>   session store (default e2e-test/session.db)
`

var storePath = flag.String("store", filepath.Join("e2e-test", "session.db"),
	"SQLite file holding the tester's WhatsApp session")

func main() {
	flag.Parse()
	args := flag.Args()
	if len(args) < 1 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx := context.Background()
	var err error
	switch args[0] {
	case "pair":
		err = runPair(ctx)
	case "send-text":
		if len(args) != 3 {
			fmt.Fprint(os.Stderr, "send-text requires <jid> <text>\n\n"+usage)
			os.Exit(2)
		}
		err = runSendText(ctx, args[1], args[2])
	case "reply":
		if len(args) != 4 {
			fmt.Fprint(os.Stderr, "reply requires <jid> <target> <text>\n\n"+usage)
			os.Exit(2)
		}
		err = runReply(ctx, args[1], args[2], args[3])
	case "edit":
		if len(args) != 4 {
			fmt.Fprint(os.Stderr, "edit requires <jid> <target> <text>\n\n"+usage)
			os.Exit(2)
		}
		err = runEdit(ctx, args[1], args[2], args[3])
	case "react":
		if len(args) != 4 {
			fmt.Fprint(os.Stderr, "react requires <jid> <target> <emoji>\n\n"+usage)
			os.Exit(2)
		}
		err = runReact(ctx, args[1], args[2], args[3])
	case "revoke":
		if len(args) != 3 {
			fmt.Fprint(os.Stderr, "revoke requires <jid> <target>\n\n"+usage)
			os.Exit(2)
		}
		err = runRevoke(ctx, args[1], args[2])
	case "send-image":
		if len(args) != 3 && len(args) != 4 {
			fmt.Fprint(os.Stderr, "send-image requires <jid> <file> [caption]\n\n"+usage)
			os.Exit(2)
		}
		caption := ""
		if len(args) == 4 {
			caption = args[3]
		}
		err = runSendImage(ctx, args[1], args[2], caption)
	case "send-video":
		if len(args) != 3 && len(args) != 4 {
			fmt.Fprint(os.Stderr, "send-video requires <jid> <file> [caption]\n\n"+usage)
			os.Exit(2)
		}
		err = runSendVideo(ctx, args[1], args[2], strings.Join(args[3:], ""))
	case "send-voice":
		if len(args) != 3 {
			fmt.Fprint(os.Stderr, "send-voice requires <jid> <file>\n\n"+usage)
			os.Exit(2)
		}
		err = runSendVoice(ctx, args[1], args[2])
	case "send-pdf":
		if len(args) != 3 {
			fmt.Fprint(os.Stderr, "send-pdf requires <jid> <file>\n\n"+usage)
			os.Exit(2)
		}
		err = runSendPDF(ctx, args[1], args[2])
	case "await":
		if len(args) != 2 {
			fmt.Fprint(os.Stderr, "await requires <id>\n\n"+usage)
			os.Exit(2)
		}
		err = runAwait(ctx, args[1])
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n%s", args[0], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func newClient(ctx context.Context) (*whatsmeow.Client, error) {
	// A distinct device name so the tester is recognizable — and
	// deletable — in the second number's Linked Devices list.
	store.SetOSInfo("whatskept-tester", [3]uint32{0, 1, 0})
	if err := os.MkdirAll(filepath.Dir(*storePath), 0o755); err != nil {
		return nil, err
	}
	dsn := fmt.Sprintf("file:%s?_foreign_keys=on&_busy_timeout=5000", *storePath)
	container, err := sqlstore.New(ctx, "sqlite3", dsn, waLog.Stdout("store", "ERROR", false))
	if err != nil {
		return nil, fmt.Errorf("open session store %s: %w", *storePath, err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("read device from store: %w", err)
	}
	return whatsmeow.NewClient(device, waLog.Stdout("client", "ERROR", false)), nil
}

func runPair(ctx context.Context) error {
	client, err := newClient(ctx)
	if err != nil {
		return err
	}
	defer client.Disconnect()
	if client.Store.ID != nil {
		fmt.Printf("already paired as %s — to re-pair, delete %s\n", client.Store.ID, *storePath)
		return nil
	}

	// The QR "success" event is NOT the end of pairing: the phone still
	// syncs keys and app state with this device, over a connection
	// whatsmeow drops and re-establishes after the handshake.
	// Disconnecting at "success" leaves a half-paired device that never
	// appears in Linked Devices — so wait for the post-pair login
	// (events.Connected) and then let the initial sync settle.
	connected := make(chan struct{}, 1)
	client.AddEventHandler(func(evt any) {
		if _, ok := evt.(*events.Connected); ok {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	})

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
			fmt.Println("── Scan with the TESTER number's WhatsApp → Linked Devices ──")
			qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, os.Stdout)
			fmt.Printf("\n(expires in %s)\n\n", item.Timeout.Round(time.Second))
		case "success":
			fmt.Println("QR accepted — completing pairing, keep the phone online…")
			select {
			case <-connected:
			case <-time.After(60 * time.Second):
				return fmt.Errorf("pairing never completed — delete %s and try again", *storePath)
			}
			fmt.Println("connected — letting the initial sync settle (15s)…")
			time.Sleep(15 * time.Second)
			fmt.Printf("paired as %s\n", client.Store.ID)
			return nil
		case "timeout":
			return errors.New("QR expired — run pair again for a fresh code")
		default:
			if item.Error != nil {
				return fmt.Errorf("pairing failed (%s): %w", item.Event, item.Error)
			}
		}
	}
	return nil
}

// connect brings up an already-paired session and waits until it is
// usable for sending.
func connect(ctx context.Context) (*whatsmeow.Client, error) {
	client, err := newClient(ctx)
	if err != nil {
		return nil, err
	}
	if client.Store.ID == nil {
		return nil, errors.New("not paired — run `whatsapp-tester pair` first")
	}
	if err := client.Connect(); err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if !client.WaitForConnection(20 * time.Second) {
		client.Disconnect()
		return nil, errors.New("connection not established within 20s")
	}
	return client, nil
}

// runAwait waits for the message with the given stanza ID to reach
// the tester — a message sent while the tester was offline arrives on
// connect — and prints the people it @-mentions.
func runAwait(ctx context.Context, id string) error {
	client, err := newClient(ctx)
	if err != nil {
		return err
	}
	if client.Store.ID == nil {
		return errors.New("not paired — run `whatsapp-tester pair` first")
	}
	got := make(chan *events.Message, 1)
	client.AddEventHandler(func(evt any) {
		if v, ok := evt.(*events.Message); ok && string(v.Info.ID) == id {
			select {
			case got <- v:
			default:
			}
		}
	})
	if err := client.Connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer client.Disconnect()
	select {
	case v := <-got:
		mentions := v.Message.GetExtendedTextMessage().GetContextInfo().GetMentionedJID()
		line := fmt.Sprintf("got id=%s mentions=%s", v.Info.ID, strings.Join(mentions, ","))
		if a := v.Message.GetAudioMessage(); a != nil {
			line += fmt.Sprintf(" audio ptt=%v seconds=%d", a.GetPTT(), a.GetSeconds())
		}
		if i := v.Message.GetImageMessage(); i != nil {
			line += fmt.Sprintf(" image %dx%d caption=%q", i.GetWidth(), i.GetHeight(), i.GetCaption())
		}
		if d := v.Message.GetVideoMessage(); d != nil {
			line += fmt.Sprintf(" video %dx%d seconds=%d gif=%v caption=%q", d.GetWidth(), d.GetHeight(), d.GetSeconds(), d.GetGifPlayback(), d.GetCaption())
		}
		if d := v.Message.GetDocumentMessage(); d != nil {
			line += fmt.Sprintf(" document name=%q mime=%s size=%d pages=%d caption=%q", d.GetFileName(), d.GetMimetype(), d.GetFileLength(), d.GetPageCount(), d.GetCaption())
		}
		fmt.Println(line)
		return nil
	case <-time.After(60 * time.Second):
		return fmt.Errorf("message %s never arrived within 60s", id)
	}
}

func runSendText(ctx context.Context, jid, text string) error {
	to, err := types.ParseJID(jid)
	if err != nil {
		return fmt.Errorf("parse jid %q: %w", jid, err)
	}
	client, err := connect(ctx)
	if err != nil {
		return err
	}
	defer client.Disconnect()
	resp, err := client.SendMessage(ctx, to, &waE2E.Message{Conversation: proto.String(text)})
	if err != nil {
		return fmt.Errorf("send: %w", err)
	}
	// The stanza ID is the contract with the e2e suite — everything
	// asserts (and later edits/revokes) by this key.
	fmt.Printf("sent id=%s ts=%s\n", resp.ID, resp.Timestamp.UTC().Format(time.RFC3339))
	return nil
}

func runReply(ctx context.Context, jid, targetID, text string) error {
	to, err := types.ParseJID(jid)
	if err != nil {
		return fmt.Errorf("parse jid %q: %w", jid, err)
	}
	client, err := connect(ctx)
	if err != nil {
		return err
	}
	defer client.Disconnect()
	// The quote context needs the quoted message's sender and a body;
	// the tester only ever replies to its own messages, and receivers
	// don't verify the quoted body, so a placeholder suffices.
	msg := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String(text),
		ContextInfo: &waE2E.ContextInfo{
			StanzaID:      proto.String(targetID),
			Participant:   proto.String(client.Store.ID.ToNonAD().String()),
			QuotedMessage: &waE2E.Message{Conversation: proto.String("(quoted)")},
		},
	}}
	resp, err := client.SendMessage(ctx, to, msg)
	if err != nil {
		return fmt.Errorf("send reply: %w", err)
	}
	fmt.Printf("sent id=%s target=%s\n", resp.ID, targetID)
	return nil
}

func runEdit(ctx context.Context, jid, targetID, text string) error {
	to, err := types.ParseJID(jid)
	if err != nil {
		return fmt.Errorf("parse jid %q: %w", jid, err)
	}
	client, err := connect(ctx)
	if err != nil {
		return err
	}
	defer client.Disconnect()
	edited := client.BuildEdit(to, types.MessageID(targetID), &waE2E.Message{Conversation: proto.String(text)})
	resp, err := client.SendMessage(ctx, to, edited)
	if err != nil {
		return fmt.Errorf("send edit: %w", err)
	}
	fmt.Printf("edited id=%s target=%s\n", resp.ID, targetID)
	return nil
}

func runReact(ctx context.Context, jid, targetID, emoji string) error {
	to, err := types.ParseJID(jid)
	if err != nil {
		return fmt.Errorf("parse jid %q: %w", jid, err)
	}
	client, err := connect(ctx)
	if err != nil {
		return err
	}
	defer client.Disconnect()
	// An empty sender means the target is the tester's own message.
	resp, err := client.SendMessage(ctx, to, client.BuildReaction(to, types.EmptyJID, types.MessageID(targetID), emoji))
	if err != nil {
		return fmt.Errorf("send reaction: %w", err)
	}
	fmt.Printf("reacted id=%s target=%s emoji=%q\n", resp.ID, targetID, emoji)
	return nil
}

func runRevoke(ctx context.Context, jid, targetID string) error {
	to, err := types.ParseJID(jid)
	if err != nil {
		return fmt.Errorf("parse jid %q: %w", jid, err)
	}
	client, err := connect(ctx)
	if err != nil {
		return err
	}
	defer client.Disconnect()
	resp, err := client.SendMessage(ctx, to, client.BuildRevoke(to, types.EmptyJID, types.MessageID(targetID)))
	if err != nil {
		return fmt.Errorf("send revoke: %w", err)
	}
	fmt.Printf("revoked id=%s target=%s\n", resp.ID, targetID)
	return nil
}

// sendMedia uploads a file's bytes and sends msg (whose media fields
// the caller filled from the upload response via build).
func sendMedia(ctx context.Context, jid, file string, mediaType whatsmeow.MediaType,
	build func(whatsmeow.UploadResponse, []byte) *waE2E.Message) error {
	to, err := types.ParseJID(jid)
	if err != nil {
		return fmt.Errorf("parse jid %q: %w", jid, err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	client, err := connect(ctx)
	if err != nil {
		return err
	}
	defer client.Disconnect()
	up, err := client.Upload(ctx, data, mediaType)
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	resp, err := client.SendMessage(ctx, to, build(up, data))
	if err != nil {
		return fmt.Errorf("send: %w", err)
	}
	fmt.Printf("sent id=%s ts=%s\n", resp.ID, resp.Timestamp.UTC().Format(time.RFC3339))
	return nil
}

func runSendImage(ctx context.Context, jid, file, caption string) error {
	return sendMedia(ctx, jid, file, whatsmeow.MediaImage, func(up whatsmeow.UploadResponse, data []byte) *waE2E.Message {
		m := &waE2E.ImageMessage{
			Mimetype:      proto.String("image/jpeg"),
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(uint64(len(data))),
		}
		if caption != "" {
			m.Caption = proto.String(caption)
		}
		return &waE2E.Message{ImageMessage: m}
	})
}

func runSendVideo(ctx context.Context, jid, file, caption string) error {
	return sendMedia(ctx, jid, file, whatsmeow.MediaVideo, func(up whatsmeow.UploadResponse, data []byte) *waE2E.Message {
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			Mimetype:      proto.String("video/mp4"),
			Caption:       proto.String(caption),
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(uint64(len(data))),
		}}
	})
}

func runSendVoice(ctx context.Context, jid, file string) error {
	return sendMedia(ctx, jid, file, whatsmeow.MediaAudio, func(up whatsmeow.UploadResponse, data []byte) *waE2E.Message {
		return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
			PTT:           proto.Bool(true), // voice note, not shared audio
			Mimetype:      proto.String("audio/ogg; codecs=opus"),
			Seconds:       proto.Uint32(2),
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(uint64(len(data))),
		}}
	})
}

func runSendPDF(ctx context.Context, jid, file string) error {
	return sendMedia(ctx, jid, file, whatsmeow.MediaDocument, func(up whatsmeow.UploadResponse, data []byte) *waE2E.Message {
		return &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
			FileName:      proto.String(filepath.Base(file)),
			Mimetype:      proto.String("application/pdf"),
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(uint64(len(data))),
		}}
	})
}
