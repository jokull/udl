package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/organize"
	"github.com/jokull/udl/internal/parser"
	"github.com/jokull/udl/internal/quality"
)

// ---------------------------------------------------------------------------
// Import types
// ---------------------------------------------------------------------------

// LibraryImportArgs contains arguments for the LibraryImport RPC method.
type LibraryImportArgs struct {
	Dir     string `arg:"dir" doc:"Folder to import from"`
	Execute bool   `doc:"Import the files; without it nothing changes"`
}

// ImportAction describes what will happen (or happened) for a single file.
type ImportAction struct {
	SourcePath string
	DestPath   string
	Action     string // "import", "upgrade", "skip-tracked", "skip-unknown"
	MediaType  string // "movie" or "episode"
	Title      string // e.g. "Die Hard (1988)" or "The Bear S04E01"
	Quality    string
	Reason     string // why skipped, or empty
	Executed   bool
}

// LibraryImportReply contains the reply for the LibraryImport RPC method.
type LibraryImportReply struct {
	Actions  []ImportAction
	Scanned  int
	Imported int
	Upgraded int
	Skipped  int
	Errors   []string
}

// ---------------------------------------------------------------------------
// Cleanup types
// ---------------------------------------------------------------------------

// LibraryCleanupArgs contains arguments for the LibraryCleanup RPC method.
type LibraryCleanupArgs struct {
	Rename  bool // Fix the names of misnamed files
	Delete  bool // Delete files UDL does not track
	Execute bool // Do it; without it nothing changes
	Confirm int  // How many untracked files may be deleted, needed for more than 10
}

// CleanupFinding describes the state of a single file in the library.
type CleanupFinding struct {
	FilePath     string
	ExpectedPath string // empty if orphan
	Finding      string // "orphan", "misnamed", "missing"
	MediaType    string
	Title        string
	Folder       string // the title's folder in the library
	Size         int64
	Renamed      bool
	Deleted      bool

	id int64 // of the movie or episode
}

