package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jokull/udl/internal/backoff"
	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/failure"
	"github.com/jokull/udl/internal/newznab"
	"github.com/jokull/udl/internal/nntp"
	"github.com/jokull/udl/internal/nzb"
	"github.com/jokull/udl/internal/organize"
	"github.com/jokull/udl/internal/parser"
	"github.com/jokull/udl/internal/postprocess"
	"github.com/jokull/udl/internal/quality"
	"github.com/jokull/udl/internal/rangefetch"
)

// DownloadEngine abstracts the NNTP download engine for testing.
type DownloadEngine interface {
	Download(ctx context.Context, n *nzb.NZB, outputDir string, progressFn func(nntp.Progress) bool) ([]string, error)
	Close()
}

// PoolStatuser is optionally implemented by DownloadEngine to expose provider health.
type PoolStatuser interface {
	PoolStatuses() []nntp.PoolStatus
}

// Downloader picks items from the download queue and processes them.
// Uses a worker pool for NNTP/Plex downloads and a separate worker for
// post-processing. The pool prevents a single hung item (e.g. a wedged
// cross-device copy) from blocking the entire queue: other workers keep
// consuming while one item is stuck. Each item gets its own context so
// timeouts and cancellation are per-item, not per-queue.
type Downloader struct {
	svc           *Service
	engine        DownloadEngine
	indexers      []*newznab.Client
	downloadCh    chan database.QueueItem // buffered, cap 32, for queued items
	postProcessCh chan database.QueueItem // buffered, cap 8, for post_processing items
	stop          chan struct{}
	stopOnce      sync.Once
	paused        atomic.Bool
	// downloadWorkers is the number of concurrent download worker goroutines.
	// Defaults to 4; configurable via daemon.download_workers.
	downloadWorkers int
	// inFlight holds the items a worker is busy with (see claim). The watchdog
	// re-enqueues pending items every 30s, so without it two workers could end
	// up in the same download folder. It is also what tells a running download
	// from an abandoned one: a timer cannot.
	inFlight sync.Map
	// plexFetch transfers Plex friend media with validated, resumable range
	// requests (see internal/rangefetch).
	plexFetch *rangefetch.Fetcher
	// lastPrune throttles pruning of the logs in the watchdog.
	lastPrune time.Time
	// step is called after each step whose completion is safely stored. Tests
	// use it to stop the pipeline there.
	step func(string)
}

func (d *Downloader) at(step string) {
	if d.step != nil {
		d.step(step)
	}
}

// claim reserves an item for the calling worker. It returns false if another
// worker has it.
func (d *Downloader) claim(item database.QueueItem) (release func(), ok bool) {
	key := queueKey(item)
	if _, taken := d.inFlight.LoadOrStore(key, struct{}{}); taken {
		return nil, false
	}
	return func() { d.inFlight.Delete(key) }, true
}

func queueKey(item database.QueueItem) string {
	return item.Category + ":" + strconv.FormatInt(item.MediaID, 10)
}

// current re-reads an item that may have been cancelled, finished or grabbed
// again since it was put in a channel. It returns false if there is nothing to
// do for it in the given statuses now.
func (d *Downloader) current(item database.QueueItem, statuses ...string) (database.QueueItem, bool) {
	now, err := d.svc.db.QueueItem(item.Category, item.MediaID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			d.svc.log.Warn("could not read queue item, skipping", "category", item.Category, "media_id", item.MediaID, "error", err)
		}
		return item, false
	}
	return *now, !now.Waiting && slices.Contains(statuses, now.Status)
}

// stopping reports that the daemon is shutting down, as opposed to an item
// running out of time. Nothing may be concluded from work it cut short.
func stopping(ctx context.Context) bool { return errors.Is(ctx.Err(), context.Canceled) }

// Pause pauses the download queue processing.
func (d *Downloader) Pause() { d.paused.Store(true) }

// Resume resumes the download queue processing.
func (d *Downloader) Resume() { d.paused.Store(false) }

// IsPaused returns whether the downloader is paused.
func (d *Downloader) IsPaused() bool { return d.paused.Load() }

// NewDownloader creates a downloader with NNTP engine initialized from config providers.
func NewDownloader(svc *Service, log *slog.Logger) *Downloader {
	cfg := svc.cfg
	providers := make([]nntp.ProviderConfig, len(cfg.Usenet.Providers))
	for i, p := range cfg.Usenet.Providers {
		providers[i] = nntp.ProviderConfig{
			Name:        p.Name,
			Host:        p.Host,
			Port:        p.Port,
			TLS:         p.TLS,
			Username:    p.Username,
			Password:    p.Password,
			Connections: p.Connections,
			Level:       p.Level,
		}
	}
	engine := nntp.NewEngine(providers, log)

	return &Downloader{
		svc:             svc,
		engine:          engine,
		indexers:        svc.indexers,
		downloadCh:      make(chan database.QueueItem, 32),
		postProcessCh:   make(chan database.QueueItem, 8),
		stop:            make(chan struct{}),
		downloadWorkers: cfg.Daemon.DownloadWorkers,
		plexFetch:       newPlexFetcher(),
	}
}

// NewDownloaderWithEngine creates a Downloader with a custom DownloadEngine.
// Used in tests to inject a fake engine that doesn't require real NNTP providers.
func NewDownloaderWithEngine(svc *Service, engine DownloadEngine) *Downloader {
	return &Downloader{
		svc:             svc,
		engine:          engine,
		downloadCh:      make(chan database.QueueItem, 32),
		postProcessCh:   make(chan database.QueueItem, 8),
		stop:            make(chan struct{}),
		downloadWorkers: 4,
		plexFetch:       newPlexFetcher(),
	}
}

// Enqueue sends a queue item to the appropriate worker channel based on status.
// Non-blocking — drops the item if the channel is full (watchdog will recover it).
func (d *Downloader) Enqueue(item database.QueueItem) {
	ch := d.downloadCh
	if item.Status == "post_processing" {
		ch = d.postProcessCh
	}
	select {
	case ch <- item:
	default:
		d.svc.log.Debug("channel full, watchdog will pick up", "title", item.Title)
	}
}

// Start begins processing downloads. Non-blocking — runs worker and watchdog goroutines.
// On startup, resets any downloads stuck in 'downloading' from a previous run.
func (d *Downloader) Start(ctx context.Context) {
	cfg := d.svc.cfg
	db := d.svc.db

	d.recoverInterrupted()

	// Clean up stale .udl-tmp files from interrupted imports (runs in background
	// because filepath.Walk on a large external library can take minutes).
	if cfg != nil {
		go func() {
			if n := organize.CleanStaleTmpFiles(cfg.Library.Movies, cfg.Library.TV); n > 0 {
				d.svc.log.Warn("cleaned stale .udl-tmp files from previous crash", "count", n)
			}
		}()
	}

	// Scan DB for pending items and seed the channel.
	if pending, err := db.PendingMedia(); err != nil {
		d.svc.log.Error("downloader: failed to query pending media on startup", "error", err)
	} else {
		d.svc.log.Info("downloader: seeding work channel", "pending", len(pending))
		for _, item := range pending {
			if item.Waiting {
				continue
			}
			if item.Status == "post_processing" {
				d.svc.log.Info("resuming post-processing from previous run", "title", item.Title)
			}
			d.Enqueue(item)
		}
	}

	// Download worker pool: N workers consume from downloadCh in parallel.
	// A hung item (wedged copy, stuck HTTP read) blocks only its own worker;
	// the rest of the queue keeps draining. Default 4, configurable.
	n := d.downloadWorkers
	if n < 1 {
		n = 4
	}
	d.svc.log.Info("downloader: starting worker pool", "workers", n)
	for i := 0; i < n; i++ {
		go d.downloadWorker(ctx)
	}
	// Post-process worker: picks up post_processing items, runs PAR2/RAR/import.
	go d.postProcessWorker(ctx)

	// Watchdog goroutine: 30s tick, re-enqueues missed items and finished waits.
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-d.stop:
				return
			case <-ticker.C:
				d.watchdog()
			}
		}
	}()
}

