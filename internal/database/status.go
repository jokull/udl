package database

import (
	"fmt"
	"strings"
	"time"
)

// The status of a movie or episode is worked out, not stored. The facts are:
//
//	stage         where the open download is, or NULL
//	file_path     the file in the library, or NULL; '' when there is one but
//	              its path was lost, which the library check repairs
//	own           movies only: 0 when a friend's copy in the shadow is enough
//	failed_until  when a failure stops counting and the item is wanted again
//
// Queries read the views movies_now and episodes_now, whose status column is
// derived from these. Because a failure lapses by itself, nothing has to sweep
// failed items back, and none can be forgotten.
//
// The status column of the tables is only a copy, written so that the previous
// release can still open the database. Nothing here reads it but adoptStatus.

// GrabParkWindow is how long an item that was grabbed too often stays parked.
const GrabParkWindow = 7 * 24 * time.Hour

// failedFor is how long a failed item is left alone before it is wanted again.
var failedFor = map[string]time.Duration{
	"movies":   6 * time.Hour,
	"episodes": 2 * time.Hour,
}

const (
	// lapsed: it failed, that no longer counts, and nothing has happened since.
	// Never NULL, so that NOT works on it.
	lapsed = `(failed_until IS NOT NULL AND failed_until <= datetime('now') AND stage IS NULL AND file_path IS NULL)`
)

// statusExpr is the one definition of status, over the columns of table.
func statusExpr(table string) string {
	shadow := ""
	if table == "movies" {
		shadow = ` WHEN own = 0 THEN 'shadow'`
	}
	return `(CASE WHEN stage IS NOT NULL THEN stage WHEN file_path IS NOT NULL THEN 'downloaded'` + shadow +
		` WHEN failed_until > datetime('now') THEN 'failed' ELSE 'wanted' END)`
}

// factsFor returns the assignments that make statusExpr yield status. until is
// an SQL expression for the end of a failure; "" means the usual wait.
func factsFor(table, status, until string) string {
	stage, failedUntil := "NULL", "NULL"
	if contains(activeStatuses, status) {
		stage = "'" + status + "'"
	}
	if status == "failed" {
		failedUntil = until
		if until == "" {
			failedUntil = "datetime('now', " + seconds(failedFor[table]) + ")"
		}
	}
	set := `status = '` + status + `', stage = ` + stage + `, failed_until = ` + failedUntil
	if status != "downloaded" {
		set += `, file_path = NULL`
	}
	if table == "movies" {
		own := "1"
		if status == "shadow" {
			own = "0"
		}
		set += `, own = ` + own
	}
	return set
}

// seconds renders a duration as a modifier for SQLite's datetime().
func seconds(d time.Duration) string { return fmt.Sprintf("'+%d seconds'", int(d.Seconds())) }

// parkedUntil is when an item of table was last grabbed, plus the park window.
func parkedUntil(table string) string {
	return `datetime(COALESCE((SELECT MAX(h.created_at) FROM history h
		WHERE h.media_type = '` + categoryOf(table) + `' AND h.media_id = ` + table + `.id AND h.event = 'grabbed'),
		CURRENT_TIMESTAMP), ` + seconds(GrabParkWindow) + `)`
}

// migrateStatus adds the facts, fills them in and defines the views.
func (db *DB) migrateStatus() error {
	for _, add := range []string{
		`movies ADD COLUMN stage TEXT`, `episodes ADD COLUMN stage TEXT`,
		`movies ADD COLUMN failed_until TEXT`, `episodes ADD COLUMN failed_until TEXT`,
		`movies ADD COLUMN own INTEGER NOT NULL DEFAULT 1`,
	} {
		if _, err := db.Exec(`ALTER TABLE ` + add); err != nil && !isAlterDuplicate(err) {
			return fmt.Errorf("alter table %s: %w", add, err)
		}
	}
	for _, table := range []string{"movies", "episodes"} {
		if err := db.adoptStatus(table); err != nil {
			return fmt.Errorf("adopt status of %s: %w", table, err)
		}
		if err := db.defineView(table); err != nil {
			return fmt.Errorf("define %s_now: %w", table, err)
		}
	}
	return nil
}

// defineView creates table_now: the table with its status derived, and without
// what a lapsed failure left behind.
func (db *DB) defineView(table string) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		switch name {
		case "status":
			name = statusExpr(table) + " AS status"
		case "nzb_url", "nzb_name", "download_size", "download_error", "download_source", "download_started_at":
			name = "CASE WHEN " + lapsed + " THEN NULL ELSE " + name + " END AS " + name
		case "download_progress", "download_bytes":
			name = "CASE WHEN " + lapsed + " THEN 0 ELSE " + name + " END AS " + name
		}
		cols = append(cols, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()

	view := table + "_now"
	want := "CREATE VIEW " + view + " AS SELECT " + strings.Join(cols, ", ") + " FROM " + table
	var have string
	// No row means no view yet. Every command opens the database, so leave a
	// view that is already right alone.
	_ = db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'view' AND name = ?`, view).Scan(&have)
	if have == want {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit
	for _, stmt := range []string{"DROP VIEW IF EXISTS " + view, want} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}