// LibraryCleanupReply contains the reply for the LibraryCleanup RPC method.
type LibraryCleanupReply struct {
	Findings         []CleanupFinding
	Scanned          int
	Orphans          int
	Misnamed         int
	Missing          int
	EmptyDirsRemoved int
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// abs returns the absolute value of an integer.
func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// dirNamePattern matches "Title (Year)" folder names.
var dirNamePattern = regexp.MustCompile(`^(.+?)\s*\((\d{4})\)\s*$`)

// parseDirName extracts title and year from a folder name like "Die Hard (1988)".
func parseDirName(name string) (title string, year int) {
	m := dirNamePattern.FindStringSubmatch(name)
	if m == nil {
		return name, 0
	}
	y, _ := strconv.Atoi(m[2])
	return strings.TrimSpace(m[1]), y
}

// cleanParsedTitle strips trailing dashes/hyphens from parser output.
// Sonarr-style names like "The Bear -" leave a trailing dash after title extraction.
func cleanParsedTitle(title string) string {
	title = strings.TrimSpace(title)
	title = strings.TrimRight(title, "- ")
	return strings.TrimSpace(title)
}

// ---------------------------------------------------------------------------
// LibraryImport RPC
// ---------------------------------------------------------------------------

// LibraryImport scans a directory, identifies media via TMDB, and imports
// files into the library with canonical naming. Dry-run by default.
func (s *Service) LibraryImport(args *LibraryImportArgs, reply *LibraryImportReply) error {
	if s.tmdb == nil {
		return fmt.Errorf("LibraryImport: TMDB client not configured")
	}

	dir, err := filepath.Abs(args.Dir)
	if err != nil {
		return fmt.Errorf("LibraryImport: resolve path: %w", err)
	}

	// Safety: don't import from the library itself.
	if dir == s.cfg.Library.Movies || dir == s.cfg.Library.TV {
		return fmt.Errorf("LibraryImport: cannot import from library directory %s (use 'library cleanup' instead)", dir)
	}

	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("LibraryImport: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("LibraryImport: %s is not a directory", dir)
	}

	// Collect media files.
	var mediaFiles []string
	walkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if organize.IsMediaFile(path) {
			mediaFiles = append(mediaFiles, path)
		}
		return nil
	})

	reply.Scanned = len(mediaFiles)

	// TMDB lookup cache to avoid redundant API calls.
	type tmdbMovie struct {
		tmdbID int
		imdbID string
		title  string
		year   int
	}
	type tmdbSeries struct {
		tmdbID int
		tvdbID int
		imdbID string
		title  string
		year   int
		status string
	}
	movieCache := make(map[string]*tmdbMovie)   // keyed by cleanTitle
	seriesCache := make(map[string]*tmdbSeries) // keyed by cleanTitle

	for _, filePath := range mediaFiles {
		filename := filepath.Base(filePath)
		parentDir := filepath.Base(filepath.Dir(filePath))
		ext := strings.ToLower(filepath.Ext(filename))

		parsed := parser.Parse(filename)
		parsedTitle := cleanParsedTitle(parsed.Title)

		// Fallback: if parser gives weak title, try parent directory.
		if parsedTitle == "" || len(parsedTitle) < 2 {
			dirTitle, dirYear := parseDirName(parentDir)
			parsedTitle = dirTitle
			if parsed.Year == 0 && dirYear > 0 {
				parsed.Year = dirYear
			}
		}

		// Fold diacritics for TMDB search (ō→o, ð→d, þ→th, æ→ae, etc.)
		parsedTitle = foldDiacritics(parsedTitle)

		if parsedTitle == "" {
			action := ImportAction{
				SourcePath: filePath,
				Action:     "skip-unknown",
				Reason:     "could not parse title from filename",
			}
			reply.Actions = append(reply.Actions, action)
			reply.Skipped++
			continue
		}

		// Classify: TV vs movie.
		if parsed.IsTV && parsed.Season >= 0 && parsed.Episode < 0 {
			// --- Season pack (S01 without episode number) ---
			action := ImportAction{
				SourcePath: filePath,
				Action:     "skip-unknown",
				MediaType:  "episode",
				Title:      fmt.Sprintf("%s S%02d", parsedTitle, parsed.Season),
				Reason:     "season pack — import individual episodes instead",
			}
			reply.Actions = append(reply.Actions, action)
			reply.Skipped++
			continue
		} else if parsed.IsTV && parsed.Season >= 0 && parsed.Episode >= 0 {
			// --- TV Episode ---
			cacheKey := fmt.Sprintf("%s|%d", strings.ToLower(parsedTitle), parsed.Year)
			series, ok := seriesCache[cacheKey]
			if !ok {
				time.Sleep(250 * time.Millisecond) // TMDB rate limiting
				results, err := s.tmdb.SearchTVYear(parsedTitle, parsed.Year)
				if (err != nil || len(results) == 0) && parsed.Year > 0 {
					// Retry without year filter as fallback.
					time.Sleep(250 * time.Millisecond)
					results, err = s.tmdb.SearchTV(parsedTitle)
				}
				if err != nil || len(results) == 0 {
					action := ImportAction{
						SourcePath: filePath,
						Action:     "skip-unknown",
						MediaType:  "episode",
						Reason:     fmt.Sprintf("TMDB search failed for series %q", parsedTitle),
					}
					reply.Actions = append(reply.Actions, action)
					reply.Skipped++
					seriesCache[cacheKey] = nil
					continue
				}

				// Pick the best result, preferring fuzzy year match (+-1).
				bestResult := results[0]
				if parsed.Year > 0 {
					for _, r := range results {
						if abs(r.Year-parsed.Year) <= 1 {
							bestResult = r
							break
						}
					}
				}

				time.Sleep(250 * time.Millisecond)
				sr, err := s.tmdb.GetSeries(bestResult.TMDBID)
				if err != nil {
					reply.Errors = append(reply.Errors, fmt.Sprintf("TMDB get series %q: %v", parsedTitle, err))
					seriesCache[cacheKey] = nil
					continue
				}
				series = &tmdbSeries{
					tmdbID: sr.TMDBID,
					tvdbID: sr.TVDBID,
					imdbID: sr.IMDBID,
					title:  sr.Title,
					year:   sr.Year,
					status: sr.Status,
				}
				seriesCache[cacheKey] = series
			}

			if series == nil {
				action := ImportAction{
					SourcePath: filePath,
					Action:     "skip-unknown",
					MediaType:  "episode",
					Reason:     fmt.Sprintf("no TMDB match for series %q", parsedTitle),
				}
				reply.Actions = append(reply.Actions, action)
				reply.Skipped++
				continue
			}

			// Check DB.
			dbSeries, err := s.db.FindSeriesByTmdbID(series.tmdbID)
			if err != nil {
				reply.Errors = append(reply.Errors, fmt.Sprintf("db lookup series: %v", err))
				continue
			}

			q := parsed.Quality
			if q == quality.Unknown {
				q = quality.WEBDL1080p // reasonable default for unknown quality
			}

			epTitle := ""
			displayTitle := fmt.Sprintf("%s S%02dE%02d", series.title, parsed.Season, parsed.Episode)
			destPath := organize.EpisodePath(s.cfg.Library.TV, series.title, series.year,
				parsed.Season, parsed.Episode, epTitle, q, ext)

			if dbSeries != nil {
				// Series is tracked. Check if episode exists and is already downloaded.
				dbEp, _ := s.db.FindEpisode(dbSeries.ID, parsed.Season, parsed.Episode)
				if dbEp != nil && dbEp.Status == "downloaded" && dbEp.FilePath.String != "" {
					// Check if this is a quality upgrade.
					existingQ := quality.Unknown
					if dbEp.Quality.Valid {
						existingQ = quality.Parse(dbEp.Quality.String)
					}
					if q.BetterThan(existingQ) {
						if args.Execute {
							oldPath := dbEp.FilePath.String
							if err := organize.Import(filePath, destPath); err != nil {
								reply.Errors = append(reply.Errors, fmt.Sprintf("upgrade import %s: %v", filePath, err))
								continue
							}
							if !sameFile(oldPath, destPath) {
								os.Remove(oldPath)
							}
							s.db.UpdateEpisodeStatus(dbEp.ID, "downloaded", q.String(), destPath)
							s.db.AddHistory("episode", dbEp.ID, displayTitle, "upgraded", "library-import", q.String())
						}
						action := ImportAction{
							SourcePath: filePath,
							DestPath:   destPath,
							Action:     "upgrade",
							MediaType:  "episode",
							Title:      displayTitle,
							Quality:    q.String(),
							Reason:     fmt.Sprintf("upgrade from %s", existingQ.String()),
							Executed:   args.Execute,
						}
						reply.Actions = append(reply.Actions, action)
						reply.Upgraded++
						continue
					}
					action := ImportAction{
						SourcePath: filePath,
						DestPath:   dbEp.FilePath.String,
						Action:     "skip-tracked",
						MediaType:  "episode",
						Title:      displayTitle,
						Quality:    q.String(),
						Reason:     "already downloaded",
					}
					reply.Actions = append(reply.Actions, action)
					reply.Skipped++
					continue
				}

				// Episode is wanted or missing — fulfill it.
				if args.Execute {
					if dbEp == nil {
						s.db.AddEpisode(dbSeries.ID, parsed.Season, parsed.Episode, "", "")
						dbEp, _ = s.db.FindEpisode(dbSeries.ID, parsed.Season, parsed.Episode)
					}
					if err := organize.Import(filePath, destPath); err != nil {
						reply.Errors = append(reply.Errors, fmt.Sprintf("import %s: %v", filePath, err))
						continue
					}
					if dbEp != nil {
						s.db.UpdateEpisodeStatus(dbEp.ID, "downloaded", q.String(), destPath)
						s.db.AddHistory("episode", dbEp.ID, displayTitle, "imported", "library-import", q.String())
					}
				}

				action := ImportAction{
					SourcePath: filePath,
					DestPath:   destPath,
					Action:     "import",
					MediaType:  "episode",
					Title:      displayTitle,
					Quality:    q.String(),
					Executed:   args.Execute,
				}
				reply.Actions = append(reply.Actions, action)
				reply.Imported++
			} else {
				// Series not tracked — add it and the episode.
				if args.Execute {
					seriesID, err := s.db.AddSeries(series.tmdbID, series.tvdbID, series.imdbID, series.title, series.year, "", "")
					if err != nil {
						reply.Errors = append(reply.Errors, fmt.Sprintf("add series %s: %v", series.title, err))
						continue
					}
					s.db.AddEpisode(seriesID, parsed.Season, parsed.Episode, "", "")
					dbEp, _ := s.db.FindEpisode(seriesID, parsed.Season, parsed.Episode)
					if err := organize.Import(filePath, destPath); err != nil {
						reply.Errors = append(reply.Errors, fmt.Sprintf("import %s: %v", filePath, err))
						continue
					}
					if dbEp != nil {
						s.db.UpdateEpisodeStatus(dbEp.ID, "downloaded", q.String(), destPath)
						s.db.AddHistory("episode", dbEp.ID, displayTitle, "imported", "library-import", q.String())
					}
				}

				action := ImportAction{
					SourcePath: filePath,
					DestPath:   destPath,
					Action:     "import",
					MediaType:  "episode",
					Title:      displayTitle,
					Quality:    q.String(),
					Executed:   args.Execute,
				}
				reply.Actions = append(reply.Actions, action)
				reply.Imported++
			}
		} else {
			// --- Movie ---
			cacheKey := fmt.Sprintf("%s|%d", strings.ToLower(parsedTitle), parsed.Year)
			movie, ok := movieCache[cacheKey]
			if !ok {
				time.Sleep(250 * time.Millisecond) // TMDB rate limiting
				results, err := s.tmdb.SearchMovieYear(parsedTitle, parsed.Year)
				if (err != nil || len(results) == 0) && parsed.Year > 0 {
					// Retry without year filter as fallback.
					time.Sleep(250 * time.Millisecond)
					results, err = s.tmdb.SearchMovie(parsedTitle)
				}
				if err != nil || len(results) == 0 {
					action := ImportAction{
						SourcePath: filePath,
						Action:     "skip-unknown",
						MediaType:  "movie",
						Reason:     fmt.Sprintf("TMDB search failed for %q", parsedTitle),
					}
					reply.Actions = append(reply.Actions, action)
					reply.Skipped++
					movieCache[cacheKey] = nil
					continue
				}

				// Filter by year if we have one (fuzzy: accept +-1 year).
				bestResult := results[0]
				if parsed.Year > 0 {
					for _, r := range results {
						if abs(r.Year-parsed.Year) <= 1 {
							bestResult = r
							break
						}
					}
				}

				time.Sleep(250 * time.Millisecond)
				m, err := s.tmdb.GetMovie(bestResult.TMDBID)
				if err != nil {
					reply.Errors = append(reply.Errors, fmt.Sprintf("TMDB get movie %q: %v", parsedTitle, err))
					movieCache[cacheKey] = nil
					continue
				}
				movie = &tmdbMovie{
					tmdbID: m.TMDBID,
					imdbID: m.IMDBID,
					title:  m.Title,
					year:   m.Year,
				}
				movieCache[cacheKey] = movie
			}

			if movie == nil {
				action := ImportAction{
					SourcePath: filePath,
					Action:     "skip-unknown",
					MediaType:  "movie",
					Reason:     fmt.Sprintf("no TMDB match for %q", parsedTitle),
				}
				reply.Actions = append(reply.Actions, action)
				reply.Skipped++
				continue
			}

			q := parsed.Quality
			if q == quality.Unknown {
				q = quality.WEBDL1080p
			}

			displayTitle := fmt.Sprintf("%s (%d)", movie.title, movie.year)
			destPath := organize.MoviePath(s.cfg.Library.Movies, movie.title, movie.year, q, ext)

			// Check DB.
			dbMovie, err := s.db.FindMovieByTmdbID(movie.tmdbID)
			if err != nil {
				reply.Errors = append(reply.Errors, fmt.Sprintf("db lookup movie: %v", err))
				continue
			}

			if dbMovie != nil && dbMovie.Status == "downloaded" && dbMovie.FilePath.String != "" {
				// Check if this is a quality upgrade.
				existingQ := quality.Unknown
				if dbMovie.Quality.Valid {
					existingQ = quality.Parse(dbMovie.Quality.String)
				}
				if q.BetterThan(existingQ) {
					// Quality upgrade opportunity.
					if args.Execute {
						oldPath := dbMovie.FilePath.String
						if err := organize.Import(filePath, destPath); err != nil {
							reply.Errors = append(reply.Errors, fmt.Sprintf("upgrade import %s: %v", filePath, err))
							continue
						}
						if !sameFile(oldPath, destPath) {
							os.Remove(oldPath)
						}
						s.db.UpdateMovieStatus(dbMovie.ID, "downloaded", q.String(), destPath)
						s.db.AddHistory("movie", dbMovie.ID, displayTitle, "upgraded", "library-import", q.String())
					}
					action := ImportAction{
						SourcePath: filePath,
						DestPath:   destPath,
						Action:     "upgrade",
						MediaType:  "movie",
						Title:      displayTitle,
						Quality:    q.String(),
						Reason:     fmt.Sprintf("upgrade from %s", existingQ.String()),
						Executed:   args.Execute,
					}
					reply.Actions = append(reply.Actions, action)
					reply.Upgraded++
					continue
				}
				action := ImportAction{
					SourcePath: filePath,
					DestPath:   dbMovie.FilePath.String,
					Action:     "skip-tracked",
					MediaType:  "movie",
					Title:      displayTitle,
					Quality:    q.String(),
					Reason:     "already downloaded",
				}
				reply.Actions = append(reply.Actions, action)
				reply.Skipped++
				continue
			}

			if args.Execute {
				var movieID int64
				if dbMovie != nil {
					movieID = dbMovie.ID
				} else {
					movieID, err = s.db.AddMovie(movie.tmdbID, movie.imdbID, movie.title, movie.year, "", "")
					if err != nil {
						reply.Errors = append(reply.Errors, fmt.Sprintf("add movie %s: %v", movie.title, err))
						continue
					}
				}
				if err := organize.Import(filePath, destPath); err != nil {
					reply.Errors = append(reply.Errors, fmt.Sprintf("import %s: %v", filePath, err))
					continue
				}
				s.db.UpdateMovieStatus(movieID, "downloaded", q.String(), destPath)
				s.db.AddHistory("movie", movieID, displayTitle, "imported", "library-import", q.String())
			}

			action := ImportAction{
				SourcePath: filePath,
				DestPath:   destPath,
				Action:     "import",
				MediaType:  "movie",
				Title:      displayTitle,
				Quality:    q.String(),
				Executed:   args.Execute,
			}
			reply.Actions = append(reply.Actions, action)
			reply.Imported++
		}
	}

	return nil
}

