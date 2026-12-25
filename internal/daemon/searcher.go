package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/newznab"
	"github.com/jokull/udl/internal/parser"
	"github.com/jokull/udl/internal/plex"
	"github.com/jokull/udl/internal/quality"
)

// GrabContext provides metadata needed for both quality selection and Plex
// availability checks.
type GrabContext struct {
	Category string
	MediaID  int64
	Title    string
	Year     int
	ImdbID   string
	TmdbID   int
	Season   int
	Episode  int
	Existing quality.Quality
}

// ScoredRelease is a Newznab release with parsed metadata and quality score.
type ScoredRelease struct {
	Release         newznab.Release
	Parsed          parser.Result
	Quality         quality.Quality
	Score           int    // higher is better
	Rejected        bool   // set by scoreRelease or GrabBest
	RejectionReason string // human-readable rejection reason
	Indexer         string // name of the indexer that returned this release
}

// logSearchFailure reports a failed indexer search, and quietly one that was
// never sent because the indexer is backing off.
func (s *Service) logSearchFailure(msg string, client *newznab.Client, err error, attrs ...any) {
	attrs = append(attrs, "indexer", client.Name, "error", err)
	if errors.Is(err, newznab.ErrPaused) {
		s.log.Debug(msg, attrs...)
		return
	}
	if until, _ := client.SearchPause(); !until.IsZero() {
		attrs = append(attrs, "paused_until", until.Format("15:04"))
	}
	s.log.Warn(msg, attrs...)
}

