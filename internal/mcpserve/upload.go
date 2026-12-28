package mcpserve

// Uploading a file to send. An agent on another machine can't name a
// path here, so asking to send one that isn't here answers with a
// one-time address to PUT it to. The address is the credential: a
// signed ticket (oauth.go), good for one file and nothing else. The
// file waits in the workspace's uploads until send names it.

import (
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"whatskept/internal/live"
)

//go:embed upload.md
var uploadSteps string

const (
	uploadPath   = "/mcp/upload/"
	uploadPrefix = "upload:" // marks an uploaded file in a send argument
	uploadTTL    = 10 * time.Minute

	kindVoiceUpload = "upload-voice"
	kindMediaUpload = "upload-media"

	// baseHeader carries the origin a client reached us at to the tools,
	// which see a request's headers only. Always set here, so a client's
	// own is never believed.
	baseHeader = "X-Whatskept-Base"
)

func withBase(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(baseHeader, baseURL(r))
		next.ServeHTTP(w, r)
	})
}

// uploadHelp says how to get the file at path across. Over stdio the
// client's machine is this one, so there is only the path to correct.
func (s *server) uploadHelp(req *mcp.CallToolRequest, arg, path string) string {
	if s.oauth == nil || req.Extra == nil || req.Extra.Header.Get(baseHeader) == "" {
		return "Give the file's absolute path on this machine, or an https URL that downloads it."
	}
	kind := kindMediaUpload
	if arg == "voice_file" {
		kind = kindVoiceUpload
	}
	base, id := req.Extra.Header.Get(baseHeader), rand.Text()
	ticket := s.oauth.sign(claims{Kind: kind, Name: id, Exp: s.oauth.now().Add(uploadTTL).Unix()})
	host := base
	if u, err := url.Parse(base); err == nil {
		host = u.Hostname()
	}
	return strings.NewReplacer(
		"{{path}}", "'"+strings.ReplaceAll(path, "'", `'\''`)+"'",
		"{{url}}", base+uploadPath+ticket,
		"{{arg}}", arg,
		"{{ref}}", uploadPrefix+id,
		"{{host}}", host,
	).Replace(uploadSteps)
}

// upload takes in the file a ticket was issued for. A refused or broken
// upload leaves the ticket good for another try.
func (o *oauth) upload(root string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ticket := r.PathValue("ticket")
		c, voice := o.verify(ticket, kindVoiceUpload)
		if !voice {
			var ok bool
			if c, ok = o.verify(ticket, kindMediaUpload); !ok {
				http.Error(w, "this upload address is not valid or has expired — call send again for a new one", http.StatusForbidden)
				return
			}
		}
		if o.spent(c.Nonce) {
			http.Error(w, "this upload address was already used — call send again for a new one", http.StatusConflict)
			return
		}
		// A stalled upload must not hold on forever.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(uploadTTL))
		if err := live.TakeUpload(root, c.Name, r.Body, voice); err != nil {
			status := http.StatusUnprocessableEntity
			if errors.Is(err, live.ErrNotRunning) {
				status = http.StatusServiceUnavailable
			}
			http.Error(w, "refused: "+err.Error(), status)
			return
		}
		o.spend(c.Nonce, c.Exp)
		fmt.Fprintf(w, "accepted — nothing is sent yet: call send with %s%s\n", uploadPrefix, c.Name)
	}
}