// recoverInterrupted picks up what the previous run left unfinished: downloads
// go back in the queue, and folders of completed ones are removed. Items in
// post_processing need nothing: their files are on disk.
func (d *Downloader) recoverInterrupted() {
	if n, err := d.svc.db.RequeueInterrupted(); err != nil {
		d.svc.log.Error("failed to requeue interrupted downloads", "error", err)
	} else if n > 0 {
		d.svc.log.Info("requeued interrupted downloads", "count", n)
	}
	if d.svc.cfg == nil || d.svc.cfg.Paths.Incomplete == "" {
		return
	}
	dirs, _ := os.ReadDir(d.svc.cfg.Paths.Incomplete)
	for _, dir := range dirs {
		category, id, ok := parseIncompleteDirName(dir.Name())
		if !ok || !dir.IsDir() {
			continue
		}
		if item, err := d.svc.db.QueueItem(category, id); err == nil && item.Status == "downloaded" {
			d.svc.log.Info("removing folder of a completed download", "dir", dir.Name())
			_ = os.RemoveAll(filepath.Join(d.svc.cfg.Paths.Incomplete, dir.Name()))
		}
	}
}

// Stop signals the downloader to stop. Safe to call multiple times.
// Drains both channels to prevent goroutine leaks from blocked senders.
func (d *Downloader) Stop() {
	d.stopOnce.Do(func() {
		close(d.stop)
		// Drain channels so any goroutines blocked on send can proceed.
		for {
			select {
			case <-d.downloadCh:
			case <-d.postProcessCh:
			default:
				d.engine.Close()
				return
			}
		}
	})
}

// watchdog re-enqueues pending items that no worker has: missed because a
// channel was full, or done waiting for their next try.
// Note: failed items are NOT auto-reset here. failAndRetry() handles immediate
// re-search on failure. Items that exhaust all releases stay 'failed' until the
// next scheduler sweep finds new indexer results.
func (d *Downloader) watchdog() {
	// Keep the evidence bounded without hiding recent behaviour.
	if d.lastPrune.IsZero() || time.Since(d.lastPrune) > 6*time.Hour {
		d.lastPrune = time.Now()
		if _, err := d.svc.db.PruneTransitions(90 * 24 * time.Hour); err != nil {
			d.svc.log.Warn("watchdog: prune status log failed", "error", err)
		}
		if n, err := d.svc.db.PruneServerAttempts(90 * 24 * time.Hour); err != nil {
			d.svc.log.Warn("watchdog: prune server attempts failed", "error", err)
		} else if n > 0 {
			d.svc.log.Info("watchdog: pruned server attempts", "rows", n)
		}
	}

	pending, err := d.svc.db.PendingMedia()
	if err != nil {
		d.svc.log.Error("watchdog: query pending", "error", err)
		return
	}
	for _, item := range pending {
		if _, busy := d.inFlight.Load(queueKey(item)); !busy && !item.Waiting {
			d.Enqueue(item)
		}
	}
}

// downloadWorker processes queued items: NNTP download or Plex stream.
// Each item gets a 4-hour timeout to prevent indefinite hangs.
// Multiple workers run in parallel; the inFlight map guarantees each item
// is processed by at most one worker even when the watchdog re-enqueues it.
func (d *Downloader) downloadWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.stop:
			return
		case item := <-d.downloadCh:
			// Wait while paused — re-check every 2s.
			for d.paused.Load() {
				select {
				case <-ctx.Done():
					return
				case <-d.stop:
					return
				case <-time.After(2 * time.Second):
				}
			}
			release, ok := d.claim(item)
			if !ok {
				continue
			}
			itemCtx, cancel := context.WithTimeout(ctx, 4*time.Hour)
			d.processDownload(itemCtx, item)
			cancel()
			release()
			// Hand over only now: the other worker cannot claim it earlier.
			if item, ok := d.current(item, "post_processing"); ok {
				d.Enqueue(item)
			}
		}
	}
}

// postProcessWorker processes post_processing items: PAR2/RAR/import.
// Each item gets a 2-hour timeout (par2 has its own 30min timeout as first line of defense).
func (d *Downloader) postProcessWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.stop:
			return
		case item := <-d.postProcessCh:
			for d.paused.Load() {
				select {
				case <-ctx.Done():
					return
				case <-d.stop:
					return
				case <-time.After(2 * time.Second):
				}
			}
			release, ok := d.claim(item)
			if !ok {
				continue
			}
			itemCtx, cancel := context.WithTimeout(ctx, 2*time.Hour)
			d.processPostProcessing(itemCtx, item)
			cancel()
			release()
		}
	}
}

// processDownload handles a single download item (NNTP or Plex).
func (d *Downloader) processDownload(ctx context.Context, item database.QueueItem) {
	if ctx.Err() != nil {
		return
	}
	item, ok := d.current(item, "queued", "downloading")
	if !ok {
		return
	}
	d.svc.log.Info("download worker: processing", "category", item.Category, "media_id", item.MediaID, "title", item.Title, "status", item.Status)

	var err error
	if isPlexSource(item) {
		err = d.processPlexDownload(ctx, item)
	} else {
		err = d.processUsenetDownload(ctx, item)
	}
	d.logOutcome(ctx, item, "download failed", err)
}

func (d *Downloader) logOutcome(ctx context.Context, item database.QueueItem, msg string, err error) {
	switch {
	case err == nil:
	case stopping(ctx):
		d.svc.log.Info("interrupted by shutdown, will resume", "category", item.Category, "media_id", item.MediaID, "title", item.Title)
	default:
		d.svc.log.Error(msg, "category", item.Category, "media_id", item.MediaID, "title", item.Title, "error", err)
	}
}

// processPostProcessing handles a single post_processing item: unpack and
// import a finished download, or carry on where a previous try stopped.
func (d *Downloader) processPostProcessing(ctx context.Context, item database.QueueItem) {
	if ctx.Err() != nil {
		return
	}
	item, ok := d.current(item, "post_processing")
	if !ok {
		return
	}
	d.svc.log.Info("post-process worker: processing", "category", item.Category, "media_id", item.MediaID, "title", item.Title)
	d.logOutcome(ctx, item, "post-processing failed", d.postProcess(ctx, item))
}

