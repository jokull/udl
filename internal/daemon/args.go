package daemon

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// The ...Args types below and in the other files are also the definition of
// the commands' arguments: package op reads their tags. See internal/op.

// MediaRef names a movie or a series the way people do: by TMDB ID or title.
type MediaRef struct {
	TmdbID int
	Title  string
}

// UnmarshalText reads a word of the command line.
func (r *MediaRef) UnmarshalText(text []byte) error {
	*r = MediaRef{}
	s := strings.TrimSpace(string(text))
	if s == "" {
		return fmt.Errorf("give a TMDB ID or a title")
	}
	if id, err := strconv.Atoi(s); err == nil {
		if id <= 0 {
			return fmt.Errorf("%d is not a TMDB ID", id)
		}
		r.TmdbID = id
		return nil
	}
	r.Title = s
	return nil
}

// TMDBID is an exact TMDB ID, for commands that must not guess from a title.
type TMDBID int

// UnmarshalText reads a word of the command line.
func (id *TMDBID) UnmarshalText(text []byte) error {
	n, err := strconv.Atoi(string(text))
	if err != nil || n <= 0 {
		return fmt.Errorf("a TMDB ID is a number (use 'udl movie search' or 'udl tv search' to find it)")
	}
	*id = TMDBID(n)
	return nil
}

// MediaTarget names one download: movie:TMDB_ID or episode:TMDB_ID:S01E02.
type MediaTarget struct {
	Category string // "movie", "episode", or empty for no target
	TmdbID   int
	Season   int
	Episode  int
}

var mediaTarget = regexp.MustCompile(`^(?:(movie):(\d+)|(episode):(\d+):[Ss](\d+)[Ee](\d+))$`)

// UnmarshalText reads a word of the command line.
func (t *MediaTarget) UnmarshalText(text []byte) error {
	m := mediaTarget.FindStringSubmatch(string(text))
	if m == nil {
		return fmt.Errorf("%q is not movie:TMDB_ID or episode:TMDB_ID:S01E02", text)
	}
	number := func(s string) int { n, _ := strconv.Atoi(s); return n }
	*t = MediaTarget{Category: m[1] + m[3], TmdbID: number(m[2] + m[4]), Season: number(m[5]), Episode: number(m[6])}
	return nil
}

// Call asks the daemon for one operation. When ctx ends first the daemon still
// finishes what it started.
func Call(ctx context.Context, method string, args, reply any) error {
	client, err := Dial()
	if err != nil {
		return fmt.Errorf("cannot connect to daemon: %w", err)
	}
	defer client.Close()
	call := client.Go("Service."+method, args, reply, nil)
	select {
	case <-call.Done:
		return call.Error
	case <-ctx.Done():
		return fmt.Errorf("no answer in time; the daemon may still be working on it, so check before repeating: %w", ctx.Err())
	}
}
