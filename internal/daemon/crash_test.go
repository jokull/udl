package daemon

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/nntp"
	"github.com/jokull/udl/internal/nzb"
)

// These tests kill the pipeline after each of its steps, start it again on the
// same database and folders, and check that the item still ends up in the
// library exactly once, without downloading it again or blaming the release.

// killed is what a simulated crash panics with.
type killed struct{ step string }

// contentEngine writes the same bytes for every file in the NZB.
type contentEngine struct {
	content []byte
	calls   int
}

func (e *contentEngine) Download(_ context.Context, n *nzb.NZB, dir string, _ func(nntp.Progress) bool) ([]string, error) {
	e.calls++
	for i, f := range n.Files {
		if err := os.WriteFile(filepath.Join(dir, extractTestFilename(f.Subject, i)), e.content, 0o644); err != nil {
			return nil, err
		}
	}
	return nil, nil
}
func (e *contentEngine) Close() {}

type crashWorld struct {
	cfg     *config.Config
	db      *database.DB
	engine  *contentEngine
	content []byte
	served  atomic.Int64 // bytes sent by the fake Plex friend
	id      int64
}

func (w *crashWorld) downloader(step func(string)) *Downloader {
	d := NewDownloaderWithEngine(testSvc(w.cfg, w.db), w.engine)
	d.step = step
	return d
}

// run works through the queue the way the workers and the watchdog do. It
// reports the step it was killed at, or "".
func (w *crashWorld) run(t *testing.T, step func(string)) (at string) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			k, ok := r.(killed)
			if !ok {
				panic(r)
			}
			at = k.step
		}
	}()
	d := w.downloader(step)
	d.recoverInterrupted()
	for range 6 {
		pending, err := w.db.PendingMedia()
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) == 0 {
			return ""
		}
		for _, item := range pending {
			if item.Status == "post_processing" {
				d.processPostProcessing(context.Background(), item)
			} else {
				d.processDownload(context.Background(), item)
			}
		}
	}
	return ""
}

func libraryFiles(t *testing.T, cfg *config.Config) []string {
	t.Helper()
	var out []string
	for _, root := range []string{cfg.Library.Movies, cfg.Library.TV} {
		_ = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				out = append(out, p)
			}
			return nil
		})
	}
	return out
}

var crashScenarios = map[string]func(t *testing.T, w *crashWorld){
	"usenet movie":   func(t *testing.T, w *crashWorld) { w.usenetMovie(t, "mkv") },
	"usenet mp4":     func(t *testing.T, w *crashWorld) { w.usenetMovie(t, "mp4") },
	"usenet episode": func(t *testing.T, w *crashWorld) { w.usenetEpisode(t) },
	"plex movie":     func(t *testing.T, w *crashWorld) { w.plexMovie(t) },
	// The library already holds a file by the same name, such as a broken copy
	// that is being replaced. It must not be mistaken for the new download.
	"replaces a file": func(t *testing.T, w *crashWorld) {
		w.usenetMovie(t, "mkv")
		old := filepath.Join(w.cfg.Library.Movies, "Crash Movie (2024)", "Crash.Movie.2024.WEBDL-1080p.mkv")
		if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(old, []byte("broken copy"), 0o644); err != nil {
			t.Fatal(err)
		}
	},
}

func (w *crashWorld) movie(t *testing.T) {
	id, err := w.db.AddMovie(1, "tt1", "Crash Movie", 2024, "", "")
	if err != nil {
		t.Fatal(err)
	}
	w.id = id
}

func (w *crashWorld) usenetMovie(t *testing.T, ext string) {
	w.movie(t)
	srv := serveNZB(minimalNZB(`x "Crash.Movie.2024.WEBDL-1080p.` + ext + `" yEnc (1/1)`))
	t.Cleanup(srv.Close)
	enqueueItem(t, w.db, "movie", w.id, srv.URL, "Crash.Movie.2024.WEBDL-1080p", 1024, "usenet")
}

func (w *crashWorld) usenetEpisode(t *testing.T) {
	sid, err := w.db.AddSeries(2, 3, "tt2", "Crash Show", 2024, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.db.AddEpisode(sid, 1, 2, "Pilot", "2024-01-01"); err != nil {
		t.Fatal(err)
	}
	ep, err := w.db.FindEpisode(sid, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	w.id = ep.ID
	srv := serveNZB(minimalNZB(`x "Crash.Show.S01E02.WEBDL-1080p.mkv" yEnc (1/1)`))
	t.Cleanup(srv.Close)
	enqueueItem(t, w.db, "episode", w.id, srv.URL, "Crash.Show.S01E02.WEBDL-1080p", 1024, "usenet")
}

type countingWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n.Add(int64(n))
	return n, err
}

func (w *crashWorld) plexMovie(t *testing.T) {
	w.movie(t)
	w.content = append(append([]byte{}, mkvMagic...), bytes.Repeat([]byte("plex"), 750_000)...)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "video/x-matroska")
		http.ServeContent(countingWriter{rw, &w.served}, r, "", time.Time{}, bytes.NewReader(w.content))
	}))
	t.Cleanup(srv.Close)
	enqueueItem(t, w.db, "movie", w.id, srv.URL, "plex:Friend", int64(len(w.content)), "plex")
}