func (d *Downloader) postProcess(ctx context.Context, item database.QueueItem) error {
	dlDir := d.downloadDir(item)
	if _, err := os.Stat(dlDir); os.IsNotExist(err) {
		if !exists(d.svc.cfg.Paths.Incomplete) {
			// The whole drive is gone; the download is probably still on it.
			return d.deferPostProcessing(item, fmt.Errorf("%s is not there", d.svc.cfg.Paths.Incomplete))
		}
		return d.failAs(item, failure.Local, "post-process: download directory missing")
	}
	if rec := readImportRecord(dlDir); rec != nil && !exists(rec.Source) && exists(rec.Dest) {
		d.svc.log.Info("post-process: file already imported, completing", "title", item.Title, "path", rec.Dest)
		return d.finishImport(ctx, item, *rec, dlDir)
	}
	if isPlexSource(item) {
		file := finishedPlexFile(dlDir)
		if file == "" {
			return d.failAs(item, failure.Local, "post-process: plex download missing", dlDir)
		}
		return d.importToLibrary(ctx, item, file, nil, d.plexQuality(item), dlDir)
	}
	return d.unpackAndImport(ctx, item, dlDir)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// readManifestPassword reads the saved manifest.nzb in a download directory
// and extracts the archive password from NZB metadata, if present.
func (d *Downloader) readManifestPassword(dlDir string) string {
	data, err := os.ReadFile(filepath.Join(dlDir, "manifest.nzb"))
	if err != nil {
		return ""
	}
	parsed, err := nzb.Parse(bytes.NewReader(data))
	if err != nil {
		return ""
	}
	pw := parsed.Password()
	if pw != "" {
		d.svc.log.Info("recovered NZB password from manifest", "dir", filepath.Base(dlDir))
	}
	return pw
}

// processUsenetDownload handles the NNTP download phase only. It leaves the
// item in post_processing for the other worker.
func (d *Downloader) processUsenetDownload(ctx context.Context, item database.QueueItem) error {
	// 1. Update status to "downloading".
	if err := d.svc.db.UpdateMediaDownloadStatus(item.Category, item.MediaID, "downloading"); err != nil {
		return fmt.Errorf("update status to downloading: %w", err)
	}

	d.at("started")

	// 2. Check disk space before starting.
	if item.SizeBytes.Valid {
		if err := checkDiskSpace(d.svc.cfg.Paths.Incomplete, item.SizeBytes.Int64, 2); err != nil {
			return d.failAs(item, failure.Local, err.Error())
		}
	}

	// 3. Fetch NZB bytes from the item's nzb_url.
	if !item.NzbURL.Valid || item.NzbURL.String == "" {
		return d.failAs(item, failure.Client, "download has no NZB URL")
	}
	nzbURL := item.NzbURL.String

	nzbData, err := d.fetchNZB(ctx, nzbURL)
	if err != nil {
		if stopping(ctx) {
			return err
		}
		return d.failAndRetryAs(item, classifyError(err), fmt.Sprintf("fetch NZB: %v", err))
	}

	// 4. Parse NZB XML.
	parsed, err := nzb.Parse(bytes.NewReader(nzbData))
	if err != nil {
		return d.failAndRetryAs(item, failure.Content, fmt.Sprintf("parse NZB: %v", err))
	}
	d.svc.log.Info("usenet: starting NNTP download", "title", item.Title, "files", len(parsed.Files))

	// 5. Create download directory under incomplete.
	dlDir := d.downloadDir(item)

	// If the dir exists with a different release, clean it to avoid mixed files.
	d.cleanStaleDownloadDir(dlDir, nzbData)

	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		return d.failAs(item, failure.Local, fmt.Sprintf("create download dir: %v", err), dlDir)
	}

	// Extract password from NZB metadata (if present).
	nzbPassword := parsed.Password()
	if nzbPassword != "" {
		d.svc.log.Info("NZB contains archive password", "title", item.Title)
	}

	// Save NZB for potential resume (includes password metadata).
	_ = os.WriteFile(filepath.Join(dlDir, "manifest.nzb"), nzbData, 0o644)

	// 6. NNTP Download with progress callback and health abort.
	var healthAborted bool
	var lastFailedSegments int
	progressFn := func(p nntp.Progress) bool {
		if p.TotalSegments == 0 {
			return true
		}
		lastFailedSegments = p.FailedSegments
		progress := float64(p.DoneSegments) / float64(p.TotalSegments) * 100
		_ = d.svc.db.UpdateMediaProgress(item.Category, item.MediaID, progress, p.BytesDownloaded)
		// Health check: after 100 segments, abort if >50% failed.
		processed := p.DoneSegments + p.FailedSegments
		if processed >= 100 && p.FailedSegments > processed/2 {
			d.svc.log.Warn("health abort: too many segment failures",
				"title", item.Title, "done", p.DoneSegments, "failed", p.FailedSegments, "total", p.TotalSegments)
			healthAborted = true
			return false
		}
		return true
	}

	// Segment health is written when a download ends, so finding it means this
	// release is all here and only the handover was lost.
	if readSegmentHealth(dlDir) < 0 {
		_, err = d.engine.Download(ctx, parsed, dlDir, progressFn)
	} else {
		lastFailedSegments = readSegmentHealth(dlDir)
	}
	if stopping(ctx) {
		return ctx.Err() // whatever the engine says, it was cut short
	}
	if healthAborted {
		return d.failAndRetryAs(item, failure.Missing, fmt.Sprintf("health abort: %d%% segments expired", 100), dlDir)
	}
	if err != nil {
		if strings.Contains(err.Error(), "segments failed") {
			d.svc.log.Warn("some segments failed, proceeding to PAR2 repair", "title", item.Title, "error", err)
		} else {
			return d.failAndRetryAs(item, classifyError(err), fmt.Sprintf("NNTP download: %v", err), dlDir)
		}
	}

	// Save segment health for resume (post-process worker reads this).
	saveSegmentHealth(dlDir, lastFailedSegments)
	d.at("fetched")

	// 7. Update status to "post_processing".
	if err := d.svc.db.UpdateMediaDownloadStatus(item.Category, item.MediaID, "post_processing"); err != nil {
		return fmt.Errorf("update status to post_processing: %w", err)
	}
	d.at("handed to post-processing")
	return nil
}

// downloadDir returns the path to the incomplete directory for this item. Plex
// and Usenet downloads never share files, so they have separate ones.
func (d *Downloader) downloadDir(item database.QueueItem) string {
	name := fmt.Sprintf("%s-%d", item.Category, item.MediaID)
	if isPlexSource(item) {
		name = "plex-" + name
	}
	return filepath.Join(d.svc.cfg.Paths.Incomplete, name)
}

// cleanStaleDownloadDir removes the download directory if it contains a manifest.nzb
// from a different release than the current one. This prevents files from two different
// releases mixing in the same directory (e.g. after a retry picks a different release).
// If the manifest matches or doesn't exist, the directory is left intact for resume.
func (d *Downloader) cleanStaleDownloadDir(dlDir string, currentNZB []byte) {
	oldManifest, err := os.ReadFile(filepath.Join(dlDir, "manifest.nzb"))
	if err != nil {
		return // no existing manifest — fresh dir or already clean
	}
	if bytes.Equal(oldManifest, currentNZB) {
		return // same release — safe to resume
	}
	d.svc.log.Info("download dir contains different release, cleaning", "dir", filepath.Base(dlDir))
	if err := os.RemoveAll(dlDir); err != nil {
		d.svc.log.Warn("failed to clean stale download dir", "dir", dlDir, "error", err)
	}
}

// checkDiskSpace verifies that there's enough free space at path for the download.
// multiplier controls the size factor: use 2 for Usenet (download + extraction),
// 1 for Plex (just the library copy). Always adds 1GB margin.
// Returns nil if size is unknown (0) or if the check can't be performed.
func checkDiskSpace(path string, requiredBytes int64, multiplier int) error {
	if requiredBytes <= 0 {
		return nil // size unknown, skip check
	}
	if multiplier <= 0 {
		multiplier = 2
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return nil // can't check, proceed
	}
	available := int64(stat.Bavail) * int64(stat.Bsize)
	needed := requiredBytes*int64(multiplier) + 1<<30 // Nx size + 1GB margin
	if available < needed {
		return fmt.Errorf("insufficient disk space: %d MB available, need ~%d MB",
			available>>20, needed>>20)
	}
	return nil
}

// newPlexFetcher builds the transport used for Plex friend downloads.
//
// The retry budget is sized to the failure actually observed in production:
// Stradivarius truncates most responses around 704 KiB, so a 2 MiB block
// typically needs three or four requests. Allowing more attempts per block
// than the default lets a block complete in one Run instead of leaving a
// partial block for the next (30s-backoff) item attempt.
func newPlexFetcher() *rangefetch.Fetcher {
	f := rangefetch.New(&http.Client{Timeout: 10 * time.Minute})
	f.Retry = rangefetch.RetryPolicy{
		Attempts: 6,
		Base:     500 * time.Millisecond,
		Max:      15 * time.Second,
	}
	return f
}

// Plex download tuning.
const (
	// plexBlockSize is the verified-transfer granularity for Plex downloads; it
	// matches the shadow cache so both share one transport.
	plexBlockSize = rangefetch.DefaultBlockSize
	// Consecutive interruptions of one download back off exponentially. A
	// source that keeps closing the connection early is retried, but not
	// forever: after maxPlexRetries without any new bytes the partial is
	// discarded and the item fails so the scheduler can try another source.
	maxPlexRetries = 8
)

// plexBackoff paces resumes of an interrupted Plex download.
var plexBackoff = backoff.Policy{Base: 30 * time.Second, Max: 30 * time.Minute}

