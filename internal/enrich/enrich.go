package enrich

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"whatskept/internal/chatdb"
)

const (
	// breakerThreshold aborts the run after this many CONSECUTIVE items
	// exhaust their transient retries — that pattern is an outage, not
	// bad files, and churning the rest of the queue would waste hours.
	breakerThreshold = 5

	progressEvery = 25

	// costLogEvery is how often a cost snapshot line lands in
	// enrich.log, so cost-per-file is reconstructable from history.
	costLogEvery = 1000
)

// logBalance records the key's remaining credits in enrich.log; a
// fetch failure is logged, never fatal — accounting must not fail runs.
func logBalance(ctx context.Context, c *Client, al *attemptLog, when string) {
	balance, err := c.Balance(ctx)
	if err != nil {
		al.line("credit balance at %s unavailable: %v", when, err)
		return
	}
	al.line("credit balance at %s usd=%.4f", when, balance)
}

// DefaultConcurrency is the in-flight OpenRouter request cap. The
// original repo defaulted to a conservative 8; we run much hotter
// because the error taxonomy absorbs pushback safely (429s retry with
// Retry-After-aware backoff, and sustained failure trips the circuit
// breaker). --concurrency overrides in either direction.
const DefaultConcurrency = 48

// FailedDir is where permanently-failing files are quarantined,
// relative to the .unenriched/ queue directory. One permanent failure
// is enough — no retry will ever help those, so no retry counter is
// needed anywhere.
const FailedDir = "failed"

// LogName is the append-only attempt log at .unenriched/enrich.log:
// one timestamped line per event across all runs. Pure observability —
// the runner never reads it (the queue directory stays the only
// control state); it exists so an operator agent can reconstruct what
// happened in previous runs (e.g. spot a file that fails transiently
// every single run) and suggest the next action.
const LogName = "enrich.log"

// attemptLog appends to the run history. A log that can't be opened
// degrades to a no-op — observability must never fail a run.
type attemptLog struct{ f *os.File }

