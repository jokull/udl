package database

import (
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/jokull/udl/internal/failure"
)

func mustExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// both returns the derived status and the stored copy.
func both(t *testing.T, db *DB, table string, id int64) (derived, stored string) {
	t.Helper()
	if err := db.QueryRow(`SELECT n.status, t.status FROM `+table+`_now n JOIN `+table+` t USING (id) WHERE id = ?`, id).
		Scan(&derived, &stored); err != nil {
		t.Fatal(err)
	}
	return derived, stored
}

// Whatever happens to an item, in whatever order, the facts say what the stored
// status used to say.
func TestDerivedStatusMatchesEveryChange(t *testing.T) {
	db := mustOpen(t)
	movie, err := db.AddMovie(1, "tt1", "Movie", 2024, "", "")
	if err != nil {
		t.Fatal(err)
	}
	series, err := db.AddSeries(2, 2, "tt2", "Show", 2024, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AddEpisode(series, 1, 1, "One", "2024-01-01"); err != nil {
		t.Fatal(err)
	}
	ep, err := db.FindEpisode(series, 1, 1)
	if err != nil {
		t.Fatal(err)
	}

	for _, it := range []struct {
		category, table string
		id              int64
	}{{"movie", "movies", movie}, {"episode", "episodes", ep.ID}} {
		c, id := it.category, it.id
		status := func(to, path string) func() {
			return func() { _ = db.UpdateMediaStatus(it.table, id, to, "", path) }
		}
		step := func(to string) func() { return func() { _ = db.UpdateMediaDownloadStatus(c, id, to) } }
		ops := []func(){
			func() { _, _ = db.EnqueueDownload(Grab{Category: c, MediaID: id, Release: "R", Source: "usenet"}) },
			step("queued"), step("downloading"), step("post_processing"),
			step("downloaded"), step("wanted"), step("failed"), step("shadow"),
			status("queued", ""), status("downloading", ""), status("post_processing", "/x"), status("failed", ""),
			status("wanted", "/x"), status("shadow", "/x"),
			func() { _ = db.DeferMedia(c, id, "queued", time.Minute, 1, 0, "x") },
			func() { _ = db.CompleteDownload(c, id, "T", "R", "", "/f.mkv") },
			func() { _ = db.FailDownload(c, id, Failure{Message: "x", Class: failure.Content}) },
			func() { _ = db.SetMediaDownloadError(c, id, "exhausted") },
			func() { _ = db.MarkGrabLimitReached(c, id, 9) },
			func() { _, _ = db.RequeueInterrupted() },
			func() { _ = db.ResetMediaForRetry(c, id) },
			func() { _, _ = db.ClearMediaQueue() },
			func() { _ = db.CancelDownload(c, id) },
			status("wanted", ""), status("downloaded", "/f.mkv"), status("downloaded", ""),
		}
		if c == "movie" {
			ops = append(ops, status("shadow", ""), func() { _, _ = db.ClaimOrphanMovie("Movie", 2024, "/o.mkv", "") })
		} else {
			ops = append(ops, func() { _ = db.ResetEpisodeFile(id) }, func() { _ = db.ResetEpisodeToWanted(id) },
				func() { _ = db.EvictFromQueue(c, id) }, func() { _, _ = db.ClaimOrphanEpisode("Show", 1, 1, "/o.mkv", "") })
		}
		rnd := rand.New(rand.NewSource(1))
		seen := map[string]bool{}
		for n := range 20000 {
			op := rnd.Intn(len(ops))
			ops[op]()
			derived, stored := both(t, db, it.table, id)
			if derived != stored {
				t.Fatalf("%s, step %d (op %d): derived %s, stored %s", c, n, op, derived, stored)
			}
			seen[derived] = true
		}
		want := len(allowedMediaTransitions)
		if c == "episode" {
			want-- // no shadow
		}
		if len(seen) != want {
			t.Errorf("%s: only reached %v", c, seen)
		}
	}
}

// A database written by a release that stored the status, before this one or
// after going back to it, keeps every status.
func TestAdoptsStoredStatus(t *testing.T) {
	path := t.TempDir() + "/udl.db"
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	rows := []struct{ status, set, want string }{
		{"wanted", "", "wanted"},
		{"queued", "nzb_name = 'R'", "queued"},
		{"downloading", "nzb_name = 'R'", "downloading"},
		{"post_processing", "nzb_name = 'R'", "post_processing"},
		{"downloaded", "file_path = '/f.mkv'", "downloaded"},
		{"downloaded", "file_path = NULL", "downloaded"},
		{"shadow", "nzb_name = 'left over'", "shadow"},
		{"failed", "download_started_at = CURRENT_TIMESTAMP", "failed"},
		{"failed", "download_started_at = datetime('now', '-7 hours')", "wanted"},
		{"failed", "download_error = 'cleared by user'", "failed"},
		{"failed", "download_error = 'grab limit reached (9 grabs without completion)'", "failed"},
		// The older release retried or finished what this one had marked.
		{"wanted", "failed_until = datetime('now', '+1 hour')", "wanted"},
		{"wanted", "own = 0", "wanted"},
		{"wanted", "stage = 'downloading'", "wanted"},
		{"downloaded", "stage = 'downloading', file_path = '/f.mkv'", "downloaded"},
		{"downloaded", "failed_until = datetime('now', '-1 hour'), file_path = '/f.mkv', download_source = 'plex'", "downloaded"},
		{"wanted", "file_path = '/f.mkv'", "wanted"},
	}
	for i, r := range rows {
		id, err := db.AddMovie(i+1, "", "M", 2024, "", "")
		if err != nil {
			t.Fatal(err)
		}
		set := "status = ?"
		if r.set != "" {
			set += ", " + r.set
		}
		mustExec(t, db, `UPDATE movies SET `+set+` WHERE id = ?`, r.status, id)
	}
	for range 2 { // and opening it again changes nothing
		db.Close()
		if db, err = Open(path); err != nil {
			t.Fatal(err)
		}
		for i, r := range rows {
			m, err := db.FindMovieByTmdbID(i + 1)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(r.set, "download_source") && !item(t, db, m.ID).Source.Valid {
				t.Errorf("%s with %q lost its source", r.status, r.set)
			}
			if m.Status != r.want {
				t.Errorf("%s with %q became %s, want %s", r.status, r.set, m.Status, r.want)
			}
		}
	}
	db.Close()
}

// A failure stops counting by itself, and leaves nothing of itself behind.
func TestFailureLapses(t *testing.T) {
	db, id := lifecycleMovie(t)
	grab(t, db, id)
	// Cleared while still queued: such an item used to stay failed for ever.
	if _, err := db.ClearMediaQueue(); err != nil {
		t.Fatal(err)
	}
	if it := item(t, db, id); it.Status != "failed" || it.ErrorMsg.String != "cleared by user" {
		t.Fatalf("item = %+v", it)
	}
	mustExec(t, db, `UPDATE movies SET failed_until = datetime('now', '-1 second')`)
	if it := item(t, db, id); it.Status != "wanted" || it.ErrorMsg.Valid || it.NzbName.Valid || it.NzbURL.Valid {
		t.Errorf("after the failure lapsed: %+v", it)
	}
	if list, err := db.WantedMovies(); err != nil || len(list) != 1 {
		t.Errorf("wanted = %v, %v", list, err)
	}
	grab(t, db, id)
	if it := item(t, db, id); it.Status != "queued" || it.NzbName.String != "Movie.2024" {
		t.Errorf("grabbed again: %+v", it)
	}
}