// isPlexSource reports whether a queue item came from a Plex friend rather
// than Usenet.
func isPlexSource(item database.QueueItem) bool {
	return item.Source.Valid && item.Source.String == "plex"
}

// plexServerName extracts the friend's server name from a Plex queue item.
// The downloader carries it as the "nzb name" (e.g. "plex:Vader") because a
// Plex download has no release title.
func plexServerName(item database.QueueItem) string {
	if !item.NzbName.Valid {
		return ""
	}
	return strings.TrimPrefix(item.NzbName.String, "plex:")
}

// classifyPlexFailure decides whether a failure is the server's fault. Only
// FailureTransport counts against a server's reputation — a friend hosting a
// file that will not post-process, or one whose sharing is misconfigured, must
// not be recorded as flaky.
func classifyPlexFailure(err error) failure.Class {
	if err == nil {
		return failure.Unknown
	}
	var he *rangefetch.HTTPError
	if errors.As(err, &he) {
		switch he.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return failure.Permission
		case http.StatusNotFound, http.StatusGone:
			return failure.Missing
		}
	}
	switch {
	case errors.Is(err, rangefetch.ErrResourceChanged),
		errors.Is(err, rangefetch.ErrRangeBeyondEOF):
		return failure.Missing
	case errors.Is(err, rangefetch.ErrSizeMismatch):
		return failure.Content
	default:
		return failure.Transport
	}
}

// classifyError maps a download-side error onto the shared failure taxonomy.
//
// It reads the typed errors the lower layers already return (rangefetch's
// HTTPError, newznab's retryable/invalid/permanent kinds, the nntp engine's
// article-not-found) rather than matching on message text, so that a change of
// wording cannot silently move a failure into the wrong bucket.
func classifyError(err error) failure.Class {
	if err == nil {
		return failure.Unknown
	}

	var he *rangefetch.HTTPError
	if errors.As(err, &he) {
		switch {
		case he.StatusCode == http.StatusUnauthorized, he.StatusCode == http.StatusForbidden:
			return failure.Permission
		case he.StatusCode == http.StatusNotFound, he.StatusCode == http.StatusGone:
			return failure.Missing
		case he.StatusCode == http.StatusTooManyRequests, he.StatusCode >= 500:
			return failure.Transport
		case he.StatusCode >= 400:
			return failure.Client
		}
	}

	var ne *newznab.Error
	if errors.As(err, &ne) {
		switch ne.Kind {
		case newznab.Retryable:
			// The indexer or the network hiccuped; the release is not implicated.
			return failure.Transport
		case newznab.Invalid:
			// The server refused our request — credentials, headers, or a URL
			// we built wrong. Never the release's fault.
			return failure.Permission
		case newznab.Permanent:
			return failure.Missing
		}
	}

	if nntp.IsArticleNotFound(err) {
		return failure.Missing
	}

	switch {
	case errors.Is(err, rangefetch.ErrResourceChanged), errors.Is(err, rangefetch.ErrRangeBeyondEOF):
		return failure.Missing
	case errors.Is(err, rangefetch.ErrSizeMismatch):
		return failure.Content
	case errors.Is(err, rangefetch.ErrShortRead), errors.Is(err, rangefetch.ErrUnknownSize),
		errors.Is(err, rangefetch.ErrRangeIgnored), errors.Is(err, rangefetch.ErrMalformedContentRange),
		errors.Is(err, rangefetch.ErrRangeMismatch):
		return failure.Transport
	}
	return failure.Unknown
}

// isDBClosedErr reports a write that failed only because the database was
// already closed during shutdown. Such writes are best-effort: an interrupted
// download's resume sidecar is on disk, and startup resets anything left in
// 'downloading' back to 'queued', so this is not worth an operator's attention.
func isDBClosedErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sql.ErrConnDone) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "database is closed")
}

// recordPlexAttempt appends one server_attempts row. Failure to record is
// logged but never returned: reputation is advisory.
func (d *Downloader) recordPlexAttempt(item database.QueueItem, started time.Time, startBytes, endBytes, total int64, outcome string, class failure.Class, errMsg string) {
	server := plexServerName(item)
	if server == "" {
		return
	}
	verified := endBytes - startBytes
	if verified < 0 {
		verified = 0
	}
	if err := d.svc.db.RecordServerAttempt(database.ServerAttempt{
		Server:        server,
		Category:      item.Category,
		MediaID:       item.MediaID,
		Title:         item.Title,
		StartedAt:     started,
		EndedAt:       time.Now(),
		BytesVerified: verified,
		BytesTotal:    total,
		Outcome:       outcome,
		FailureClass:  class,
		Error:         errMsg,
	}); err != nil {
		if isDBClosedErr(err) {
			d.svc.log.Debug("server attempt not recorded (daemon shutting down)", "server", server)
			return
		}
		d.svc.log.Warn("failed to record server attempt", "server", server, "error", err)
	}
}

// processPlexDownload handles downloads from Plex friends' servers.
//
// The transfer is a sequence of validated range requests written into a
// persistent partial file. A source that closes the connection early (the
// usual Stradivarius failure) costs at most the in-flight block: the next
// attempt resumes from the last verified offset instead of restarting at byte
// zero, which is what made these downloads burn bandwidth and grab budget.
func (d *Downloader) processPlexDownload(ctx context.Context, item database.QueueItem) error {
	if err := d.svc.db.UpdateMediaDownloadStatus(item.Category, item.MediaID, "downloading"); err != nil {
		return fmt.Errorf("update status to downloading: %w", err)
	}

	// Check disk space before starting. Plex needs 1x size (stream + library copy on same volume).
	if item.SizeBytes.Valid {
		if err := checkDiskSpace(d.svc.cfg.Paths.Incomplete, item.SizeBytes.Int64, 1); err != nil {
			return d.failAs(item, failure.Local, err.Error())
		}
	}

	if !item.NzbURL.Valid || item.NzbURL.String == "" {
		return d.failAs(item, failure.Client, "plex download has no URL")
	}
	dlURL := item.NzbURL.String
	started := time.Now()

	downloadDir := d.downloadDir(item)
	if file := finishedPlexFile(downloadDir); file != "" {
		if info, err := os.Stat(file); err == nil && item.SizeBytes.Valid && info.Size() == item.SizeBytes.Int64 {
			d.svc.log.Info("plex download: already complete", "title", item.Title)
			return d.importPlexDownload(ctx, item, file, downloadDir)
		}
		_ = os.Remove(file) // some other copy
	}
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		return d.failAs(item, failure.Local, fmt.Sprintf("create download dir: %v", err), downloadDir)
	}

	res, err := d.plexResource(ctx, item, dlURL)
	if err != nil {
		if stopping(ctx) {
			return err
		}
		outcome := database.OutcomeFailed
		if rangefetch.Retryable(err) {
			// The attempt itself still happened and still failed on transport;
			// record it before deferring so the breaker can see a bad run.
			d.recordPlexAttempt(item, started, 0, 0, 0, database.OutcomeInterrupted,
				classifyPlexFailure(err), err.Error())
			return d.deferPlexRetry(item, fmt.Sprintf("probe: %v", err), 0)
		}
		d.recordPlexAttempt(item, started, 0, 0, 0, outcome, classifyPlexFailure(err), err.Error())
		return d.failAs(item, classifyPlexFailure(err), fmt.Sprintf("plex download: %v", err), downloadDir)
	}

	// The stored size may be missing or stale; check against the origin's own
	// total so a full disk is caught before any bytes are written.
	if err := checkDiskSpace(d.svc.cfg.Paths.Incomplete, res.Size, 1); err != nil {
		return d.failAs(item, failure.Local, err.Error())
	}

	partPath := filepath.Join(downloadDir, "plex-download.part")
	dl, err := rangefetch.Open(d.plexFetch, partPath, res, plexBlockSize)
	if err != nil {
		return d.failAs(item, failure.Local, fmt.Sprintf("open download: %v", err), downloadDir)
	}
	defer func() { _ = dl.Close() }()

	startBytes := dl.Completed()
	if startBytes > 0 {
		d.svc.log.Info("plex download: resuming partial transfer",
			"title", item.Title, "completed", startBytes, "total", res.Size)
	}

	lastPct := -1.0
	err = dl.Run(ctx, func(completed, total int64) {
		if total <= 0 {
			return
		}
		pct := float64(completed) / float64(total) * 100
		if pct-lastPct < 0.5 {
			return
		}
		lastPct = pct
		_ = d.svc.db.UpdateMediaProgress(item.Category, item.MediaID, pct, completed)
	})
	if err != nil {
		if stopping(ctx) {
			return err
		}
		class := classifyPlexFailure(err)
		if rangefetch.Retryable(err) {
			d.recordPlexAttempt(item, started, startBytes, dl.Completed(), res.Size,
				database.OutcomeInterrupted, class, err.Error())
			return d.deferPlexRetry(item, fmt.Sprintf("download: %v", err), dl.Completed())
		}
		d.recordPlexAttempt(item, started, startBytes, dl.Completed(), res.Size,
			database.OutcomeFailed, class, err.Error())
		return d.failAs(item, class, fmt.Sprintf("plex download: %v", err), downloadDir)
	}
	d.recordPlexAttempt(item, started, startBytes, dl.Completed(), res.Size,
		database.OutcomeCompleted, "", "")

	d.at("transferred")

	// Run only returns after the file holds exactly total bytes.
	ext := ".mkv" // most common
	if strings.Contains(dl.Resource().ContentType, "mp4") {
		ext = ".mp4"
	}
	finalPath := filepath.Join(downloadDir, "plex-download"+ext)
	if err := os.Rename(partPath, finalPath); err != nil {
		return d.failAs(item, failure.Local, fmt.Sprintf("rename: %v", err))
	}
	_ = os.Remove(partPath + ".meta.json")

	d.at("renamed")
	return d.importPlexDownload(ctx, item, finalPath, downloadDir)
}

