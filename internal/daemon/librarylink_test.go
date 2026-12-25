package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jokull/udl/internal/database"
)

// linkedTV makes the TV library a link, like a library kept on another drive,
// and returns the folder it leads to.
func linkedTV(t *testing.T, svc *Service) string {
	t.Helper()
	real := svc.cfg.Library.TV + "-real"
	if err := os.Rename(svc.cfg.Library.TV, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, svc.cfg.Library.TV); err != nil {
		t.Fatal(err)
	}
	return real
}

// addDownloaded adds S01E<n> of a show, downloaded to dir under name.
func addDownloaded(t *testing.T, db *database.DB, sid int64, n int, dir, name string) (*database.Episode, string) {
	t.Helper()
	if err := db.AddEpisode(sid, 1, n, "Title", "2025-01-01"); err != nil {
		t.Fatal(err)
	}
	ep, err := db.FindEpisode(sid, 1, n)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "Show (2025)", "Season 01", name)
	createFakeMedia(t, path)
	if err := db.UpdateEpisodeStatus(ep.ID, "downloaded", "WEBDL-1080p", path); err != nil {
		t.Fatal(err)
	}
	return ep, path
}

// Cleanup sees a library behind a link, and knows tracked files by what they
// are: recorded under the real path or the link, neither is an orphan.
func TestCleanupThroughLink(t *testing.T) {
	svc, db := testService(t)
	real := linkedTV(t, svc)
	sid, err := db.AddSeries(1, 2, "", "Show", 2025, "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, viaReal := addDownloaded(t, db, sid, 1, real, "Show.S01E01.Title.WEBDL-1080p.mkv")
	_, viaLink := addDownloaded(t, db, sid, 2, svc.cfg.Library.TV, "Show.S01E02.Title.WEBDL-1080p.mkv")
	ep, wrong := addDownloaded(t, db, sid, 3, real, "wrong.mkv")
	createFakeMedia(t, filepath.Join(filepath.Dir(wrong), "wrong.en.srt"))
	orphan := filepath.Join(real, "Old Show", "old.mkv")
	createFakeMedia(t, orphan)

	var reply LibraryCleanupReply
	if err := svc.LibraryCleanup(&LibraryCleanupArgs{Delete: true, Rename: true, Execute: true}, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Scanned != 4 || reply.Orphans != 1 || reply.Misnamed != 1 || reply.Missing != 0 {
		t.Errorf("reply = %+v", reply)
	}
	if !exists(viaReal) || !exists(viaLink) || exists(orphan) || exists(filepath.Dir(orphan)) {
		t.Error("want the tracked files kept and only the orphan and its folder gone")
	}
	ep, err = db.GetEpisode(ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(ep.FilePath.String, "Show.S01E03.Title.WEBDL-1080p.mkv") || !exists(ep.FilePath.String) {
		t.Errorf("renamed path = %q", ep.FilePath.String)
	}
	if !exists(strings.TrimSuffix(ep.FilePath.String, ".mkv") + ".en.srt") {
		t.Error("the subtitle did not follow its video")
	}
}

func TestCleanupRenameNeverReplaces(t *testing.T) {
	svc, db := testService(t)
	sid, err := db.AddSeries(1, 2, "", "Show", 2025, "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, wrong := addDownloaded(t, db, sid, 1, svc.cfg.Library.TV, "wrong.mkv")
	taken := filepath.Join(filepath.Dir(wrong), "Show.S01E01.Title.WEBDL-1080p.mkv")
	if err := os.WriteFile(taken, []byte("another copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	var reply LibraryCleanupReply
	if err := svc.LibraryCleanup(&LibraryCleanupArgs{Rename: true, Execute: true}, &reply); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(taken); string(data) != "another copy" || !exists(wrong) {
		t.Error("the rename replaced a file")
	}
}

// Many orphans are probably a collection: deleting them takes the exact number,
// and without it nothing at all is changed.
func TestCleanupManyOrphansNeedConfirm(t *testing.T) {
	svc, _ := testService(t)
	const n = orphansWithoutConfirm + 1
	for i := range n {
		createFakeMedia(t, filepath.Join(svc.cfg.Library.TV, "Pokémon (1997)", fmt.Sprintf("%d.mkv", i)))
	}
	left := func() int {
		files, _ := filepath.Glob(filepath.Join(svc.cfg.Library.TV, "Pokémon (1997)", "*.mkv"))
		return len(files)
	}
	for _, confirm := range []int{0, n - 1} {
		err := svc.LibraryCleanup(&LibraryCleanupArgs{Delete: true, Execute: true, Confirm: confirm}, &LibraryCleanupReply{})
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("--confirm %d", n)) {
			t.Errorf("confirm %d: err = %v", confirm, err)
		}
		if left() != n {
			t.Fatalf("confirm %d: %d files left of %d", confirm, left(), n)
		}
	}
	if err := svc.LibraryCleanup(&LibraryCleanupArgs{Delete: true, Execute: true, Confirm: n}, &LibraryCleanupReply{}); err != nil {
		t.Fatal(err)
	}
	if left() != 0 {
		t.Errorf("%d files left after confirming", left())
	}
}

func TestSameFile(t *testing.T) {
	svc, _ := testService(t)
	real := linkedTV(t, svc)
	createFakeMedia(t, filepath.Join(real, "a.mkv"))
	createFakeMedia(t, filepath.Join(real, "b.mkv"))
	link := svc.cfg.Library.TV
	if !sameFile(filepath.Join(real, "a.mkv"), filepath.Join(link, "a.mkv")) {
		t.Error("one file under two paths is not recognised")
	}
	if sameFile(filepath.Join(real, "a.mkv"), filepath.Join(link, "b.mkv")) || sameFile(filepath.Join(real, "x"), filepath.Join(real, "x")) {
		t.Error("different or absent files taken for the same")
	}
}

// Deleting a film deletes its folder. For one that lies in the library itself
// that folder is the library.
func TestDeleteNeverTakesTheLibrary(t *testing.T) {
	svc, db := testService(t)
	root := svc.cfg.Library.Movies
	loose := filepath.Join(root, "loose.mkv")
	createFakeMedia(t, loose)
	createFakeMedia(t, filepath.Join(root, "Other (2020)", "other.mkv"))
	id, err := db.AddMovie(7, "", "Loose", 2024, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateMovieStatus(id, "downloaded", "WEBDL-1080p", loose); err != nil {
		t.Fatal(err)
	}
	if err := svc.ensureLibraryPath(filepath.Dir(loose)); err == nil {
		t.Error("the library root passed as a title's folder")
	}
	if err := svc.ensureLibraryPath(filepath.Join(root, "Other (2020)")); err != nil {
		t.Errorf("a title's folder was refused: %v", err)
	}
	_ = svc.RemoveMovie(&RemoveMovieArgs{Movie: MediaRef{TmdbID: 7}}, &RemoveMovieReply{})
	if !exists(filepath.Join(root, "Other (2020)", "other.mkv")) {
		t.Fatal("removing one film deleted another")
	}
}
