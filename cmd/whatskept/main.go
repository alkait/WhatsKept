package main

import (
	"fmt"
	"os"
	"path/filepath"

	"whatskept/internal/backup"
)

// version is stamped by the release workflow via
// -ldflags "-X main.version=v0.1.N"; source builds report "dev".
var version = "dev"

const usage = `whatskept — WhatsApp history, kept.

Usage:
  whatskept init [dir]               initialize a workspace (default: current directory)
  whatskept import <ios-backup-path> import history from an iOS backup
  whatskept import --list            list iOS backups on this machine
  whatskept enrich                   turn queued media into searchable text via OpenRouter [--concurrency n]
  whatskept live                     capture new messages as they arrive (links via QR on first run)
  whatskept send <chat> <text>       send a text through the running live (chat: phone number or JID)
                                     [--reply-to <stanza-id>] quotes a message in that chat
                                     [--mention <phone|jid>]… @-mentions a person (in a group,
                                     a member); the text must contain @<number> where their
                                     name should appear
  whatskept send <chat> --voice <ogg-opus-file|https-url>
                                     send a voice note: the audio must be Ogg Opus, mono, at most
                                     16 MiB, and is sent as it is; a URL must be public and
                                     download the audio directly [--reply-to <stanza-id>]
  whatskept send <chat> --media <file|https-url>
                                     send a JPEG or PNG image, at most 16 MiB, or an MP4 video
                                     (H.264 + AAC), at most 90 MiB; place and device metadata is
                                     removed
                                     [--caption <text>] [--reply-to <stanza-id>] [--mention <phone|jid>]…
                                     [--gif] plays a silent MP4 as a GIF, at most 16 MiB
                                     [--preview <image>] the still shown before a video is downloaded
  whatskept send <chat> --document <file|https-url>
                                     send any file as a document, at most 90 MiB, exactly as it is
                                     (metadata included); a URL must download the file directly
                                     [--name <filename>] what the recipient sees (default: the file's own)
                                     [--caption <text>] [--reply-to <stanza-id>] [--mention <phone|jid>]…
  whatskept send <chat> --forward <stanza-id>
                                     forward a message (text, image, voice note, document) to a chat
  whatskept archive <chat>           archive a chat through the running live
                                     [--undo] unarchives it instead
  whatskept read <chat>              mark a chat as read through the running live (no read receipts)
                                     [--undo] marks it unread instead
  whatskept list create <name>       create a chat list (a filter atop the chat list) through the running live
  whatskept list rename <list> <name>
                                     rename one of your lists (<list>: its v_lists id or name)
  whatskept list delete <list>       delete one of your lists (WhatsApp's built-in filters can't be changed)
  whatskept list add <list> <chat>   add a chat to one of your lists
  whatskept list remove <list> <chat>
                                     remove a chat from one of your lists
  whatskept mcp --database <file>    serve a database file over MCP (HTTP) [--addr host:port]
                                     [--stdio] serves over stdin/stdout instead (no token)
  whatskept -v | --version           show the version
  whatskept -h | --help              show this help
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "-h", "--help", "help":
		fmt.Print(usage)
	case "-v", "--version", "version":
		fmt.Println(version)
	case "init":
		dir := "."
		if len(os.Args) > 2 {
			dir = os.Args[2]
		}
		if err := runInit(filepath.Clean(dir)); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	case "import":
		if len(os.Args) < 3 {
			fmt.Fprint(os.Stderr, "import requires the path to an iOS backup, or --list\n\n"+usage)
			os.Exit(2)
		}
		if os.Args[2] == "--list" {
			root := backup.DefaultRoot()
			if len(os.Args) > 3 {
				root = os.Args[3]
			}
			if err := runList(root); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			return
		}
		if err := runImport(filepath.Clean(os.Args[2])); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	case "enrich":
		if err := runEnrich(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	case "live":
		if err := runLive(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	case "send":
		o, ok := sendArgs(os.Args[2:])
		if !ok {
			fmt.Fprint(os.Stderr, "send requires a chat (phone number or JID) and the message text, then optionally --reply-to <stanza-id> and any number of --mention <phone|jid>; or a chat, --voice <ogg-opus-file|https-url> and optionally --reply-to <stanza-id>; or a chat, --media <file|https-url> and optionally --caption <text>, --gif, --preview <image>, --reply-to <stanza-id> and any number of --mention <phone|jid>; or a chat, --document <file|https-url> and optionally --name <filename>, --caption <text>, --reply-to <stanza-id> and any number of --mention <phone|jid>; or a chat and --forward <stanza-id>\n\n"+usage)
			os.Exit(2)
		}
		if err := runSend(o); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	case "archive":
		var undo bool
		switch {
		case len(os.Args) == 3 && os.Args[2] != "--undo":
		case len(os.Args) == 4 && os.Args[2] != "--undo" && os.Args[3] == "--undo":
			undo = true
		default:
			fmt.Fprint(os.Stderr, "archive requires a chat (phone number or JID), then optionally --undo to unarchive it\n\n"+usage)
			os.Exit(2)
		}
		if err := runArchive(os.Args[2], undo); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	case "read":
		var undo bool
		switch {
		case len(os.Args) == 3 && os.Args[2] != "--undo":
		case len(os.Args) == 4 && os.Args[2] != "--undo" && os.Args[3] == "--undo":
			undo = true
		default:
			fmt.Fprint(os.Stderr, "read requires a chat (phone number or JID), then optionally --undo to mark it unread\n\n"+usage)
			os.Exit(2)
		}
		if err := runRead(os.Args[2], undo); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	case "list":
		if len(os.Args) < 3 || listArgs[os.Args[2]] == 0 || len(os.Args) != 3+listArgs[os.Args[2]] {
			fmt.Fprint(os.Stderr, "list requires one of: create <name>, rename <list> <name>, delete <list>, add <list> <chat>, remove <list> <chat>\n\n"+usage)
			os.Exit(2)
		}
		if err := runListChange(os.Args[2], os.Args[3:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	case "mcp":
		if err := runMCP(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", os.Args[1])
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}