// importPlexDownload imports a finished transfer right away: there is nothing
// to unpack, so it need not queue behind a long repair. If the import fails the
// item waits in post_processing like any other.
func (d *Downloader) importPlexDownload(ctx context.Context, item database.QueueItem, file, downloadDir string) error {
	if err := d.svc.db.UpdateMediaDownloadStatus(item.Category, item.MediaID, "post_processing"); err != nil {
		return fmt.Errorf("update status to post_processing: %w", err)
	}
	d.at("handed to post-processing")
	item.RetryCount = 0
	return d.importToLibrary(ctx, item, file, nil, d.plexQuality(item), downloadDir)
}

// finishedPlexFile returns the completed transfer in a Plex download folder.
// The name is only given to a file that holds every byte.
func finishedPlexFile(dir string) string {
	for _, ext := range []string{".mkv", ".mp4"} {
		if path := filepath.Join(dir, "plex-download"+ext); exists(path) {
			return path
		}
	}
	return ""
}

// plexQuality is the quality the friend's server reported when the item was
// grabbed. The queue item carries no release name to parse, only a display
// title, so the grab history is where that quality survives a restart.
func (d *Downloader) plexQuality(item database.QueueItem) quality.Quality {
	name, err := d.svc.db.GrabbedQuality(item.Category, item.MediaID, item.NzbName.String)
	if err != nil {
		d.svc.log.Warn("grabbed quality lookup failed", "title", item.Title, "error", err)
	}
	if q := quality.Parse(name); q != quality.Unknown {
		return q
	}
	if q := parser.Parse(item.Title).Quality; q != quality.Unknown {
		return q
	}
	return quality.WEBDL1080p // conservative default for Plex
}

// plexResource resolves the authoritative identity of a Plex download URL.
// The size stored on the queue item is only a hint: the origin's own
// Content-Range total wins, so a release that changed size is transferred
// afresh rather than stitched onto stale bytes.
func (d *Downloader) plexResource(ctx context.Context, item database.QueueItem, url string) (rangefetch.Resource, error) {
	res, err := d.plexFetch.Probe(ctx, url)
	if err != nil {
		return res, err
	}
	if item.SizeBytes.Valid && item.SizeBytes.Int64 > 0 && item.SizeBytes.Int64 != res.Size {
		d.svc.log.Warn("plex download: size differs from stored metadata",
			"title", item.Title, "stored", item.SizeBytes.Int64, "origin", res.Size)
	}
	return res, nil
}

// deferPlexRetry keeps the verified partial download and schedules another
// attempt after a backoff. It deliberately does not blocklist the release: the
// failure was transport, not a bad candidate.
//
// done is how many bytes are verified. Getting further than ever before starts
// the count over, so a slow but advancing source is never abandoned.
func (d *Downloader) deferPlexRetry(item database.QueueItem, msg string, done int64) error {
	tries := item.RetryCount + 1
	if done > item.DownloadedBytes {
		tries = 1
	}
	if tries > maxPlexRetries {
		return d.failAs(item, failure.Transport,
			fmt.Sprintf("%s (gave up after %d interruptions)", msg, tries), d.downloadDir(item))
	}
	pause := plexBackoff.Delay(tries)
	// Back to 'queued' (with the URL intact): the next attempt opens the same
	// partial file.
	if err := d.svc.db.DeferMedia(item.Category, item.MediaID, "queued", pause, tries, max(done, item.DownloadedBytes), msg); err != nil {
		return fmt.Errorf("defer plex download: %w", err)
	}
	d.svc.log.Warn("plex download interrupted, partial kept for resume",
		"title", item.Title, "attempt", tries, "backoff", pause.String(), "error", msg)
	return nil
}

// unpackAndImport repairs and unpacks a finished Usenet download and imports
// the video in it.
func (d *Downloader) unpackAndImport(ctx context.Context, item database.QueueItem, downloadDir string) error {
	// Clear what the previous try left on display.
	_ = d.svc.db.UpdateMediaProgress(item.Category, item.MediaID, 0, 0)
	_ = d.svc.db.UpdateMediaPhaseLabel(item.Category, item.MediaID, "")

	progressFn := func(phase string, pct float64) {
		_ = d.svc.db.UpdateMediaProgress(item.Category, item.MediaID, pct, 0)
		_ = d.svc.db.UpdateMediaPhaseLabel(item.Category, item.MediaID, phase)
	}

	result, err := postprocess.Process(ctx, downloadDir, d.svc.log, progressFn, postprocess.Options{
		Password: d.readManifestPassword(downloadDir),
		// 0 = all OK (skip PAR2), >0 = some failed (skip verify), -1 = unknown (full verify+repair).
		FailedSegments: readSegmentHealth(downloadDir),
	})
	if err != nil {
		if stopping(ctx) {
			return err // startup resumes it
		}
		if postprocess.IsPermanent(err) {
			// Permanent post-processing error (bad RAR, encrypted, etc.) — this NZB is
			// definitively bad. Blocklist it and immediately try an alternative release.
			return d.failAndRetryAs(item, failure.Content, fmt.Sprintf("post-processing: %v", err), downloadDir)
		}
		// Possibly transient: try again from the last completed stage. If it
		// keeps failing the release is the problem, unless the disk is.
		if item.RetryCount >= maxPPRetries && !diskTrouble(err) {
			return d.failAndRetryAs(item, failure.Content, fmt.Sprintf("post-processing: %v", err), downloadDir)
		}
		return d.deferPostProcessing(item, fmt.Errorf("post-processing: %w", err))
	}
	if !result.Success {
		return d.failAndRetryAs(item, failure.Content, fmt.Sprintf("post-processing failed: %s", result.Error), downloadDir)
	}
	if len(result.MediaFiles) == 0 {
		// The directory is about to go; its contents say why nothing was found.
		d.svc.log.Warn("no media files in download", "title", item.Title, "files", describeDir(downloadDir))
		return d.failAndRetryAs(item, failure.Content, "no media files found after post-processing", downloadDir)
	}

	mainMedia := result.MediaFiles[0]
	if reason := implausibleMedia(mainMedia, item.SizeBytes.Int64); reason != "" {
		d.svc.log.Warn("not importing", "title", item.Title, "reason", reason, "files", describeDir(downloadDir))
		return d.failAndRetryAs(item, failure.Content, reason, downloadDir)
	}

	nzbName := ""
	if item.NzbName.Valid {
		nzbName = item.NzbName.String
	}
	d.at("unpacked")
	return d.importToLibrary(ctx, item, mainMedia, result.SubtitleFiles, parser.Parse(nzbName).Quality, downloadDir)
}

