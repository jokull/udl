package daemon

import (
	"errors"
	"fmt"

	"github.com/jokull/udl/internal/shadow"
)

var errMovieExcluded = errors.New("movie is excluded (see 'udl shadow exclude movies')")

// movieExcluded returns errMovieExcluded for a movie kept out of the 'movies'
// shadow. Leaving the shadow makes a title look uncovered, so without this a
// request would download it straight back into the same Plex library. Only
// that shadow counts: excluding a dub says nothing about the original.
func movieExcluded(title string, year, tmdbID int) error {
	hit, err := shadow.MovieExcluded("movies", title, year, tmdbID)
	if err != nil {
		return fmt.Errorf("check exclusions: %w", err)
	}
	if hit {
		return fmt.Errorf("%s (%d): %w", title, year, errMovieExcluded)
	}
	return nil
}