// ---------------------------------------------------------------------------
// LibraryCleanup RPC
// ---------------------------------------------------------------------------

// LibraryCleanup scans the library directories and reports orphan files
// (not in DB), misnamed tracked files, and missing files (in DB but not on disk).
// Dry-run by default.
func (s *Service) LibraryCleanup(args *LibraryCleanupArgs, reply *LibraryCleanupReply) error {
	moviePaths, err := s.db.AllMovieFilePaths()
	if err != nil {
		return fmt.Errorf("LibraryCleanup: %w", err)
	}
	episodePaths, err := s.db.AllEpisodeFilePaths()
	if err != nil {
		return fmt.Errorf("LibraryCleanup: %w", err)
	}

	// Files are matched by identity: a library reached through a link, or moved
	// since the import, has the same files under another path.
	tracked := make(map[fileID]libraryTrackedFile)
	track := func(paths map[string]int64, mediaType string) error {
		for path, id := range paths {
			fid, err := identify(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				// Without this file's identity it would look like an orphan.
				return fmt.Errorf("LibraryCleanup: %w", err)
			}
			tracked[fid] = libraryTrackedFile{mediaType: mediaType, id: id}
		}
		return nil
	}
	if err := track(moviePaths, "movie"); err != nil {
		return err
	}
	if err := track(episodePaths, "episode"); err != nil {
		return err
	}

	s.walkLibrary(s.cfg.Library.Movies, "movie", tracked, reply)
	s.walkLibrary(s.cfg.Library.TV, "episode", tracked, reply)

	// Decide before touching anything.
	if args.Delete && args.Execute && reply.Orphans > orphansWithoutConfirm && args.Confirm != reply.Orphans {
		var size int64
		for _, f := range reply.Findings {
			if f.Finding == "orphan" {
				size += f.Size
			}
		}
		return fmt.Errorf("this would delete %d files (%s) that udl does not track, nothing was changed; if that is what you want, add --confirm %d",
			reply.Orphans, formatBytes(size), reply.Orphans)
	}
	if args.Execute {
		var changed bool
		for i := range reply.Findings {
			f := &reply.Findings[i]
			switch {
			case f.Finding == "orphan" && args.Delete:
				if err := os.Remove(f.FilePath); err != nil {
					s.log.Error("cleanup: delete orphan", "path", f.FilePath, "error", err)
					continue
				}
				s.log.Info("cleanup: deleted orphan", "path", f.FilePath)
				f.Deleted, changed = true, true
			case f.Finding == "misnamed" && args.Rename:
				if err := s.renameToExpected(f); err != nil {
					s.log.Error("cleanup: rename", "from", f.FilePath, "to", f.ExpectedPath, "error", err)
					continue
				}
				f.Renamed, changed = true, true
			}
		}
		if changed {
			reply.EmptyDirsRemoved += removeEmptyDirs(s.cfg.Library.Movies)
			reply.EmptyDirsRemoved += removeEmptyDirs(s.cfg.Library.TV)
		}
	}

	// Last, so that it sees the files where they are now.
	s.checkMissingFiles(args, reply)
	return nil
}