// diskTrouble recognises errors that say nothing about the download.
func diskTrouble(err error) bool {
	for _, e := range []error{unix.ENOSPC, unix.EDQUOT, unix.EROFS, unix.EACCES, unix.EPERM, unix.EIO} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// ppRetryPolicy spaces out post-processing retries. An import may copy many
// gigabytes before failing, so it must not repeat every few minutes.
var ppRetryPolicy = backoff.Policy{Base: 2 * time.Minute, Max: time.Hour}

// maxPPRetries is how often unpacking is retried before giving up on a release.
// Failed imports have no limit: those are never the release's fault.
const maxPPRetries = 3

// deferPostProcessing leaves a finished download in place to be tried again.
func (d *Downloader) deferPostProcessing(item database.QueueItem, err error) error {
	tries := item.RetryCount + 1
	pause := ppRetryPolicy.Delay(tries)
	d.svc.log.Warn("post-processing failed, will retry", "title", item.Title, "try", tries, "in", pause, "error", err)
	if derr := d.svc.db.DeferMedia(item.Category, item.MediaID, "post_processing", pause, tries, 0, err.Error()); derr != nil {
		d.svc.log.Error("could not store the wait", "title", item.Title, "error", derr)
	}
	return err
}

// implausibleMedia says why a file cannot be the video that was downloaded, or
// "". When the real one is missing, what remains is often the sample.
func implausibleMedia(path string, downloadBytes int64) string {
	info, err := os.Stat(path)
	if err != nil {
		return "" // the import will report it
	}
	if info.Size() == 0 {
		return "video file is empty"
	}
	// A download too small to be a video says nothing about its contents.
	if downloadBytes > 100<<20 && info.Size() < downloadBytes/5 {
		return fmt.Sprintf("largest video is %s of a %s download, probably a sample",
			formatBytes(info.Size()), formatBytes(downloadBytes))
	}
	return ""
}

// describeDir lists a download's files and sizes for the log.
func describeDir(dir string) []string {
	const limit = 12
	entries, _ := os.ReadDir(dir)
	var out []string
	for i, e := range entries {
		if i == limit {
			return append(out, fmt.Sprintf("and %d more", len(entries)-limit))
		}
		size := int64(0)
		if info, err := e.Info(); err == nil {
			size = info.Size()
		}
		out = append(out, fmt.Sprintf("%s (%s)", e.Name(), formatBytes(size)))
	}
	return out
}

// importRecord is written to the download folder before a file is moved to the
// library. After a crash it tells a finished move from one that never started.
type importRecord struct {
	Source    string
	Dest      string
	Quality   string
	Subtitles []string
}

const importRecordFile = ".import.json"

func readImportRecord(dlDir string) *importRecord {
	data, err := os.ReadFile(filepath.Join(dlDir, importRecordFile))
	if err != nil {
		return nil
	}
	var rec importRecord
	if json.Unmarshal(data, &rec) != nil || rec.Source == "" || rec.Dest == "" {
		return nil
	}
	return &rec
}

// importToLibrary moves a media file (and optional subtitles) to the library
// and completes the item. If it fails, the download is good and the trouble is
// ours (full disk, permissions, unmounted library), so it is kept and tried
// again: fetching it once more would not help.
func (d *Downloader) importToLibrary(ctx context.Context, item database.QueueItem, mediaFile string, subtitles []string, q quality.Quality, dlDir string) error {
	dst, err := d.libraryPath(item, q, filepath.Ext(mediaFile))
	if err != nil {
		return d.deferPostProcessing(item, err)
	}
	rec := importRecord{Source: mediaFile, Dest: dst, Quality: q.String(), Subtitles: subtitles}
	data, err := json.Marshal(rec)
	if err == nil {
		err = os.WriteFile(filepath.Join(dlDir, importRecordFile), data, 0o644)
	}
	if err != nil {
		return d.deferPostProcessing(item, fmt.Errorf("record import: %w", err))
	}
	if _, ok := d.current(item, "post_processing"); !ok {
		return fmt.Errorf("%s was cancelled, not importing it", item.Title)
	}
	if err := organize.ImportCtx(ctx, mediaFile, dst); err != nil {
		if stopping(ctx) {
			return err
		}
		return d.deferPostProcessing(item, fmt.Errorf("import: %w", err))
	}
	return d.finishImport(ctx, item, rec, dlDir)
}

// finishImport does what is left once the video is in the library.
func (d *Downloader) finishImport(ctx context.Context, item database.QueueItem, rec importRecord, dlDir string) error {
	d.at("moved")
	for _, sub := range rec.Subtitles {
		if !exists(sub) {
			continue // imported before a crash
		}
		dst := organize.SubtitlePath(rec.Dest, "en", filepath.Ext(sub))
		if err := organize.ImportCtx(ctx, sub, dst); err != nil {
			d.svc.log.Warn("failed to import subtitle", "src", sub, "dst", dst, "error", err)
		}
	}
	return d.completeDownload(item, rec.Quality, rec.Dest, dlDir)
}

// libraryPath is where an item's video belongs.
func (d *Downloader) libraryPath(item database.QueueItem, q quality.Quality, ext string) (string, error) {
	switch item.Category {
	case "movie":
		movie, err := d.svc.db.GetMovie(item.MediaID)
		if err != nil {
			return "", fmt.Errorf("get movie %d: %w", item.MediaID, err)
		}
		return organize.MoviePath(d.svc.cfg.Library.Movies, movie.Title, movie.Year, q, ext), nil
	case "episode":
		ep, err := d.svc.db.GetEpisode(item.MediaID)
		if err != nil {
			return "", fmt.Errorf("get episode %d: %w", item.MediaID, err)
		}
		series, err := d.svc.db.GetSeries(ep.SeriesID)
		if err != nil {
			return "", fmt.Errorf("get series %d: %w", ep.SeriesID, err)
		}
		return organize.EpisodePath(d.svc.cfg.Library.TV, series.Title, series.Year,
			ep.Season, ep.Episode, ep.Title.String, q, ext), nil
	default:
		return "", fmt.Errorf("unknown category: %s", item.Category)
	}
}

// completeDownload records completion in the DB and cleans up the download directory.
func (d *Downloader) completeDownload(item database.QueueItem, quality, dstPath, downloadDir string) error {
	if err := d.svc.db.CompleteDownload(item.Category, item.MediaID, item.Title, item.NzbName.String, quality, dstPath); err != nil {
		return fmt.Errorf("complete download: %w", err)
	}
	d.at("completed")

	if err := os.RemoveAll(downloadDir); err != nil {
		d.svc.log.Warn("failed to remove download directory", "dir", downloadDir, "error", err)
	}

	d.svc.log.Info("download completed", "category", item.Category, "media_id", item.MediaID, "title", item.Title, "path", dstPath)

	if d.svc.plex != nil {
		go func() {
			if err := d.svc.plex.ScanLibrary(item.Category, dstPath); err != nil {
				d.svc.log.Warn("plex scan after import failed", "path", dstPath, "error", err)
			}
		}()
	}

	return nil
}

// failEvent classifies a failure message into a descriptive history event.
func failEvent(msg string) string {
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "health abort"):
		return "failed:health"
	case strings.Contains(lower, "par2"):
		return "failed:par2"
	case strings.Contains(lower, "rar"):
		return "failed:unpack"
	case strings.Contains(lower, "nntp") || strings.Contains(lower, "segments failed"):
		return "failed:nntp"
	case strings.Contains(lower, "disk space"):
		return "failed:disk"
	case strings.Contains(lower, "nzb"):
		return "failed:nzb"
	case strings.Contains(lower, "no media files"):
		return "failed:no-media"
	case strings.Contains(lower, "plex"):
		return "failed:plex"
	case strings.Contains(lower, "encrypted"):
		return "failed:encrypted"
	default:
		return "failed"
	}
}

