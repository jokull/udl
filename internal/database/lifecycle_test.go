package database

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jokull/udl/internal/failure"
)

// Status is changed in lifecycle.go and nowhere else. Code that writes it
// directly skips the rules and the log.
func TestStatusOnlyChangesInLifecycle(t *testing.T) {
	write := regexp.MustCompile(`(?is)(UPDATE\s+(movies|episodes|%s|"\s*\+\s*\w+\s*\+\s*")\s+SET[^;` + "`" + `"]*\bstatus\s*=)`)
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") ||
			strings.HasSuffix(path, "_test.go") || filepath.Base(path) == "lifecycle.go" {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range write.FindAllString(string(src), -1) {
			// "WHERE id = ? AND status = ..." only reads it.
			if set, _, _ := strings.Cut(strings.ToUpper(m), "WHERE"); strings.Contains(set, "STATUS") {
				t.Errorf("%s writes a status directly: %s", path, m)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func lifecycleMovie(t *testing.T) (*DB, int64) {
	t.Helper()
	db := mustOpen(t)
	id, err := db.AddMovie(1, "tt1", "Movie", 2024, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return db, id
}

func grab(t *testing.T, db *DB, id int64) {
	t.Helper()
	ok, err := db.EnqueueDownload(Grab{Category: "movie", MediaID: id, Title: "Movie", URL: "http://x", Release: "Movie.2024", Size: 5, Source: "usenet", Quality: "WEBDL-1080p"})
	if err != nil || !ok {
		t.Fatalf("grab: %v %v", ok, err)
	}
}

func item(t *testing.T, db *DB, id int64) *QueueItem {
	t.Helper()
	it, err := db.QueueItem("movie", id)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

func TestGrabSetsTheDownloadFields(t *testing.T) {
	db, id := lifecycleMovie(t)
	grab(t, db, id)
	it := item(t, db, id)
	if it.Status != "queued" || it.NzbURL.String != "http://x" || it.NzbName.String != "Movie.2024" || it.SizeBytes.Int64 != 5 || it.Source.String != "usenet" {
		t.Errorf("item = %+v", it)
	}
	if n, _ := db.GrabCountSinceCompleted("movie", id); n != 1 {
		t.Errorf("%d grabs recorded, want 1", n)
	}
	if ok, err := db.EnqueueDownload(Grab{Category: "movie", MediaID: id, Release: "Other"}); ok || err != nil {
		t.Errorf("second grab: %v %v, want refused", ok, err)
	}
	if n, _ := db.GrabCountSinceCompleted("movie", id); n != 1 {
		t.Errorf("refused grab was recorded")
	}
}

// Cancelling wins over a worker that is still busy with the item.
func TestWorkerCannotReviveCancelledItem(t *testing.T) {
	for name, cancel := range map[string]func(*DB, int64) error{
		"cancelled": func(db *DB, id int64) error { return db.CancelDownload("movie", id) },
		"cleared":   func(db *DB, _ int64) error { _, err := db.ClearMediaQueue(); return err },
	} {
		t.Run(name, func(t *testing.T) {
			db, id := lifecycleMovie(t)
			grab(t, db, id)
			if err := db.UpdateMediaDownloadStatus("movie", id, "downloading"); err != nil {
				t.Fatal(err)
			}
			if err := cancel(db, id); err != nil {
				t.Fatal(err)
			}
			before := item(t, db, id)
			_ = db.UpdateMediaProgress("movie", id, 50, 100)
			_ = db.UpdateMediaPhaseLabel("movie", id, "unpacking")
			for what, err := range map[string]error{
				"start":     db.UpdateMediaDownloadStatus("movie", id, "downloading"),
				"next step": db.UpdateMediaDownloadStatus("movie", id, "post_processing"),
				"defer":     db.DeferMedia("movie", id, "queued", time.Minute, 1, 0, "x"),
				"complete":  db.CompleteDownload("movie", id, "Movie", "Movie.2024", "", "/m.mkv"),
				"fail":      db.FailDownload("movie", id, Failure{Message: "x", Release: "Movie.2024", Class: failure.Content, Block: true}),
			} {
				if !errors.Is(err, ErrTransition) {
					t.Errorf("%s: err = %v, want refused", what, err)
				}
			}
			if after := item(t, db, id); *after != *before {
				t.Errorf("item changed:\n%+v\n%+v", before, after)
			}
			if n, _ := db.BlocklistCount(); n != 0 {
				t.Error("release blocked by a refused failure")
			}
		})
	}
}

func TestDeferSurvivesAndClears(t *testing.T) {
	db, id := lifecycleMovie(t)
	grab(t, db, id)
	for _, s := range []string{"downloading", "post_processing"} {
		if err := db.UpdateMediaDownloadStatus("movie", id, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.DeferMedia("movie", id, "post_processing", time.Hour, 2, 7, "disk full"); err != nil {
		t.Fatal(err)
	}
	it := item(t, db, id)
	if !it.Waiting || it.RetryCount != 2 || it.Status != "post_processing" || !strings.Contains(it.ErrorMsg.String, "disk full") {
		t.Errorf("deferred item = %+v", it)
	}
	if _, err := db.Exec(`UPDATE movies SET retry_at = datetime('now', '-1 second')`); err != nil {
		t.Fatal(err)
	}
	if it := item(t, db, id); it.Waiting || it.RetryCount != 2 {
		t.Errorf("after the wait: %+v", it)
	}
	if err := db.CompleteDownload("movie", id, "Movie", "Movie.2024", "WEBDL-1080p", "/m.mkv"); err != nil {
		t.Fatal(err)
	}
	if it := item(t, db, id); it.RetryCount != 0 || it.ErrorMsg.Valid || it.NzbURL.Valid {
		t.Errorf("completed item keeps old download fields: %+v", it)
	}
	log, err := db.Transitions("movi", 10)
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, tr := range log {
		steps = append(steps, tr.To)
	}
	if got := strings.Join(steps, " "); got != "downloaded post_processing post_processing downloading queued" {
		t.Errorf("log = %s", got)
	}
}

// Parked items were excluded from the sweep that was meant to bring them back.
func TestUnpark(t *testing.T) {
	db, id := lifecycleMovie(t)
	if err := db.AddHistory("movie", id, "Movie", "grabbed", "x", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkGrabLimitReached("movie", id, 10); err != nil {
		t.Fatal(err)
	}
	if n, err := db.UnparkMedia("movie", 24*time.Hour); n != 0 || err != nil {
		t.Errorf("unparked %d too early, %v", n, err)
	}
	if _, err := db.Exec(`UPDATE history SET created_at = datetime('now', '-2 days')`); err != nil {
		t.Fatal(err)
	}
	if n, err := db.UnparkMedia("movie", 24*time.Hour); n != 1 || err != nil {
		t.Errorf("unparked %d, %v, want 1", n, err)
	}
	if it := item(t, db, id); it.Status != "wanted" {
		t.Errorf("status = %s", it.Status)
	}
}

// "All releases exhausted" from one search must not fail what another queued.
func TestExhaustedSearchSparesQueuedItem(t *testing.T) {
	db, id := lifecycleMovie(t)
	grab(t, db, id)
	if err := db.SetMediaDownloadError("movie", id, "all releases exhausted"); !errors.Is(err, ErrTransition) {
		t.Errorf("err = %v, want refused", err)
	}
	if it := item(t, db, id); it.Status != "queued" || it.ErrorMsg.Valid {
		t.Errorf("item = %+v", it)
	}
}
