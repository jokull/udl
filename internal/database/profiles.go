package database

import (
	"database/sql"
	"fmt"
)

// AnyNumber marks the season or episode a ProfileOverride does not narrow to.
// It is not 0 because season 0 is specials.
const AnyNumber = -1

// ProfileOverride replaces the configured quality profile for a series, one of
// its seasons, or one episode.
type ProfileOverride struct {
	Season  int // AnyNumber for the whole series
	Episode int // AnyNumber for the whole season
	Profile string
}

// SetProfileOverride stores an override, or removes it when profile is "".
// Overrides are kept apart from the episode rows so they also cover episodes
// TMDB announces later. Wanted episodes in scope become due for a search.
func (db *DB) SetProfileOverride(seriesID int64, o ProfileOverride) error {
	return db.WithTx(func(tx *sql.Tx) error {
		var err error
		if o.Profile == "" {
			_, err = tx.Exec(`DELETE FROM profile_overrides WHERE series_id = ? AND season = ? AND episode = ?`,
				seriesID, o.Season, o.Episode)
		} else {
			_, err = tx.Exec(`INSERT INTO profile_overrides (series_id, season, episode, profile) VALUES (?, ?, ?, ?)
				ON CONFLICT(series_id, season, episode) DO UPDATE SET profile = excluded.profile`,
				seriesID, o.Season, o.Episode, o.Profile)
		}
		if err != nil {
			return fmt.Errorf("store profile override: %w", err)
		}
		_, err = tx.Exec(`UPDATE episodes SET last_searched_at = NULL
			WHERE id IN (SELECT id FROM episodes_now WHERE series_id = ?1 AND status = 'wanted') AND ?2 IN (-1, season) AND ?3 IN (-1, episode)`,
			seriesID, o.Season, o.Episode)
		return err
	})
}

// ProfileOverrides lists a series' overrides, broadest first.
func (db *DB) ProfileOverrides(seriesID int64) ([]ProfileOverride, error) {
	rows, err := db.Query(`SELECT season, episode, profile FROM profile_overrides
		WHERE series_id = ? ORDER BY season, episode`, seriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []ProfileOverride
	for rows.Next() {
		var o ProfileOverride
		if err := rows.Scan(&o.Season, &o.Episode, &o.Profile); err != nil {
			return nil, err
		}
		list = append(list, o)
	}
	return list, rows.Err()
}

// EpisodeProfile returns the most specific override covering an episode, or ""
// if it follows the configured profile.
func (db *DB) EpisodeProfile(seriesID int64, season, episode int) (string, error) {
	var profile string
	err := db.QueryRow(`SELECT profile FROM profile_overrides
		WHERE series_id = ? AND season IN (-1, ?) AND episode IN (-1, ?)
		ORDER BY season DESC, episode DESC LIMIT 1`, seriesID, season, episode).Scan(&profile)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return profile, err
}