// maxAutoRetries is the maximum number of immediate retries failAndRetry will
// attempt within a single failure chain (1-hour window). After this, the item
// stays failed until the scheduler resets it (2h episodes, 6h movies), at which
// point the retry budget resets and the next batch of releases is tried.
const maxAutoRetries = 5

// failAs gives up on a download: it marks the item failed, records a history
// event, remembers the release if it is to blame, and returns an error. If
// cleanupDir is given, the directory is removed. Callers that want another
// release right away use failAndRetryAs instead.
//
// The class decides whether the release is remembered at all (only a release
// that arrived wrong, or that the user rejected, is remembered permanently) and
// how long the item waits before trying again.
func (d *Downloader) failAs(item database.QueueItem, class failure.Class, msg string, cleanupDir ...string) error {
	release := item.NzbName.String
	dbErr := d.svc.db.FailDownload(item.Category, item.MediaID, database.Failure{
		Title: item.Title, Event: failEvent(msg), Message: msg, Release: release, Class: class,
		// A Plex item's "nzb name" is the friend's server name, not a release:
		// blocklisting it would pollute the release blocklist and the Usenet retry
		// budget (which counts blocklist rows per media). Server problems are
		// recorded in server_attempts and acted on by the source breaker instead.
		Block: release != "" && !isPlexSource(item),
	})
	switch {
	case errors.Is(dbErr, database.ErrTransition):
		d.svc.log.Info("download was cancelled meanwhile", "title", item.Title, "error", msg)
	case dbErr != nil:
		// The files stay: the item is still active and will come back to them.
		return fmt.Errorf("record failure %q: %w", msg, dbErr)
	case class.BlamesUs():
		// Our own fault: say so, and do not hold the release responsible.
		d.svc.log.Warn("failure was local, release not blocklisted",
			"title", item.Title, "release", release, "class", class.String())
	}
	d.at("failed")

	for _, dir := range cleanupDir {
		if dir != "" {
			if err := os.RemoveAll(dir); err != nil {
				d.svc.log.Warn("cleanup incomplete dir failed", "dir", dir, "error", err)
			}
		}
	}
	if dbErr != nil {
		return dbErr
	}
	return &failedError{fmt.Sprintf("%s %d (%s): %s", item.Category, item.MediaID, item.Title, msg)}
}

// failedError is returned by failAs once the item is marked failed.
type failedError struct{ msg string }

func (e *failedError) Error() string { return e.msg }

// failAndRetryAs gives up on a release like failAs, then immediately
// re-searches indexers for an alternative. If all releases are exhausted, the
// item stays in 'failed' status.
//
// Uses the blocklist count (within the last hour) as a persistent retry budget
// instead of in-memory state, so it survives daemon restarts. After the scheduler
// resets an item to 'wanted' (2h episodes, 6h movies), the 1-hour window means
// the retry budget is fresh for the next failure chain.
func (d *Downloader) failAndRetryAs(item database.QueueItem, class failure.Class, msg string, cleanupDir ...string) error {
	failErr := d.failAs(item, class, msg, cleanupDir...)
	var failed *failedError
	if !errors.As(failErr, &failed) {
		return failErr // cancelled by the user: do not look for another
	}

	// Use recent blocklist entries as a persistent retry budget.
	tried, _ := d.svc.db.RecentBlocklistCountForMedia(item.Category, item.MediaID, 1*time.Hour)
	if tried >= maxAutoRetries {
		d.svc.log.Info("retry limit reached, staying failed",
			"category", item.Category, "media_id", item.MediaID, "title", item.Title, "tried", tried)
		return failErr
	}

	// Reset to 'wanted' so EnqueueDownload can transition it back to 'queued'.
	if err := d.svc.db.ResetMediaForRetry(item.Category, item.MediaID); err != nil {
		d.svc.log.Error("failAndRetry: reset to wanted failed", "title", item.Title, "error", err)
		return failErr
	}

	grabbed, searchErr := d.retrySearch(item)
	if searchErr != nil {
		d.svc.log.Error("failAndRetry: re-search failed", "title", item.Title, "error", searchErr)
		_ = d.svc.db.SetMediaDownloadError(item.Category, item.MediaID,
			formatClassifiedError("re-search failed", searchErr))
		return failErr
	}

	if !grabbed {
		d.svc.log.Info("failAndRetry: all releases exhausted",
			"category", item.Category, "media_id", item.MediaID, "title", item.Title, "tried", tried)
		_ = d.svc.db.SetMediaDownloadError(item.Category, item.MediaID,
			fmt.Sprintf("all releases exhausted after %d retries", tried))
		return failErr
	}

	d.svc.log.Info("failAndRetry: grabbed alternative release",
		"category", item.Category, "media_id", item.MediaID, "title", item.Title, "tried", tried)
	return nil
}

// retrySearch re-searches indexers for a media item and grabs the best available
// release. Returns true if a new release was grabbed and enqueued.
func (d *Downloader) retrySearch(item database.QueueItem) (bool, error) {
	switch item.Category {
	case "movie":
		movie, err := d.svc.db.GetMovie(item.MediaID)
		if err != nil {
			return false, fmt.Errorf("get movie %d: %w", item.MediaID, err)
		}
		return d.svc.SearchAndGrabMovie(movie)

	case "episode":
		ep, err := d.svc.db.GetEpisode(item.MediaID)
		if err != nil {
			return false, fmt.Errorf("get episode %d: %w", item.MediaID, err)
		}
		tvdbID := 0
		if ep.TvdbID.Valid {
			tvdbID = int(ep.TvdbID.Int64)
		}
		return d.svc.SearchAndGrabEpisode(ep, tvdbID)

	default:
		return false, fmt.Errorf("unknown category: %s", item.Category)
	}
}