// orphansWithoutConfirm is how many files --delete removes without being told
// the number. More than a few usually means a collection udl never managed.
const orphansWithoutConfirm = 10

// libraryTrackedFile associates a file with its media type and DB ID.
type libraryTrackedFile struct {
	mediaType string
	id        int64
}

// fileID identifies a file whatever path leads to it.
type fileID struct{ dev, ino uint64 }

func identify(path string) (fileID, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileID{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, fmt.Errorf("cannot identify %s", path)
	}
	return fileID{uint64(st.Dev), uint64(st.Ino)}, nil
}

// sameFile reports whether two paths lead to one existing file.
func sameFile(a, b string) bool {
	x, errA := identify(a)
	y, errB := identify(b)
	return errA == nil && errB == nil && x == y
}

// walkDir is filepath.WalkDir for the contents of a root that may be a link.
func walkDir(root string, fn fs.WalkDirFunc) {
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		filepath.WalkDir(filepath.Join(root, e.Name()), fn)
	}
}

// walkLibrary scans a library directory and classifies files as ok, orphan, or
// misnamed. It changes nothing.
func (s *Service) walkLibrary(root, mediaType string, tracked map[fileID]libraryTrackedFile, reply *LibraryCleanupReply) {
	if root == "" {
		return
	}
	walkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !organize.IsMediaFile(path) {
			return nil
		}
		fid, err := identify(path)
		if err != nil {
			s.log.Warn("cleanup: skipping file", "path", path, "error", err)
			return nil
		}
		reply.Scanned++

		rel, _ := filepath.Rel(root, path)
		folder, _, _ := strings.Cut(rel, string(filepath.Separator))
		finding := CleanupFinding{FilePath: path, MediaType: mediaType, Folder: folder}
		if info, err := os.Stat(path); err == nil {
			finding.Size = info.Size()
		}

		tf, isTracked := tracked[fid]
		if !isTracked {
			finding.Finding = "orphan"
			reply.Findings = append(reply.Findings, finding)
			reply.Orphans++
			return nil
		}

		expected, title, err := s.expectedPath(tf, strings.ToLower(filepath.Ext(path)))
		if err != nil {
			s.log.Warn("cleanup: expected path", "path", path, "error", err)
			return nil
		}
		if path == expected || sameFile(path, expected) {
			return nil
		}
		finding.Finding, finding.ExpectedPath = "misnamed", expected
		finding.MediaType, finding.Title, finding.id = tf.mediaType, title, tf.id
		reply.Findings = append(reply.Findings, finding)
		reply.Misnamed++
		return nil
	})
}

