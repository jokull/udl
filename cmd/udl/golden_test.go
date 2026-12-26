package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/failure"
)

var update = flag.Bool("update", false, "rewrite testdata/cli.golden")

// TestMain lets the test binary stand in for udl, so a command is tested as
// users run it: its own process, real stdout, real exit code.
func TestMain(m *testing.M) {
	if os.Getenv("UDL_TEST_AS_CLI") != "" {
		main()
		os.Exit(0)
	}
	if os.Getenv("UDL_TEST_AS_HANDOVER") != "" {
		fmt.Println("up")
		_, _ = os.Stdin.Read(make([]byte, 1))
		fmt.Println("handover failed:", becomeInstalled())
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// goldenCases are run in order inside a group against one seeded install.
// Every group starts from a fresh one.
var goldenCases = [][]string{
	{"movie list"},
	{"movie info 101", "movie info Queued", "movie info 104", "movie info 999"},
	{"movie releases 101", "movie releases Nowhere", "movie grab 101 1", "movie grab 101 x"},
	{"movie add abc", "movie own abc"},
	{"movie delete Have", "movie delete 102 --execute", "movie list", "movie delete 101"},
	{"movie delete 102 --execute --search", "movie list", "blocklist"},
	{"movie remove 102 --keep-files", "movie remove Wanted Film", "movie remove Wanted", "movie list"},
	{"movie", "movie add", "movie info"},
	{"tv list"},
	{"tv info 201", "tv info Nothing"},
	{"tv episodes 201", "tv episodes Show -s 1", "tv episodes Show --season 0", "tv episodes 201 -s 9"},
	{"tv releases 201", "tv releases 201 -s 1 -e 1", "tv grab 201 1 -s 1 -e 1", "tv grab 201 x -s 1 -e 1"},
	{"tv monitor 201", "tv monitor 201 -s 1 --off", "tv monitor 201 -s 0", "tv monitor 201 --latest", "tv monitor 201 --all", "tv monitor Show --none"},
	{"tv profile 201", "tv profile 201 4k", "tv profile Show 720p -s 1 -e 2", "tv profile 201 default", "tv profile 201 bogus", "tv profile 201 -s 1", "tv profile 201 4k -e 1"},
	{"tv delete 201", "tv delete 201 -s 0", "tv delete 201 -s 0 --execute", "tv episodes 201"},
	{"tv delete 201 -e 1", "tv delete 201 -s 1 -e 1 --execute --search", "tv episodes 201", "blocklist"},
	{"tv remove 201", "tv list"},
	{"tv refresh"},
	{"queue", "queue pause", "queue resume", "queue log -n 3", "queue log Queued"},
	{"queue evict movie:104", "queue", "queue evict movie", "queue evict show:1", "queue evict movie:x", "queue evict episode:201", "queue evict episode:201:x", "queue evict episode:201:S01E02"},
	{"queue retry episode:201:S00E01", "queue retry", "queue retry movie:105", "queue retry episode:201:S01E02", "queue retry nope"},
	{"queue clear --unmonitored", "queue clear", "queue"},
	{"history", "history --type movie", "history --event completed --limit 1", "history --tmdb 102", "history --tmdb 201 -s 1 -e 1", "history --tmdb 201 -s 0 -e 1"},
	{"blocklist", "blocklist --all", "blocklist remove 1", "blocklist remove", "blocklist remove x", "blocklist remove --media movie:105", "blocklist clear", "blocklist"},
	{"wanted", "schedule", "schedule --days 400"},
	{"library verify", "library verify --all", "library cleanup", "library cleanup --delete --execute", "library cleanup --all"},
	{"library prune", "library prune --unmonitored", "library prune --unmonitored --execute"},
	{"library prune-incomplete", "library prune-incomplete --execute"},
	{"library import $HOME/inbox", "library import $HOME/inbox --execute", "library import"},
	{"search-trigger 999", "search-trigger --tmdb 201 -s 9 -e 9", "search-trigger 201 -s 0 -e 1"},
	{"plex servers", "plex check 102", "plex check x", "plex cleanup", "plex probe"},
	{"nzb search some words", "nzb grab"},
	{"shadow list", "shadow create kids --type movie --mount $HOME/kids", "shadow create kids --type movie --mount $HOME/kids", "shadow create x --type nope", "shadow create x --type show", "shadow add kids Friend Movies", "shadow add none a b", "shadow list", "shadow exclude kids", "shadow exclude kids --title Muppets", "shadow exclude kids", "shadow include kids 550", "shadow covered 102", "shadow manifest none", "shadow sources none"},
	{"config show", "config check"},
	{"movie list --json", "movie info 104 --json", "tv list --json", "queue --json", "history --limit 2 --json", "blocklist --json", "library verify --json", "tv delete 201 --json"},
}

func TestGolden(t *testing.T) {
	var got bytes.Buffer
	for _, group := range goldenCases {
		home := newInstall(t)
		for _, line := range group {
			fmt.Fprintf(&got, "$ udl %s\n%s\n", line, runCLI(t, home, line))
		}
	}
	if strings.Contains(got.String(), "SECRET") {
		t.Error("output shows an indexer's API key")
	}
	golden := filepath.Join("testdata", "cli.golden")
	if *update {
		if err := os.WriteFile(golden, got.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	wantCases, gotCases := strings.Split(string(want), "\n$ "), strings.Split(got.String(), "\n$ ")
	for i, w := range wantCases {
		if i >= len(gotCases) || gotCases[i] != w {
			g := "(missing)"
			if i < len(gotCases) {
				g = gotCases[i]
			}
			t.Errorf("output changed\n--- want\n%s\n--- got\n%s", w, g)
		}
	}
}

var (
	stamp = regexp.MustCompile(`20\d\d-\d\d-\d\d([ T]\d\d:\d\d(:\d\d)?(\.\d+)?Z?)?`)
	// Help texts are generated, so only the message above them is compared.
	usage = regexp.MustCompile(`(?s)(^|\n)Usage:\n.*`)
	free  = regexp.MustCompile(`\d+(\.\d+)? [KMGT]?i?B free`)
)

func runCLI(t *testing.T, home, line string) string {
	t.Helper()
	args := strings.Fields(strings.ReplaceAll(line, "$HOME", home))
	cmd := exec.Command(os.Args[0], args...)
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "UDL_TEST_AS_CLI=1", "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(out), "/private"+home, "$HOME")
	text = strings.ReplaceAll(text, home, "$HOME")
	text = stamp.ReplaceAllString(text, "<time>")
	text = usage.ReplaceAllString(text, "$1")
	text = free.ReplaceAllString(text, "<free>")
	if code != 0 {
		text += fmt.Sprintf("[exit %d]\n", code)
	}
	return text
}

var installs int

// newInstall makes a home folder with a config, a small library and a daemon
// answering on its socket.
func newInstall(t *testing.T) string {
	t.Helper()
	// Short, because a Unix socket path has room for about 100 bytes, and always
	// the same length, because table columns depend on it.
	installs++
	home := fmt.Sprintf("/tmp/udl-golden-%06d-%03d", os.Getpid(), installs)
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })

	write := func(path string, size int) string {
		full := filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		return full
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	id := func(n int64, err error) int64 {
		t.Helper()
		must(err)
		return n
	}

	const mb = 1 << 20
	must(os.MkdirAll(filepath.Join(home, ".config/udl"), 0o755))
	must(os.WriteFile(filepath.Join(home, ".config/udl/config.toml"), []byte(fmt.Sprintf(`
[library]
tv = "%[1]s/tv"
movies = "%[1]s/movies"
[paths]
incomplete = "%[1]s/incomplete"
complete = "%[1]s/complete"
[quality]
profile = "1080p"
[tmdb]
apikey = "x"
[[usenet.providers]]
name = "news"
host = "localhost"
port = 563
username = "u"
password = "p"
connections = 1
[[indexers]]
name = "idx"
url = "http://localhost:1"
apikey = "x"
`, home)), 0o600))
	t.Setenv("UDL_CONFIG", filepath.Join(home, ".config/udl/config.toml"))
	cfg, err := config.Load()
	must(err)
	cfg.Indexers = nil // nothing here may reach the network
	cfg.Usenet.Providers = nil

	db, err := database.Open(filepath.Join(home, ".config/udl/udl.db"))
	must(err)
	t.Cleanup(func() { db.Close() })

	id(db.AddMovie(101, "tt0000101", "Wanted", 2001, "en", ""))
	have := id(db.AddMovie(102, "tt0000102", "Have", 2002, "is", ""))
	id(db.AddMovie(103, "", "No Imdb", 2003, "", ""))
	queued := id(db.AddMovie(104, "tt0000104", "Queued", 2004, "en", ""))
	failed := id(db.AddMovie(105, "tt0000105", "Failed", 2005, "en", ""))

	grab := func(category string, media int64, release string) {
		_, err := db.EnqueueDownload(database.Grab{Category: category, MediaID: media, URL: "http://indexer/get?apikey=SECRET", Title: release, Release: release, Quality: "WEBDL-1080p", Size: 5 * 1024 * mb, Source: "idx"})
		must(err)
	}
	finish := func(category string, media int64, title, release, file string) {
		grab(category, media, release)
		must(db.UpdateMediaDownloadStatus(category, media, "downloading"))
		must(db.UpdateMediaDownloadStatus(category, media, "post_processing"))
		must(db.CompleteDownload(category, media, title, release, "WEBDL-1080p", write(file, 3*mb)))
	}
	finish("movie", have, "Have (2002)", "Have.2002.1080p.WEB-DL-GRP", "movies/Have (2002)/Have (2002) [WEBDL-1080p].mkv")
	grab("movie", queued, "Queued.2004.1080p.WEB-DL-GRP")
	grab("movie", failed, "Failed.2005.1080p.WEB-DL-GRP")
	must(db.UpdateMediaDownloadStatus("movie", failed, "downloading"))
	must(db.FailDownload("movie", failed, database.Failure{Title: "Failed (2005)", Release: "Failed.2005.1080p.WEB-DL-GRP", Event: "failed", Message: "missing articles", Class: failure.Content, Block: true}))

	show := id(db.AddSeries(201, 301, "tt0000201", "Show", 2010, "en", ""))
	must(db.AddEpisode(show, 0, 1, "Special", "2010-01-01"))
	must(db.AddEpisode(show, 1, 1, "Pilot", "2010-02-01"))
	must(db.AddEpisode(show, 1, 2, "Second", "2010-02-08"))
	must(db.AddEpisode(show, 2, 1, "Return", "2011-02-01"))
	episode := func(season, number int) int64 {
		ep, err := db.FindEpisode(show, season, number)
		must(err)
		return ep.ID
	}
	finish("episode", episode(0, 1), "Show S00E01", "Show.S00E01.1080p.WEB-DL-GRP", "tv/Show (2010)/Season 00/Show - S00E01 - Special [WEBDL-1080p].mkv")
	finish("episode", episode(1, 1), "Show S01E01", "Show.S01E01.1080p.WEB-DL-GRP", "tv/Show (2010)/Season 01/Show - S01E01 - Pilot [WEBDL-1080p].mkv")
	grab("episode", episode(1, 2), "Show.S01E02.1080p.WEB-DL-GRP")
	_, err = db.SetSeasonMonitored(show, 0, false)
	must(err)

	write("movies/Stray (1999)/Stray (1999).mkv", mb)
	write("incomplete/leftover/part.bin", mb)
	write("inbox/Wanted.2001.1080p.WEB-DL-GRP/Wanted.2001.1080p.WEB-DL-GRP.mkv", mb)
	write("complete/.keep", 0)

	ln, err := net.Listen("unix", filepath.Join(home, ".config/udl/udl.sock"))
	must(err)
	t.Cleanup(func() { ln.Close() })
	go daemon.ServeCommands(ln, cfg, db, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return home
}