func newCrashWorld(t *testing.T, setup func(*testing.T, *crashWorld)) *crashWorld {
	t.Helper()
	cfg := testConfig(t)
	db, err := database.Open(filepath.Join(t.TempDir(), "udl.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	w := &crashWorld{cfg: cfg, db: db}
	w.content = append(append([]byte{}, mkvMagic...), bytes.Repeat([]byte("new"), 400)...)
	setup(t, w)
	w.engine = &contentEngine{content: w.content}
	return w
}

func (w *crashWorld) check(t *testing.T) {
	t.Helper()
	files := libraryFiles(t, w.cfg)
	if len(files) != 1 {
		t.Fatalf("library holds %v, want exactly one file", files)
	}
	if got, _ := os.ReadFile(files[0]); !bytes.Equal(got, w.content) {
		t.Errorf("library file is not the new download (%d bytes, want %d)", len(got), len(w.content))
	}
	var status, path, label string
	for _, table := range []string{"movies", "episodes"} {
		_ = w.db.QueryRow(fmt.Sprintf(`SELECT status, COALESCE(file_path, ''), COALESCE(download_error, '') FROM %s`, table)).Scan(&status, &path, &label)
	}
	if status != "downloaded" || path != files[0] || label != "" {
		t.Errorf("status=%q path=%q error=%q, want downloaded at %q", status, path, label, files[0])
	}
	events := map[string]int{}
	history, err := w.db.ListHistory(100)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range history {
		events[strings.SplitN(h.Event, ":", 2)[0]]++
	}
	if events["completed"] != 1 || events["failed"] != 0 {
		t.Errorf("history = %v, want one completed and no failures", events)
	}
	if n, _ := w.db.BlocklistCount(); n != 0 {
		t.Errorf("%d release(s) blocked for a crash of ours", n)
	}
	if left, _ := os.ReadDir(w.cfg.Paths.Incomplete); len(left) != 0 {
		t.Errorf("%d download folder(s) left behind", len(left))
	}
	if w.engine.calls > 2 {
		t.Errorf("downloaded %d times", w.engine.calls)
	}
	if n := w.served.Load(); n > int64(len(w.content))*3/2 {
		t.Errorf("friend sent %d bytes for a %d byte file", n, len(w.content))
	}
}

func TestCrashAtEveryStep(t *testing.T) {
	for name, setup := range crashScenarios {
		t.Run(name, func(t *testing.T) {
			var steps []string
			t.Run("no crash", func(t *testing.T) {
				w := newCrashWorld(t, setup)
				w.run(t, func(s string) { steps = append(steps, s) })
				w.check(t)
			})
			if len(steps) < 5 {
				t.Fatalf("only %d steps seen: %v", len(steps), steps)
			}
			for i, s := range steps {
				t.Run(fmt.Sprintf("%d after %s", i+1, s), func(t *testing.T) {
					w := newCrashWorld(t, setup)
					n := 0
					if at := w.run(t, func(s string) {
						if n++; n == i+1 {
							panic(killed{s})
						}
					}); at != s {
						t.Fatalf("killed at %q, want %q", at, s)
					}
					w.run(t, nil)
					w.check(t)
				})
			}
		})
	}
}

// blockedEngine downloads until it is told to stop.
type blockedEngine struct{ started chan struct{} }

func (e *blockedEngine) Download(ctx context.Context, _ *nzb.NZB, dir string, _ func(nntp.Progress) bool) ([]string, error) {
	if err := os.WriteFile(filepath.Join(dir, "partial"), []byte("x"), 0o644); err != nil {
		return nil, err
	}
	close(e.started)
	<-ctx.Done()
	return nil, ctx.Err()
}
func (e *blockedEngine) Close() {}

// Stopping the daemon mid-download is not the release's fault, and what has
// been downloaded must still be there afterwards.
func TestShutdownKeepsTheDownload(t *testing.T) {
	w := newCrashWorld(t, crashScenarios["usenet movie"])
	engine := &blockedEngine{started: make(chan struct{})}
	d := NewDownloaderWithEngine(testSvc(w.cfg, w.db), engine)
	pending, err := w.db.PendingMedia()
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %v, %v", pending, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.processDownload(ctx, pending[0]); close(done) }()
	<-engine.started
	cancel()
	<-done
	if n, _ := w.db.BlocklistCount(); n != 0 {
		t.Error("release blocked because the daemon was stopped")
	}
	if !fileExists(filepath.Join(d.downloadDir(pending[0]), "partial")) {
		t.Error("partial download deleted")
	}
	w.run(t, nil)
	w.check(t)
}

// A finished Plex transfer whose import fails is kept, like a Usenet one, and
// is not fetched again.
func TestFailedPlexImportKeepsTheDownload(t *testing.T) {
	w := newCrashWorld(t, crashScenarios["plex movie"])
	library := w.cfg.Library.Movies
	w.cfg.Library.Movies = filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(w.cfg.Library.Movies, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	w.run(t, nil)
	if it, err := w.db.QueueItem("movie", w.id); err != nil || it.Status != "post_processing" || !it.Waiting {
		t.Fatalf("item = %+v, %v, want it waiting to be imported", it, err)
	}
	w.cfg.Library.Movies = library
	endWait(t, w.db)
	w.run(t, nil)
	w.check(t)
}

// An item cancelled while a worker has it is neither imported nor searched for
// again.
func TestCancelledDownloadStaysCancelled(t *testing.T) {
	for _, step := range []string{"started", "fetched", "handed to post-processing", "unpacked"} {
		t.Run(step, func(t *testing.T) {
			w := newCrashWorld(t, crashScenarios["usenet movie"])
			w.run(t, func(s string) {
				if s == step {
					if _, err := w.db.ClearMediaQueue(); err != nil {
						t.Fatal(err)
					}
				}
			})
			if files := libraryFiles(t, w.cfg); len(files) != 0 {
				t.Errorf("imported %v", files)
			}
			it, err := w.db.QueueItem("movie", w.id)
			if err != nil || it.Status != "failed" || it.ErrorMsg.String != "cleared by user" {
				t.Errorf("item = %+v, %v", it, err)
			}
			if n, _ := w.db.BlocklistCount(); n != 0 {
				t.Error("release blocked")
			}
		})
	}
}

// A bad release must be remembered no matter when the daemon dies, or it is
// fetched all over again.
func TestCrashWhileFailingRemembersTheRelease(t *testing.T) {
	w := newCrashWorld(t, crashScenarios["usenet movie"])
	w.engine.content = nil // an empty video
	if at := w.run(t, func(s string) {
		if s == "failed" {
			panic(killed{s})
		}
	}); at != "failed" {
		t.Fatalf("killed at %q", at)
	}
	w.run(t, nil)
	if blocked, _ := w.db.IsBlocklisted("movie", w.id, "Crash.Movie.2024.WEBDL-1080p"); !blocked {
		t.Error("release not blocked")
	}
	if w.engine.calls != 1 {
		t.Errorf("downloaded %d times", w.engine.calls)
	}
}

// A finished download on an unplugged drive waits for it.
func TestUnpluggedDriveKeepsTheDownload(t *testing.T) {
	w := newCrashWorld(t, crashScenarios["usenet movie"])
	w.run(t, func(s string) {
		if s == "handed to post-processing" {
			panic(killed{s})
		}
	})
	dir := w.cfg.Paths.Incomplete
	if err := os.Rename(dir, dir+"-away"); err != nil {
		t.Fatal(err)
	}
	w.run(t, nil)
	if err := os.Rename(dir+"-away", dir); err != nil {
		t.Fatal(err)
	}
	endWait(t, w.db)
	w.run(t, nil)
	w.check(t)
	if w.engine.calls != 1 {
		t.Errorf("downloaded %d times", w.engine.calls)
	}
}

// The real workers hand items to each other without waiting for the watchdog.
func TestWorkersRunThePipeline(t *testing.T) {
	for _, name := range []string{"usenet movie", "plex movie"} {
		t.Run(name, func(t *testing.T) {
			w := newCrashWorld(t, crashScenarios[name])
			ctx, cancel := context.WithCancel(context.Background())
			d := w.downloader(nil)
			d.Start(ctx)
			defer func() { cancel(); d.Stop() }()
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				if _, busy := d.inFlight.Load(fmt.Sprintf("movie:%d", w.id)); busy {
					continue
				}
				if it, err := w.db.QueueItem("movie", w.id); err == nil && it.Status == "downloaded" {
					break
				}
			}
			w.check(t)
		})
	}
}
