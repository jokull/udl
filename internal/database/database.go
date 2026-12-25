// Package database provides SQLite storage for UDL media management.
package database

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jokull/udl/internal/failure"
	_ "modernc.org/sqlite"
)

// DB wraps a *sql.DB connection to the UDL SQLite database.
type DB struct {
	*sql.DB
}

// GrabCooldown is the minimum time between grab attempts for a media item
// that has not yet completed. Prevents nightly re-grab churn of wanted items
// (issue #3).
const GrabCooldown = 6 * time.Hour

// Open opens (or creates) the SQLite database at path, enables WAL mode and
// foreign keys, and runs schema migrations. Use ":memory:" for an in-memory
// database suitable for tests.
func Open(path string) (*DB, error) {
	// Use _pragma DSN parameters so every pooled connection gets foreign_keys=ON.
	// WAL mode is per-database (persistent), but we set it here too for first open.
	dsn := path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	if path == ":memory:" {
		dsn = ":memory:?_pragma=foreign_keys(1)"
	}

	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// Serialize all access through a single connection to avoid SQLite BUSY errors.
	// SQLite only allows one writer at a time; with unlimited pool connections,
	// concurrent goroutines cause "database is locked" errors.
	sqlDB.SetMaxOpenConns(1)

	db := &DB{sqlDB}

	if err := db.migrate(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}

	return db, nil
}

// migrate runs CREATE TABLE IF NOT EXISTS statements for the current schema.
func (db *DB) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS movies (
    id INTEGER PRIMARY KEY,
    tmdb_id INTEGER UNIQUE NOT NULL,
    imdb_id TEXT,
    title TEXT NOT NULL,
    year INTEGER,
    status TEXT NOT NULL DEFAULT 'wanted',
    quality TEXT,
    file_path TEXT,
    added_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    nzb_url TEXT,
    nzb_name TEXT,
    download_progress REAL DEFAULT 0,
    download_size INTEGER,
    download_bytes INTEGER DEFAULT 0,
    download_error TEXT,
    download_source TEXT,
    download_started_at TEXT
);

CREATE TABLE IF NOT EXISTS series (
    id INTEGER PRIMARY KEY,
    tmdb_id INTEGER UNIQUE NOT NULL,
    tvdb_id INTEGER,
    imdb_id TEXT,
    title TEXT NOT NULL,
    year INTEGER,
    status TEXT NOT NULL DEFAULT 'monitored',
    added_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    last_refreshed_at TEXT
);

CREATE TABLE IF NOT EXISTS episodes (
    id INTEGER PRIMARY KEY,
    series_id INTEGER REFERENCES series(id),
    season INTEGER NOT NULL,
    episode INTEGER NOT NULL,
    title TEXT,
    air_date TEXT,
    status TEXT NOT NULL DEFAULT 'wanted',
    quality TEXT,
    file_path TEXT,
    last_searched_at TEXT,
    nzb_url TEXT,
    nzb_name TEXT,
    download_progress REAL DEFAULT 0,
    download_size INTEGER,
    download_bytes INTEGER DEFAULT 0,
    download_error TEXT,
    download_source TEXT,
    download_started_at TEXT,
    UNIQUE(series_id, season, episode)
);

-- Quality profile overrides. -1 means "any": (-1, -1) is the whole series,
-- (2, -1) is season 2. NULL would defeat the primary key.
CREATE TABLE IF NOT EXISTS profile_overrides (
    series_id INTEGER NOT NULL REFERENCES series(id),
    season INTEGER NOT NULL DEFAULT -1,
    episode INTEGER NOT NULL DEFAULT -1,
    profile TEXT NOT NULL,
    PRIMARY KEY (series_id, season, episode)
);

CREATE TABLE IF NOT EXISTS indexers (
    id INTEGER PRIMARY KEY,
    name TEXT NOT NULL,
    url TEXT NOT NULL,
    apikey TEXT NOT NULL,
    last_rss_at TIMESTAMP
);

CREATE TABLE IF NOT EXISTS history (
    id INTEGER PRIMARY KEY,
    media_type TEXT NOT NULL,
    media_id INTEGER NOT NULL,
    title TEXT NOT NULL DEFAULT '',
    event TEXT NOT NULL,
    source TEXT,
    quality TEXT,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS blocklist (
    id INTEGER PRIMARY KEY,
    media_type TEXT NOT NULL,
    media_id INTEGER NOT NULL,
    release_title TEXT NOT NULL,
    reason TEXT,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    -- Why the release was blocked, and when the block lapses. A NULL expiry
    -- means permanent: only a release that arrived wrong, or that the user
    -- rejected, is remembered forever.
    failure_class TEXT,
    expires_at TIMESTAMP
);

-- One row per transfer attempt against a Plex friend server. This is the
-- evidence a server's reputation is derived from: it is keyed by SOURCE, so a
-- flaky friend shows up as a flaky friend instead of as an undownloadable
-- media item. failure_class separates the server's fault (transport) from the
-- release's (content) and from configuration problems (permission).
CREATE TABLE IF NOT EXISTS server_attempts (
    id INTEGER PRIMARY KEY,
    server TEXT NOT NULL,
    category TEXT NOT NULL,
    media_id INTEGER NOT NULL,
    title TEXT NOT NULL DEFAULT '',
    started_at TIMESTAMP NOT NULL,
    ended_at TIMESTAMP NOT NULL,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    bytes_verified INTEGER NOT NULL DEFAULT 0,
    bytes_total INTEGER NOT NULL DEFAULT 0,
    outcome TEXT NOT NULL,                  -- completed | interrupted | failed
    failure_class TEXT NOT NULL DEFAULT '', -- transport | permission | missing | content
    error TEXT
);
`
	_, err := db.Exec(schema)
	if err != nil {
		return err
	}

	if err := db.backfillServerAttempts(); err != nil {
		return fmt.Errorf("backfill server attempts: %w", err)
	}

	for _, idx := range []string{
		`CREATE INDEX IF NOT EXISTS idx_episodes_status ON episodes(status)`,
		`CREATE INDEX IF NOT EXISTS idx_movies_status ON movies(status)`,
		`CREATE INDEX IF NOT EXISTS idx_blocklist_lookup ON blocklist(media_type, media_id, release_title)`,
		`CREATE INDEX IF NOT EXISTS idx_history_lookup ON history(media_type, media_id, event)`,
		`CREATE INDEX IF NOT EXISTS idx_server_attempts_server ON server_attempts(server, ended_at)`,
	} {
		if _, err := db.Exec(idx); err != nil {
			return fmt.Errorf("create index: %w", err)
		}
	}

	// Add monitored column to episodes (idempotent).
	_, err = db.Exec(`ALTER TABLE episodes ADD COLUMN monitored INTEGER NOT NULL DEFAULT 1`)
	if err != nil && !isAlterDuplicate(err) {
		return fmt.Errorf("add monitored column: %w", err)
	}

	// Index on monitored column (must come after ALTER TABLE).
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_episodes_monitored_status ON episodes(monitored, status)`); err != nil {
		return fmt.Errorf("create index: %w", err)
	}

	// Add original_language column to movies and series (idempotent).
	_, err = db.Exec(`ALTER TABLE movies ADD COLUMN original_language TEXT`)
	if err != nil && !isAlterDuplicate(err) {
		return fmt.Errorf("add movies original_language column: %w", err)
	}
	_, err = db.Exec(`ALTER TABLE series ADD COLUMN original_language TEXT`)
	if err != nil && !isAlterDuplicate(err) {
		return fmt.Errorf("add series original_language column: %w", err)
	}

	// Add failure class and expiry to blocklist (idempotent).
	_, err = db.Exec(`ALTER TABLE blocklist ADD COLUMN failure_class TEXT`)
	if err != nil && !isAlterDuplicate(err) {
		return fmt.Errorf("add blocklist failure_class column: %w", err)
	}
	_, err = db.Exec(`ALTER TABLE blocklist ADD COLUMN expires_at TIMESTAMP`)
	if err != nil && !isAlterDuplicate(err) {
		return fmt.Errorf("add blocklist expires_at column: %w", err)
	}
	if err := db.backfillBlocklistClasses(); err != nil {
		return fmt.Errorf("backfill blocklist classes: %w", err)
	}

	// Add poster_path column to movies and series (idempotent).
	_, err = db.Exec(`ALTER TABLE movies ADD COLUMN poster_path TEXT`)
	if err != nil && !isAlterDuplicate(err) {
		return fmt.Errorf("add movies poster_path column: %w", err)
	}
	_, err = db.Exec(`ALTER TABLE series ADD COLUMN poster_path TEXT`)
	if err != nil && !isAlterDuplicate(err) {
		return fmt.Errorf("add series poster_path column: %w", err)
	}

	return nil
}

