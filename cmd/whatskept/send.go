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

// sendArgs parses send's arguments: <chat> --forward <stanza-id>, or
// <chat> <text> followed by at most one --reply-to and any number of
// --mention, each with a value.
func sendArgs(args []string) (chat, text, replyTo, forward string, mentions []string, ok bool) {
	if len(args) < 2 {
		return
	}
	chat = args[0]
	if args[1] == "--forward" {
		if len(args) != 3 || args[2] == "" {
			return
		}
		return chat, "", "", args[2], nil, true
	}
	text = args[1]
	for rest := args[2:]; len(rest) > 0; rest = rest[2:] {
		if len(rest) < 2 || rest[1] == "" {
			return
		}
		switch {
		case rest[0] == "--reply-to" && replyTo == "":
			replyTo = rest[1]
		case rest[0] == "--mention":
			mentions = append(mentions, rest[1])
		default:
			return
		}
	}
	return chat, text, replyTo, "", mentions, true
}

// runSend hands one text message to the `whatskept live` process
// running in this workspace — live owns the WhatsApp connection, so it
// does the sending and records the message in the database. A non-empty
// replyTo is the stanza ID of the message to quote; a non-empty forward
// is the stanza ID of a message to forward instead of sending text.
// Each of mentions is @-mentioned in the text.
func runSend(chat, text, replyTo, forward string, mentions []string) error {
	root, err := workspace.Find()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	send := func() (live.Sent, error) { return live.Send(ctx, root, chat, text, replyTo, mentions...) }
	if forward != "" {
		send = func() (live.Sent, error) { return live.Forward(ctx, root, chat, forward) }
	}
	sent, err := send()
	if err != nil {
		return err
	}
	fmt.Printf("sent id=%s chat=%s ts=%s\n", sent.ID, sent.Chat, sent.Ts)
	if sent.Warning != "" {
		fmt.Fprintln(os.Stderr, "warning:", sent.Warning)
	}
	return nil
}