// SearchMovieReleases queries all indexers for a movie by IMDB ID, falling back
// to text search if IMDB search returns no results.
// expectedTitle is used to filter out mismatched results from indexers.
// expectedYear (if > 0) rejects releases whose parsed year doesn't match.
// Returns scored results sorted best-first.
func (s *Service) SearchMovieReleases(imdbID, expectedTitle string, expectedYear int) ([]ScoredRelease, error) {
	var all []ScoredRelease
	var anySearchSucceeded bool
	var lastErr error
	err := s.withSearchPermit("SearchMovieReleases", func() error {
		for _, client := range s.indexers {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			releases, err := client.SearchMovieContext(ctx, imdbID)
			cancel()
			if err != nil {
				s.logSearchFailure("search movie failed", client, err, "imdb", imdbID)
				lastErr = err
				continue
			}
			anySearchSucceeded = true
			s.log.Info("search movie results", "indexer", client.Name, "imdb", imdbID, "count", len(releases))

			// Fall back to text search if IMDB search returned nothing.
			if len(releases) == 0 && expectedTitle != "" {
				// Clean the query: strip punctuation (colons etc. break some indexers)
				// and remove leading articles.
				query := punctuationRe.ReplaceAllString(expectedTitle, " ")
				query = strings.Join(strings.Fields(query), " ") // collapse whitespace
				for _, article := range []string{"The ", "A ", "An "} {
					if strings.HasPrefix(query, article) {
						query = query[len(article):]
						break
					}
				}
				if expectedYear > 0 {
					query = fmt.Sprintf("%s %d", query, expectedYear)
				}
				ctx, cancel = context.WithTimeout(context.Background(), 12*time.Second)
				releases, err = client.SearchMovieTextContext(ctx, query)
				cancel()
				if err != nil {
					s.logSearchFailure("text search fallback failed", client, err, "query", query)
					lastErr = err
					continue
				}
				anySearchSucceeded = true
				s.log.Info("text search fallback results", "indexer", client.Name, "query", query, "count", len(releases))
			}

			for _, rel := range releases {
				scored := scoreRelease(rel, s.cfg)
				scored.Indexer = client.Name
				if scored.Quality == quality.Unknown {
					continue
				}
				// Verify the parsed title matches what we're looking for.
				if expectedTitle != "" && !titleMatches(scored.Parsed.Title, expectedTitle) {
					s.log.Debug("title mismatch, skipping",
						"release", rel.Title, "parsed", scored.Parsed.Title, "expected", expectedTitle)
					continue
				}
				// Verify the year matches if both sides have one.
				if expectedYear > 0 && scored.Parsed.Year > 0 && scored.Parsed.Year != expectedYear {
					s.log.Debug("year mismatch, skipping",
						"release", rel.Title, "parsed_year", scored.Parsed.Year, "expected_year", expectedYear)
					continue
				}
				all = append(all, scored)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !anySearchSucceeded && lastErr != nil {
		return nil, wrapRetryClass(errorClass(lastErr), "search movie indexers", lastErr)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Score > all[j].Score })
	return all, nil
}

// SearchEpisodeReleases queries all indexers for a TV episode by TVDB ID.
// Returns results sorted best-first, scored for cfg (see episodeConfig).
func (s *Service) SearchEpisodeReleases(cfg *config.Config, tvdbID, season, episode int) ([]ScoredRelease, error) {
	var all []ScoredRelease
	var anySearchSucceeded bool
	var lastErr error
	err := s.withSearchPermit("SearchEpisodeReleases", func() error {
		for _, client := range s.indexers {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			releases, err := client.SearchTVContext(ctx, tvdbID, season, episode)
			cancel()
			if err != nil {
				s.logSearchFailure("search episode failed", client, err,
					"tvdb", tvdbID, "season", season, "episode", episode)
				lastErr = err
				continue
			}
			anySearchSucceeded = true
			s.log.Info("search episode results", "indexer", client.Name,
				"tvdb", tvdbID, "season", season, "episode", episode, "count", len(releases))
			for _, rel := range releases {
				scored := scoreRelease(rel, cfg)
				scored.Indexer = client.Name
				if scored.Quality == quality.Unknown {
					continue
				}
				all = append(all, scored)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !anySearchSucceeded && lastErr != nil {
		return nil, wrapRetryClass(errorClass(lastErr), "search episode indexers", lastErr)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Score > all[j].Score })
	return all, nil
}

// sizeRange defines min/max byte limits for a quality tier within a category.
type sizeRange struct {
	min int64
	max int64
}

// sizeLimits maps "category:quality_group" to byte ranges.
var sizeLimits = map[string]sizeRange{
	"movie:sd":      {200 * 1024 * 1024, 5 * 1024 * 1024 * 1024},
	"movie:720p":    {500 * 1024 * 1024, 10 * 1024 * 1024 * 1024},
	"movie:1080p":   {1 * 1024 * 1024 * 1024, 25 * 1024 * 1024 * 1024},
	"movie:2160p":   {3 * 1024 * 1024 * 1024, 80 * 1024 * 1024 * 1024},
	"movie:remux":   {15 * 1024 * 1024 * 1024, 100 * 1024 * 1024 * 1024},
	"episode:sd":    {50 * 1024 * 1024, 2 * 1024 * 1024 * 1024},
	"episode:720p":  {100 * 1024 * 1024, 4 * 1024 * 1024 * 1024},
	"episode:1080p": {200 * 1024 * 1024, 8 * 1024 * 1024 * 1024},
	"episode:2160p": {500 * 1024 * 1024, 20 * 1024 * 1024 * 1024},
}

// qualityGroup maps a Quality tier to a size-limit group key.
func qualityGroup(q quality.Quality) string {
	switch {
	case q <= quality.DVD:
		return "sd"
	case q <= quality.Bluray720p:
		return "720p"
	case q <= quality.Bluray1080p:
		return "1080p"
	case q <= quality.Bluray2160p:
		return "2160p"
	default:
		return "remux"
	}
}

// formatBytes returns a human-readable size string.
func formatBytes(b int64) string {
	const gb = 1024 * 1024 * 1024
	const mb = 1024 * 1024
	if b >= gb {
		return fmt.Sprintf("%.1f GB", float64(b)/float64(gb))
	}
	return fmt.Sprintf("%d MB", b/mb)
}

// sizeAcceptable checks whether a release size is within the expected range.
// Returns (true, "") if acceptable, or (false, reason) if not.
// Unknown sizes (sizeBytes <= 0) always pass.
func sizeAcceptable(category string, q quality.Quality, sizeBytes int64) (bool, string) {
	if sizeBytes <= 0 {
		return true, ""
	}
	key := category + ":" + qualityGroup(q)
	limits, ok := sizeLimits[key]
	if !ok {
		return true, ""
	}
	if sizeBytes < limits.min {
		return false, fmt.Sprintf("size %s below minimum %s for %s %s", formatBytes(sizeBytes), formatBytes(limits.min), qualityGroup(q), category)
	}
	if sizeBytes > limits.max {
		return false, fmt.Sprintf("size %s above maximum %s for %s %s", formatBytes(sizeBytes), formatBytes(limits.max), qualityGroup(q), category)
	}
	return true, ""
}

// releaseAge parses the PubDate (RFC 2822) and returns the age in days.
// Returns -1 on parse failure.
func releaseAge(pubDate string) int {
	if pubDate == "" {
		return -1
	}
	t, err := mail.ParseDate(pubDate)
	if err != nil {
		return -1
	}
	days := int(time.Since(t).Hours() / 24)
	if days < 0 {
		return 0
	}
	return days
}

// GrabBest picks the best acceptable release and enqueues it for download.
// Returns true if a release was grabbed.
func (s *Service) GrabBest(releases []ScoredRelease, ctx GrabContext) (bool, error) {
	cfg, err := s.configFor(ctx)
	if err != nil {
		return false, err
	}

	// Check Plex friends first — skip Usenet entirely if available there.
	if s.plex != nil {
		plexGrabbed, plexErr := s.grabFromPlex(ctx)
		if plexErr != nil {
			s.log.Debug("plex grab failed, falling through to usenet", "title", ctx.Title, "error", plexErr)
		} else if plexGrabbed {
			s.log.Info("release evaluation", "total", len(releases), "rejected", 0, "grabbed", true, "source", "plex")
			return true, nil
		}
	}

	// Every hard rule is applied before anything picks, so the LLM can only
	// choose among releases the scorer would also have accepted.
	var acceptable []ScoredRelease
	for _, sr := range releases {
		if reason := s.rejectReason(cfg, sr, ctx); reason != "" {
			s.log.Debug("release rejected", "title", sr.Release.Title, "quality", sr.Quality, "reason", reason)
			continue
		}
		acceptable = append(acceptable, sr)
	}
	rejected := len(releases) - len(acceptable)
	if len(acceptable) == 0 {
		s.log.Info("release evaluation", "total", len(releases), "rejected", rejected, "grabbed", false)
		return false, nil
	}

	pick, via := acceptable[0], "score"
	if s.llmCLI != "" {
		idx, err := s.LLMPickRelease(acceptable, ctx)
		switch {
		case err != nil:
			s.log.Warn("LLM pick failed, falling back to scoring", "error", err)
		case idx == -1:
			s.log.Info("LLM said SKIP", "title", ctx.Title)
			return false, nil
		default:
			pick, via = acceptable[idx], "llm"
		}
	}

	grabbed, err := s.grabUsenet(pick, ctx, via)
	if err != nil {
		return false, err
	}
	s.log.Info("release evaluation", "total", len(releases), "rejected", rejected, "grabbed", grabbed)
	return grabbed, nil
}

// rejectReason says why a release may not be grabbed for an item, or "" if it
// may. It is the only place the hard rules live: quality range, size,
// retention, and what has already been tried.
func (s *Service) rejectReason(cfg *config.Config, sr ScoredRelease, ctx GrabContext) string {
	if sr.Rejected {
		return sr.RejectionReason
	}
	if !cfg.Prefs.ShouldGrab(sr.Quality, ctx.Existing) {
		return "outside quality profile"
	}
	if ok, reason := sizeAcceptable(ctx.Category, sr.Quality, sr.Release.Size); !ok {
		return reason
	}
	if limit := cfg.Usenet.RetentionDays; limit > 0 {
		if age := releaseAge(sr.Release.PubDate); age > limit {
			return fmt.Sprintf("article age %dd exceeds retention %dd", age, limit)
		}
	}
	if blocked, _ := s.db.IsBlocklisted(ctx.Category, ctx.MediaID, sr.Release.Title); blocked {
		return "blocklisted"
	}
	if imported, _ := s.db.IsCompletedInHistory(ctx.Category, ctx.MediaID, sr.Release.Title); imported {
		return "already imported"
	}
	// Re-grabbing a release that never completed is pure waste (issue #3).
	if grabbed, _ := s.db.HasGrabbedHistory(ctx.Category, ctx.MediaID, sr.Release.Title); grabbed {
		return "already grabbed without completing"
	}
	return ""
}

func usenetGrab(category string, id int64, sr ScoredRelease) database.Grab {
	return database.Grab{
		Category: category, MediaID: id, Title: sr.Parsed.Title,
		URL: sr.Release.Link, Release: sr.Release.Title, Size: sr.Release.Size,
		Source: "usenet", Quality: sr.Quality.String(),
	}
}

// grabUsenet enqueues a release and hands it to the downloader. Returns false
// if the item is already being downloaded.
func (s *Service) grabUsenet(sr ScoredRelease, ctx GrabContext, via string) (bool, error) {
	// Atomic: only succeeds if the item is wanted or failed.
	enqueued, err := s.db.EnqueueDownload(usenetGrab(ctx.Category, ctx.MediaID, sr))
	if err != nil {
		return false, fmt.Errorf("enqueue download: %w", err)
	}
	if !enqueued {
		s.log.Debug("already active", "title", sr.Release.Title, "category", ctx.Category)
		return false, nil
	}
	s.log.Info("grabbed release",
		"title", sr.Release.Title,
		"quality", sr.Quality,
		"score", sr.Score,
		"picked_by", via,
		"category", ctx.Category,
		"media_id", ctx.MediaID,
	)
	if s.dl != nil {
		s.dl.Enqueue(database.QueueItem{
			MediaID:   ctx.MediaID,
			Category:  ctx.Category,
			Title:     sr.Parsed.Title,
			Status:    "queued",
			NzbURL:    database.NullStr(sr.Release.Link),
			NzbName:   database.NullStr(sr.Release.Title),
			SizeBytes: database.NullInt(sr.Release.Size),
			Source:    database.NullStr("usenet"),
		})
	}
	return true, nil
}

// grabFromPlex checks Plex friends for the media and enqueues an HTTP download
// from the best server, instead of going through Usenet. Returns true if a Plex
// download was enqueued.
//
// Servers are ranked by derived reputation (reliability band, then measured
// throughput) with config overrides on top, rather than being taken as
// whichever friend happened to answer first.
func (s *Service) grabFromPlex(ctx GrabContext) (bool, error) {
	cfg, err := s.configFor(ctx)
	if err != nil {
		return false, err
	}
	var candidates []plex.MediaMatch

	switch ctx.Category {
	case "movie":
		candidates, err = s.plex.FindMovie(ctx.Title, ctx.Year, ctx.ImdbID, ctx.TmdbID, cfg.Prefs.Min)
	case "episode":
		candidates, err = s.plex.FindEpisode(ctx.Title, ctx.Season, ctx.Episode, cfg.Prefs.Min)
	default:
		return false, nil
	}
	if err != nil {
		return false, err
	}
	candidates = withinQuality(candidates, cfg.Prefs)
	if len(candidates) == 0 {
		return false, nil
	}

	policies := s.serverPolicies()
	ranked := rankPlexCandidates(candidates, policies)
	if len(ranked) == 0 {
		s.log.Debug("every plex server offering this item is denied by config", "title", ctx.Title)
		return false, nil
	}

	pick, ok := pickPlexIndex(ranked, policies, s.rand())
	if !ok {
		return false, nil
	}

	// A server can have the item and still fail to hand over a usable part, so
	// walk the ranked candidates rather than giving up on the first failure.
	order := make([]int, 0, len(ranked))
	order = append(order, pick)
	for i := range ranked {
		if i != pick {
			order = append(order, i)
		}
	}

	var (
		info   *plex.DownloadInfo
		match  plex.MediaMatch
		tries  int
		policy serverPolicy
	)
	for _, i := range order {
		if tries >= plexGrabTries {
			break
		}
		tries++
		m := ranked[i]
		got, gerr := s.plex.GetDownloadInfo(m)
		if gerr != nil {
			s.log.Warn("plex download info failed, trying next server",
				"title", ctx.Title, "server", m.ServerName, "error", gerr)
			continue
		}
		info, match, policy = got, m, policies[m.ServerName]
		break
	}
	if info == nil {
		return false, fmt.Errorf("no plex server could provide %q", ctx.Title)
	}

	sourceName := fmt.Sprintf("plex:%s", match.ServerName)
	enqueued, err := s.db.EnqueueDownload(database.Grab{
		Category: ctx.Category, MediaID: ctx.MediaID, Title: ctx.Title,
		URL: info.URL, Release: sourceName, Size: info.Size, Source: "plex", Quality: match.Quality.String(),
	})
	if err != nil {
		return false, fmt.Errorf("enqueue plex download: %w", err)
	}
	if !enqueued {
		s.log.Debug("already active, skipping plex grab", "title", ctx.Title)
		return false, nil
	}

	reliability, mbps := "unknown", 0.0
	if policy.hasScore {
		reliability = fmt.Sprintf("%.0f%%", policy.score.SuccessRate*100)
		mbps = policy.score.Mbps
	}
	s.log.Info("grabbed from plex friend",
		"title", ctx.Title,
		"server", match.ServerName,
		"quality", match.Quality,
		"size_mb", info.Size/(1024*1024),
		"candidates", len(ranked),
		"reliability", reliability,
		"mbps", mbps,
	)

	// Instant dispatch via channel if downloader is available.
	if s.dl != nil {
		s.dl.Enqueue(database.QueueItem{
			MediaID:   ctx.MediaID,
			Category:  ctx.Category,
			Title:     ctx.Title,
			Status:    "queued",
			NzbURL:    database.NullStr(info.URL),
			NzbName:   database.NullStr(sourceName),
			SizeBytes: database.NullInt(info.Size),
			Source:    database.NullStr("plex"),
		})
	}

	return true, nil
}

// withinQuality keeps the copies inside the profile's range. FindMovie and
// FindEpisode only apply the floor, and ranking puts the highest quality first,
// so without the ceiling a 1080p profile would prefer a friend's 4K copy.
func withinQuality(matches []plex.MediaMatch, prefs quality.Prefs) []plex.MediaMatch {
	var out []plex.MediaMatch
	for _, m := range matches {
		if prefs.ShouldGrab(m.Quality, quality.Unknown) {
			out = append(out, m)
		}
	}
	return out
}

// SearchAndGrabMovie searches indexers for a movie and grabs the best result.
func (s *Service) SearchAndGrabMovie(movie *database.Movie) (bool, error) {
	if err := movieExcluded(movie.Title, movie.Year, movie.TmdbID); errors.Is(err, errMovieExcluded) {
		s.log.Info("movie is excluded, skipping search", "title", movie.Title)
		return false, nil
	} else if err != nil {
		return false, err
	}
	imdbID := ""
	if movie.ImdbID.Valid {
		imdbID = movie.ImdbID.String
	}
	if imdbID == "" {
		s.log.Warn("movie has no IMDB ID, skipping search", "title", movie.Title)
		return false, nil
	}

	releases, err := s.SearchMovieReleases(imdbID, movie.Title, movie.Year)
	if err != nil {
		return false, err
	}
	if len(releases) == 0 {
		s.log.Info("no releases found", "title", movie.Title, "imdb", imdbID)
		return false, nil
	}

	existing := existingQualityFromDB(s.db, "movie", movie.ID)
	return s.GrabBest(releases, GrabContext{
		Category: "movie",
		MediaID:  movie.ID,
		Title:    movie.Title,
		Year:     movie.Year,
		ImdbID:   imdbID,
		TmdbID:   movie.TmdbID,
		Existing: existing,
	})
}

// SearchAndGrabEpisode searches indexers for an episode and grabs the best result.
func (s *Service) SearchAndGrabEpisode(ep *database.Episode, tvdbID int) (bool, error) {
	if tvdbID == 0 {
		s.log.Warn("series has no TVDB ID, skipping episode search",
			"series", ep.SeriesTitle, "season", ep.Season, "episode", ep.Episode)
		return false, nil
	}

	cfg, err := s.episodeConfig(ep.SeriesID, ep.Season, ep.Episode)
	if err != nil {
		return false, err
	}
	releases, err := s.SearchEpisodeReleases(cfg, tvdbID, ep.Season, ep.Episode)
	if err != nil {
		return false, err
	}
	if len(releases) == 0 {
		return false, nil
	}

	existing := existingQualityFromDB(s.db, "episode", ep.ID)
	return s.GrabBest(releases, GrabContext{
		Category: "episode",
		MediaID:  ep.ID,
		Title:    ep.SeriesTitle,
		Season:   ep.Season,
		Episode:  ep.Episode,
		Existing: existing,
	})
}

// SearchWantedMovies searches indexers for all wanted movies.
func (s *Service) SearchWantedMovies() error {
	// Reset movies that have been 'failed' for >6h back to 'wanted' so they
	// get re-searched. New indexer results may have appeared since exhaustion.
	if n, err := s.db.ResetFailedMedia(6 * time.Hour); err != nil {
		s.log.Error("movie sweep: reset failed media", "error", err)
	} else if n > 0 {
		s.log.Info("movie sweep: reset stale failed movies to wanted", "count", n)
	}

	if n, err := s.db.UnparkMedia("movie", grabParkWindow); err != nil {
		s.log.Error("movie sweep: unpark movies", "error", err)
	} else if n > 0 {
		s.log.Info("movie sweep: parked movies get another chance", "count", n)
	}

	movies, err := s.db.WantedMovies()
	if err != nil {
		return fmt.Errorf("wanted movies: %w", err)
	}

	var firstErr error
	for i := range movies {
		m := &movies[i]

		// Grab attempt cap: stop re-searching movies grabbed many times
		// without completing (issue #3).
		grabbedCount, err := s.db.GrabCountSinceCompleted("movie", m.ID)
		if err != nil {
			s.log.Error("movie sweep: grab count query failed", "title", m.Title, "error", err)
		} else if grabbedCount >= grabAttemptLimit {
			if s.rearmGrabCap("movie", m.ID) {
				s.log.Info("movie grab cap re-armed after park window",
					"title", m.Title, "previous_grabs", grabbedCount)
			} else {
				if err := s.db.MarkGrabLimitReached("movie", m.ID, grabbedCount); err != nil {
					s.log.Error("movie sweep: mark grab limit reached failed", "title", m.Title, "error", err)
				}
				s.log.Warn("movie grab limit reached, marking failed", "title", m.Title, "grabs", grabbedCount)
				continue
			}
		}

		// Grab cooldown: skip movies grabbed recently without completing.
		if last, err := s.db.LastGrabSinceCompleted("movie", m.ID); err == nil && last != "" {
			if t, err := time.Parse(dbTimeLayout, last); err == nil && time.Since(t) < grabCooldown {
				s.log.Debug("movie sweep: skipping movie in grab cooldown", "title", m.Title, "last_grab", last)
				continue
			}
		}

		grabbed, err := s.SearchAndGrabMovie(m)
		if err != nil {
			if isRetryable(err) {
				s.log.Warn("search movie transient failure", "title", m.Title, "error", err)
			} else {
				s.log.Error("search movie failed", "title", m.Title, "error", err)
			}
			firstErr = err
			continue
		}
		if grabbed {
			s.log.Info("grabbed movie", "title", m.Title)
		}
	}
	if firstErr != nil {
		return wrapRetryClass(errorClass(firstErr), "search wanted movies", firstErr)
	}
	return nil
}

// punctuationRe matches any character that is not a letter, digit, or space.
// Used by SearchMovieReleases for text search fallback query cleaning.
var punctuationRe = regexp.MustCompile(`[^\p{L}\p{N}\s]`)

// grabAttemptLimit is the maximum number of times a media item may be grabbed
// without completing before it is marked failed and left alone (issue #3).
const grabAttemptLimit = 10

// grabCooldown is the minimum time between grab attempts for a media item that
// has not completed. Mirrors database.GrabCooldown for Go-side checks.
const grabCooldown = 6 * time.Hour

// grabParkWindow is how long an item parked by the grab cap stays parked before
// the cap half-opens and it gets another chance.
//
// The cap exists to stop an item churning against indexers forever, not to make
// it permanently undownloadable. The reason it filled up usually changes within
// a week — a new release gets posted, a friend's server comes back, a bug in the
// client gets fixed — and a parked item is invisible to every automatic retry,
// so the decision to give up has to expire like any other verdict.
const grabParkWindow = 7 * 24 * time.Hour

// dbTimeLayout is the shape database.LastGrabSinceCompleted returns.
const dbTimeLayout = "2006-01-02 15:04:05"

// rearmGrabCap reports whether an item that burned the grab cap has been parked
// long enough to deserve another attempt, resetting its counter if so.
func (s *Service) rearmGrabCap(category string, mediaID int64) bool {
	last, err := s.db.LastGrabSinceCompleted(category, mediaID)
	if err != nil || last == "" {
		return false
	}
	t, err := time.Parse(dbTimeLayout, last)
	if err != nil || time.Since(t) < grabParkWindow {
		return false
	}
	if err := s.db.ResetGrabCounter(category, mediaID); err != nil {
		s.log.Error("re-arm grab cap: reset failed", "category", category, "media_id", mediaID, "error", err)
		return false
	}
	return true
}

// rawDiscRe matches release titles for raw Bluray disc images (not playable media files).
var rawDiscRe = regexp.MustCompile(`(?i)\b(COMPLETE\.?BLURAY|AVC\.?REMUX|BDREMUX|DISC\d*|ISO|BDISO)\b`)

// defaultMustNotContain is applied when the config list is empty.
var defaultMustNotContain = []string{"CAM", "HDTS", "TELECINE"}

// tokenSplitRe splits a release title into tokens on any non-alphanumeric run
// (dots, dashes, spaces, brackets, etc.).
var tokenSplitRe = regexp.MustCompile(`[^\p{L}\p{N}]+`)

// mustNotContainMatch reports whether a banned quality term appears in the
// release title as a whole token (case-insensitive). This avoids false
// positives where a short tag like "CAM" appears inside a larger word such as
// "Campus" (issue #2). Multi-token banned terms (containing a separator) fall
// back to a case-insensitive substring check.
func mustNotContainMatch(title, word string) bool {
	word = strings.TrimSpace(word)
	if word == "" {
		return false
	}
	// Multi-token banned terms (e.g. "Off Campus") can't match a single token;
	// fall back to substring matching for those.
	if tokenSplitRe.MatchString(word) {
		return strings.Contains(strings.ToUpper(title), strings.ToUpper(word))
	}
	wordUpper := strings.ToUpper(word)
	for _, tok := range tokenSplitRe.Split(title, -1) {
		if strings.ToUpper(tok) == wordUpper {
			return true
		}
	}
	return false
}

// scoreRelease parses a release title and assigns a quality score.
// Rejects raw disc releases, must-not-contain patterns, and applies preferred word bonuses.
func scoreRelease(rel newznab.Release, cfg *config.Config) ScoredRelease {
	parsed := parser.Parse(rel.Title)
	q := parsed.Quality
	prefs := cfg.Prefs

	sr := ScoredRelease{
		Release: rel,
		Parsed:  parsed,
		Quality: q,
	}

	// Reject raw disc releases.
	if rawDiscRe.MatchString(rel.Title) {
		sr.Rejected = true
		sr.RejectionReason = "raw disc release"
		return sr
	}

	// Must-not-contain filter. Match on whole tokens (word boundaries) so that
	// short quality tags like "CAM" don't falsely match inside larger words
	// (e.g. "Campus"). See issue #2.
	mustNot := cfg.Quality.MustNotContain
	if len(mustNot) == 0 {
		mustNot = defaultMustNotContain
	}
	for _, word := range mustNot {
		if mustNotContainMatch(rel.Title, word) {
			sr.Rejected = true
			sr.RejectionReason = fmt.Sprintf("must_not_contain: %s", word)
			return sr
		}
	}

	// Blocked codecs: hard reject (e.g. AV1 when clients can't decode it).
	// Codec is normalized by the parser (av1/hevc/h264/vc1/mpeg2/xvid/divx).
	if parsed.Codec != "" {
		for _, bc := range cfg.Quality.BlockedCodecs {
			if strings.EqualFold(strings.TrimSpace(bc), parsed.Codec) {
				sr.Rejected = true
				sr.RejectionReason = fmt.Sprintf("blocked codec: %s", parsed.Codec)
				return sr
			}
		}
	}
	score := int(q) * 100 // base score from quality tier
	if q == prefs.Preferred {
		score += 50 // bonus for preferred quality
	}
	// Prefer larger files within the same quality (better bitrate).
	// Cap at +100 (10GB) so massive releases don't dominate.
	if rel.Size > 0 {
		sizeBonus := int(rel.Size / (1024 * 1024 * 100)) // +1 per 100MB
		if sizeBonus > 100 {
			sizeBonus = 100
		}
		score += sizeBonus
	}

	// Preferred words bonus: +200 per match.
	titleUpper := strings.ToUpper(rel.Title)
	for _, word := range cfg.Quality.PreferredWords {
		if strings.Contains(titleUpper, strings.ToUpper(word)) {
			score += 200
		}
	}

	// Preferred codecs bonus: +100 per match — enough to break ties between
	// same-tier releases without dominating quality tier or size.
	if parsed.Codec != "" {
		for _, pc := range cfg.Quality.PreferredCodecs {
			if strings.EqualFold(strings.TrimSpace(pc), parsed.Codec) {
				score += 100
				break
			}
		}
	}
	// Age decay: prefer newer releases. -1 per day old, capped at -500.
	if ageDays := releaseAge(rel.PubDate); ageDays > 0 {
		penalty := ageDays
		if penalty > 500 {
			penalty = 500
		}
		score -= penalty
	}

	sr.Score = score
	return sr
}

// nonAlphanumRe matches any character that is not a letter or digit.
var nonAlphanumRe = regexp.MustCompile(`[^\p{L}\p{N}]+`)

// cleanTitleStopWords are removed from middle positions only (not start/end).
var cleanTitleStopWords = map[string]bool{
	"a": true, "an": true, "the": true,
	"and": true, "or": true, "of": true,
}

// transliterations maps standalone Unicode letters that NFD cannot decompose
// to their ASCII equivalents. Same approach as Sonarr's AdditionalDiacriticsProvider
// and Radarr's ReplaceGermanUmlauts.
var transliterations = map[rune]string{
	'ð': "d", 'Ð': "D",
	'þ': "th", 'Þ': "Th",
	'æ': "ae", 'Æ': "AE",
	'ß': "ss",
	'ł': "l", 'Ł': "L",
	'ø': "o", 'Ø': "O",
}

// foldDiacritics replaces non-decomposable letters via a manual map, then
// strips combining marks via NFD decomposition. Handles macrons (ō→o),
// Icelandic (ð→d, þ→th, æ→ae), German (ß→ss), etc.
func foldDiacritics(s string) string {
	// Step 1: Replace standalone letters that NFD can't decompose.
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if rep, ok := transliterations[r]; ok {
			b.WriteString(rep)
		} else {
			b.WriteRune(r)
		}
	}

	// Step 2: NFD decompose → strip combining marks → NFC recompose.
	s = norm.NFD.String(b.String())
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, s)
	return norm.NFC.String(s)
}

// cleanTitle strips a title down to pure lowercase alphanumeric for exact matching.
// Ports Radarr's CleanMovieTitle approach: strip diacritics, remove non-alphanumeric,
// remove stop words from middle positions, lowercase.
func cleanTitle(title string) string {
	// Fold diacritics and transliterate non-ASCII letters.
	s := foldDiacritics(title)

	s = strings.ToLower(s)

	// Split on non-alphanumeric boundaries to get words.
	words := nonAlphanumRe.Split(s, -1)

	// Remove empty strings from split.
	var filtered []string
	for _, w := range words {
		if w != "" {
			filtered = append(filtered, w)
		}
	}

	// Remove stop words from middle positions only (preserve first and last).
	if len(filtered) > 2 {
		result := []string{filtered[0]}
		for _, w := range filtered[1 : len(filtered)-1] {
			if !cleanTitleStopWords[w] {
				result = append(result, w)
			}
		}
		result = append(result, filtered[len(filtered)-1])
		filtered = result
	}

	return strings.Join(filtered, "")
}

// titleMatches checks if a parsed release title matches the expected title.
// Uses exact equality on cleaned title forms (Radarr's approach).
func titleMatches(parsedTitle, expectedTitle string) bool {
	a := cleanTitle(parsedTitle)
	b := cleanTitle(expectedTitle)
	if a == "" || b == "" {
		return false
	}
	return a == b
}

// existingQualityFromDB looks up the quality of the file we hold for a media
// item. An item with no file has none, even if its quality column is set: a
// movie moved from a shadow to wanted keeps the label of the friend's copy.
func existingQualityFromDB(db *database.DB, category string, mediaID int64) quality.Quality {
	var qualStr string
	var err error

	switch category {
	case "movie":
		err = db.QueryRow(`SELECT COALESCE(quality, '') FROM movies WHERE id = ? AND COALESCE(file_path, '') != ''`, mediaID).Scan(&qualStr)
	case "episode":
		err = db.QueryRow(`SELECT COALESCE(quality, '') FROM episodes WHERE id = ? AND COALESCE(file_path, '') != ''`, mediaID).Scan(&qualStr)
	}

	if err != nil || qualStr == "" {
		return quality.Unknown
	}
	return quality.Parse(qualStr)
}

// annotateRejections marks releases as rejected if they are blocklisted,
// already completed, or previously grabbed without completing.
func annotateRejections(db *database.DB, category string, mediaID int64, releases []ScoredRelease) {
	for i := range releases {
		if releases[i].Rejected {
			continue
		}
		if blocked, _ := db.IsBlocklisted(category, mediaID, releases[i].Release.Title); blocked {
			releases[i].Rejected = true
			releases[i].RejectionReason = "blocklisted"
		} else if imported, _ := db.IsCompletedInHistory(category, mediaID, releases[i].Release.Title); imported {
			releases[i].Rejected = true
			releases[i].RejectionReason = "already completed"
		} else if prevGrabbed, _ := db.HasGrabbedHistory(category, mediaID, releases[i].Release.Title); prevGrabbed {
			releases[i].Rejected = true
			releases[i].RejectionReason = "already grabbed"
		}
	}
}