// backfillBlocklistClasses assigns a failure class to rows written before the
// class was recorded, so that old transient failures stop being permanent.
//
// It also deletes rows that were never releases. Before Plex server faults were
// recorded in server_attempts, a friend's server name was written into the
// release blocklist ("plex:Stradivarius"). Such a row can never match a
// candidate — it is not a release title — but it inflated the blocklist count
// and, because the Usenet retry budget counts blocklist rows per media item, it
// permanently burned the retry budget of whatever item it was attached to.
//
// Idempotent: it only touches rows with no class, and the delete is by pattern.
func (db *DB) backfillBlocklistClasses() error {
	if _, err := db.Exec(`DELETE FROM blocklist WHERE release_title LIKE 'plex:%'`); err != nil {
		return err
	}

	rows, err := db.Query(`SELECT id, COALESCE(reason, ''), created_at FROM blocklist
		WHERE failure_class IS NULL OR failure_class = ''`)
	if err != nil {
		return err
	}
	type pending struct {
		id        int64
		class     failure.Class
		expiresAt sql.NullString
	}
	var work []pending
	for rows.Next() {
		var (
			id        int64
			reason    string
			createdAt sql.NullTime
		)
		if err := rows.Scan(&id, &reason, &createdAt); err != nil {
			rows.Close()
			return err
		}
		p := pending{id: id, class: failure.ClassifyReason(reason)}
		if !p.class.Permanent() {
			// Anchor the cooldown at the row's own age, so a failure that was
			// already old when this migration ran is expired immediately
			// instead of blocking for another full cooldown.
			base := time.Now()
			if createdAt.Valid {
				base = createdAt.Time
			}
			switch {
			case p.class.BlamesUs():
				// Our own fault never holds a release back: it is expired on
				// arrival rather than left with no expiry at all.
				p.expiresAt = sql.NullString{String: base.UTC().Format(tsLayout), Valid: true}
			case p.class.Cooldown() > 0:
				p.expiresAt = sql.NullString{String: base.Add(p.class.Cooldown()).UTC().Format(tsLayout), Valid: true}
			}
		}
		work = append(work, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, p := range work {
		if _, err := db.Exec(`UPDATE blocklist SET failure_class = ?, expires_at = ? WHERE id = ?`,
			string(p.class), p.expiresAt, p.id); err != nil {
			return err
		}
	}

	// Rows classified by an earlier version of this migration cannot be reached
	// by the loop above, which only touches rows with no class. Expire any held
	// by a failure of our own making: the release was never given a fair chance,
	// so it must be a candidate again. Idempotent — after this, no rows match.
	if _, err := db.Exec(`UPDATE blocklist SET expires_at = COALESCE(created_at, CURRENT_TIMESTAMP)
		WHERE failure_class IN (?, ?) AND (expires_at IS NULL OR expires_at > CURRENT_TIMESTAMP)`,
		string(failure.Local), string(failure.Client)); err != nil {
		return err
	}
	return nil
}

func isAlterDuplicate(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "duplicate column") || strings.Contains(msg, "already exists")
}

// ---------------------------------------------------------------------------
// Movie CRUD
// ---------------------------------------------------------------------------

// AddMovie inserts a new movie with status 'wanted' and returns the new row ID.
func (db *DB) AddMovie(tmdbID int, imdbID, title string, year int, originalLanguage, posterPath string) (int64, error) {
	res, err := db.Exec(
		`INSERT INTO movies (tmdb_id, imdb_id, title, year, original_language, poster_path) VALUES (?, ?, ?, ?, ?, ?)`,
		tmdbID, nullString(imdbID), title, year, nullString(originalLanguage), nullString(posterPath),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListMovies returns all movies ordered by added_at descending.
func (db *DB) ListMovies() ([]Movie, error) {
	rows, err := db.Query(
		`SELECT id, tmdb_id, imdb_id, title, year, original_language, poster_path, status, quality, file_path, added_at, download_error
		 FROM movies ORDER BY added_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var movies []Movie
	for rows.Next() {
		var m Movie
		if err := rows.Scan(&m.ID, &m.TmdbID, &m.ImdbID, &m.Title, &m.Year, &m.OriginalLanguage, &m.PosterPath,
			&m.Status, &m.Quality, &m.FilePath, &m.AddedAt, &m.DownloadError); err != nil {
			return nil, err
		}
		movies = append(movies, m)
	}
	return movies, rows.Err()
}

// WantedMovies returns movies with status='wanted'.
func (db *DB) WantedMovies() ([]Movie, error) {
	rows, err := db.Query(
		`SELECT id, tmdb_id, imdb_id, title, year, original_language, poster_path, status, quality, file_path, added_at
		 FROM movies WHERE status = 'wanted' ORDER BY added_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var movies []Movie
	for rows.Next() {
		var m Movie
		if err := rows.Scan(&m.ID, &m.TmdbID, &m.ImdbID, &m.Title, &m.Year, &m.OriginalLanguage, &m.PosterPath,
			&m.Status, &m.Quality, &m.FilePath, &m.AddedAt); err != nil {
			return nil, err
		}
		movies = append(movies, m)
	}
	return movies, rows.Err()
}

// tableFor returns the SQL table name for a category or table alias.
// Panics if the value is not "movies", "episodes", "movie", or "episode".
func tableFor(category string) string {
	switch category {
	case "movies", "movie":
		return "movies"
	case "episodes", "episode":
		return "episodes"
	default:
		panic(fmt.Sprintf("database: invalid table/category %q", category))
	}
}

var allowedMediaTransitions = map[string]map[string]bool{
	"wanted": {
		"wanted":      true,
		"queued":      true,
		"downloading": true,
		"downloaded":  true,
		"failed":      true,
		"shadow":      true, // covered by a shadow at add time — nothing to download
	},
	"queued": {
		"queued":      true,
		"downloading": true,
		"downloaded":  true,
		"failed":      true,
		"wanted":      true,
	},
	"downloading": {
		"downloading":     true,
		"post_processing": true,
		"downloaded":      true,
		"failed":          true,
		"queued":          true,
	},
	"post_processing": {
		"post_processing": true,
		"downloaded":      true,
		"failed":          true,
		"queued":          true,
	},
	"downloaded": {
		"downloaded": true,
		"wanted":     true,
		"failed":     true,
		"shadow":     true,
	},
	"shadow": {
		"shadow":     true,
		"wanted":     true,
		"downloaded": true,
		"failed":     true,
	},
	"failed": {
		"failed": true,
		"wanted": true,
		"queued": true,
	},
}

func isAllowedMediaTransition(from, to string) bool {
	next, ok := allowedMediaTransitions[from]
	if !ok {
		return false
	}
	return next[to]
}

func (db *DB) ensureMediaTransition(table string, id int64, toStatus string) error {
	if _, ok := allowedMediaTransitions[toStatus]; !ok {
		return fmt.Errorf("invalid target status %q", toStatus)
	}
	var current string
	if err := db.QueryRow(fmt.Sprintf(`SELECT status FROM %s WHERE id = ?`, tableFor(table)), id).Scan(&current); err != nil {
		return err
	}
	if !isAllowedMediaTransition(current, toStatus) {
		return fmt.Errorf("invalid status transition %s -> %s", current, toStatus)
	}
	return nil
}

// UpdateMediaStatus updates the status, quality, and file_path of a media item.
// table must be "movies" or "episodes".
func (db *DB) UpdateMediaStatus(table string, id int64, status, quality, filePath string) error {
	if err := db.ensureMediaTransition(table, id, status); err != nil {
		return err
	}
	_, err := db.Exec(
		fmt.Sprintf(`UPDATE %s SET status = ?, quality = ?, file_path = ? WHERE id = ?`, tableFor(table)),
		status, nullString(quality), nullString(filePath), id,
	)
	return err
}

// UpdateMovieStatus updates the status, quality, and file_path of a movie.
func (db *DB) UpdateMovieStatus(id int64, status, quality, filePath string) error {
	return db.UpdateMediaStatus("movies", id, status, quality, filePath)
}

// ---------------------------------------------------------------------------
// Series CRUD
// ---------------------------------------------------------------------------

// AddSeries inserts a new series with status 'monitored' and returns the new row ID.
func (db *DB) AddSeries(tmdbID, tvdbID int, imdbID, title string, year int, originalLanguage, posterPath string) (int64, error) {
	res, err := db.Exec(
		`INSERT INTO series (tmdb_id, tvdb_id, imdb_id, title, year, original_language, poster_path) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		tmdbID, nullInt(tvdbID), nullString(imdbID), title, year, nullString(originalLanguage), nullString(posterPath),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListSeries returns all series ordered by added_at descending.
func (db *DB) ListSeries() ([]Series, error) {
	rows, err := db.Query(
		`SELECT id, tmdb_id, tvdb_id, imdb_id, title, year, original_language, poster_path, status, added_at, last_refreshed_at
		 FROM series ORDER BY added_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []Series
	for rows.Next() {
		var s Series
		if err := rows.Scan(&s.ID, &s.TmdbID, &s.TvdbID, &s.ImdbID, &s.Title, &s.Year, &s.OriginalLanguage, &s.PosterPath,
			&s.Status, &s.AddedAt, &s.LastRefreshedAt); err != nil {
			return nil, err
		}
		list = append(list, s)
	}
	return list, rows.Err()
}

// ---------------------------------------------------------------------------
// Episode CRUD
// ---------------------------------------------------------------------------

// AddEpisode inserts a new episode for a series with status 'wanted'.
func (db *DB) AddEpisode(seriesID int64, season, episode int, title, airDate string) error {
	_, err := db.Exec(
		`INSERT INTO episodes (series_id, season, episode, title, air_date)
		 VALUES (?, ?, ?, ?, ?)`,
		seriesID, season, episode, nullString(title), nullString(airDate),
	)
	return err
}

// UpsertEpisode inserts a new episode and fills metadata that was blank on an
// existing row. Non-empty dates are never overwritten: TMDB remains primary,
// while a fallback provider may safely repair only missing dates.
func (db *DB) UpsertEpisode(seriesID int64, season, episode int, title, airDate string) error {
	_, err := db.Exec(
		`INSERT INTO episodes (series_id, season, episode, title, air_date)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(series_id, season, episode) DO UPDATE SET
		   title = CASE
		     WHEN episodes.title IS NULL OR episodes.title = '' THEN excluded.title
		     ELSE episodes.title
		   END,
		   air_date = CASE
		     WHEN episodes.air_date IS NULL OR episodes.air_date = '' THEN excluded.air_date
		     ELSE episodes.air_date
		   END`,
		seriesID, season, episode, nullString(title), nullString(airDate),
	)
	return err
}

// UpdateSeriesStatus sets the status of a series (e.g. "monitored", "ended").
func (db *DB) UpdateSeriesStatus(id int64, status string) error {
	_, err := db.Exec(`UPDATE series SET status = ? WHERE id = ?`, status, id)
	return err
}

// UpdateSeriesRefreshedAt stamps the current time as the last refresh time for a series.
func (db *DB) UpdateSeriesRefreshedAt(id int64) error {
	_, err := db.Exec(`UPDATE series SET last_refreshed_at = CURRENT_TIMESTAMP WHERE id = ?`, id)
	return err
}

// WantedEpisodes returns episodes with status='wanted' that have already aired,
// joined with the series title so callers have context about which show the
// episode belongs to. Episodes with a future air_date are excluded.
func (db *DB) WantedEpisodes() ([]Episode, error) {
	rows, err := db.Query(
		`SELECT e.id, e.series_id, e.season, e.episode, e.title, e.air_date,
		        e.monitored, e.status, e.quality, e.file_path, s.title
		 FROM episodes e
		 JOIN series s ON s.id = e.series_id
		 WHERE e.status = 'wanted'
		   AND e.monitored = 1
		   AND e.air_date IS NOT NULL AND e.air_date != '' AND e.air_date <= date('now')
		 ORDER BY s.title, e.season, e.episode`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var episodes []Episode
	for rows.Next() {
		var ep Episode
		if err := rows.Scan(&ep.ID, &ep.SeriesID, &ep.Season, &ep.Episode,
			&ep.Title, &ep.AirDate, &ep.Monitored, &ep.Status, &ep.Quality, &ep.FilePath,
			&ep.SeriesTitle); err != nil {
			return nil, err
		}
		episodes = append(episodes, ep)
	}
	return episodes, rows.Err()
}

// UpcomingEpisodes returns episodes with air_date within the next N days,
// joined with series title, ordered by air_date ASC.
func (db *DB) UpcomingEpisodes(days int) ([]Episode, error) {
	if days <= 0 {
		days = 30
	}
	rows, err := db.Query(`
		SELECT e.id, e.series_id, e.season, e.episode, e.title, e.air_date,
		       e.monitored, e.status, e.quality, e.file_path, s.title, s.tmdb_id
		FROM episodes e
		JOIN series s ON s.id = e.series_id
		WHERE e.air_date IS NOT NULL AND e.air_date != ''
		  AND e.air_date >= date('now')
		  AND e.air_date <= date('now', '+' || ? || ' days')
		ORDER BY e.air_date ASC, s.title, e.season, e.episode`, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var episodes []Episode
	for rows.Next() {
		var ep Episode
		if err := rows.Scan(&ep.ID, &ep.SeriesID, &ep.Season, &ep.Episode,
			&ep.Title, &ep.AirDate, &ep.Monitored, &ep.Status, &ep.Quality, &ep.FilePath,
			&ep.SeriesTitle, &ep.SeriesTmdbID); err != nil {
			return nil, err
		}
		episodes = append(episodes, ep)
	}
	return episodes, rows.Err()
}

// EpisodesForSeries returns all episodes for a given series, ordered by season/episode.
func (db *DB) EpisodesForSeries(seriesID int64) ([]Episode, error) {
	rows, err := db.Query(`
		SELECT e.id, e.series_id, e.season, e.episode, e.title, e.air_date,
		       e.monitored, e.status, e.quality, e.file_path, e.nzb_name,
		       e.last_searched_at, s.title
		FROM episodes e
		JOIN series s ON s.id = e.series_id
		WHERE e.series_id = ?
		ORDER BY e.season, e.episode`, seriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var episodes []Episode
	for rows.Next() {
		var ep Episode
		if err := rows.Scan(&ep.ID, &ep.SeriesID, &ep.Season, &ep.Episode,
			&ep.Title, &ep.AirDate, &ep.Monitored, &ep.Status, &ep.Quality, &ep.FilePath,
			&ep.NzbName, &ep.LastSearchedAt, &ep.SeriesTitle); err != nil {
			return nil, err
		}
		episodes = append(episodes, ep)
	}
	return episodes, rows.Err()
}

// SearchableEpisodes returns wanted, already-aired episodes that are "due" for
// search based on their air_date age and last_searched_at timestamp.
// Search intervals by episode age (since air_date):
//   - Aired today: eligible every 30 minutes
//   - Aired 1-7 days ago: eligible every 2 hours
//   - Aired 8-30 days ago: eligible every 6 hours
//   - Aired 31+ days ago: eligible every 24 hours
//   - No air_date: excluded (unannounced episodes are not searched)
//
// Episodes are additionally excluded during a grab cooldown: an episode whose
// most recent grab (after its last completed download) is younger than
// GrabCooldown is not re-searched, preventing nightly re-grabs of the same
// wanted episode (issue #3).
//
// Results are ordered by air_date DESC (most recently aired first) and limited.
// Includes the series' tvdb_id in the join.
func (db *DB) SearchableEpisodes(limit int) ([]Episode, error) {
	if limit <= 0 {
		limit = 5
	}
	cooldownMod := fmt.Sprintf("-%d hours", int(GrabCooldown.Hours()))
	rows, err := db.Query(`
		WITH grab_state AS (
			SELECT e.id AS episode_id,
			       COALESCE((SELECT MAX(c.id) FROM history c
			                 WHERE c.media_type = 'episode' AND c.media_id = e.id
			                   AND c.event IN ('completed', 'reset')), 0) AS cutoff
			FROM episodes e
		)
		SELECT e.id, e.series_id, e.season, e.episode, e.title, e.air_date,
		       e.monitored, e.status, e.quality, e.file_path, e.last_searched_at, s.title, s.tvdb_id
		FROM episodes e
		JOIN series s ON s.id = e.series_id
		JOIN grab_state g ON g.episode_id = e.id
		WHERE e.status = 'wanted'
		  AND e.monitored = 1
		  AND e.air_date IS NOT NULL AND e.air_date != '' AND e.air_date <= date('now')
		  AND (
		    e.last_searched_at IS NULL
		    OR (
		      -- Aired today: every 30 minutes
		      (e.air_date = date('now') AND e.last_searched_at < datetime('now', '-30 minutes'))
		      -- Aired 1-7 days ago: every 2 hours
		      OR (e.air_date >= date('now', '-7 days') AND e.air_date < date('now') AND e.last_searched_at < datetime('now', '-2 hours'))
		      -- Aired 8-30 days ago: every 6 hours
		      OR (e.air_date >= date('now', '-30 days') AND e.air_date < date('now', '-7 days') AND e.last_searched_at < datetime('now', '-6 hours'))
		      -- Aired 31+ days ago: every 24 hours
		      OR (e.air_date < date('now', '-30 days') AND e.last_searched_at < datetime('now', '-24 hours'))
		    )
		  )
		  -- Grab cooldown: exclude episodes grabbed recently without completing.
		  AND (
		    NOT EXISTS (
		      SELECT 1 FROM history h
		      WHERE h.media_type = 'episode' AND h.media_id = e.id
		        AND h.event = 'grabbed' AND h.id > g.cutoff
		    )
		    OR (
		      SELECT MAX(h.created_at) FROM history h
		      WHERE h.media_type = 'episode' AND h.media_id = e.id
		        AND h.event = 'grabbed' AND h.id > g.cutoff
		    ) < datetime('now', ?)
		  )
		ORDER BY
		  e.air_date DESC
		LIMIT ?`, cooldownMod, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var episodes []Episode
	for rows.Next() {
		var ep Episode
		if err := rows.Scan(&ep.ID, &ep.SeriesID, &ep.Season, &ep.Episode,
			&ep.Title, &ep.AirDate, &ep.Monitored, &ep.Status, &ep.Quality, &ep.FilePath,
			&ep.LastSearchedAt, &ep.SeriesTitle, &ep.TvdbID); err != nil {
			return nil, err
		}
		episodes = append(episodes, ep)
	}
	return episodes, rows.Err()
}

// UpdateEpisodeSearchedAt sets last_searched_at to the current time for an episode.
func (db *DB) UpdateEpisodeSearchedAt(id int64) error {
	_, err := db.Exec(`UPDATE episodes SET last_searched_at = CURRENT_TIMESTAMP WHERE id = ?`, id)
	return err
}

// SetSeasonMonitored sets the monitored flag for all episodes in a given season.
func (db *DB) SetSeasonMonitored(seriesID int64, season int, monitored bool) (int64, error) {
	val := 0
	if monitored {
		val = 1
	}
	res, err := db.Exec(
		`UPDATE episodes SET monitored = ? WHERE series_id = ? AND season = ?`,
		val, seriesID, season,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SetAllEpisodesMonitored sets the monitored flag for all episodes of a series.
func (db *DB) SetAllEpisodesMonitored(seriesID int64, monitored bool) (int64, error) {
	val := 0
	if monitored {
		val = 1
	}
	res, err := db.Exec(
		`UPDATE episodes SET monitored = ? WHERE series_id = ?`,
		val, seriesID,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SeasonMonitoringSummary returns per-season counts of total, monitored, wanted, and completed episodes.
func (db *DB) SeasonMonitoringSummary(seriesID int64) ([]SeasonMonitorInfo, error) {
	rows, err := db.Query(`
		SELECT season,
		       COUNT(*) AS total,
		       SUM(CASE WHEN monitored = 1 THEN 1 ELSE 0 END) AS monitored,
		       SUM(CASE WHEN status = 'wanted' AND monitored = 1 THEN 1 ELSE 0 END) AS wanted,
		       SUM(CASE WHEN status IN ('downloaded', 'completed') THEN 1 ELSE 0 END) AS completed
		FROM episodes
		WHERE series_id = ?
		GROUP BY season
		ORDER BY season`, seriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var seasons []SeasonMonitorInfo
	for rows.Next() {
		var s SeasonMonitorInfo
		if err := rows.Scan(&s.Season, &s.Total, &s.Monitored, &s.Wanted, &s.Completed); err != nil {
			return nil, err
		}
		seasons = append(seasons, s)
	}
	return seasons, rows.Err()
}

// MaxSeason returns the highest season number for a series, excluding season 0 (specials).
func (db *DB) MaxSeason(seriesID int64) (int, error) {
	var max int
	err := db.QueryRow(
		`SELECT COALESCE(MAX(season), 0) FROM episodes WHERE series_id = ? AND season > 0`,
		seriesID,
	).Scan(&max)
	return max, err
}

// UpdateEpisodeStatus updates the status, quality, and file_path of an episode.
func (db *DB) UpdateEpisodeStatus(id int64, status, quality, filePath string) error {
	return db.UpdateMediaStatus("episodes", id, status, quality, filePath)
}

// WithTx executes fn within a database transaction.
// If fn returns an error, the transaction is rolled back.
func (db *DB) WithTx(fn func(tx *sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// GetMovie returns a single movie by ID.
func (db *DB) GetMovie(id int64) (*Movie, error) {
	var m Movie
	err := db.QueryRow(
		`SELECT id, tmdb_id, imdb_id, title, year, poster_path, status, quality, file_path, added_at
		 FROM movies WHERE id = ?`, id,
	).Scan(&m.ID, &m.TmdbID, &m.ImdbID, &m.Title, &m.Year, &m.PosterPath,
		&m.Status, &m.Quality, &m.FilePath, &m.AddedAt)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// GetEpisode returns a single episode by ID, including series info.
func (db *DB) GetEpisode(id int64) (*Episode, error) {
	var ep Episode
	err := db.QueryRow(
		`SELECT e.id, e.series_id, e.season, e.episode, e.title, e.air_date,
		        e.monitored, e.status, e.quality, e.file_path, s.title, s.tvdb_id
		 FROM episodes e
		 JOIN series s ON s.id = e.series_id
		 WHERE e.id = ?`, id,
	).Scan(&ep.ID, &ep.SeriesID, &ep.Season, &ep.Episode,
		&ep.Title, &ep.AirDate, &ep.Monitored, &ep.Status, &ep.Quality, &ep.FilePath,
		&ep.SeriesTitle, &ep.TvdbID)
	if err != nil {
		return nil, err
	}
	return &ep, nil
}

// GetSeries returns a single series by ID.
func (db *DB) GetSeries(id int64) (*Series, error) {
	var s Series
	err := db.QueryRow(
		`SELECT id, tmdb_id, tvdb_id, imdb_id, title, year, poster_path, status, added_at, last_refreshed_at
		 FROM series WHERE id = ?`, id,
	).Scan(&s.ID, &s.TmdbID, &s.TvdbID, &s.ImdbID, &s.Title, &s.Year, &s.PosterPath,
		&s.Status, &s.AddedAt, &s.LastRefreshedAt)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// MoviesWithoutPoster returns movies that have no poster_path set.
func (db *DB) MoviesWithoutPoster() ([]Movie, error) {
	rows, err := db.Query(`SELECT id, tmdb_id FROM movies WHERE poster_path IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Movie
	for rows.Next() {
		var m Movie
		if err := rows.Scan(&m.ID, &m.TmdbID); err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	return list, rows.Err()
}

// SeriesWithoutPoster returns series that have no poster_path set.
func (db *DB) SeriesWithoutPoster() ([]Series, error) {
	rows, err := db.Query(`SELECT id, tmdb_id FROM series WHERE poster_path IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Series
	for rows.Next() {
		var s Series
		if err := rows.Scan(&s.ID, &s.TmdbID); err != nil {
			return nil, err
		}
		list = append(list, s)
	}
	return list, rows.Err()
}

// UpdateMoviePoster sets the poster_path for a movie.
func (db *DB) UpdateMoviePoster(id int64, posterPath string) error {
	_, err := db.Exec(`UPDATE movies SET poster_path = ? WHERE id = ?`, posterPath, id)
	return err
}

// UpdateSeriesPoster sets the poster_path for a series.
func (db *DB) UpdateSeriesPoster(id int64, posterPath string) error {
	_, err := db.Exec(`UPDATE series SET poster_path = ? WHERE id = ?`, posterPath, id)
	return err
}

// ---------------------------------------------------------------------------
// History CRUD
// ---------------------------------------------------------------------------

// AddHistory records a history event for a media item.
// event is one of "grabbed", "completed", "failed".
func (db *DB) AddHistory(mediaType string, mediaID int64, title, event, source, quality string) error {
	_, err := db.Exec(
		`INSERT INTO history (media_type, media_id, title, event, source, quality) VALUES (?, ?, ?, ?, ?, ?)`,
		mediaType, mediaID, title, event, nullString(source), nullString(quality),
	)
	return err
}

// IsCompletedInHistory returns true if a release with the given title was
// previously completed for the specified media item.
func (db *DB) IsCompletedInHistory(mediaType string, mediaID int64, releaseTitle string) (bool, error) {
	var count int
	err := db.QueryRow(
		`SELECT COUNT(*) FROM history WHERE media_type = ? AND media_id = ? AND source = ? AND event = 'completed'`,
		mediaType, mediaID, releaseTitle,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// GrabbedQuality returns the quality recorded by the latest grab of a media
// item from source, or "" if there is none.
func (db *DB) GrabbedQuality(mediaType string, mediaID int64, source string) (string, error) {
	var q string
	err := db.QueryRow(`
		SELECT COALESCE(quality, '') FROM history
		WHERE media_type = ? AND media_id = ? AND event = 'grabbed' AND source = ?
		ORDER BY id DESC LIMIT 1`, mediaType, mediaID, source).Scan(&q)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return q, err
}

// HistoryEventCount returns how many history rows exist for the media item
// matching any of the given events. Used to detect re-grab signals: a
// 'deleted'/'cleaned' event followed by re-acquisition means the user wanted
// HasGrabbedHistory returns true if the release title was previously grabbed
// for the media item without ever completing. Used to dedup grabs: re-grabbing
// the exact same release after a failed or aborted download is pure waste
// (same NZB, same failure) and burns indexer quota (issue #3).
func (db *DB) HasGrabbedHistory(mediaType string, mediaID int64, releaseTitle string) (bool, error) {
	var count int
	err := db.QueryRow(`
		SELECT COUNT(*) FROM history h
		WHERE h.media_type = ? AND h.media_id = ? AND h.source = ? AND h.event = 'grabbed'
		  AND NOT EXISTS (
		    SELECT 1 FROM history c
		    WHERE c.media_type = h.media_type AND c.media_id = h.media_id
		      AND c.source = h.source AND c.event = 'completed' AND c.id > h.id
		  )`, mediaType, mediaID, releaseTitle).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// HistoryEventCount returns how many history rows exist for the media item
// matching any of the given events. Used to detect re-grab signals: a
// 'deleted'/'cleaned' event followed by re-acquisition means the user wanted
// the item back, which weighs against cleanup.
func (db *DB) HistoryEventCount(mediaType string, mediaID int64, events ...string) (int, error) {
	if len(events) == 0 {
		return 0, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(events)), ",")
	args := make([]any, 0, len(events)+2)
	args = append(args, mediaType, mediaID)
	for _, e := range events {
		args = append(args, e)
	}
	var count int
	err := db.QueryRow(fmt.Sprintf(
		`SELECT COUNT(*) FROM history WHERE media_type = ? AND media_id = ? AND event IN (%s)`,
		placeholders), args...).Scan(&count)
	return count, err
}

// grabCutoff returns the history row id after which grabs should count toward
// the grab-attempt cap: the most recent 'completed' or 'reset' event. Events
// before the item last completed (or was explicitly re-armed by the user) are
// not counted.
func grabCutoff(db *DB, mediaType string, mediaID int64) int64 {
	var cutoff int64
	_ = db.QueryRow(`
		SELECT COALESCE(MAX(id), 0) FROM history
		WHERE media_type = ? AND media_id = ? AND event IN ('completed', 'reset')`,
		mediaType, mediaID).Scan(&cutoff)
	return cutoff
}

// GrabCountSinceCompleted returns how many times the media item has been
// grabbed since its most recent completed download (or explicit user reset).
// If it never completed, returns the total grab count. Used for the grab
// attempt cap (issue #3).
func (db *DB) GrabCountSinceCompleted(mediaType string, mediaID int64) (int, error) {
	cutoff := grabCutoff(db, mediaType, mediaID)
	var count int
	err := db.QueryRow(`
		SELECT COUNT(*) FROM history
		WHERE media_type = ? AND media_id = ? AND event = 'grabbed' AND id > ?`,
		mediaType, mediaID, cutoff).Scan(&count)
	return count, err
}

// LastGrabSinceCompleted returns the timestamp of the most recent grab that has
// not yet led to a completed download or explicit reset. Returns "" if there
// is none. Used for the grab cooldown (issue #3).
func (db *DB) LastGrabSinceCompleted(mediaType string, mediaID int64) (string, error) {
	cutoff := grabCutoff(db, mediaType, mediaID)
	var ts sql.NullString
	err := db.QueryRow(`
		SELECT MAX(created_at) FROM history
		WHERE media_type = ? AND media_id = ? AND event = 'grabbed' AND id > ?`,
		mediaType, mediaID, cutoff).Scan(&ts)
	if err != nil {
		return "", err
	}
	return ts.String, nil
}

// MarkGrabLimitReached marks a media item as failed because it was grabbed too
// many times without completing. Unlike a normal failure, download_started_at
// is left NULL so the scheduler's failed-reset logic will not resurrect it —
// the item stays failed until the user explicitly retries (issue #3).
func (db *DB) MarkGrabLimitReached(category string, mediaID int64, attempts int) error {
	table := tableFor(category)
	if err := db.ensureMediaTransition(table, mediaID, "failed"); err != nil {
		return err
	}
	_, err := db.Exec(fmt.Sprintf(`
		UPDATE %s SET
			status = 'failed',
			download_error = ?,
			nzb_url = NULL, nzb_name = NULL,
			download_progress = 0, download_size = NULL, download_bytes = 0,
			download_source = NULL, download_started_at = NULL
		WHERE id = ?`, table),
		fmt.Sprintf("grab limit reached (%d grabs without completion)", attempts), mediaID)
	return err
}

// ResetGrabCounter re-arms a media item's grab-attempt tracking by recording a
// 'reset' history event. Used when a user explicitly retries a failed item, so
// the grab attempt cap and cooldown start over (issue #3).
func (db *DB) ResetGrabCounter(category string, mediaID int64) error {
	_, err := db.Exec(
		`INSERT INTO history (media_type, media_id, title, event, source, quality) VALUES (?, ?, '', 'reset', '', '')`,
		category, mediaID)
	return err
}

// ListHistory returns recent history events, most recent first.
// limit controls how many rows to return (0 = default 50).
func (db *DB) ListHistory(limit int) ([]History, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := db.Query(`
		SELECT h.id, h.media_type, h.media_id, h.title, h.event, h.source, h.quality, h.created_at,
		       COALESCE(m.tmdb_id, s.tmdb_id, 0),
		       COALESCE(e.series_id, 0),
		       COALESCE(e.season, 0),
		       COALESCE(e.episode, 0)
		FROM history h
		LEFT JOIN movies m ON h.media_type = 'movie' AND h.media_id = m.id
		LEFT JOIN episodes e ON h.media_type = 'episode' AND h.media_id = e.id
		LEFT JOIN series s ON e.series_id = s.id
		ORDER BY h.created_at DESC LIMIT ?`, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []History
	for rows.Next() {
		var h History
		if err := rows.Scan(&h.ID, &h.MediaType, &h.MediaID, &h.Title, &h.Event,
			&h.Source, &h.Quality, &h.CreatedAt,
			&h.TmdbID, &h.SeriesID, &h.Season, &h.EpisodeNum); err != nil {
			return nil, err
		}
		events = append(events, h)
	}
	return events, rows.Err()
}

// ListHistoryFiltered returns history events filtered by optional media type
// and event kind. Empty strings mean "all". Limit 0 defaults to 50.
func (db *DB) ListHistoryFiltered(mediaType, event string, limit int) ([]History, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `
		SELECT h.id, h.media_type, h.media_id, h.title, h.event, h.source, h.quality, h.created_at,
		       COALESCE(m.tmdb_id, s.tmdb_id, 0),
		       COALESCE(e.series_id, 0),
		       COALESCE(e.season, 0),
		       COALESCE(e.episode, 0)
		FROM history h
		LEFT JOIN movies m ON h.media_type = 'movie' AND h.media_id = m.id
		LEFT JOIN episodes e ON h.media_type = 'episode' AND h.media_id = e.id
		LEFT JOIN series s ON e.series_id = s.id`

	var conditions []string
	var params []interface{}
	if mediaType != "" {
		conditions = append(conditions, "h.media_type = ?")
		params = append(params, mediaType)
	}
	if event != "" {
		conditions = append(conditions, "h.event = ?")
		params = append(params, event)
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY h.created_at DESC LIMIT ?"
	params = append(params, limit)

	rows, err := db.Query(query, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []History
	for rows.Next() {
		var h History
		if err := rows.Scan(&h.ID, &h.MediaType, &h.MediaID, &h.Title, &h.Event,
			&h.Source, &h.Quality, &h.CreatedAt,
			&h.TmdbID, &h.SeriesID, &h.Season, &h.EpisodeNum); err != nil {
			return nil, err
		}
		events = append(events, h)
	}
	return events, rows.Err()
}

// ListHistoryForMedia returns history events for a specific media item.
func (db *DB) ListHistoryForMedia(mediaType string, mediaID int64, limit int) ([]History, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := db.Query(`
		SELECT h.id, h.media_type, h.media_id, h.title, h.event, h.source, h.quality, h.created_at,
		       COALESCE(m.tmdb_id, s.tmdb_id, 0),
		       COALESCE(e.series_id, 0),
		       COALESCE(e.season, 0),
		       COALESCE(e.episode, 0)
		FROM history h
		LEFT JOIN movies m ON h.media_type = 'movie' AND h.media_id = m.id
		LEFT JOIN episodes e ON h.media_type = 'episode' AND h.media_id = e.id
		LEFT JOIN series s ON e.series_id = s.id
		WHERE h.media_type = ? AND h.media_id = ?
		ORDER BY h.created_at DESC LIMIT ?`, mediaType, mediaID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []History
	for rows.Next() {
		var h History
		if err := rows.Scan(&h.ID, &h.MediaType, &h.MediaID, &h.Title, &h.Event,
			&h.Source, &h.Quality, &h.CreatedAt,
			&h.TmdbID, &h.SeriesID, &h.Season, &h.EpisodeNum); err != nil {
			return nil, err
		}
		events = append(events, h)
	}
	return events, rows.Err()
}

// ListHistoryForSeries returns history events for all episodes in a series.
func (db *DB) ListHistoryForSeries(seriesID int64, limit int) ([]History, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := db.Query(`
		SELECT h.id, h.media_type, h.media_id, h.title, h.event, h.source, h.quality, h.created_at,
		       COALESCE(s.tmdb_id, 0),
		       COALESCE(e.series_id, 0),
		       COALESCE(e.season, 0),
		       COALESCE(e.episode, 0)
		FROM history h
		JOIN episodes e ON h.media_type = 'episode' AND h.media_id = e.id
		JOIN series s ON e.series_id = s.id
		WHERE e.series_id = ?
		ORDER BY h.created_at DESC LIMIT ?`, seriesID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []History
	for rows.Next() {
		var h History
		if err := rows.Scan(&h.ID, &h.MediaType, &h.MediaID, &h.Title, &h.Event,
			&h.Source, &h.Quality, &h.CreatedAt,
			&h.TmdbID, &h.SeriesID, &h.Season, &h.EpisodeNum); err != nil {
			return nil, err
		}
		events = append(events, h)
	}
	return events, rows.Err()
}

// ListBlocklistForMedia returns blocklist entries for a specific media item.
func (db *DB) ListBlocklistForMedia(mediaType string, mediaID int64) ([]BlocklistEntry, error) {
	rows, err := db.Query(`
		SELECT b.id, b.media_type, b.media_id, b.release_title, b.reason, b.created_at,
		       COALESCE(b.failure_class, ''), b.expires_at, `+activeBlockClause+` AS active,
		       COALESCE(m.tmdb_id, s.tmdb_id, 0),
		       COALESCE(e.season, 0),
		       COALESCE(e.episode, 0)
		FROM blocklist b
		LEFT JOIN movies m ON b.media_type = 'movie' AND b.media_id = m.id
		LEFT JOIN episodes e ON b.media_type = 'episode' AND b.media_id = e.id
		LEFT JOIN series s ON e.series_id = s.id
		WHERE b.media_type = ? AND b.media_id = ?
		ORDER BY b.created_at DESC`, mediaType, mediaID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []BlocklistEntry
	for rows.Next() {
		var e BlocklistEntry
		if err := rows.Scan(&e.ID, &e.MediaType, &e.MediaID, &e.ReleaseTitle, &e.Reason, &e.CreatedAt,
			&e.FailureClass, &e.ExpiresAt, &e.Active, &e.TmdbID, &e.Season, &e.EpisodeNum); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// SeriesEpisodeCounts returns episode count summaries per series.
// Returns a map of series ID → [total, wanted, downloaded].
func (db *DB) SeriesEpisodeCounts() (map[int64][3]int, error) {
	rows, err := db.Query(`
		SELECT series_id,
		       COUNT(*) AS total,
		       SUM(CASE WHEN status = 'wanted' THEN 1 ELSE 0 END) AS wanted,
		       SUM(CASE WHEN status = 'downloaded' THEN 1 ELSE 0 END) AS have
		FROM episodes
		GROUP BY series_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := make(map[int64][3]int)
	for rows.Next() {
		var seriesID int64
		var total, wanted, have int
		if err := rows.Scan(&seriesID, &total, &wanted, &have); err != nil {
			return nil, err
		}
		counts[seriesID] = [3]int{total, wanted, have}
	}
	return counts, rows.Err()
}

// ---------------------------------------------------------------------------
// Blocklist CRUD
// ---------------------------------------------------------------------------

// activeBlockClause matches blocklist rows whose block has not lapsed. A row
// with a NULL expiry is permanent.
const activeBlockClause = `(expires_at IS NULL OR expires_at > CURRENT_TIMESTAMP)`

// AddBlocklist records that a release is not to be tried again for this media
// item. The failure class decides how long that lasts: only a release that
// arrived wrong, or that the user rejected, is blocked permanently. Everything
// else lapses, because a failed transfer is usually about the moment rather
// than about the release — and a blocklist entry is the one decision that
// cannot be walked back by waiting.
func (db *DB) AddBlocklist(mediaType string, mediaID int64, releaseTitle, reason string, class failure.Class) error {
	if class.BlamesUs() {
		// Nothing about the release may be concluded from our own fault, and
		// parking it would only delay the retry that will work once the
		// condition clears.
		return nil
	}
	var expiresAt sql.NullString
	if !class.Permanent() {
		cooldown := class.Cooldown()
		if cooldown == 0 {
			// The failure says nothing about the release, so there is nothing
			// worth remembering.
			return nil
		}
		expiresAt = sql.NullString{
			String: time.Now().Add(cooldown).UTC().Format(tsLayout),
			Valid:  true,
		}
	}
	_, err := db.Exec(
		`INSERT INTO blocklist (media_type, media_id, release_title, reason, failure_class, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		mediaType, mediaID, releaseTitle, reason, string(class), expiresAt,
	)
	return err
}

// IsBlocklisted returns true if the release title is currently blocklisted for
// the given media item. Lapsed cooldowns count as not blocklisted.
func (db *DB) IsBlocklisted(mediaType string, mediaID int64, releaseTitle string) (bool, error) {
	var count int
	err := db.QueryRow(
		`SELECT COUNT(*) FROM blocklist WHERE media_type = ? AND media_id = ? AND release_title = ? AND `+activeBlockClause,
		mediaType, mediaID, releaseTitle,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// RemoveBlocklistWhere deletes blocklist entries matching the given filters and
// returns how many were removed. Empty filters match everything, so at least
// one must be supplied. This exists so that repairing a mistaken block — for
// example the releases blocked by a client-side bug — does not require knowing
// every row id or clearing the whole list.
func (db *DB) RemoveBlocklistWhere(mediaType string, mediaID int64, reasonContains string) (int64, error) {
	query := `DELETE FROM blocklist WHERE 1 = 1`
	var args []any
	if mediaType != "" {
		query += ` AND media_type = ?`
		args = append(args, mediaType)
	}
	if mediaID != 0 {
		query += ` AND media_id = ?`
		args = append(args, mediaID)
	}
	if reasonContains != "" {
		query += ` AND (LOWER(reason) LIKE ? OR LOWER(release_title) LIKE ?)`
		like := "%" + strings.ToLower(reasonContains) + "%"
		args = append(args, like, like)
	}
	if len(args) == 0 {
		return 0, fmt.Errorf("refusing to remove every blocklist entry; use ClearBlocklist")
	}
	res, err := db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListBlocklist returns all blocklist entries, most recent first.
func (db *DB) ListBlocklist() ([]BlocklistEntry, error) {
	rows, err := db.Query(`
		SELECT b.id, b.media_type, b.media_id, b.release_title, b.reason, b.created_at,
		       COALESCE(b.failure_class, ''), b.expires_at, ` + activeBlockClause + ` AS active,
		       COALESCE(m.tmdb_id, s.tmdb_id, 0),
		       COALESCE(e.season, 0),
		       COALESCE(e.episode, 0)
		FROM blocklist b
		LEFT JOIN movies m ON b.media_type = 'movie' AND b.media_id = m.id
		LEFT JOIN episodes e ON b.media_type = 'episode' AND b.media_id = e.id
		LEFT JOIN series s ON e.series_id = s.id
		ORDER BY b.created_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []BlocklistEntry
	for rows.Next() {
		var e BlocklistEntry
		if err := rows.Scan(&e.ID, &e.MediaType, &e.MediaID, &e.ReleaseTitle, &e.Reason, &e.CreatedAt,
			&e.FailureClass, &e.ExpiresAt, &e.Active, &e.TmdbID, &e.Season, &e.EpisodeNum); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// RemoveBlocklist removes a single blocklist entry by ID.
func (db *DB) RemoveBlocklist(id int64) error {
	res, err := db.Exec(`DELETE FROM blocklist WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("blocklist entry %d not found", id)
	}
	return nil
}

// ClearBlocklist removes all blocklist entries and returns the number removed.
func (db *DB) ClearBlocklist() (int64, error) {
	res, err := db.Exec(`DELETE FROM blocklist`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---------------------------------------------------------------------------
// Remove operations
// ---------------------------------------------------------------------------

// RemoveMovie deletes a movie from the database by ID. Does not remove files from disk.
func (db *DB) RemoveMovie(id int64) error {
	res, err := db.Exec(`DELETE FROM movies WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("movie %d not found", id)
	}
	return nil
}

// RemoveSeries deletes a series and all its episodes from the database by ID.
// Does not remove files from disk. Uses a transaction to avoid orphan episodes
// if the series DELETE fails.
func (db *DB) RemoveSeries(id int64) error {
	return db.WithTx(func(tx *sql.Tx) error {
		// Delete episodes first (foreign key would block otherwise).
		if _, err := tx.Exec(`DELETE FROM episodes WHERE series_id = ?`, id); err != nil {
			return fmt.Errorf("delete episodes: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM profile_overrides WHERE series_id = ?`, id); err != nil {
			return fmt.Errorf("delete profile overrides: %w", err)
		}
		res, err := tx.Exec(`DELETE FROM series WHERE id = ?`, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("series %d not found", id)
		}
		return nil
	})
}

// FindMovieByTitle returns the first movie whose title matches (case-insensitive).
func (db *DB) FindMovieByTitle(title string) (*Movie, error) {
	var m Movie
	err := db.QueryRow(
		`SELECT id, tmdb_id, imdb_id, title, year, status, quality, file_path, added_at
		 FROM movies WHERE LOWER(title) = LOWER(?) LIMIT 1`, title,
	).Scan(&m.ID, &m.TmdbID, &m.ImdbID, &m.Title, &m.Year,
		&m.Status, &m.Quality, &m.FilePath, &m.AddedAt)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// GetMovieFull returns a movie with all fields including download columns.
// Resolves by TmdbID or Title (case-insensitive).
func (db *DB) GetMovieFull(tmdbID int, title string) (*Movie, error) {
	var m Movie
	var err error
	q := `SELECT id, tmdb_id, imdb_id, title, year, status, quality, file_path, added_at,
	             nzb_url, nzb_name, download_progress, download_size, download_bytes,
	             download_error, download_source, download_started_at
	      FROM movies`
	if tmdbID != 0 {
		err = db.QueryRow(q+" WHERE tmdb_id = ?", tmdbID).Scan(
			&m.ID, &m.TmdbID, &m.ImdbID, &m.Title, &m.Year,
			&m.Status, &m.Quality, &m.FilePath, &m.AddedAt,
			&m.NzbURL, &m.NzbName, &m.DownloadProgress, &m.DownloadSize, &m.DownloadBytes,
			&m.DownloadError, &m.DownloadSource, &m.DownloadStartedAt)
	} else if title != "" {
		err = db.QueryRow(q+" WHERE LOWER(title) = LOWER(?) LIMIT 1", title).Scan(
			&m.ID, &m.TmdbID, &m.ImdbID, &m.Title, &m.Year,
			&m.Status, &m.Quality, &m.FilePath, &m.AddedAt,
			&m.NzbURL, &m.NzbName, &m.DownloadProgress, &m.DownloadSize, &m.DownloadBytes,
			&m.DownloadError, &m.DownloadSource, &m.DownloadStartedAt)
	} else {
		return nil, fmt.Errorf("tmdb_id or title required")
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// FindSeriesByTitle returns the first series whose title matches (case-insensitive).
func (db *DB) FindSeriesByTitle(title string) (*Series, error) {
	var s Series
	err := db.QueryRow(
		`SELECT id, tmdb_id, tvdb_id, imdb_id, title, year, status, added_at, last_refreshed_at
		 FROM series WHERE LOWER(title) = LOWER(?) LIMIT 1`, title,
	).Scan(&s.ID, &s.TmdbID, &s.TvdbID, &s.ImdbID, &s.Title, &s.Year,
		&s.Status, &s.AddedAt, &s.LastRefreshedAt)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// ClaimOrphanMovie marks a wanted/failed movie as downloaded with the given file path and quality.
// Returns true if a row was updated (i.e. a matching movie in claimable status was found).
func (db *DB) ClaimOrphanMovie(title string, year int, filePath string, q string) (bool, error) {
	var res sql.Result
	var err error
	if year > 0 {
		res, err = db.Exec(`UPDATE movies SET status = 'downloaded', file_path = ?, quality = ?,
			download_error = NULL, nzb_url = NULL, nzb_name = NULL, download_progress = 0,
			download_size = NULL, download_bytes = 0, download_source = NULL, download_started_at = NULL
			WHERE LOWER(title) = LOWER(?) AND year = ? AND status IN ('wanted', 'failed')`,
			filePath, q, title, year)
	} else {
		res, err = db.Exec(`UPDATE movies SET status = 'downloaded', file_path = ?, quality = ?,
			download_error = NULL, nzb_url = NULL, nzb_name = NULL, download_progress = 0,
			download_size = NULL, download_bytes = 0, download_source = NULL, download_started_at = NULL
			WHERE LOWER(title) = LOWER(?) AND status IN ('wanted', 'failed')`,
			filePath, q, title)
	}
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ClaimOrphanEpisode marks a wanted/failed episode as downloaded with the given file path and quality.
// Matches by series title (case-insensitive), season, and episode number.
// Returns true if a row was updated.
func (db *DB) ClaimOrphanEpisode(seriesTitle string, season, episode int, filePath string, q string) (bool, error) {
	res, err := db.Exec(`UPDATE episodes SET status = 'downloaded', file_path = ?, quality = ?,
		download_error = NULL, nzb_url = NULL, nzb_name = NULL, download_progress = 0,
		download_size = NULL, download_bytes = 0, download_source = NULL, download_started_at = NULL
		WHERE series_id IN (SELECT id FROM series WHERE LOWER(title) = LOWER(?))
		  AND season = ? AND episode = ?
		  AND status IN ('wanted', 'failed')`,
		filePath, q, seriesTitle, season, episode)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ---------------------------------------------------------------------------
// Library queries
// ---------------------------------------------------------------------------

// FindMovieByTmdbID returns the movie with the given TMDB ID, or nil,nil if not found.
func (db *DB) FindMovieByTmdbID(tmdbID int) (*Movie, error) {
	var m Movie
	err := db.QueryRow(
		`SELECT id, tmdb_id, imdb_id, title, year, status, quality, file_path, added_at
		 FROM movies WHERE tmdb_id = ?`, tmdbID,
	).Scan(&m.ID, &m.TmdbID, &m.ImdbID, &m.Title, &m.Year,
		&m.Status, &m.Quality, &m.FilePath, &m.AddedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// FindSeriesByTmdbID returns the series with the given TMDB ID, or nil,nil if not found.
func (db *DB) FindSeriesByTmdbID(tmdbID int) (*Series, error) {
	var s Series
	err := db.QueryRow(
		`SELECT id, tmdb_id, tvdb_id, imdb_id, title, year, status, added_at, last_refreshed_at
		 FROM series WHERE tmdb_id = ?`, tmdbID,
	).Scan(&s.ID, &s.TmdbID, &s.TvdbID, &s.ImdbID, &s.Title, &s.Year,
		&s.Status, &s.AddedAt, &s.LastRefreshedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// FindEpisode returns the episode matching (seriesID, season, episode), or nil,nil if not found.
func (db *DB) FindEpisode(seriesID int64, season, episode int) (*Episode, error) {
	var ep Episode
	err := db.QueryRow(
		`SELECT e.id, e.series_id, e.season, e.episode, e.title, e.air_date,
		        e.monitored, e.status, e.quality, e.file_path, s.title
		 FROM episodes e
		 JOIN series s ON s.id = e.series_id
		 WHERE e.series_id = ? AND e.season = ? AND e.episode = ?`,
		seriesID, season, episode,
	).Scan(&ep.ID, &ep.SeriesID, &ep.Season, &ep.Episode,
		&ep.Title, &ep.AirDate, &ep.Monitored, &ep.Status, &ep.Quality, &ep.FilePath,
		&ep.SeriesTitle)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ep, nil
}

// DownloadedMovies returns all movies with status 'downloaded'.
func (db *DB) DownloadedMovies() ([]Movie, error) {
	rows, err := db.Query(
		`SELECT id, tmdb_id, imdb_id, title, year, status, quality, file_path, added_at
		 FROM movies WHERE status = 'downloaded' ORDER BY added_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var movies []Movie
	for rows.Next() {
		var m Movie
		if err := rows.Scan(&m.ID, &m.TmdbID, &m.ImdbID, &m.Title, &m.Year,
			&m.Status, &m.Quality, &m.FilePath, &m.AddedAt); err != nil {
			return nil, err
		}
		movies = append(movies, m)
	}
	return movies, rows.Err()
}

// DownloadedEpisodes returns all episodes with status 'downloaded', including
// series title and per-episode monitoring/download-source state (used by
// plex cleanup's flattened episode rows).
func (db *DB) DownloadedEpisodes() ([]Episode, error) {
	rows, err := db.Query(
		`SELECT e.id, e.series_id, e.season, e.episode, e.title, e.air_date,
		        e.status, e.quality, e.file_path, s.title, e.monitored, e.download_source
		 FROM episodes e
		 JOIN series s ON s.id = e.series_id
		 WHERE e.status = 'downloaded'
		 ORDER BY s.title, e.season, e.episode`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var episodes []Episode
	for rows.Next() {
		var ep Episode
		if err := rows.Scan(&ep.ID, &ep.SeriesID, &ep.Season, &ep.Episode,
			&ep.Title, &ep.AirDate, &ep.Status, &ep.Quality, &ep.FilePath,
			&ep.SeriesTitle, &ep.Monitored, &ep.DownloadSource); err != nil {
			return nil, err
		}
		episodes = append(episodes, ep)
	}
	return episodes, rows.Err()
}

// AllMovieFilePaths returns a map of file_path → movie ID for all movies with a non-NULL file_path.
func (db *DB) AllMovieFilePaths() (map[string]int64, error) {
	rows, err := db.Query(`SELECT id, file_path FROM movies WHERE file_path IS NOT NULL AND file_path != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	m := make(map[string]int64)
	for rows.Next() {
		var id int64
		var fp string
		if err := rows.Scan(&id, &fp); err != nil {
			return nil, err
		}
		m[fp] = id
	}
	return m, rows.Err()
}

// AllEpisodeFilePaths returns a map of file_path → episode ID for all episodes with a non-NULL file_path.
func (db *DB) AllEpisodeFilePaths() (map[string]int64, error) {
	rows, err := db.Query(`SELECT id, file_path FROM episodes WHERE file_path IS NOT NULL AND file_path != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	m := make(map[string]int64)
	for rows.Next() {
		var id int64
		var fp string
		if err := rows.Scan(&id, &fp); err != nil {
			return nil, err
		}
		m[fp] = id
	}
	return m, rows.Err()
}

// ResetEpisodeFile clears the file_path and quality for an episode, sets status
// to 'wanted' and monitored to false. Used when deleting files from the library.
func (db *DB) ResetEpisodeFile(id int64) error {
	_, err := db.Exec(
		`UPDATE episodes SET status = 'wanted', monitored = 0, file_path = NULL, quality = NULL WHERE id = ?`,
		id,
	)
	return err
}

// ResetEpisodeToWanted resets an episode to wanted status, clearing file_path and quality
// but keeping monitored unchanged. Used when deleting a single episode for re-download.
func (db *DB) ResetEpisodeToWanted(id int64) error {
	_, err := db.Exec(
		`UPDATE episodes SET status = 'wanted', file_path = NULL, quality = NULL,
		 nzb_url = NULL, nzb_name = NULL, download_progress = 0,
		 download_size = NULL, download_bytes = 0, download_error = NULL,
		 download_source = NULL, download_started_at = NULL
		 WHERE id = ?`, id,
	)
	return err
}

// UnmonitoredDownloadedEpisodes returns episodes that are unmonitored but still
// have downloaded files on disk (monitored=0, status='downloaded', file_path set).
// Joins with series for title info.
func (db *DB) UnmonitoredDownloadedEpisodes() ([]Episode, error) {
	rows, err := db.Query(`
		SELECT e.id, e.series_id, e.season, e.episode, e.title, e.air_date,
		       e.monitored, e.status, e.quality, e.file_path, s.title, s.tmdb_id
		FROM episodes e
		JOIN series s ON s.id = e.series_id
		WHERE e.monitored = 0 AND e.status = 'downloaded' AND e.file_path IS NOT NULL AND e.file_path != ''
		ORDER BY s.title, e.season, e.episode`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var episodes []Episode
	for rows.Next() {
		var ep Episode
		if err := rows.Scan(&ep.ID, &ep.SeriesID, &ep.Season, &ep.Episode,
			&ep.Title, &ep.AirDate, &ep.Monitored, &ep.Status, &ep.Quality, &ep.FilePath,
			&ep.SeriesTitle, &ep.SeriesTmdbID); err != nil {
			return nil, err
		}
		episodes = append(episodes, ep)
	}
	return episodes, rows.Err()
}

// ActiveBlocklistByClass counts blocks still in force, grouped by failure
// class. This is the actionable view: a bare lifetime total says nothing about
// whether anything is actually being held back.
func (db *DB) ActiveBlocklistByClass() (map[failure.Class]int, error) {
	rows, err := db.Query(`SELECT COALESCE(failure_class, ?), COUNT(*) FROM blocklist WHERE `+activeBlockClause+` GROUP BY 1`, string(failure.Unknown))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[failure.Class]int{}
	for rows.Next() {
		var class failure.Class
		var n int
		if err := rows.Scan(&class, &n); err != nil {
			return nil, err
		}
		out[class] = n
	}
	return out, rows.Err()
}

// BlocklistCount returns the total number of blocklist entries, including
// rows whose cooldown has lapsed.
func (db *DB) BlocklistCount() (int, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM blocklist`).Scan(&count)
	return count, err
}

// ActiveBlocklistCount returns the number of entries still in force. This is
// the number that means something to an operator: a high lifetime count is
// history, not a health problem.
func (db *DB) ActiveBlocklistCount() (int, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM blocklist WHERE ` + activeBlockClause).Scan(&count)
	return count, err
}

// ShadowMoviesForProbe returns movies that a friend is known to have: ours are
// deliberately not stored locally (status "shadow"), so asking Plex about them
// is a reliable way to find something to sample per server.
func (db *DB) ShadowMoviesForProbe(limit int) ([]Movie, error) {
	if limit <= 0 {
		limit = 25
	}
	rows, err := db.Query(`
		SELECT id, tmdb_id, imdb_id, title, year
		FROM movies WHERE status = 'shadow' AND tmdb_id > 0
		ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Movie
	for rows.Next() {
		var m Movie
		if err := rows.Scan(&m.ID, &m.TmdbID, &m.ImdbID, &m.Title, &m.Year); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ParkedCount returns how many media items are parked because they burned the
// grab cap. Such items are deliberately excluded from the failed-in-24h count
// (the park path clears download_started_at so the scheduler will not resurrect
// them), which also makes them invisible in a health summary — but they are not
// going to fix themselves before the park window, so an operator should be able
// to see them and decide.
func (db *DB) ParkedCount() (int, error) {
	var count int
	err := db.QueryRow(`
		SELECT (SELECT COUNT(*) FROM movies   WHERE status = 'failed' AND download_error LIKE 'grab limit reached%')
		     + (SELECT COUNT(*) FROM episodes WHERE status = 'failed' AND download_error LIKE 'grab limit reached%')`).Scan(&count)
	return count, err
}

// RecentBlocklistCountForMedia returns the number of blocklist entries for a
// specific media item created within the given duration. Used by failAndRetry
// to determine retry budget without in-memory state.
func (db *DB) RecentBlocklistCountForMedia(mediaType string, mediaID int64, since time.Duration) (int, error) {
	threshold := time.Now().Add(-since).UTC().Format(tsLayout)
	var count int
	// Failures that were our own doing do not consume the budget: the release
	// was never given a fair chance, so counting it would retire the item for a
	// reason that has nothing to do with its availability.
	err := db.QueryRow(
		`SELECT COUNT(*) FROM blocklist
		 WHERE media_type = ? AND media_id = ? AND created_at > ? AND `+activeBlockClause+`
		   AND COALESCE(failure_class, '') NOT IN (?, ?)`,
		mediaType, mediaID, threshold, string(failure.Local), string(failure.Client),
	).Scan(&count)
	return count, err
}

// ---------------------------------------------------------------------------
// Queue methods (media-based, replaces downloads table)
// ---------------------------------------------------------------------------

// queueStatusPriority returns a sort key for queue status ordering.
func queueStatusPriority(status string) int {
	switch status {
	case "post_processing":
		return 0
	case "downloading":
		return 1
	case "queued":
		return 2
	case "failed":
		return 3
	default:
		return 4
	}
}

// EnqueueDownload atomically sets a media item to 'queued' with download metadata.
// Only updates if the current status is 'wanted' or 'failed', preventing duplicate
// enqueues. Returns (true, nil) if enqueued, (false, nil) if already active.
func (db *DB) EnqueueDownload(category string, mediaID int64, nzbURL, nzbName string, sizeBytes int64, source string) (bool, error) {
	table := tableFor(category)
	res, err := db.Exec(
		fmt.Sprintf(`UPDATE %s SET status = 'queued', nzb_url = ?, nzb_name = ?, download_size = ?,
			download_source = ?, download_progress = 0, download_bytes = 0, download_error = NULL,
			download_started_at = NULL
			WHERE id = ? AND status IN ('wanted', 'failed')`, table),
		nzbURL, nzbName, sizeBytes, source, mediaID,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// PendingMedia returns all movies and episodes in queued/downloading/post_processing state.
// Results are ordered: post_processing first, then downloading, then queued.
func (db *DB) PendingMedia() ([]QueueItem, error) {
	rows, err := db.Query(`
		SELECT m.id, m.tmdb_id, 0, 'movie' as category,
		       m.title || ' (' || m.year || ')' as display_title,
		       0, 0,
		       m.status, m.nzb_url, m.nzb_name, m.download_progress,
		       m.download_size, m.download_bytes, m.download_error,
		       m.download_source, m.download_started_at, m.added_at
		FROM movies m WHERE m.status IN ('queued','downloading','post_processing')
		UNION ALL
		SELECT e.id, s.tmdb_id, e.series_id, 'episode',
		       s.title || ' S' || printf('%02d', e.season) || 'E' || printf('%02d', e.episode),
		       e.season, e.episode,
		       e.status, e.nzb_url, e.nzb_name, e.download_progress,
		       e.download_size, e.download_bytes, e.download_error,
		       e.download_source, e.download_started_at, CURRENT_TIMESTAMP
		FROM episodes e JOIN series s ON s.id = e.series_id
		WHERE e.status IN ('queued','downloading','post_processing')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []QueueItem
	for rows.Next() {
		var qi QueueItem
		if err := rows.Scan(&qi.MediaID, &qi.TmdbID, &qi.SeriesID, &qi.Category, &qi.Title,
			&qi.Season, &qi.EpisodeNum,
			&qi.Status, &qi.NzbURL, &qi.NzbName, &qi.Progress, &qi.SizeBytes,
			&qi.DownloadedBytes, &qi.ErrorMsg, &qi.Source, &qi.StartedAt,
			&qi.AddedAt); err != nil {
			return nil, err
		}
		items = append(items, qi)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Sort: post_processing first, then downloading, then queued.
	// Within same status tier, plex sources come before usenet (fast completions first).
	sort.Slice(items, func(i, j int) bool {
		pi, pj := queueStatusPriority(items[i].Status), queueStatusPriority(items[j].Status)
		if pi != pj {
			return pi < pj
		}
		if items[i].Source != items[j].Source {
			return items[i].Source.Valid && items[i].Source.String == "plex"
		}
		return false
	})
	return items, nil
}

// QueueItems returns all media items in active or failed download states.
func (db *DB) QueueItems(limit int) ([]QueueItem, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := db.Query(`
		SELECT m.id, m.tmdb_id, 0, 'movie' as category,
		       m.title || ' (' || m.year || ')' as display_title,
		       0, 0,
		       m.status, m.nzb_url, m.nzb_name, m.download_progress,
		       m.download_size, m.download_bytes, m.download_error,
		       m.download_source, m.download_started_at, m.added_at
		FROM movies m WHERE m.status IN ('queued','downloading','post_processing','failed')
		UNION ALL
		SELECT e.id, s.tmdb_id, e.series_id, 'episode',
		       s.title || ' S' || printf('%02d', e.season) || 'E' || printf('%02d', e.episode),
		       e.season, e.episode,
		       e.status, e.nzb_url, e.nzb_name, e.download_progress,
		       e.download_size, e.download_bytes, e.download_error,
		       e.download_source, e.download_started_at, CURRENT_TIMESTAMP
		FROM episodes e JOIN series s ON s.id = e.series_id
		WHERE e.status IN ('queued','downloading','post_processing','failed')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []QueueItem
	for rows.Next() {
		var qi QueueItem
		if err := rows.Scan(&qi.MediaID, &qi.TmdbID, &qi.SeriesID, &qi.Category, &qi.Title,
			&qi.Season, &qi.EpisodeNum,
			&qi.Status, &qi.NzbURL, &qi.NzbName, &qi.Progress, &qi.SizeBytes,
			&qi.DownloadedBytes, &qi.ErrorMsg, &qi.Source, &qi.StartedAt,
			&qi.AddedAt); err != nil {
			return nil, err
		}
		items = append(items, qi)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Sort: post_processing first, then downloading, then queued, then failed.
	sort.Slice(items, func(i, j int) bool {
		return queueStatusPriority(items[i].Status) < queueStatusPriority(items[j].Status)
	})
	if len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

// UpdateMediaDownloadStatus updates the download status of a media item.
// Sets download_started_at when transitioning to "downloading".
func (db *DB) UpdateMediaDownloadStatus(category string, id int64, status string) error {
	table := tableFor(category)
	if err := db.ensureMediaTransition(table, id, status); err != nil {
		return err
	}
	if status == "downloading" {
		_, err := db.Exec(fmt.Sprintf(`UPDATE %s SET status = ?, download_started_at = CURRENT_TIMESTAMP WHERE id = ?`, table), status, id)
		return err
	}
	_, err := db.Exec(fmt.Sprintf(`UPDATE %s SET status = ? WHERE id = ?`, table), status, id)
	return err
}

// UpdateMediaProgress updates download progress and downloaded byte count.
func (db *DB) UpdateMediaProgress(category string, id int64, progress float64, downloadedBytes int64) error {
	table := tableFor(category)
	_, err := db.Exec(
		fmt.Sprintf(`UPDATE %s SET download_progress = ?, download_bytes = ? WHERE id = ?`, table),
		progress, downloadedBytes, id,
	)
	return err
}

// UpdateMediaPhaseLabel stores a post-processing phase label in download_error.
// This reuses the column to avoid schema changes — the label is cleared on completion/failure.
func (db *DB) UpdateMediaPhaseLabel(category string, id int64, phase string) error {
	table := tableFor(category)
	_, err := db.Exec(
		fmt.Sprintf(`UPDATE %s SET download_error = ? WHERE id = ?`, table),
		phase, id,
	)
	return err
}

// SetMediaDownloadError marks a media item as failed with an error message.
func (db *DB) SetMediaDownloadError(category string, id int64, errMsg string) error {
	table := tableFor(category)
	if err := db.ensureMediaTransition(table, id, "failed"); err != nil {
		return err
	}
	_, err := db.Exec(
		fmt.Sprintf(`UPDATE %s SET status = 'failed', download_error = ?,
		download_started_at = COALESCE(download_started_at, CURRENT_TIMESTAMP)
		WHERE id = ?`, table),
		errMsg, id,
	)
	return err
}

// TouchDownload restarts an item's stuck timer. An item waiting to retry is not
// stuck, and resetting it would download again what is already on disk.
func (db *DB) TouchDownload(category string, mediaID int64) error {
	table := "movies"
	if category == "episode" {
		table = "episodes"
	}
	_, err := db.Exec(fmt.Sprintf(`UPDATE %s SET download_started_at = datetime('now') WHERE id = ?`, table), mediaID)
	return err
}

// ResetStuckMedia resets media items stuck in 'downloading' or 'post_processing' state for >2 hours.
func (db *DB) ResetStuckMedia() (int64, error) {
	var total int64
	for _, table := range []string{"movies", "episodes"} {
		res, err := db.Exec(fmt.Sprintf(`
			UPDATE %s SET status = 'queued', download_error = 'reset: stuck in ' || status || ' state'
			WHERE status IN ('downloading', 'post_processing')
			  AND download_started_at IS NOT NULL
			  AND download_started_at < datetime('now', '-2 hours')`, table))
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}

// ResetFailedMedia resets movies that have been 'failed' for longer than `after`
// back to 'wanted'. Used by the movie search sweep to re-try with new indexer results.
func (db *DB) ResetFailedMedia(after time.Duration) (int64, error) {
	return db.resetFailedTable("movies", after)
}

// ResetFailedEpisodes resets episodes that have been 'failed' for longer than `after`
// back to 'wanted'. Used by the episode search loop to re-try with new indexer results.
func (db *DB) ResetFailedEpisodes(after time.Duration) (int64, error) {
	return db.resetFailedTable("episodes", after)
}

func (db *DB) resetFailedTable(table string, after time.Duration) (int64, error) {
	threshold := time.Now().Add(-after).UTC().Format("2006-01-02 15:04:05")
	res, err := db.Exec(fmt.Sprintf(`
		UPDATE %s SET status = 'wanted',
		nzb_url = NULL, nzb_name = NULL, download_progress = 0,
		download_size = NULL, download_bytes = 0, download_error = NULL,
		download_source = NULL, download_started_at = NULL
		WHERE status = 'failed'
		  AND download_started_at IS NOT NULL
		  AND download_started_at < ?`, table), threshold)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ClearMediaQueue marks all queued/downloading/post_processing media as failed.
func (db *DB) ClearMediaQueue() (int64, error) {
	var total int64
	for _, table := range []string{"movies", "episodes"} {
		res, err := db.Exec(fmt.Sprintf(
			`UPDATE %s SET status = 'failed', download_error = 'cleared by user' WHERE status IN ('queued', 'downloading', 'post_processing')`, table))
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}

// ClearUnmonitoredQueue resets unmonitored episodes that are queued/downloading/post_processing
// back to wanted status, clearing their download fields.
func (db *DB) ClearUnmonitoredQueue() (int64, error) {
	res, err := db.Exec(`
		UPDATE episodes SET
			status = 'wanted',
			nzb_url = NULL, nzb_name = NULL,
			download_progress = 0, download_size = NULL, download_bytes = 0,
			download_error = NULL, download_source = NULL, download_started_at = NULL
		WHERE status IN ('queued', 'downloading', 'post_processing')
		  AND monitored = 0`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// MediaQueueStats returns the number of queued and active (downloading + post_processing) items.
func (db *DB) MediaQueueStats() (queued, downloading int, err error) {
	err = db.QueryRow(`
		SELECT
			COALESCE(SUM(CASE WHEN status = 'queued' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status IN ('downloading', 'post_processing') THEN 1 ELSE 0 END), 0)
		FROM (
			SELECT status FROM movies WHERE status IN ('queued', 'downloading', 'post_processing')
			UNION ALL
			SELECT status FROM episodes WHERE status IN ('queued', 'downloading', 'post_processing')
		)`).Scan(&queued, &downloading)
	return
}

// EvictFromQueue removes an item from the queue.
// Movies: deletes the movie row entirely.
// Episodes: clears download fields, sets status='wanted', sets monitored=0.
func (db *DB) EvictFromQueue(category string, mediaID int64) error {
	switch category {
	case "movie":
		_, err := db.Exec(`DELETE FROM movies WHERE id = ?`, mediaID)
		return err
	case "episode":
		_, err := db.Exec(`
			UPDATE episodes SET
				status = 'wanted',
				monitored = 0,
				nzb_url = NULL, nzb_name = NULL,
				download_progress = 0, download_size = NULL, download_bytes = 0,
				download_error = NULL, download_source = NULL, download_started_at = NULL
			WHERE id = ?`, mediaID)
		return err
	default:
		return fmt.Errorf("unknown category: %s", category)
	}
}

// WantedItems returns a unified list of wanted movies and wanted episodes,
// sorted by air date descending (most recent first).
func (db *DB) WantedItems() ([]WantedItem, error) {
	rows, err := db.Query(`
		SELECT 'movie', id, tmdb_id, 0,
		       title || ' (' || year || ')',
		       year || '-01-01',
		       NULL,
		       (imdb_id IS NOT NULL AND imdb_id != ''),
		       status
		FROM movies WHERE status IN ('wanted', 'failed')
		UNION ALL
		SELECT 'episode', e.id, s.tmdb_id, e.series_id,
		       s.title || ' · S' || printf('%02d', e.season) || 'E' || printf('%02d', e.episode) || ' ' || COALESCE(e.title, ''),
		       e.air_date,
		       e.last_searched_at,
		       (s.tvdb_id IS NOT NULL AND s.tvdb_id != 0),
		       e.status
		FROM episodes e
		JOIN series s ON s.id = e.series_id
		WHERE e.status IN ('wanted', 'failed')
		  AND e.monitored = 1
		  AND e.air_date IS NOT NULL AND e.air_date != '' AND e.air_date <= date('now')
		ORDER BY 6 DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []WantedItem
	for rows.Next() {
		var wi WantedItem
		if err := rows.Scan(&wi.Category, &wi.MediaID, &wi.TmdbID, &wi.SeriesID,
			&wi.Title, &wi.AirDate, &wi.LastSearchedAt, &wi.CanSearch, &wi.Status); err != nil {
			return nil, err
		}
		items = append(items, wi)
	}
	return items, rows.Err()
}

// ClearWantedEpisodeSearchTimers resets last_searched_at on all wanted episodes
// so the episode search loop will pick them up on the next tick.
func (db *DB) ClearWantedEpisodeSearchTimers() error {
	_, err := db.Exec(`UPDATE episodes SET last_searched_at = NULL
		WHERE status = 'wanted' AND monitored = 1`)
	return err
}

// QueueTotalSize returns the sum of download_size for all active queue items.
func (db *DB) QueueTotalSize() (int64, error) {
	var total sql.NullInt64
	err := db.QueryRow(`
		SELECT SUM(download_size) FROM (
			SELECT download_size FROM movies WHERE status IN ('queued', 'downloading', 'post_processing') AND download_size IS NOT NULL
			UNION ALL
			SELECT download_size FROM episodes WHERE status IN ('queued', 'downloading', 'post_processing') AND download_size IS NOT NULL
		)`).Scan(&total)
	if err != nil {
		return 0, err
	}
	if !total.Valid {
		return 0, nil
	}
	return total.Int64, nil
}

// FailedMediaCount24h returns the count of media items that failed in the last 24 hours.
func (db *DB) FailedMediaCount24h() (int, error) {
	var count int
	err := db.QueryRow(`
		SELECT COUNT(*) FROM (
			SELECT id FROM movies WHERE status = 'failed' AND download_started_at > datetime('now', '-24 hours')
			UNION ALL
			SELECT id FROM episodes WHERE status = 'failed' AND download_started_at > datetime('now', '-24 hours')
		)`).Scan(&count)
	return count, err
}

// ResetMediaForRetry resets a single failed media item to 'wanted' and clears download fields.
func (db *DB) ResetMediaForRetry(category string, mediaID int64) error {
	table := tableFor(category)
	_, err := db.Exec(fmt.Sprintf(`UPDATE %s SET status = 'wanted',
		nzb_url = NULL, nzb_name = NULL, download_progress = 0,
		download_size = NULL, download_bytes = 0, download_error = NULL,
		download_source = NULL, download_started_at = NULL
		WHERE id = ? AND status = 'failed'`, table), mediaID)
	return err
}

// ClearMediaDownloadFields resets all download-related columns on a media item
// without changing its status. Used after completing a download.
func (db *DB) ClearMediaDownloadFields(category string, mediaID int64) error {
	table := tableFor(category)
	_, err := db.Exec(fmt.Sprintf(`UPDATE %s SET
		nzb_url = NULL, nzb_name = NULL, download_progress = 0,
		download_size = NULL, download_bytes = 0, download_error = NULL,
		download_source = NULL, download_started_at = NULL
		WHERE id = ?`, table), mediaID)
	return err
}

// CompleteDownloadTx atomically clears download fields and records a history event
// in a single transaction. Prevents inconsistent state on crash.
func (db *DB) CompleteDownloadTx(category string, mediaID int64, title, nzbName, quality string) error {
	return db.WithTx(func(tx *sql.Tx) error {
		table := tableFor(category)
		if _, err := tx.Exec(fmt.Sprintf(`UPDATE %s SET
			status = 'downloaded',
			nzb_url = NULL, nzb_name = NULL, download_progress = 0,
			download_size = NULL, download_bytes = 0, download_error = NULL,
			download_source = NULL, download_started_at = NULL
			WHERE id = ?`, table), mediaID); err != nil {
			return fmt.Errorf("clear download fields: %w", err)
		}
		if _, err := tx.Exec(
			`INSERT INTO history (media_type, media_id, title, event, source, quality) VALUES (?, ?, ?, ?, ?, ?)`,
			category, mediaID, title, "completed", nullString(nzbName), nullString(quality),
		); err != nil {
			return fmt.Errorf("add history: %w", err)
		}
		return nil
	})
}

// FailedMediaItems returns category + media_id pairs for all failed media items.
func (db *DB) FailedMediaItems() ([]QueueItem, error) {
	rows, err := db.Query(`
		SELECT m.id, m.tmdb_id, 0, 'movie' as category,
		       m.title || ' (' || m.year || ')' as display_title,
		       0, 0,
		       m.status, m.nzb_url, m.nzb_name, m.download_progress,
		       m.download_size, m.download_bytes, m.download_error,
		       m.download_source, m.download_started_at, m.added_at
		FROM movies m WHERE m.status = 'failed'
		UNION ALL
		SELECT e.id, s.tmdb_id, e.series_id, 'episode',
		       s.title || ' S' || printf('%02d', e.season) || 'E' || printf('%02d', e.episode),
		       e.season, e.episode,
		       e.status, e.nzb_url, e.nzb_name, e.download_progress,
		       e.download_size, e.download_bytes, e.download_error,
		       e.download_source, e.download_started_at, CURRENT_TIMESTAMP
		FROM episodes e JOIN series s ON s.id = e.series_id
		WHERE e.status = 'failed'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []QueueItem
	for rows.Next() {
		var qi QueueItem
		if err := rows.Scan(&qi.MediaID, &qi.TmdbID, &qi.SeriesID, &qi.Category, &qi.Title,
			&qi.Season, &qi.EpisodeNum,
			&qi.Status, &qi.NzbURL, &qi.NzbName, &qi.Progress, &qi.SizeBytes,
			&qi.DownloadedBytes, &qi.ErrorMsg, &qi.Source, &qi.StartedAt,
			&qi.AddedAt); err != nil {
			return nil, err
		}
		items = append(items, qi)
	}
	return items, rows.Err()
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// NullStr converts a string to sql.NullString. Empty string → Valid=false.
// Exported for use by other packages constructing QueueItem literals.
func NullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

// NullInt converts an int64 to sql.NullInt64. Zero → Valid=false.
// Exported for use by other packages constructing QueueItem literals.
func NullInt(v int64) sql.NullInt64 {
	if v == 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: v, Valid: true}
}

// nullString converts an empty string to a sql.NullString with Valid=false,
// and a non-empty string to one with Valid=true.
func nullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

// nullInt converts 0 to sql.NullInt64{Valid: false}, non-zero to Valid=true.
func nullInt(v int) sql.NullInt64 {
	if v == 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(v), Valid: true}
}
