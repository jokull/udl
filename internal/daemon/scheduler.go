package daemon

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jokull/udl/internal/plex"
	"github.com/jokull/udl/internal/seerr"
	"github.com/jokull/udl/internal/tmdb"
	"github.com/jokull/udl/internal/tvmaze"
)

// Scheduler runs periodic tasks for the daemon.
type Scheduler struct {
	svc           *Service
	tmdb          *tmdb.Client
	tvmaze        *tvmaze.Client
	seerr         *seerr.Client // nil if Seerr integration is disabled
	stop          chan struct{}
	stopOnce      sync.Once
	watchlistETag string
}

// NewScheduler creates a scheduler that shares the Service's searcher, DB,
// and plex client.
func NewScheduler(svc *Service, tc *tmdb.Client, sc *seerr.Client) *Scheduler {
	return &Scheduler{
		svc:    svc,
		tmdb:   tc,
		tvmaze: tvmaze.New(),
		seerr:  sc,
		stop:   make(chan struct{}),
	}
}

// Start begins the scheduler loops. Non-blocking — runs in background goroutines.
func (s *Scheduler) Start(ctx context.Context) {
	go s.episodeSearchLoop(ctx)
	go s.searchLoop(ctx)
	go s.refreshLoop(ctx)
	go s.shadowRebuildLoop(ctx)
	go s.libraryFilesLoop(ctx)
	if s.seerr != nil {
		go s.seerrApproveLoop(ctx)
	}
	if s.svc.plex != nil && s.svc.cfg.Plex.Watchlist {
		go s.watchlistLoop(ctx)
	}
}

// watchlistLoop conditionally checks Plex once a minute. Plex's documented
// webhooks do not include Universal Watchlist changes; ETag makes unchanged
// checks a 304 with no XML body.
func (s *Scheduler) watchlistLoop(ctx context.Context) {
	s.runWatchlistSync(ctx)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case <-ticker.C:
			s.runWatchlistSync(ctx)
		}
	}
}

func (s *Scheduler) runWatchlistSync(ctx context.Context) {
	result, err := s.svc.plex.Watchlist(ctx, s.watchlistETag)
	if err != nil {
		s.svc.log.Error("watchlist: fetch failed", "error", err)
		return
	}
	if result.NotModified {
		return
	}

	added, available, tracked, skipped := 0, 0, 0, 0
	complete := true
	for _, item := range result.Items {
		if item.TMDBID == 0 {
			s.svc.log.Warn("watchlist: item has no TMDB identity", "title", item.Title, "year", item.Year)
			skipped++
			continue
		}
		switch item.Type {
		case "movie":
			existing, lookupErr := s.svc.db.FindMovieByTmdbID(item.TMDBID)
			if lookupErr != nil {
				s.svc.log.Error("watchlist: movie lookup failed", "title", item.Title, "error", lookupErr)
				complete = false
				continue
			}
			if existing != nil {
				tracked++
				continue
			}
			present, checkErr := s.watchlistMovieAvailable(item)
			if checkErr != nil {
				s.svc.log.Warn("watchlist: movie availability uncertain", "title", item.Title, "error", checkErr)
				complete = false
				continue
			}
			if present {
				available++
				continue
			}
			var reply AddMovieReply
			if err := s.svc.AddMovie(&AddMovieArgs{TmdbID: TMDBID(item.TMDBID)}, &reply); err != nil {
				s.svc.log.Error("watchlist: add movie failed", "title", item.Title, "error", err)
				complete = false
				continue
			}
			added++
			s.svc.log.Info("watchlist: added movie", "title", reply.Title, "year", reply.Year)
		case "show":
			existing, lookupErr := s.svc.db.FindSeriesByTmdbID(item.TMDBID)
			if lookupErr != nil {
				s.svc.log.Error("watchlist: series lookup failed", "title", item.Title, "error", lookupErr)
				complete = false
				continue
			}
			if existing != nil {
				tracked++
				continue
			}
			present, checkErr := s.watchlistSeriesAvailable(item)
			if checkErr != nil {
				s.svc.log.Warn("watchlist: series availability uncertain", "title", item.Title, "error", checkErr)
				complete = false
				continue
			}
			if present {
				available++
				continue
			}
			var reply AddSeriesReply
			if err := s.svc.AddSeries(&AddSeriesArgs{TmdbID: TMDBID(item.TMDBID)}, &reply); err != nil {
				s.svc.log.Error("watchlist: add series failed", "title", item.Title, "error", err)
				complete = false
				continue
			}
			added++
			s.svc.log.Info("watchlist: added series", "title", reply.Title, "year", reply.Year)
		default:
			skipped++
		}
	}
	if complete {
		s.watchlistETag = result.ETag
	}
	s.svc.log.Info("watchlist: sync complete", "items", len(result.Items), "added", added,
		"available", available, "tracked", tracked, "skipped", skipped, "complete", complete)
}