// HealthChecks runs all diagnostic checks and returns the results.
func (d *Downloader) HealthChecks() []HealthCheck {
	var checks []HealthCheck
	cfg := d.svc.cfg
	db := d.svc.db

	// a) NNTP providers — read pool state, no live dial.
	if ps, ok := d.engine.(PoolStatuser); ok {
		for _, s := range ps.PoolStatuses() {
			name := "provider:" + s.Name
			switch {
			case s.ConsecutiveFails >= 5:
				checks = append(checks, HealthCheck{
					Name:    name,
					Status:  "error",
					Message: fmt.Sprintf("%d consecutive failures", s.ConsecutiveFails),
				})
			case s.InBackoff:
				checks = append(checks, HealthCheck{
					Name:    name,
					Status:  "warning",
					Message: fmt.Sprintf("backoff %s remaining", s.BackoffRemaining.Truncate(time.Second)),
				})
			default:
				checks = append(checks, HealthCheck{
					Name:    name,
					Status:  "ok",
					Message: fmt.Sprintf("%d conns, healthy", s.MaxConnections),
				})
			}
		}
	}

	// b) Indexers — lightweight caps check with 5s timeout.
	for _, idx := range d.indexers {
		name := "indexer:" + idx.Name
		capsCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := idx.CapsContext(capsCtx)
		cancel()
		if err != nil {
			checks = append(checks, HealthCheck{
				Name:    name,
				Status:  "error",
				Message: err.Error(),
			})
		} else if until, limited := idx.SearchPause(); !until.IsZero() {
			// Caps answers even when searches are refused.
			why := "searches failing"
			if limited {
				why = "search limit reached"
			}
			checks = append(checks, HealthCheck{
				Name:    name,
				Status:  "warning",
				Message: fmt.Sprintf("%s, trying again at %s", why, until.Format("15:04")),
			})
		} else {
			checks = append(checks, HealthCheck{
				Name:    name,
				Status:  "ok",
				Message: "reachable",
			})
		}
	}

	// b2) Plex friend servers — derived reputation, so a flaky friend is
	// visible before it burns an item's grab budget.
	if db == nil {
		// Partially constructed service (tests): no reputation evidence.
	} else if scores, err := db.ServerScores(30*24*time.Hour, 50); err == nil {
		now := time.Now()
		names := make([]string, 0, len(scores))
		for name := range scores {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			sc := scores[name]
			status := "ok"
			msg := fmt.Sprintf("%.0f%% success · %.1f MB/s · %d attempts (30d)",
				sc.SuccessRate*100, sc.Mbps, sc.Attempts)
			switch {
			case serverCooling(sc, now):
				status = "warning"
				msg += fmt.Sprintf(" · cooling after %d transport failures", sc.ConsecutiveTransportFails)
			case sc.Completed+sc.Failed >= 5 && sc.SuccessRate < 0.6:
				status = "warning"
				if sc.ConsecutiveTransportFails > 0 {
					msg += fmt.Sprintf(" · %d transport failures in a row", sc.ConsecutiveTransportFails)
				} else {
					msg += " · low success rate"
				}
			}
			checks = append(checks, HealthCheck{Name: "plex:" + name, Status: status, Message: msg})
		}
	} else {
		checks = append(checks, HealthCheck{
			Name:    "plex:reputation",
			Status:  "warning",
			Message: fmt.Sprintf("cannot read server attempts: %v", err),
		})
	}

	// c) Disk space on configured paths.
	diskPaths := map[string]string{}
	if cfg != nil {
		if cfg.Library.Movies != "" {
			diskPaths["disk:movies"] = cfg.Library.Movies
		}
		if cfg.Library.TV != "" {
			diskPaths["disk:tv"] = cfg.Library.TV
		}
		if cfg.Paths.Incomplete != "" {
			diskPaths["disk:downloads"] = cfg.Paths.Incomplete
		}
	}
	for name, path := range diskPaths {
		var stat unix.Statfs_t
		if err := unix.Statfs(path, &stat); err != nil {
			checks = append(checks, HealthCheck{
				Name:    name,
				Status:  "error",
				Message: fmt.Sprintf("cannot stat: %v", err),
			})
			continue
		}
		availGB := float64(int64(stat.Bavail)*int64(stat.Bsize)) / (1 << 30)
		switch {
		case availGB < 2:
			checks = append(checks, HealthCheck{
				Name:    name,
				Status:  "error",
				Message: fmt.Sprintf("%.0f GB free", availGB),
			})
		case availGB < 10:
			checks = append(checks, HealthCheck{
				Name:    name,
				Status:  "warning",
				Message: fmt.Sprintf("%.0f GB free", availGB),
			})
		default:
			checks = append(checks, HealthCheck{
				Name:    name,
				Status:  "ok",
				Message: fmt.Sprintf("%.0f GB free", availGB),
			})
		}
	}

	// d) PAR2 availability.
	if postprocess.HasPar2() {
		checks = append(checks, HealthCheck{
			Name:    "par2",
			Status:  "ok",
			Message: "par2 installed",
		})
	} else {
		checks = append(checks, HealthCheck{
			Name:    "par2",
			Status:  "warning",
			Message: "par2 not found — repair unavailable",
		})
	}

	// e) Library paths accessible.
	if cfg != nil {
		for label, path := range map[string]string{
			"path:movies": cfg.Library.Movies,
			"path:tv":     cfg.Library.TV,
		} {
			if path == "" {
				continue
			}
			if _, err := os.Stat(path); err != nil {
				checks = append(checks, HealthCheck{
					Name:    label,
					Status:  "error",
					Message: fmt.Sprintf("not accessible: %v", err),
				})
			}
		}
	}

	// f) Downloads that get nowhere: no worker has had one for hours, or the
	// same step keeps failing (a full disk, an unmounted library).
	if db != nil {
		var stuckCount int
		_ = db.QueryRow(`
			SELECT COUNT(*) FROM (
				SELECT status, download_started_at, retry_at FROM movies_now
				UNION ALL
				SELECT status, download_started_at, retry_at FROM episodes_now
			) WHERE status IN ('downloading', 'post_processing') AND retry_at IS NULL
			    AND download_started_at < datetime('now', '-7 hours')`).Scan(&stuckCount)
		if stuckCount > 0 {
			checks = append(checks, HealthCheck{
				Name:    "stuck",
				Status:  "warning",
				Message: fmt.Sprintf("%d download(s) running > 7h", stuckCount),
			})
		}
		pending, _ := db.PendingMedia()
		for _, item := range pending {
			if item.RetryCount >= 3 {
				checks = append(checks, HealthCheck{
					Name:    "retrying:" + item.Title,
					Status:  "warning",
					Message: fmt.Sprintf("failed %d times, %s", item.RetryCount, item.ErrorMsg.String),
				})
			}
		}
	}

	return checks
}

// maxNZBSize caps an NZB download; large season packs exceed the client's
// default response limit.
const maxNZBSize = 50 * 1024 * 1024

// fetchNZB downloads the NZB file from the given URL with context cancellation,
// limiting the response to 50MB to prevent resource exhaustion.
//
// The request carries the same User-Agent and per-indexer headers as the search
// calls: NZBFinder answers Go's default user agent with HTTP 403 (a Cloudflare
// block page), so a bare request made a valid API key look dead on the download
// step even though search worked.
func (d *Downloader) fetchNZB(ctx context.Context, nzbURL string) ([]byte, error) {
	// Prefer the indexer that owns this URL: its client carries the default
	// User-Agent and any per-indexer header overrides through one choke point.
	if idx := d.indexerForURL(nzbURL); idx != nil {
		return idx.FetchNZB(ctx, nzbURL, maxNZBSize)
	}

	// No configured indexer matches (e.g. a manually supplied URL). Still send
	// the default user agent: a bare Go client is rejected with HTTP 403 by
	// some hosts.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nzbURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build NZB request: %w", err)
	}
	req.Header.Set("User-Agent", newznab.DefaultUserAgent)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		// The transport error already names the URL; the caller adds the phase.
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxNZBSize))
	if err != nil {
		return nil, fmt.Errorf("read NZB body: %w", err)
	}
	return data, nil
}

// indexerForURL returns the configured indexer responsible for an NZB URL, so
// its header overrides apply to the download too. Indexers commonly serve the
// NZB from a different host than their API (dl.dognzb.cr for api.dognzb.cr),
// so a base host with three or more labels also matches on its registrable
// domain. Returns nil when nothing matches.
func (d *Downloader) indexerForURL(rawURL string) *newznab.Client {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return nil
	}
	for _, idx := range d.indexers {
		if idx == nil {
			continue
		}
		base, err := url.Parse(idx.URL)
		if err != nil {
			continue
		}
		baseHost := strings.ToLower(base.Hostname())
		if baseHost == "" {
			continue
		}
		candidates := []string{baseHost}
		if parts := strings.Split(baseHost, "."); len(parts) >= 3 {
			candidates = append(candidates, strings.Join(parts[1:], "."))
		}
		for _, c := range candidates {
			if host == c || strings.HasSuffix(host, "."+c) {
				return idx
			}
		}
	}
	return nil
}

// segmentHealthFile is the filename used to persist segment failure count
// in the download directory. Used to restore PAR2 skip behavior on resume.
const segmentHealthFile = ".segment-health"

// saveSegmentHealth writes the failed segment count to the download directory.
// Best-effort — errors are silently ignored.
func saveSegmentHealth(dlDir string, failedSegments int) {
	_ = os.WriteFile(
		filepath.Join(dlDir, segmentHealthFile),
		[]byte(fmt.Sprintf("%d", failedSegments)),
		0o644,
	)
}

// readSegmentHealth reads the failed segment count from a download directory.
// Returns -1 (unknown) if the file doesn't exist or can't be parsed.
func readSegmentHealth(dlDir string) int {
	data, err := os.ReadFile(filepath.Join(dlDir, segmentHealthFile))
	if err != nil {
		return -1
	}
	var n int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &n); err != nil {
		return -1
	}
	return n
}