// expectedPath is where a tracked file belongs, and what to call the item.
func (s *Service) expectedPath(tf libraryTrackedFile, ext string) (path, title string, err error) {
	if tf.mediaType == "movie" {
		movie, err := s.db.GetMovie(tf.id)
		if err != nil {
			return "", "", err
		}
		return organize.MoviePath(s.cfg.Library.Movies, movie.Title, movie.Year, quality.Parse(movie.Quality.String), ext),
			fmt.Sprintf("%s (%d)", movie.Title, movie.Year), nil
	}
	ep, err := s.db.GetEpisode(tf.id)
	if err != nil {
		return "", "", err
	}
	series, err := s.db.GetSeries(ep.SeriesID)
	if err != nil {
		return "", "", err
	}
	return organize.EpisodePath(s.cfg.Library.TV, series.Title, series.Year,
			ep.Season, ep.Episode, ep.Title.String, quality.Parse(ep.Quality.String), ext),
		fmt.Sprintf("%s S%02dE%02d", series.Title, ep.Season, ep.Episode), nil
}

// renameToExpected moves a misnamed video, and the subtitles named after it,
// to where they belong. It never replaces a file.
func (s *Service) renameToExpected(f *CleanupFinding) error {
	if exists(f.ExpectedPath) {
		return fmt.Errorf("there is already a file at the destination")
	}
	if err := os.MkdirAll(filepath.Dir(f.ExpectedPath), 0o755); err != nil {
		return err
	}
	if err := os.Rename(f.FilePath, f.ExpectedPath); err != nil {
		return err
	}
	var err error
	if f.MediaType == "movie" {
		var m *database.Movie
		if m, err = s.db.GetMovie(f.id); err == nil {
			err = s.db.UpdateMovieStatus(f.id, m.Status, m.Quality.String, f.ExpectedPath)
		}
	} else {
		var ep *database.Episode
		if ep, err = s.db.GetEpisode(f.id); err == nil {
			err = s.db.UpdateEpisodeStatus(f.id, ep.Status, ep.Quality.String, f.ExpectedPath)
		}
	}
	if err != nil {
		// Without a record of the move the file would look missing.
		return errors.Join(err, os.Rename(f.ExpectedPath, f.FilePath))
	}

	base := strings.TrimSuffix(f.FilePath, filepath.Ext(f.FilePath))
	target := strings.TrimSuffix(f.ExpectedPath, filepath.Ext(f.ExpectedPath))
	entries, _ := os.ReadDir(filepath.Dir(f.FilePath))
	for _, e := range entries {
		sub := filepath.Join(filepath.Dir(f.FilePath), e.Name())
		suffix, ok := strings.CutPrefix(sub, base+".")
		if !ok || !organize.IsSubtitleFile(sub) || exists(target+"."+suffix) {
			continue
		}
		if err := os.Rename(sub, target+"."+suffix); err != nil {
			s.log.Warn("cleanup: rename subtitle", "path", sub, "error", err)
		}
	}
	return nil
}