func (s *Scheduler) watchlistMovieAvailable(item plex.WatchlistItem) (bool, error) {
	owned, err := s.svc.plex.DiscoverOwnedServer()
	if err != nil {
		return false, err
	}
	matches, err := s.svc.plex.SearchMovie(*owned, item.Title, item.Year, item.IMDBID, item.TMDBID)
	if err != nil || len(matches) > 0 {
		return len(matches) > 0, err
	}
	servers, err := s.svc.plex.DiscoverServers()
	if err != nil {
		return false, err
	}
	var uncertain error
	for _, server := range servers {
		matches, searchErr := s.svc.plex.SearchMovie(server, item.Title, item.Year, item.IMDBID, item.TMDBID)
		if searchErr != nil {
			uncertain = searchErr
			continue
		}
		if len(matches) > 0 {
			return true, nil
		}
	}
	return false, uncertain
}

func (s *Scheduler) watchlistSeriesAvailable(item plex.WatchlistItem) (bool, error) {
	owned, err := s.svc.plex.DiscoverOwnedServer()
	if err != nil {
		return false, err
	}
	match, err := s.svc.plex.SearchShow(*owned, item.Title, item.Year, item.IMDBID, item.TMDBID)
	if err != nil || match != nil {
		return match != nil, err
	}
	servers, err := s.svc.plex.DiscoverServers()
	if err != nil {
		return false, err
	}
	var uncertain error
	for _, server := range servers {
		match, searchErr := s.svc.plex.SearchShow(server, item.Title, item.Year, item.IMDBID, item.TMDBID)
		if searchErr != nil {
			uncertain = searchErr
			continue
		}
		if match != nil {
			return true, nil
		}
	}
	return false, uncertain
}

// Stop signals the scheduler to stop. Safe to call multiple times.
func (s *Scheduler) Stop() {
	s.stopOnce.Do(func() {
		close(s.stop)
	})
}

// episodeSearchLoop searches for TV episodes based on air date scheduling.
// Runs immediately on startup, then ticks every 2 minutes. Each tick searches
// up to 5 episodes that are "due" based on how recently they aired.
func (s *Scheduler) episodeSearchLoop(ctx context.Context) {
	s.svc.log.Info("episode search: starting initial run")
	s.runEpisodeSearch()

	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case <-ticker.C:
			s.runEpisodeSearch()
		}
	}
}

