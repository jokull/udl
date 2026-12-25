package database

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jokull/udl/internal/failure"
)

// This file is the only place that changes the status of a movie or episode.
// Every change goes through transition, which refuses moves that are not in
// allowedMediaTransitions and logs the ones it makes, with the reason, in the
// transitions table. TestStatusOnlyChangesInLifecycle keeps it that way.
//
// An active item that has to wait before its next try has retry_at set. That is
// stored, so a restart neither forgets the wait nor starts the count again.

// allowedMediaTransitions maps each status to those that may follow it.
//
// What is missing matters as much: a worker that finishes after the user
// cancelled finds the item 'wanted' or 'failed', and cannot revive it.
var allowedMediaTransitions = map[string][]string{
	"wanted":          {"wanted", "queued", "downloaded", "failed", "shadow"},
	"queued":          {"queued", "downloading", "downloaded", "failed", "wanted"},
	"downloading":     {"downloading", "post_processing", "downloaded", "failed", "queued", "wanted"},
	"post_processing": {"post_processing", "downloaded", "failed", "wanted"},
	"downloaded":      {"downloaded", "wanted", "shadow"},
	"shadow":          {"shadow", "wanted", "downloaded"},
	"failed":          {"failed", "wanted", "queued", "downloaded"},
}

// sourcesOf lists the statuses that may change to the given one.
func sourcesOf(to string) []string {
	var from []string
	for status, next := range allowedMediaTransitions {
		for _, n := range next {
			if n == to {
				from = append(from, status)
			}
		}
	}
	sort.Strings(from)
	return from
}

var activeStatuses = []string{"queued", "downloading", "post_processing"}

// ErrTransition means an item was not in a state that allows the change.
var ErrTransition = errors.New("invalid status transition")

const (
	clearDownload = `nzb_url = NULL, nzb_name = NULL, download_progress = 0,
		download_size = NULL, download_bytes = 0, download_error = NULL,
		download_source = NULL, download_started_at = NULL, retry_at = NULL, retry_count = 0`
	// The cleanup hints ask where a file came from, so a completed item keeps that.
	keepSource = `, download_source = download_source`
	clearFile  = `file_path = NULL, quality = NULL`
)

type change struct {
	to     string
	reason string
	from   []string // narrows the statuses it applies to; nil means any legal one
	set    string   // other columns to set
	args   []any
	where  string // which rows; required
	params []any
	always bool // log even when the status stays the same
}