// checkMissingFiles reports "downloaded" entries whose file is gone, and
// optionally resets them to "wanted", or records the path again if the video
// is in its folder after all. A library that is offline is skipped.
func (s *Service) checkMissingFiles(args *LibraryCleanupArgs, reply *LibraryCleanupReply) {
	broken, offline, err := s.brokenFiles()
	if err != nil {
		s.log.Error("cleanup: check files", "error", err)
		return
	}
	for _, root := range offline {
		s.log.Warn("cleanup: library is empty or not mounted, missing files not checked", "path", root)
	}
	for _, b := range broken {
		if !b.Missing {
			continue
		}
		if b.Found != "" {
			// The video is there; downloading it again would be a waste.
			reply.Findings = append(reply.Findings, CleanupFinding{
				FilePath: b.Found, Finding: "unlinked", MediaType: b.Category, Title: b.Title,
			})
			if args.Execute {
				q := parser.Parse(filepath.Base(b.Found)).Quality
				if err := s.db.UpdateMediaStatus(b.Category, b.ID, "downloaded", q.String(), b.Found); err != nil {
					s.log.Error("cleanup: relink file", "title", b.Title, "error", err)
				}
			}
			continue
		}
		reply.Findings = append(reply.Findings, CleanupFinding{
			FilePath:  b.Path,
			Finding:   "missing",
			MediaType: b.Category,
			Title:     b.Title,
		})
		reply.Missing++
		if args.Execute {
			if err := s.db.UpdateMediaStatus(b.Category, b.ID, "wanted", "", ""); err != nil {
				s.log.Error("cleanup: reset missing file", "title", b.Title, "error", err)
			}
		}
	}
}