// runEpisodeSearch queries due episodes and searches indexers for each.
func (s *Scheduler) runEpisodeSearch() {
	// Clear Plex episode cache so fresh data is fetched each cycle.
	if s.svc.plex != nil {
		s.svc.plex.ClearEpisodeCache()
	}

	episodes, err := s.svc.db.SearchableEpisodes(5)
	if err != nil {
		s.svc.log.Error("episode search: query failed", "error", err)
		return
	}

	if len(episodes) == 0 {
		s.svc.log.Debug("episode search: no episodes due")
		return
	}

	grabbed := 0
	for _, ep := range episodes {
		// Grab attempt cap (issue #3): mark episodes failed after too many
		// grabs without completing instead of re-searching forever.
		grabbedCount, err := s.svc.db.GrabCountSinceCompleted("episode", ep.ID)
		if err != nil {
			s.svc.log.Error("episode search: grab count query failed", "episode_id", ep.ID, "error", err)
		} else if grabbedCount >= grabAttemptLimit {
			if s.svc.rearmGrabCap("episode", ep.ID) {
				s.svc.log.Info("episode grab cap re-armed after park window",
					"series", ep.SeriesTitle, "season", ep.Season, "episode", ep.Episode,
					"previous_grabs", grabbedCount)
			} else {
				if err := s.svc.db.MarkGrabLimitReached("episode", ep.ID, grabbedCount); err != nil {
					s.svc.log.Error("episode search: mark grab limit reached failed", "episode_id", ep.ID, "error", err)
				}
				s.svc.log.Warn("episode grab limit reached, marking failed",
					"series", ep.SeriesTitle, "season", ep.Season, "episode", ep.Episode, "grabs", grabbedCount)
				continue
			}
		}

		tvdbID := 0
		if ep.TvdbID.Valid {
			tvdbID = int(ep.TvdbID.Int64)
		}

		ok, searchErr := s.svc.SearchAndGrabEpisode(&ep, tvdbID)
		if searchErr != nil {
			if isRetryable(searchErr) {
				s.svc.log.Warn("episode search: transient search failure",
					"series", ep.SeriesTitle, "season", ep.Season, "episode", ep.Episode, "error", searchErr)
			} else {
				s.svc.log.Error("episode search: search failed",
					"series", ep.SeriesTitle, "season", ep.Season, "episode", ep.Episode, "error", searchErr)
			}
		}
		if ok {
			grabbed++
		}

		// Update searched_at on success and non-retryable errors so we avoid
		// immediate hammering for deterministic failures.
		if searchErr == nil || !isRetryable(searchErr) {
			if err := s.svc.db.UpdateEpisodeSearchedAt(ep.ID); err != nil {
				s.svc.log.Error("episode search: update searched_at failed", "episode_id", ep.ID, "error", err)
			}
		}
	}

	s.svc.log.Info("episode search: cycle complete", "checked", len(episodes), "grabbed", grabbed)
}

// searchLoop runs periodic search sweeps for wanted movies.
func (s *Scheduler) searchLoop(ctx context.Context) {
	s.svc.log.Info("movie search sweep: running initial cycle")
	s.runMovieSearchSweep()

	// Repeat every 6 hours.
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case <-ticker.C:
			s.svc.log.Info("movie search sweep: running scheduled cycle")
			s.runMovieSearchSweep()
		}
	}
}

// runMovieSearchSweep searches indexers for all wanted movies.
func (s *Scheduler) runMovieSearchSweep() {
	// Clear Plex episode cache so fresh data is fetched each sweep.
	if s.svc.plex != nil {
		s.svc.plex.ClearEpisodeCache()
	}
	if err := s.svc.SearchWantedMovies(); err != nil {
		if isRetryable(err) {
			s.svc.log.Warn("movie search sweep: transient failure", "error", err)
			return
		}
		s.svc.log.Error("movie search sweep: failed", "error", err)
	}
}

// refreshLoop periodically re-fetches episode metadata from TMDB for all monitored series.
func (s *Scheduler) refreshLoop(ctx context.Context) {
	if s.tmdb == nil {
		s.svc.log.Warn("tmdb refresh: disabled (no TMDB client)")
		return
	}

	// Initial delay — let search run first.
	select {
	case <-ctx.Done():
		return
	case <-s.stop:
		return
	case <-time.After(5 * time.Minute):
	}

	s.svc.log.Info("tmdb refresh: running initial cycle")
	result := s.RefreshAllSeries()
	s.svc.log.Info("tmdb refresh: initial cycle complete",
		"checked", result.Checked, "new_episodes", result.NewEpisodes,
		"tvmaze_dates", result.FallbackDates, "ended", result.Ended)

	ticker := time.NewTicker(12 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case <-ticker.C:
			s.svc.log.Info("tmdb refresh: running scheduled cycle")
			result := s.RefreshAllSeries()
			s.svc.log.Info("tmdb refresh: scheduled cycle complete",
				"checked", result.Checked, "new_episodes", result.NewEpisodes,
				"tvmaze_dates", result.FallbackDates, "ended", result.Ended)
		}
	}
}

