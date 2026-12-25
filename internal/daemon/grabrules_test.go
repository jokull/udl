package daemon

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/newznab"
	"github.com/jokull/udl/internal/plex"
	"github.com/jokull/udl/internal/quality"
)

func scoredTitles(s *Service, titles ...string) []ScoredRelease {
	var out []ScoredRelease
	for _, title := range titles {
		out = append(out, scoreRelease(newznab.Release{Title: title, Link: "https://example.com/" + title, Size: 3 << 30}, s.cfg))
	}
	return out
}

// fakeLLM puts a "codex" on PATH that records its prompt and always answers #1.
func fakeLLM(t *testing.T, s *Service) (promptFile string) {
	t.Helper()
	dir := t.TempDir()
	promptFile = filepath.Join(dir, "prompt")
	script := "#!/bin/sh\ncat > '" + promptFile + "'\nwhile [ $# -gt 0 ]; do [ \"$1\" = -o ] && out=$2; shift; done\necho '1 - first' > \"$out\"\n"
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	s.llmCLI = filepath.Join(dir, "codex")
	return promptFile
}

func grabTestService(t *testing.T) (*Service, *database.DB) {
	t.Helper()
	db, err := database.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &Service{cfg: viabilityTestConfig(), db: db, log: slog.New(slog.DiscardHandler)}, db
}

// The LLM used to be offered, and could pick, releases outside the profile.
func TestLLMOnlySeesReleasesThatMayBeGrabbed(t *testing.T) {
	s, db := grabTestService(t)
	prompt := fakeLLM(t, s)
	id, _ := db.AddMovie(1, "tt1", "Test Movie", 2024, "", "")

	ok, err := s.GrabBest(scoredTitles(s,
		"Test.Movie.2024.2160p.WEB-DL.H265-HUGE",
		"Test.Movie.2024.1080p.WEB-DL.H264-GOOD",
	), GrabContext{Category: "movie", MediaID: id, Title: "Test Movie", Year: 2024})
	if err != nil || !ok {
		t.Fatalf("GrabBest = %v, %v", ok, err)
	}
	items, _ := db.PendingMedia()
	if len(items) != 1 || !strings.Contains(items[0].NzbName.String, "GOOD") {
		t.Fatalf("grabbed %+v, want the 1080p release", items)
	}
	if text, _ := os.ReadFile(prompt); strings.Contains(string(text), "HUGE") || !strings.Contains(string(text), "GOOD") {
		t.Errorf("prompt should list only the 1080p release:\n%s", text)
	}
}

func TestPlexCopiesAboveTheProfileAreNotTaken(t *testing.T) {
	got := withinQuality([]plex.MediaMatch{
		{ServerName: "uhd", Quality: quality.WEBDL2160p},
		{ServerName: "hd", Quality: quality.WEBDL1080p},
		{ServerName: "sd", Quality: quality.SDTV},
	}, viabilityTestConfig().Prefs)
	if len(got) != 1 || got[0].ServerName != "hd" {
		t.Errorf("got %+v, want only hd", got)
	}
}

func TestExistingQualityNeedsAFile(t *testing.T) {
	_, db := grabTestService(t)
	id, _ := db.AddMovie(1, "tt1", "Test Movie", 2024, "", "")
	if _, err := db.Exec(`UPDATE movies SET quality = 'WEBDL-1080p' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if q := existingQualityFromDB(db, "movie", id); q != quality.Unknown {
		t.Errorf("no file: got %v, want Unknown", q)
	}
	if _, err := db.Exec(`UPDATE movies SET file_path = '/x.mkv' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if q := existingQualityFromDB(db, "movie", id); q != quality.WEBDL1080p {
		t.Errorf("with file: got %v, want WEBDL-1080p", q)
	}
}

// A friend's 4K copy used to be filed as WEBDL-1080p.
func TestPlexImportKeepsTheGrabbedQuality(t *testing.T) {
	s, db := grabTestService(t)
	d := &Downloader{svc: s}
	item := database.QueueItem{Category: "episode", MediaID: 7, Title: "Show S01E01", NzbName: database.NullStr("plex:Friend")}
	if q := d.plexQuality(item); q != quality.WEBDL1080p {
		t.Errorf("no grab on record: got %v, want the WEBDL-1080p default", q)
	}
	for _, q := range []string{"WEBDL-1080p", "WEBDL-2160p"} {
		if err := db.AddHistory("episode", 7, "Show", "grabbed", "plex:Friend", q); err != nil {
			t.Fatal(err)
		}
	}
	if q := d.plexQuality(item); q != quality.WEBDL2160p {
		t.Errorf("got %v, want the latest grab's WEBDL-2160p", q)
	}
}
