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
// mentions), a voice note (with an optional reply), or a forward.
type sendOpts struct {
	chat, text, replyTo, forward, voice string
	mentions                            []string
}

// sendArgs parses send's arguments: <chat> --forward <stanza-id>;
// <chat> --voice <file|url> optionally followed by one --reply-to; or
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
	default:
		o.text = args[1]
	}
	for ; len(rest) > 0; rest = rest[2:] {
		if len(rest) < 2 || rest[1] == "" {
			return
		}
		switch {
		case rest[0] == "--reply-to" && o.replyTo == "":
			o.replyTo = rest[1]
		case rest[0] == "--mention" && o.voice == "":
			o.mentions = append(o.mentions, rest[1])
		default:
			return
		}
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
		var audio []byte
		if audio, err = live.ReadVoice(ctx, o.voice); err == nil {
			sent, err = live.SendVoice(ctx, root, o.chat, audio, o.replyTo)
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