// RefreshResult summarizes a TMDB refresh run.
type RefreshResult struct {
	Checked       int
	NewEpisodes   int
	Ended         int
	FallbackDates int
}

// RefreshAllSeries re-fetches episode metadata from TMDB for all monitored series.
// New episodes are inserted as "wanted"; ended/canceled series are marked "ended".
func (s *Scheduler) RefreshAllSeries() RefreshResult {
	var result RefreshResult

	if s.tmdb == nil {
		return result
	}

	allSeries, err := s.svc.db.ListSeries()
	if err != nil {
		s.svc.log.Error("tmdb refresh: list series", "error", err)
		return result
	}

	for _, series := range allSeries {
		if series.Status == "ended" {
			continue
		}
		result.Checked++

		// Fetch all episodes from TMDB and upsert (new ones become "wanted").
		episodes, err := s.tmdb.GetAllEpisodes(series.TmdbID)
		if err != nil {
			s.svc.log.Error("tmdb refresh: fetch episodes", "series", series.Title, "error", err)
			continue
		}

		// Epguides currently obtains its episode lists from TVMaze. Query that
		// structured, unauthenticated API only when TMDB left a date blank, and
		// match solely by stable external ID plus season/episode number.
		if s.tvmaze != nil && hasMissingAirDates(episodes) && (series.TvdbID.Valid || series.ImdbID.Valid) {
			tvdbID := 0
			if series.TvdbID.Valid {
				tvdbID = int(series.TvdbID.Int64)
			}
			imdbID := ""
			if series.ImdbID.Valid {
				imdbID = series.ImdbID.String
			}
			cctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			dates, fallbackErr := s.tvmaze.EpisodeDates(cctx, tvdbID, imdbID)
			cancel()
			if fallbackErr != nil {
				s.svc.log.Warn("tvmaze air-date fallback unavailable", "series", series.Title, "error", fallbackErr)
			} else {
				for _, filled := range fillMissingAirDates(episodes, dates) {
					result.FallbackDates++
					s.svc.log.Info("episode air date filled", "source", "tvmaze", "series", series.Title,
						"season", filled.Season, "episode", filled.Episode, "air_date", filled.AirDate)
				}
			}
		}

		for _, ep := range episodes {
			err := s.svc.db.UpsertEpisode(series.ID, ep.Season, ep.Episode, ep.Title, ep.AirDate)
			if err != nil {
				s.svc.log.Error("tmdb refresh: upsert episode", "series", series.Title,
					"season", ep.Season, "episode", ep.Episode, "error", err)
			}
		}

		// Check series status on TMDB.
		tmdbSeries, err := s.tmdb.GetSeries(series.TmdbID)
		if err != nil {
			s.svc.log.Error("tmdb refresh: get series status", "series", series.Title, "error", err)
		} else {
			udlStatus := tmdb.MapStatus(tmdbSeries.Status)
			if udlStatus == "ended" && series.Status != "ended" {
				if err := s.svc.db.UpdateSeriesStatus(series.ID, "ended"); err != nil {
					s.svc.log.Error("tmdb refresh: update status", "series", series.Title, "error", err)
				} else {
					s.svc.log.Info("tmdb refresh: series ended", "series", series.Title, "tmdb_status", tmdbSeries.Status)
					result.Ended++
				}
			}
		}

		if err := s.svc.db.UpdateSeriesRefreshedAt(series.ID); err != nil {
			s.svc.log.Error("tmdb refresh: update refreshed_at", "series", series.Title, "error", err)
		}

		s.svc.log.Info("tmdb refresh: checked series", "series", series.Title, "tmdb_episodes", len(episodes))

		// Rate limit to avoid TMDB API throttling.
		select {
		case <-time.After(250 * time.Millisecond):
		case <-s.stop:
			return result
		}
	}

	return result
}

func hasMissingAirDates(episodes []tmdb.Episode) bool {
	for _, ep := range episodes {
		if ep.AirDate == "" {
			return true
		}
	}
	return false
}

