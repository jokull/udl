package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jokull/udl/internal/backoff"
	"github.com/jokull/udl/internal/database"
)

// An import that fails for a local reason must keep the finished download and
// wait before trying again, not delete it and fetch it all over.
func TestFailedImportKeepsTheDownload(t *testing.T) {
	cfg := testConfig(t)
	db, err := database.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddMovie(1, "tt1", "Some Movie", 2024, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// A file where the library folder should be makes every import fail.
	blocker := filepath.Join(t.TempDir(), "library")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.Library.Movies = blocker

	d := NewDownloaderWithEngine(testSvc(cfg, db), nil)
	item := enqueueItem(t, db, "movie", id, "http://x", "Some.Movie.2024.1080p.WEB-DL-GRP", 1024, "usenet")
	item.Status = "post_processing"
	for _, status := range []string{"downloading", "post_processing"} {
		if err := db.UpdateMediaDownloadStatus("movie", id, status); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE movies SET download_started_at = datetime('now', '-3 hours')`); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(d.downloadDir(item), "out.mkv")
	if err := os.MkdirAll(filepath.Dir(video), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(video, mkvMagic, 0o644); err != nil {
		t.Fatal(err)
	}

	d.processPostProcessing(context.Background(), item)
	if _, err := os.Stat(video); err != nil {
		t.Fatalf("finished download was deleted: %v", err)
	}
	if m, _ := db.GetMovie(id); m.Status != "post_processing" {
		t.Errorf("status = %s, want post_processing so it is retried", m.Status)
	}
	if n, err := db.ResetStuckMedia(); err != nil || n != 0 {
		t.Errorf("reset %d waiting imports to be downloaded again (err %v)", n, err)
	}

	// The library is back, but the pause is not over: the watchdog's next
	// round must not retry yet.
	cfg.Library.Movies = t.TempDir()
	d.processPostProcessing(context.Background(), item)
	if m, _ := db.GetMovie(id); m.Status == "downloaded" {
		t.Error("retried during the pause")
	}
	d.ppGate(item).Succeed()
	d.processPostProcessing(context.Background(), item)
	if m, _ := db.GetMovie(id); m.Status != "downloaded" {
		t.Errorf("status = %s after the library came back, want downloaded", m.Status)
	}
}

func TestImplausibleMedia(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.mkv")
	const mb = 1 << 20
	for _, tc := range []struct {
		name           string
		file, download int64
		bad            bool
	}{
		{"whole episode", 900 * mb, 1000 * mb, false},
		{"sample only", 45 * mb, 2000 * mb, true},
		{"empty", 0, 2000 * mb, true},
		{"size unknown", 45 * mb, 0, false},
	} {
		_ = os.WriteFile(path, nil, 0o644)
		if err := os.Truncate(path, tc.file); err != nil {
			t.Fatal(err)
		}
		if got := implausibleMedia(path, tc.download); (got != "") != tc.bad {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
}

// The retry after a bad download searches by the series' TVDB ID.
func TestGetEpisodeLoadsTvdbID(t *testing.T) {
	db, err := database.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sid, err := db.AddSeries(10, 4242, "tt10", "Show", 2024, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO episodes (series_id, season, episode) VALUES (?, 1, 1)`, sid); err != nil {
		t.Fatal(err)
	}
	ep, err := db.FindEpisode(sid, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if ep, err = db.GetEpisode(ep.ID); err != nil || ep.TvdbID.Int64 != 4242 {
		t.Errorf("TvdbID = %v, err %v; without it no other release is ever tried", ep.TvdbID, err)
	}
}

// Unpacking that never succeeds is retried a few times, then the release is
// blocked so another one can be found.
func TestUnpackingGivesUpEventually(t *testing.T) {
	cfg := testConfig(t)
	db, err := database.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.AddMovie(1, "", "Some Movie", 2024, "", "")
	if err != nil {
		t.Fatal(err)
	}
	const release = "Some.Movie.2024.1080p.WEB-DL-GRP"
	d := NewDownloaderWithEngine(testSvc(cfg, db), nil)
	item := enqueueItem(t, db, "movie", id, "http://x", release, 1024, "usenet")
	for _, status := range []string{"downloading", "post_processing"} {
		if err := db.UpdateMediaDownloadStatus("movie", id, status); err != nil {
			t.Fatal(err)
		}
	}
	dir := d.downloadDir(item)
	// A directory named like an archive fails to open for a non-content reason.
	if err := os.MkdirAll(filepath.Join(dir, "a.rar"), 0o755); err != nil {
		t.Fatal(err)
	}
	for try := 1; try <= maxPPRetries+1; try++ {
		if blocked, _ := db.IsBlocklisted("movie", id, release); blocked {
			t.Fatalf("gave up before try %d", try)
		}
		if err := d.postProcessImportComplete(context.Background(), item, dir, "", 0); err == nil {
			t.Fatal("unpacking a directory succeeded")
		}
		expireGate(d, item)
	}
	if blocked, _ := db.IsBlocklisted("movie", id, release); !blocked {
		t.Error("still retrying a release that never unpacks")
	}
}

// expireGate ends the current pause but keeps the failure count.
func expireGate(d *Downloader, item database.QueueItem) {
	fails := d.ppGate(item).Fails()
	d.ppGate(item).Succeed()
	for range fails {
		d.ppGate(item).Fail(backoff.Policy{}, 0)
	}
}