// removeEmptyDirs walks a directory tree bottom-up and removes empty directories.
// Returns the count of directories removed.
func removeEmptyDirs(root string) int {
	if root == "" {
		return 0
	}
	var removed int
	var dirs []string
	walkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	// Reverse order = deepest first.
	for i := len(dirs) - 1; i >= 0; i-- {
		entries, err := os.ReadDir(dirs[i])
		if err != nil {
			continue
		}
		if len(entries) == 0 {
			if os.Remove(dirs[i]) == nil {
				removed++
			}
		}
	}
	return removed
}

// ---------------------------------------------------------------------------
// LibraryPruneIncomplete RPC
// ---------------------------------------------------------------------------

// PruneIncompleteArgs contains arguments for the LibraryPruneIncomplete RPC method.
type PruneIncompleteArgs struct {
	Execute bool `doc:"Remove the folders; without it nothing changes"`
}

// PruneIncompleteFinding describes a single orphan incomplete directory.
type PruneIncompleteFinding struct {
	Dir    string
	Reason string // "completed", "failed", "unknown"
	Size   int64
	Pruned bool
}

// PruneIncompleteReply contains the reply for the LibraryPruneIncomplete RPC method.
type PruneIncompleteReply struct {
	Findings   []PruneIncompleteFinding
	TotalSize  int64
	TotalDirs  int
	PrunedDirs int
}

// parseIncompleteDirName recognises the layouts the daemon creates under the
// incomplete directory: "{category}-{id}" for Usenet downloads and
// "plex-{category}-{id}" for Plex friend downloads. Anything else returns
// ok=false, which callers must treat as "not ours, do not delete": an
// unrecognized layout is never evidence that a directory is disposable.
func parseIncompleteDirName(name string) (category string, mediaID int64, ok bool) {
	rest := strings.TrimPrefix(name, "plex-")
	category, idPart, found := strings.Cut(rest, "-")
	if !found || (category != "movie" && category != "episode") {
		return "", 0, false
	}
	id, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil || id <= 0 {
		return "", 0, false
	}
	return category, id, true
}

// LibraryPruneIncomplete scans the incomplete directory for orphan download dirs
// whose corresponding download has completed, failed, or doesn't exist.
//
// Only directories whose name parses as one of the daemon's own layouts are
// candidates for removal, and an unrecognized name is never removed: this has
// to be safe to run against a live box, where a wrong guess destroys an active
// download (see issue #4).
func (s *Service) LibraryPruneIncomplete(args *PruneIncompleteArgs, reply *PruneIncompleteReply) error {
	incDir := s.cfg.Paths.Incomplete
	if incDir == "" {
		return fmt.Errorf("LibraryPruneIncomplete: incomplete path not configured")
	}

	entries, err := os.ReadDir(incDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // no incomplete dir = nothing to prune
		}
		return fmt.Errorf("LibraryPruneIncomplete: %w", err)
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		dirName := entry.Name()
		dirPath := filepath.Join(incDir, dirName)

		category, mediaID, recognized := parseIncompleteDirName(dirName)

		var reason string
		prunable := false
		if !recognized {
			// Could be a manual leftover, a sample dir, or a layout we don't
			// know about. Report it, never delete it.
			reason = "unknown"
		} else {
			table := "movies"
			if category == "episode" {
				table = "episodes"
			}
			var status string
			err := s.db.QueryRow(fmt.Sprintf(`SELECT status FROM %s WHERE id = ?`, table), mediaID).Scan(&status)
			switch {
			case err != nil:
				// Our naming, but no such media: a genuine orphan.
				reason, prunable = "orphan", true
			case status == "downloaded":
				reason, prunable = "completed", true
			case status == "failed":
				reason, prunable = "failed", true
			case status == "queued", status == "downloading", status == "post_processing":
				continue // active download — not an orphan
			default:
				reason = status
			}
		}

		size := dirSize(dirPath)
		finding := PruneIncompleteFinding{
			Dir:    dirPath,
			Reason: reason,
			Size:   size,
		}
		if args.Execute && prunable {
			if err := os.RemoveAll(dirPath); err == nil {
				finding.Pruned = true
				reply.PrunedDirs++
			}
		}
		reply.Findings = append(reply.Findings, finding)
		reply.TotalSize += size
		reply.TotalDirs++
	}

	return nil
}

