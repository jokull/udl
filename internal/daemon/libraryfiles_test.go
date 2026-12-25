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
