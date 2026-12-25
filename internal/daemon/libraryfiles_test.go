package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLibraryFilesCheck(t *testing.T) {
	svc, db := testService(t)
	root := svc.cfg.Library.Movies
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	add := func(tmdb int, title, path string, size int64) {
		id, err := db.AddMovie(tmdb, "", title, 2024, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if size >= 0 {
			if err := os.WriteFile(path, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, size); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.UpdateMovieStatus(id, "downloaded", "WEBDL-1080p", path); err != nil {
			t.Fatal(err)
		}
	}
	add(1, "Fine", filepath.Join(root, "fine.mkv"), 5<<20)
	add(2, "Gone", filepath.Join(root, "gone.mkv"), -1)
	add(3, "Sidecar", filepath.Join(root, "sidecar.mkv"), 4096)
	add(4, "Nowhere", "", -1)

	broken, _, err := svc.brokenFiles()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, b := range broken {
		got[strings.TrimSuffix(b.Title, " (2024)")] = b.Missing
	}
	if len(got) != 3 || !got["Gone"] || !got["Nowhere"] || got["Sidecar"] {
		t.Errorf("broken = %+v", broken)
	}

	// The drive is unplugged: nothing is reported lost, and cleanup must not
	// put the whole library back on the wanted list.
	if err := os.Rename(root, root+"-away"); err != nil {
		t.Fatal(err)
	}
	for _, mountpointExists := range []bool{false, true} {
		if mountpointExists {
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if broken, offline, _ := svc.brokenFiles(); len(broken) != 0 || len(offline) == 0 {
			t.Errorf("unplugged: broken = %v, offline = %v", broken, offline)
		}
		var reply LibraryCleanupReply
		svc.checkMissingFiles(&LibraryCleanupArgs{Execute: true}, &reply)
		if wanted, _ := db.WantedMovies(); len(wanted) != 0 {
			t.Fatalf("cleanup reset %d movies of an unplugged library", len(wanted))
		}
	}
}

// A lost path is not a lost file: cleanup records it again instead of
// downloading the episode a second time.
func TestCleanupRelinksFile(t *testing.T) {
	svc, db := testService(t)
	sid, err := db.AddSeries(1, 2, "", "LOL: Show", 2025, "", "")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(svc.cfg.Library.TV, "LOL Show (2025)", "Season 02")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for n := 5; n <= 7; n++ {
		if err := db.AddEpisode(sid, 2, n, "Title", "2025-01-01"); err != nil {
			t.Fatal(err)
		}
		ep, err := db.FindEpisode(sid, 2, n)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateEpisodeStatus(ep.ID, "downloaded", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "LOL.Show.S02E06.TBA.WEBDL-1080p.mkv")
	if err := os.WriteFile(file, make([]byte, 2<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	var reply LibraryCleanupReply
	svc.checkMissingFiles(&LibraryCleanupArgs{Execute: true}, &reply)
	if reply.Missing != 2 {
		t.Errorf("missing = %d, want the two without a file", reply.Missing)
	}
	ep, err := db.FindEpisode(sid, 2, 6)
	if err != nil {
		t.Fatal(err)
	}
	if ep.Status != "downloaded" || ep.FilePath.String != file || ep.Quality.String != "WEBDL-1080p" {
		t.Errorf("S02E06 = %s %q %q, want it relinked", ep.Status, ep.FilePath.String, ep.Quality.String)
	}
}