// dirSize returns the total size of all files in a directory tree.
func dirSize(path string) int64 {
	var size int64
	filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		size += info.Size()
		return nil
	})
	return size
}

// ---------------------------------------------------------------------------
// LibraryVerify RPC
// ---------------------------------------------------------------------------

// LibraryVerifyArgs contains arguments for the LibraryVerify RPC method.
type LibraryVerifyArgs struct {
	Fix bool // Claim untracked files that match something wanted or failed
}

// LibraryVerifyReply contains the reply for the LibraryVerify RPC method.
type LibraryVerifyReply struct {
	Findings []CleanupFinding
	Orphans  int
	Misnamed int
	Missing  int
	Claimed  int // orphans successfully matched and claimed
}

// LibraryVerify runs a read-only DB↔disk consistency check combining missing
// file detection, orphan detection, and misname detection into a single report.
// With Fix=true, it also attempts to claim orphan files by parsing their filenames
// and matching them against wanted/failed movies and episodes in the database.
func (s *Service) LibraryVerify(args *LibraryVerifyArgs, reply *LibraryVerifyReply) error {
	// Use cleanup logic in dry-run mode (never modifies anything).
	cleanupArgs := &LibraryCleanupArgs{
		Rename:  false,
		Delete:  false,
		Execute: false,
	}
	var cleanupReply LibraryCleanupReply
	if err := s.LibraryCleanup(cleanupArgs, &cleanupReply); err != nil {
		return err
	}

	reply.Findings = cleanupReply.Findings
	reply.Orphans = cleanupReply.Orphans
	reply.Misnamed = cleanupReply.Misnamed
	reply.Missing = cleanupReply.Missing

	if args.Fix {
		s.claimOrphans(reply)
	}

	return nil
}

// claimOrphans attempts to match orphan files against wanted/failed media items.
// Successfully claimed orphans are removed from findings and the DB is updated.
func (s *Service) claimOrphans(reply *LibraryVerifyReply) {
	var remaining []CleanupFinding
	for _, f := range reply.Findings {
		if f.Finding != "orphan" {
			remaining = append(remaining, f)
			continue
		}

		base := filepath.Base(f.FilePath)
		parsed := parser.Parse(base)

		var claimed bool
		q := parsed.Quality.String()

		if f.MediaType == "movie" && parsed.Title != "" {
			ok, err := s.db.ClaimOrphanMovie(parsed.Title, parsed.Year, f.FilePath, q)
			if err != nil {
				s.log.Warn("claim orphan movie", "path", f.FilePath, "error", err)
			}
			claimed = ok
		} else if f.MediaType == "episode" && parsed.IsTV && parsed.Season >= 0 && parsed.Episode >= 0 {
			// Try parsed title first, then fall back to extracting the series name
			// from the parent directory (handles non-standard filenames).
			seriesTitle := parsed.Title
			if seriesTitle == "" || !s.seriesExists(seriesTitle) {
				dirTitle := seriesTitleFromPath(f.FilePath, s.cfg.Library.TV)
				if dirTitle != "" {
					seriesTitle = dirTitle
				}
			}
			ok, err := s.db.ClaimOrphanEpisode(seriesTitle, parsed.Season, parsed.Episode, f.FilePath, q)
			if err != nil {
				s.log.Warn("claim orphan episode", "path", f.FilePath, "error", err)
			}
			claimed = ok
		}

		if claimed {
			s.log.Info("claimed orphan", "type", f.MediaType, "path", f.FilePath)
			reply.Claimed++
			reply.Orphans--
		} else {
			remaining = append(remaining, f)
		}
	}
	reply.Findings = remaining
}

// seriesExists returns true if a series with the given title exists in the DB.
func (s *Service) seriesExists(title string) bool {
	series, err := s.db.FindSeriesByTitle(title)
	return err == nil && series != nil
}

// seriesTitleFromPath extracts the series name from a TV library path.
// Expects structure: root/Series Name (Year)/[Season XX/]file.mkv
// Strips the trailing " (YYYY)" or " (YYYY-YYYY)" from the folder name.
func seriesTitleFromPath(filePath, tvRoot string) string {
	rel, err := filepath.Rel(tvRoot, filePath)
	if err != nil {
		return ""
	}
	// First component is the series folder.
	parts := strings.SplitN(rel, string(filepath.Separator), 2)
	if len(parts) == 0 {
		return ""
	}
	folder := parts[0]
	// Strip trailing " (YYYY)" or " (YYYY-YYYY)".
	if idx := strings.LastIndex(folder, " ("); idx > 0 {
		folder = folder[:idx]
	}
	return folder
}