func openAttemptLog(unenriched string) *attemptLog {
	_ = os.MkdirAll(unenriched, 0o755)
	f, err := os.OpenFile(filepath.Join(unenriched, LogName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return &attemptLog{}
	}
	return &attemptLog{f: f}
}

func (l *attemptLog) line(format string, args ...any) {
	if l.f == nil {
		return
	}
	fmt.Fprintf(l.f, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
}

func (l *attemptLog) close() {
	if l.f != nil {
		l.f.Close()
	}
}

// KindStats tallies one media kind for a run.
type KindStats struct {
	Enriched  int     // text committed, file deleted
	Failed    int     // moved to .unenriched/failed/
	Remaining int     // transient failures — still queued for the next run
	Orphaned  int     // rowid no longer in the DB — file deleted
	CostUSD   float64 // OpenRouter-reported spend, including failed attempts
}

// Stats summarizes one Run.
type Stats struct {
	Images    KindStats
	Voice     KindStats
	Documents KindStats
	FTSRows   int
}

// TotalCostUSD is the run's OpenRouter-reported spend across kinds.
func (s Stats) TotalCostUSD() float64 {
	return s.Images.CostUSD + s.Voice.CostUSD + s.Documents.CostUSD
}

// Drained reports whether the queue is fully processed (nothing left
// to retry and nothing quarantined this run).
func (s Stats) Drained() bool {
	for _, k := range []KindStats{s.Images, s.Voice, s.Documents} {
		if k.Remaining > 0 || k.Failed > 0 {
			return false
		}
	}
	return true
}

// Options configures a Run.
type Options struct {
	Root        string // workspace root: <Root>/ChatStorage.sqlite, <Root>/.unenriched/
	Client      *Client
	Concurrency int          // in-flight requests; 0 = DefaultConcurrency
	Log         func(string) // progress lines; nil = silent
	// RebuildFTS is called once at the end when anything was enriched
	// (the caller wires views.Apply; injected to keep packages
	// decoupled). Returns the FTS row count.
	RebuildFTS func(dbPath string) (int, error)
}

// item is one queued file.
type item struct {
	kind  string // "images", "voice", "documents"
	rowid int64
	path  string
}

// outcome is a worker's verdict on one item, applied by the collector.
type outcome struct {
	it      item
	write   func(context.Context, *sql.DB) error // nil when err != nil
	costUSD float64                              // spend incurred, success or not
	err     error
}

// Run drains the .unenriched/ queue. Committed work always survives:
// a hard abort or circuit-break mid-run loses nothing already written.
func Run(ctx context.Context, opts Options) (Stats, error) {
	var stats Stats
	log := opts.Log
	if log == nil {
		log = func(string) {}
	}
	dbPath := filepath.Join(opts.Root, "ChatStorage.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		return stats, errors.New("the workspace has no database yet — run `whatskept import` first")
	}

	log("Checking OpenRouter key…")
	if err := opts.Client.Preflight(ctx); err != nil {
		return stats, err
	}

	db, err := chatdb.Open(dbPath)
	if err != nil {
		return stats, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := ensureSchema(db); err != nil {
		return stats, err
	}

	unenriched := filepath.Join(opts.Root, ".unenriched")
	queue, err := scanQueue(unenriched)
	if err != nil {
		return stats, err
	}
	if len(queue) == 0 {
		log("Queue is empty — nothing to enrich.")
		return stats, nil
	}
	al := openAttemptLog(unenriched)
	defer al.close()
	al.line("run start queue=%d", len(queue))
	logBalance(ctx, opts.Client, al, "start")
	// The end-of-run balance must land even when the run is aborted or
	// the process is signalled (ctx cancelled) — use a fresh context.
	defer func() {
		endCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		logBalance(endCtx, opts.Client, al, "end")
	}()

	// Drop orphans (message deleted on device / older import) and
	// already-enriched leftovers (a crash between commit and delete)
	// without spending an API call on either.
	alive, err := loadRowidSet(db, "SELECT Z_PK FROM ZWAMESSAGE")
	if err != nil {
		return stats, err
	}
	done := map[string]map[int64]bool{}
	for kind, table := range map[string]string{
		"images": "wa_image_text", "voice": "wa_voice_text", "documents": "wa_document_text",
	} {
		if done[kind], err = loadRowidSet(db, "SELECT rowid FROM "+table); err != nil {
			return stats, err
		}
	}
	var pending []item
	for _, it := range queue {
		ks := stats.kind(it.kind)
		switch {
		case !alive[it.rowid]:
			_ = os.Remove(it.path)
			ks.Orphaned++
			al.line("%s %d orphaned (message no longer in DB; file removed)", it.kind, it.rowid)
		case done[it.kind][it.rowid]:
			_ = os.Remove(it.path)
			ks.Enriched++
			al.line("%s %d enriched (already in DB; leftover file removed)", it.kind, it.rowid)
		default:
			pending = append(pending, it)
		}
	}
	log(fmt.Sprintf("Queue: %d files to enrich.", len(pending)))

	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan item)
	results := make(chan outcome, concurrency)
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range jobs {
				results <- process(runCtx, opts.Client, it)
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, it := range pending {
			select {
			case <-runCtx.Done():
				return
			case jobs <- it:
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()

	// Collector: the only DB writer, so commits are serialized. Also
	// owns the circuit breaker and first-hard-error-wins abort.
	var hardErr error
	consecutiveTransient := 0
	processed := 0
	for res := range results {
		ks := stats.kind(res.it.kind)
		ks.CostUSD += res.costUSD
		if res.err == nil {
			err := res.write(ctx, db)
			if errors.Is(err, ErrGone) {
				res.err = err
			} else if err != nil {
				// Commit failed: keep the file — it stays queued.
				log(fmt.Sprintf("%s %d: db write failed (kept in queue): %v", res.it.kind, res.it.rowid, err))
				al.line("%s %d transient db write failed: %v (still queued)", res.it.kind, res.it.rowid, err)
				ks.Remaining++
				continue
			}
		}
		switch {
		case errors.Is(res.err, ErrGone):
			_ = os.Remove(res.it.path)
			ks.Orphaned++
			al.line("%s %d orphaned (%v)", res.it.kind, res.it.rowid, res.err)
		case errors.Is(res.err, ErrNotPDF):
			_ = os.Remove(res.it.path)
			al.line("%s %d skipped (not a PDF; file removed)", res.it.kind, res.it.rowid)
		case res.err == nil:
			_ = os.Remove(res.it.path)
			ks.Enriched++
			al.line("%s %d enriched", res.it.kind, res.it.rowid)
			consecutiveTransient = 0
			processed++
			if processed%progressEvery == 0 {
				log(fmt.Sprintf("enriched %d/%d… cost_usd=%.4f", processed, len(pending), stats.TotalCostUSD()))
			}
			if processed%costLogEvery == 0 {
				al.line("progress %d/%d cost_usd=%.4f", processed, len(pending), stats.TotalCostUSD())
			}
		case ClassOf(res.err) == ClassHard:
			if hardErr == nil {
				hardErr = res.err
			}
			cancel()
		case ClassOf(res.err) == ClassPermanent:
			if err := quarantine(res.it.path); err != nil {
				log(fmt.Sprintf("%s %d: quarantine failed (kept in queue): %v", res.it.kind, res.it.rowid, err))
				al.line("%s %d transient quarantine failed: %v (still queued)", res.it.kind, res.it.rowid, err)
				ks.Remaining++
			} else {
				log(fmt.Sprintf("%s %d: permanent failure, moved to failed/: %v", res.it.kind, res.it.rowid, res.err))
				al.line("%s %d failed %v -> failed/", res.it.kind, res.it.rowid, res.err)
				ks.Failed++
			}
			consecutiveTransient = 0
		default: // transient, retries exhausted — stays queued
			if runCtx.Err() == nil {
				log(fmt.Sprintf("%s %d: transient failure (still queued): %v", res.it.kind, res.it.rowid, res.err))
				al.line("%s %d transient %v (still queued)", res.it.kind, res.it.rowid, res.err)
			}
			ks.Remaining++
			consecutiveTransient++
			if consecutiveTransient >= breakerThreshold && hardErr == nil {
				hardErr = fmt.Errorf(
					"aborting: %d consecutive transient failures — OpenRouter or the model looks down; re-run later (last: %v)",
					consecutiveTransient, res.err)
				cancel()
			}
		}
	}
	if hardErr != nil {
		al.line("run aborted cost_usd=%.4f: %v", stats.TotalCostUSD(), hardErr)
		return stats, hardErr
	}
	if ctx.Err() != nil {
		al.line("run interrupted cost_usd=%.4f", stats.TotalCostUSD())
		return stats, ctx.Err()
	}

	if opts.RebuildFTS != nil && (stats.Images.Enriched+stats.Voice.Enriched+stats.Documents.Enriched) > 0 {
		log("Rebuilding full-text index…")
		db.Close() // RebuildFTS opens its own connection
		n, err := opts.RebuildFTS(dbPath)
		if err != nil {
			return stats, fmt.Errorf("rebuild FTS: %w", err)
		}
		stats.FTSRows = n
		al.line("fts rebuilt rows=%d", n)
	}
	al.line("run done enriched=%d failed=%d remaining=%d orphaned=%d cost_usd=%.4f images_usd=%.4f voice_usd=%.4f documents_usd=%.4f",
		stats.Images.Enriched+stats.Voice.Enriched+stats.Documents.Enriched,
		stats.Images.Failed+stats.Voice.Failed+stats.Documents.Failed,
		stats.Images.Remaining+stats.Voice.Remaining+stats.Documents.Remaining,
		stats.Images.Orphaned+stats.Voice.Orphaned+stats.Documents.Orphaned,
		stats.TotalCostUSD(), stats.Images.CostUSD, stats.Voice.CostUSD, stats.Documents.CostUSD)
	return stats, nil
}

// kind returns the mutable per-kind stats bucket.
func (s *Stats) kind(k string) *KindStats {
	switch k {
	case "images":
		return &s.Images
	case "voice":
		return &s.Voice
	default:
		return &s.Documents
	}
}

// ErrGone reports a file whose text is no longer wanted: its message
// was deleted, or the other enricher finished it first.
var ErrGone = errors.New("message deleted, or file already enriched")

// ErrNotPDF reports a queued document there is no text to extract from.
var ErrNotPDF = errors.New("not a PDF")

// save wraps the write of an item's text. The message may have been
// deleted during the API call; its text must not outlive it.
func (it item) save(insert func(*sql.Tx) error) func(context.Context, *sql.DB) error {
	return func(ctx context.Context, db *sql.DB) error {
		return chatdb.Write(ctx, db, func(tx *sql.Tx) error {
			var n int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM ZWAMESSAGE WHERE Z_PK = ? AND ZMESSAGETYPE IS NOT 14`,
				it.rowid).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return ErrGone
			}
			return insert(tx)
		})
	}
}

// process runs one item's engine call and returns the DB write to apply.
func process(ctx context.Context, c *Client, it item) outcome {
	if ctx.Err() != nil {
		return outcome{it: it, err: ctx.Err()}
	}
	data, err := os.ReadFile(it.path)
	if errors.Is(err, os.ErrNotExist) {
		return outcome{it: it, err: ErrGone}
	}
	if err != nil {
		return outcome{it: it, err: &Error{Class: ClassPermanent, Msg: "read file: " + err.Error()}}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	switch it.kind {
	case "images":
		res, cost, err := describeImage(ctx, c, strings.TrimPrefix(filepath.Ext(it.path), "."), data)
		if err != nil {
			return outcome{it: it, costUSD: cost, err: err}
		}
		return outcome{it: it, costUSD: cost, write: it.save(func(tx *sql.Tx) error {
			// A video's speech is a transcript like a voice note's, so
			// it joins the same searchable surface.
			if res.Speech != "" {
				if _, err := tx.Exec(`INSERT OR REPLACE INTO wa_voice_text
					(rowid, transcript, language, duration_sec, model, generated_at)
					VALUES (?, ?, '', NULL, ?, ?)`,
					it.rowid, res.Speech, ImageModel, now); err != nil {
					return err
				}
			}
			_, err := tx.Exec(`INSERT OR REPLACE INTO wa_image_text
				(rowid, ocr_text, description, language, source, model, generated_at)
				VALUES (?, ?, ?, '', 'cloud', ?, ?)`,
				it.rowid, res.OCRText, res.Description, ImageModel, now)
			return err
		})}
	case "voice":
		transcript, cost, err := transcribeVoice(ctx, c, data)
		if err != nil {
			return outcome{it: it, costUSD: cost, err: err}
		}
		return outcome{it: it, costUSD: cost, write: it.save(func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT OR REPLACE INTO wa_voice_text
				(rowid, transcript, language, duration_sec, model, generated_at)
				VALUES (?, ?, '', NULL, ?, ?)`,
				it.rowid, transcript, VoiceModel, now)
			return err
		})}
	default: // documents
		if !bytes.HasPrefix(data, []byte("%PDF")) {
			return outcome{it: it, err: ErrNotPDF}
		}
		res, cost, err := extractDocument(ctx, c, filepath.Base(it.path), data)
		if err != nil {
			return outcome{it: it, costUSD: cost, err: err}
		}
		return outcome{it: it, costUSD: cost, write: it.save(func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT OR REPLACE INTO wa_document_text
				(rowid, text, page_count, method, generated_at)
				VALUES (?, ?, ?, ?, ?)`,
				it.rowid, res.Text, res.PageCount, res.Method, now)
			return err
		})}
	}
}

// scanQueue lists the pending files: numeric-stem files directly in the
// three kind directories. failed/ and anything unrecognised is left
// alone — we never touch files we didn't put there.
func scanQueue(unenriched string) ([]item, error) {
	var out []item
	for _, kind := range []string{"media", "voice", "documents"} {
		dir := filepath.Join(unenriched, kind)
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		k := kind
		if kind == "media" {
			k = "images"
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			rowid, err := strconv.ParseInt(stem, 10, 64)
			if err != nil {
				continue
			}
			out = append(out, item{kind: k, rowid: rowid, path: filepath.Join(dir, e.Name())})
		}
	}
	return out, nil
}

// quarantine moves a permanently-failed file to <dir>/failed/<name>.
func quarantine(path string) error {
	dir := filepath.Join(filepath.Dir(path), FailedDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.Rename(path, filepath.Join(dir, filepath.Base(path)))
}

func loadRowidSet(db *sql.DB, query string) (map[int64]bool, error) {
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// ensureSchema creates the enrichment tables. The FTS rebuild (in the
// views package) probes for exactly these names and folds their text
// into messages_fts.
func ensureSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS wa_image_text (
			rowid        INTEGER PRIMARY KEY,
			ocr_text     TEXT,
			description  TEXT,
			language     TEXT,
			source       TEXT,
			model        TEXT,
			generated_at TEXT
		);
		CREATE TABLE IF NOT EXISTS wa_voice_text (
			rowid        INTEGER PRIMARY KEY,
			transcript   TEXT,
			language     TEXT,
			duration_sec REAL,
			model        TEXT,
			generated_at TEXT
		);
		CREATE TABLE IF NOT EXISTS wa_document_text (
			rowid        INTEGER PRIMARY KEY,
			text         TEXT,
			page_count   INTEGER,
			method       TEXT,
			generated_at TEXT
		);`)
	return err
}
