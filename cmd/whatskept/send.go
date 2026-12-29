package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"whatskept/internal/live"
	"whatskept/internal/workspace"
)

// sendOpts is one parsed send: text (with an optional reply and
// mentions), a file (the same, the text being its caption), a voice note
// (with an optional reply), or a forward.
type sendOpts struct {
	chat, text, replyTo, forward, voice string
	media, preview                      string
	document, name                      string
	gif                                 bool
	mentions                            []string
}

// sendArgs parses send's arguments: <chat> --forward <stanza-id>;
// <chat> --voice <file|url> optionally followed by one --reply-to;
// <chat> --media <file|url> optionally followed by --caption, --gif,
// --preview, --reply-to and --mention; <chat> --document <file|url>
// optionally followed by --name, --caption, --reply-to and --mention; or
// <chat> <text> followed by at most one --reply-to and any number of
// --mention, each with a value.
func sendArgs(args []string) (o sendOpts, ok bool) {
	if len(args) < 2 {
		return
	}
	o.chat = args[0]
	rest := args[2:]
	switch args[1] {
	case "--forward":
		if len(args) != 3 || args[2] == "" {
			return
		}
		o.forward = args[2]
		return o, true
	case "--voice":
		if len(args) < 3 || args[2] == "" {
			return
		}
		o.voice, rest = args[2], args[3:]
	case "--media":
		if len(args) < 3 || args[2] == "" {
			return
		}
		o.media, rest = args[2], args[3:]
	case "--document":
		if len(args) < 3 || args[2] == "" {
			return
		}
		o.document, rest = args[2], args[3:]
	default:
		o.text = args[1]
	}
	for len(rest) > 0 {
		if rest[0] == "--gif" && o.media != "" && !o.gif { // takes no value
			o.gif, rest = true, rest[1:]
			continue
		}
		if len(rest) < 2 || rest[1] == "" {
			return
		}
		switch {
		case rest[0] == "--reply-to" && o.replyTo == "":
			o.replyTo = rest[1]
		case rest[0] == "--caption" && (o.media != "" || o.document != "") && o.text == "":
			o.text = rest[1]
		case rest[0] == "--name" && o.document != "" && o.name == "":
			o.name = rest[1]
		case rest[0] == "--preview" && o.media != "" && o.preview == "":
			o.preview = rest[1]
		case rest[0] == "--mention" && o.voice == "":
			o.mentions = append(o.mentions, rest[1])
		default:
			return
		}
		rest = rest[2:]
	}
	return o, true
}

// runSend hands one message to the `whatskept live` process running in
// this workspace — live owns the WhatsApp connection, so it does the
// sending and records the message in the database.
func runSend(o sendOpts) error {
	root, err := workspace.Find()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var sent live.Sent
	switch {
	case o.forward != "":
		sent, err = live.Forward(ctx, root, o.chat, o.forward)
	case o.voice != "":
		var audio string
		if audio, err = live.TakeVoice(ctx, root, o.voice); err == nil {
			sent, err = live.SendVoice(ctx, root, o.chat, audio, o.replyTo)
			live.Drop(root, audio)
		}
	case o.media != "":
		m := live.Media{GIF: o.gif, Caption: o.text, ReplyTo: o.replyTo, Mentions: o.mentions}
		m.File, err = live.TakeMedia(ctx, root, o.media)
		if err == nil && o.preview != "" {
			m.Preview, err = live.TakeMedia(ctx, root, o.preview)
		}
		if err == nil {
			sent, err = live.SendMedia(ctx, root, o.chat, m)
		}
		live.Drop(root, m.File, m.Preview)
	case o.document != "":
		d := live.Document{Caption: o.text, ReplyTo: o.replyTo, Mentions: o.mentions}
		if d.File, d.Name, err = live.TakeDocument(ctx, root, o.document, o.name); err == nil {
			sent, err = live.SendDocument(ctx, root, o.chat, d)
			live.Drop(root, d.File)
		}
	default:
		sent, err = live.Send(ctx, root, o.chat, o.text, o.replyTo, o.mentions...)
	}
	if err != nil {
		return err
	}
	fmt.Printf("sent id=%s chat=%s ts=%s\n", sent.ID, sent.Chat, sent.Ts)
	if sent.Warning != "" {
		fmt.Fprintln(os.Stderr, "warning:", sent.Warning)
	}
	return nil
}
