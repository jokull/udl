package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jokull/udl/internal/organize"
	"github.com/jokull/udl/internal/parser"
	"github.com/jokull/udl/internal/quality"
)

// minVideoSize is below any real video, but above the few KB that macOS
// sidecar files and failed copies take up.
const minVideoSize = 1 << 20

// brokenFile is an item marked downloaded that cannot be played.
type brokenFile struct {
	Category string
	ID       int64
	Title    string
	Path     string
	Problem  string
	Missing  bool   // nothing there, as opposed to something useless
	Found    string // the video, if it is in the item's folder under another name
}

// findVideo looks in a folder for a video that accept agrees to. It returns ""
// if there is none, or more than one to choose from.
func findVideo(dir string, accept func(name string) bool) string {
	entries, _ := os.ReadDir(dir)
	var found string
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() < minVideoSize ||
			!organize.IsMediaFile(e.Name()) || !accept(e.Name()) {
			continue
		}
		if found != "" {
			return ""
		}
		found = filepath.Join(dir, e.Name())
	}
	return found
}

// brokenFiles compares what the database calls downloaded with the disk. A
// library that is not there is returned in offline and not judged: an unplugged
// drive must not look like a thousand lost files.
func (s *Service) brokenFiles() (broken []brokenFile, offline []string, err error) {
	check := func(category string, id int64, title, path string, find func() string) {
		b := brokenFile{Category: category, ID: id, Title: title, Path: path}
		if path == "" {
			b.Problem, b.Missing = "no file recorded", true
		} else if info, err := os.Stat(path); os.IsNotExist(err) {
			b.Problem, b.Missing = "file is missing", true
		} else if err != nil {
			b.Problem = err.Error()
		} else if info.Size() < minVideoSize {
			b.Problem = fmt.Sprintf("file is only %s", formatBytes(info.Size()))
		} else {
			return
		}
		if b.Missing {
			if b.Found = find(); b.Found != "" {
				b.Problem = "the database lost track of its file"
			}
		}
		broken = append(broken, b)
	}

	if libraryOnline(s.cfg.Library.Movies) {
		movies, err := s.db.DownloadedMovies()
		if err != nil {
			return nil, nil, fmt.Errorf("downloaded movies: %w", err)
		}
		for _, m := range movies {
			check("movie", m.ID, fmt.Sprintf("%s (%d)", m.Title, m.Year), m.FilePath.String, func() string {
				dir := filepath.Dir(organize.MoviePath(s.cfg.Library.Movies, m.Title, m.Year, quality.Unknown, ".mkv"))
				return findVideo(dir, func(string) bool { return true })
			})
		}
	} else {
		offline = append(offline, s.cfg.Library.Movies)
	}
	if libraryOnline(s.cfg.Library.TV) {
		episodes, err := s.db.DownloadedEpisodes()
		if err != nil {
			return nil, nil, fmt.Errorf("downloaded episodes: %w", err)
		}
		for _, ep := range episodes {
			check("episode", ep.ID, fmt.Sprintf("%s S%02dE%02d", ep.SeriesTitle, ep.Season, ep.Episode), ep.FilePath.String, func() string {
				series, err := s.db.GetSeries(ep.SeriesID)
				if err != nil {
					return ""
				}
				dir := filepath.Dir(organize.EpisodePath(s.cfg.Library.TV, series.Title, series.Year, ep.Season, ep.Episode, "", quality.Unknown, ".mkv"))
				return findVideo(dir, func(name string) bool {
					p := parser.Parse(name)
					return p.Season == ep.Season && p.Episode == ep.Episode
				})
			})
		}
	} else {
		offline = append(offline, s.cfg.Library.TV)
	}
	return broken, offline, nil
}

// libraryOnline reports whether a library folder is there with something in
// it. The mount point of an unplugged drive may exist, but it is empty.
func libraryOnline(root string) bool {
	entries, err := os.ReadDir(root)
	return err == nil && slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		return !strings.HasPrefix(e.Name(), ".") // macOS leaves .DS_Store anywhere
	})
}

// libraryFilesCheck turns the comparison into something to show. It only
// reports: what to do about a lost file is the user's call.
func (s *Service) libraryFilesCheck() []HealthCheck {
	broken, offline, err := s.brokenFiles()
	if err != nil {
		return []HealthCheck{{Name: "library:files", Status: "warning", Message: err.Error()}}
	}
	var checks []HealthCheck
	for _, root := range offline {
		checks = append(checks, HealthCheck{Name: "library:offline", Status: "warning",
			Message: root + " is empty or not mounted, files not checked"})
	}
	if len(broken) > 0 {
		const show = 3
		var names []string
		for i, b := range broken {
			if i == show {
				names = append(names, fmt.Sprintf("and %d more", len(broken)-show))
				break
			}
			names = append(names, fmt.Sprintf("%s: %s", b.Title, b.Problem))
		}
		checks = append(checks, HealthCheck{Name: "library:files", Status: "warning",
			Message: fmt.Sprintf("%d item(s) marked downloaded have no usable video (%s)", len(broken), strings.Join(names, "; "))})
	}
	return checks
}

// libraryFilesLoop keeps the last result for `udl status`, which must not wait
// for a slow disk.
func (s *Scheduler) libraryFilesLoop(ctx context.Context) {
	wait := time.Minute // let the mounts settle after a reboot
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case <-time.After(wait):
		}
		wait = 6 * time.Hour
		checks := s.svc.libraryFilesCheck()
		s.svc.libraryFiles.Store(&checks)
		for _, c := range checks {
			s.svc.log.Warn("library check", "finding", c.Message)
		}
	}
}