func fillMissingAirDates(episodes []tmdb.Episode, dates map[tvmaze.EpisodeKey]string) []tmdb.Episode {
	var filled []tmdb.Episode
	for i := range episodes {
		if episodes[i].AirDate != "" {
			continue
		}
		key := tvmaze.EpisodeKey{Season: episodes[i].Season, Episode: episodes[i].Episode}
		if date := dates[key]; date != "" {
			episodes[i].AirDate = date
			filled = append(filled, episodes[i])
		}
	}
	return filled
}

// seerrApproveLoop periodically auto-approves pending Seerr requests.
func (s *Scheduler) seerrApproveLoop(ctx context.Context) {
	s.runSeerrApprove()

	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case <-ticker.C:
			s.runSeerrApprove()
		}
	}
}

// runSeerrApprove fetches pending requests from Seerr, approves them,
// and adds the media to UDL for downloading. It also picks up requests
// that Seerr already approved (admins and users with the auto-approve
// permission never enter the pending queue) and adds any media UDL does
// not have yet.
func (s *Scheduler) runSeerrApprove() {
	pending, err := s.seerr.PendingRequests()
	if err != nil {
		s.svc.log.Error("seerr: failed to fetch pending requests", "error", err)
		return
	}

	approved := 0
	for _, r := range pending {
		if err := s.seerr.Approve(r.ID); err != nil {
			s.svc.log.Error("seerr: failed to approve request", "id", r.ID, "error", err)
			continue
		}
		approved++
		s.addRequestedMedia(r)
	}
	if approved > 0 {
		s.svc.log.Info("seerr: approved requests", "count", approved)
	}

	approvedRequests, err := s.seerr.ApprovedRequests()
	if err != nil {
		s.svc.log.Error("seerr: failed to fetch approved requests", "error", err)
		return
	}
	added := 0
	for _, r := range approvedRequests {
		if s.addRequestedMedia(r) {
			added++
		}
	}
	if added > 0 {
		s.svc.log.Info("seerr: added media from auto-approved requests", "count", added)
	}
}

// addRequestedMedia adds the media for a Seerr request to UDL if it is not
// already present. Returns true when newly added.
func (s *Scheduler) addRequestedMedia(r seerr.Request) bool {
	tmdbID := r.Media.TmdbID
	if tmdbID == 0 {
		return false
	}

	switch r.Media.MediaType {
	case "movie":
		existing, err := s.svc.db.FindMovieByTmdbID(tmdbID)
		if err != nil {
			s.svc.log.Error("seerr: lookup movie", "tmdb_id", tmdbID, "error", err)
			return false
		}
		if existing != nil {
			return false
		}
		var reply AddMovieReply
		if err := s.svc.AddMovie(&AddMovieArgs{TmdbID: TMDBID(tmdbID)}, &reply); errors.Is(err, errMovieExcluded) {
			s.svc.log.Info("seerr: request is for an excluded movie, not adding", "tmdb_id", tmdbID)
			return false
		} else if err != nil {
			s.svc.log.Error("seerr: failed to add movie", "tmdb_id", tmdbID, "error", err)
			return false
		}
		s.svc.log.Info("seerr: added movie", "title", reply.Title, "year", reply.Year)
		return true
	case "tv":
		existing, err := s.svc.db.FindSeriesByTmdbID(tmdbID)
		if err != nil {
			s.svc.log.Error("seerr: lookup series", "tmdb_id", tmdbID, "error", err)
			return false
		}
		if existing != nil {
			return false
		}
		var reply AddSeriesReply
		if err := s.svc.AddSeries(&AddSeriesArgs{TmdbID: TMDBID(tmdbID)}, &reply); err != nil {
			s.svc.log.Error("seerr: failed to add series", "tmdb_id", tmdbID, "error", err)
			return false
		}
		s.svc.log.Info("seerr: added series", "title", reply.Title, "year", reply.Year)
		return true
	default:
		s.svc.log.Warn("seerr: unknown media type", "type", r.Media.MediaType, "tmdb_id", tmdbID)
		return false
	}
}