func categoryOf(table string) string {
	if table == "movies" {
		return "movie"
	}
	return "episode"
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// transition applies one change to every matching row and returns how many
// changed. Rows in a status that does not allow it are left alone.
func transition(tx *sql.Tx, table string, c change) (int64, error) {
	if _, ok := allowedMediaTransitions[c.to]; !ok {
		return 0, fmt.Errorf("invalid target status %q", c.to)
	}
	legal := sourcesOf(c.to)
	if c.from == nil {
		c.from = legal
	}
	where := "(" + c.where + ") AND status IN (" + placeholders(len(c.from)) + ")"
	params := append([]any{}, c.params...)
	for _, f := range c.from {
		if !contains(legal, f) {
			return 0, fmt.Errorf("%w %s -> %s", ErrTransition, f, c.to)
		}
		params = append(params, f)
	}

	log := `INSERT INTO transitions (media_type, media_id, from_status, to_status, reason)
		SELECT ?, id, status, ?, ? FROM ` + table + ` WHERE ` + where
	if !c.always {
		log += ` AND status <> '` + c.to + `'`
	}
	if _, err := tx.Exec(log, append([]any{categoryOf(table), c.to, c.reason}, params...)...); err != nil {
		return 0, fmt.Errorf("log transition: %w", err)
	}

	set := "status = ?"
	if c.set != "" {
		set += ", " + c.set
	}
	args := append([]any{c.to}, c.args...)
	res, err := tx.Exec(`UPDATE `+table+` SET `+set+` WHERE `+where, append(args, params...)...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// transitionOne changes a single item, and fails if its status does not allow it.
func transitionOne(tx *sql.Tx, category string, id int64, c change) error {
	table := tableFor(category)
	c.where, c.params = "id = ?", []any{id}
	n, err := transition(tx, table, c)
	if err != nil || n > 0 {
		return err
	}
	var current string
	if err := tx.QueryRow(`SELECT status FROM `+table+` WHERE id = ?`, id).Scan(&current); err != nil {
		return err
	}
	return fmt.Errorf("%w %s -> %s", ErrTransition, current, c.to)
}

func (db *DB) changeOne(category string, id int64, c change) error {
	return db.WithTx(func(tx *sql.Tx) error { return transitionOne(tx, category, id, c) })
}

func (db *DB) changeAll(tables []string, c change) (int64, error) {
	var total int64
	err := db.WithTx(func(tx *sql.Tx) error {
		for _, table := range tables {
			n, err := transition(tx, table, c)
			if err != nil {
				return err
			}
			total += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

func addHistory(tx *sql.Tx, category string, id int64, title, event, source, quality string) error {
	_, err := tx.Exec(
		`INSERT INTO history (media_type, media_id, title, event, source, quality) VALUES (?, ?, ?, ?, ?, ?)`,
		category, id, title, event, nullString(source), nullString(quality))
	if err != nil {
		return fmt.Errorf("add history: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// The download pipeline
// ---------------------------------------------------------------------------

// Grab is a release picked for download.
type Grab struct {
	Category string // "movie" or "episode"
	MediaID  int64
	Title    string // for the history
	URL      string
	Release  string // release name, or "plex:<server>"
	Size     int64
	Source   string // "usenet" or "plex"
	Quality  string
}

// EnqueueDownload queues a wanted or failed item and records the grab. It
// returns false if the item is already active.
func (db *DB) EnqueueDownload(g Grab) (bool, error) {
	err := db.WithTx(func(tx *sql.Tx) error {
		if err := transitionOne(tx, g.Category, g.MediaID, change{
			to: "queued", from: []string{"wanted", "failed"}, reason: "grabbed " + g.Release,
			set: clearDownload + `, nzb_url = ?, nzb_name = ?, download_size = ?, download_source = ?`,
			// The later assignment to a column wins, says SQLite's UPDATE reference.
			args: []any{g.URL, g.Release, g.Size, g.Source},
		}); err != nil {
			return err
		}
		return addHistory(tx, g.Category, g.MediaID, g.Title, "grabbed", g.Release, g.Quality)
	})
	if errors.Is(err, ErrTransition) {
		return false, nil
	}
	return err == nil, err
}

// UpdateMediaDownloadStatus moves an item to the next step of the pipeline.
func (db *DB) UpdateMediaDownloadStatus(category string, id int64, status string) error {
	c := change{to: status, reason: "pipeline"}
	switch status {
	case "downloading":
		c.set = `download_started_at = CURRENT_TIMESTAMP, download_error = NULL, retry_at = NULL`
	case "post_processing":
		// A new step gets its own retries.
		c.set = `download_progress = 0, download_error = 'queued', retry_at = NULL, retry_count = 0`
	}
	return db.changeOne(category, id, c)
}

// DeferMedia makes an active item wait before its next try. status is where it
// resumes, tries the number of failures so far, and doneBytes what is safely on
// disk.
func (db *DB) DeferMedia(category string, id int64, status string, wait time.Duration, tries int, doneBytes int64, why string) error {
	from := "downloading"
	if status == "post_processing" {
		from = status
	}
	return db.changeOne(category, id, change{
		to: status, from: []string{from},
		reason: fmt.Sprintf("try %d failed, waiting %s: %s", tries, wait.Round(time.Second), why), always: true,
		set: `retry_at = datetime('now', ?), retry_count = ?, download_bytes = ?, download_error = ?`,
		args: []any{fmt.Sprintf("+%d seconds", int(wait.Seconds())), tries, doneBytes,
			fmt.Sprintf("retrying at %s: %s", time.Now().Add(wait).Format("15:04"), why)},
	})
}

// CompleteDownload records an imported file: status, path, quality and history
// together, so no crash can leave half of it.
func (db *DB) CompleteDownload(category string, id int64, title, release, quality, path string) error {
	return db.WithTx(func(tx *sql.Tx) error {
		if err := transitionOne(tx, category, id, change{
			to: "downloaded", from: []string{"downloading", "post_processing"}, reason: "imported " + release,
			set: clearDownload + keepSource + `, file_path = ?, quality = ?`, args: []any{nullString(path), nullString(quality)},
		}); err != nil {
			return err
		}
		return addHistory(tx, category, id, title, "completed", release, quality)
	})
}

// Failure describes why a download was given up.
type Failure struct {
	Title   string
	Event   string // history event
	Message string
	Release string
	Class   failure.Class
	Block   bool // remember the release as bad
}

// FailDownload gives up on an active download: status, history and blocklist
// together, or a crash in between would fetch the same bad release again.
func (db *DB) FailDownload(category string, id int64, f Failure) error {
	return db.WithTx(func(tx *sql.Tx) error {
		if err := transitionOne(tx, category, id, failedWith(f.Message, []string{"downloading", "post_processing"})); err != nil {
			return err
		}
		if err := addHistory(tx, category, id, f.Title, f.Event, f.Release, ""); err != nil {
			return err
		}
		if !f.Block {
			return nil
		}
		return addBlocklist(tx, category, id, f.Release, f.Message, f.Class)
	})
}

func failedWith(msg string, from []string) change {
	return change{
		to: "failed", from: from, reason: msg,
		set: `download_error = ?, retry_at = NULL, retry_count = 0,
			download_started_at = COALESCE(download_started_at, CURRENT_TIMESTAMP)`,
		args: []any{msg},
	}
}

// SetMediaDownloadError marks a wanted item as failed because no release could
// be found. It is refused if another search has queued one in the meantime.
func (db *DB) SetMediaDownloadError(category string, id int64, errMsg string) error {
	return db.changeOne(category, id, failedWith(errMsg, []string{"wanted"}))
}

// RequeueInterrupted puts downloads cut off by a restart back in the queue.
// Items in post_processing stay there: their files are on disk.
func (db *DB) RequeueInterrupted() (int64, error) {
	return db.changeAll([]string{"movies", "episodes"}, change{
		to: "queued", from: []string{"downloading"}, reason: "daemon restarted", where: "1",
	})
}

// ---------------------------------------------------------------------------
// Giving failed items another chance
// ---------------------------------------------------------------------------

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
	return db.changeAll([]string{table}, change{
		to: "wanted", from: []string{"failed"}, reason: "failed a while ago, trying again", set: clearDownload,
		where:  `download_started_at IS NOT NULL AND download_started_at < ?`,
		params: []any{time.Now().Add(-after).UTC().Format("2006-01-02 15:04:05")},
	})
}

const grabLimitPrefix = "grab limit reached"

// MarkGrabLimitReached parks an item that was grabbed too often without ever
// completing. UnparkMedia brings it back.
func (db *DB) MarkGrabLimitReached(category string, mediaID int64, attempts int) error {
	msg := fmt.Sprintf(grabLimitPrefix+" (%d grabs without completion)", attempts)
	return db.changeOne(category, mediaID, change{
		to: "failed", reason: msg, set: clearDownload + `, download_error = ?`, args: []any{msg},
	})
}

// UnparkMedia returns items parked by the grab limit to 'wanted' once their
// last grab is older than window. Being parked must not be for ever.
func (db *DB) UnparkMedia(category string, window time.Duration) (int64, error) {
	table := tableFor(category)
	return db.changeAll([]string{table}, change{
		to: "wanted", from: []string{"failed"}, reason: "parked long enough", set: clearDownload,
		where: `download_error LIKE '` + grabLimitPrefix + `%' AND NOT EXISTS (
			SELECT 1 FROM history h WHERE h.media_type = ? AND h.media_id = ` + table + `.id
			  AND h.event = 'grabbed' AND h.created_at > ?)`,
		params: []any{categoryOf(table), time.Now().Add(-window).UTC().Format("2006-01-02 15:04:05")},
	})
}

// ResetMediaForRetry resets a single failed media item to 'wanted' and clears
// download fields. An item that is not failed is left alone.
func (db *DB) ResetMediaForRetry(category string, mediaID int64) error {
	_, err := db.changeAll([]string{tableFor(category)}, change{
		to: "wanted", from: []string{"failed"}, reason: "retry", set: clearDownload,
		where: "id = ?", params: []any{mediaID},
	})
	return err
}

// ---------------------------------------------------------------------------
// The user, and the library
// ---------------------------------------------------------------------------

// ClearMediaQueue marks all queued/downloading/post_processing media as failed.
func (db *DB) ClearMediaQueue() (int64, error) {
	return db.changeAll([]string{"movies", "episodes"}, change{
		to: "failed", from: activeStatuses, reason: "cleared by user", where: "1",
		set: `download_error = 'cleared by user', retry_at = NULL, retry_count = 0`,
	})
}

// ClearUnmonitoredQueue resets unmonitored episodes that are queued/downloading/post_processing
// back to wanted status, clearing their download fields.
func (db *DB) ClearUnmonitoredQueue() (int64, error) {
	return db.changeAll([]string{"episodes"}, change{
		to: "wanted", from: activeStatuses, reason: "cleared by user: not monitored", set: clearDownload,
		where: "monitored = 0",
	})
}

// CancelDownload takes an item out of the queue and leaves it wanted.
func (db *DB) CancelDownload(category string, id int64) error {
	return db.changeOne(category, id, change{
		to: "wanted", from: append([]string{"wanted", "failed"}, activeStatuses...), reason: "cancelled by user", set: clearDownload + ", " + clearFile,
	})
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
		return db.changeOne(category, mediaID, change{
			to: "wanted", reason: "evicted by user", set: clearDownload + ", monitored = 0",
		})
	default:
		return fmt.Errorf("unknown category: %s", category)
	}
}

// UpdateMediaStatus sets the status, quality, and file_path of a media item
// outside the download pipeline. table must be "movies" or "episodes".
func (db *DB) UpdateMediaStatus(table string, id int64, status, quality, filePath string) error {
	set := `quality = ?, file_path = ?`
	switch status { // nothing of an old download applies any more
	case "downloaded":
		set = clearDownload + keepSource + ", " + set
	case "wanted", "shadow":
		set = clearDownload + ", " + set
	}
	return db.changeOne(table, id, change{
		to: status, reason: "library", set: set, args: []any{nullString(quality), nullString(filePath)},
	})
}

// UpdateMovieStatus updates the status, quality, and file_path of a movie.
func (db *DB) UpdateMovieStatus(id int64, status, quality, filePath string) error {
	return db.UpdateMediaStatus("movies", id, status, quality, filePath)
}

// UpdateEpisodeStatus updates the status, quality, and file_path of an episode.
func (db *DB) UpdateEpisodeStatus(id int64, status, quality, filePath string) error {
	return db.UpdateMediaStatus("episodes", id, status, quality, filePath)
}

func claimed(where string, params []any, filePath, quality string) change {
	return change{
		to: "downloaded", from: []string{"wanted", "failed"}, reason: "found in the library",
		set: clearDownload + `, file_path = ?, quality = ?`, args: []any{filePath, quality},
		where: where, params: params,
	}
}

// ClaimOrphanMovie marks a wanted/failed movie as downloaded with the given file path and quality.
// Returns true if a row was updated (i.e. a matching movie in claimable status was found).
func (db *DB) ClaimOrphanMovie(title string, year int, filePath string, q string) (bool, error) {
	where, params := `LOWER(title) = LOWER(?)`, []any{title}
	if year > 0 {
		where, params = where+` AND year = ?`, append(params, year)
	}
	n, err := db.changeAll([]string{"movies"}, claimed(where, params, filePath, q))
	return n > 0, err
}

// ClaimOrphanEpisode marks a wanted/failed episode as downloaded with the given file path and quality.
// Matches by series title (case-insensitive), season, and episode number.
// Returns true if a row was updated.
func (db *DB) ClaimOrphanEpisode(seriesTitle string, season, episode int, filePath string, q string) (bool, error) {
	n, err := db.changeAll([]string{"episodes"}, claimed(
		`series_id IN (SELECT id FROM series WHERE LOWER(title) = LOWER(?)) AND season = ? AND episode = ?`,
		[]any{seriesTitle, season, episode}, filePath, q))
	return n > 0, err
}

// ResetEpisodeFile clears the file_path and quality for an episode, sets status
// to 'wanted' and monitored to false. Used when deleting files from the library.
func (db *DB) ResetEpisodeFile(id int64) error {
	return db.changeOne("episode", id, change{
		to: "wanted", reason: "file deleted, no longer monitored", set: clearDownload + ", " + clearFile + ", monitored = 0",
	})
}

// ResetEpisodeToWanted resets an episode to wanted status, clearing file_path and quality
// but keeping monitored unchanged. Used when deleting a single episode for re-download.
func (db *DB) ResetEpisodeToWanted(id int64) error {
	return db.changeOne("episode", id, change{
		to: "wanted", reason: "file deleted", set: clearDownload + ", " + clearFile,
	})
}

// ---------------------------------------------------------------------------
// The log
// ---------------------------------------------------------------------------

// Transition is one logged status change.
type Transition struct {
	At, Title, From, To, Reason string
}

// Transitions returns the latest status changes, newest first, optionally only
// those of items whose title contains match.
func (db *DB) Transitions(match string, limit int) ([]Transition, error) {
	rows, err := db.Query(`
		SELECT * FROM (
			SELECT strftime('%Y-%m-%d %H:%M:%S', t.created_at, 'localtime'),
			       COALESCE(m.title, s.title || ' S' || printf('%02d', e.season) || 'E' || printf('%02d', e.episode),
			                t.media_type || ' ' || t.media_id) AS title,
			       t.from_status, t.to_status, t.reason
			FROM transitions t
			LEFT JOIN movies m ON t.media_type = 'movie' AND m.id = t.media_id
			LEFT JOIN episodes e ON t.media_type = 'episode' AND e.id = t.media_id
			LEFT JOIN series s ON s.id = e.series_id
			ORDER BY t.id DESC)
		WHERE instr(LOWER(title), LOWER(?)) > 0 LIMIT ?`, match, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Transition
	for rows.Next() {
		var t Transition
		if err := rows.Scan(&t.At, &t.Title, &t.From, &t.To, &t.Reason); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// PruneTransitions forgets status changes older than the given age.
func (db *DB) PruneTransitions(older time.Duration) (int64, error) {
	res, err := db.Exec(`DELETE FROM transitions WHERE created_at < ?`,
		time.Now().Add(-older).UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
