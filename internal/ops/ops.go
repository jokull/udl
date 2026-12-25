// Package ops holds every operation of UDL, each defined once. The CLI and the
// MCP server are both made from All. An operation that asks the daemon uses the
// daemon's own request type as its input, so that type is the definition of the
// arguments; the rest run in the calling process.
package ops

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/op"
)

// All returns the operations in the order help lists them.
func All() []*op.Op {
	return slices.Concat(system(), movies(), tv(), queue(), library(), plexOps(), shadows(), nzbs())
}

// Groups describes the commands that only hold others.
var Groups = map[string]string{
	"movie":   "Manage movies",
	"tv":      "Manage TV series",
	"library": "Manage the media library on disk",
	"plex":    "Look at your own and friends' Plex servers",
	"shadow":  "Manage shadow libraries: friends' media mounted next to your own",
	"nzb":     "Search and download NZBs directly, outside the library",
	"config":  "Look at the configuration",
}

// ask runs a method of the daemon.
func ask[In, Out any](method string) func(context.Context, *In) (*Out, error) {
	return func(ctx context.Context, in *In) (*Out, error) {
		out := new(Out)
		return out, daemon.Call(ctx, method, in, out)
	}
}

// none is the input of an operation without arguments.
type none = daemon.Empty

// table prints aligned columns. Without rows it prints only empty, if given.
func table(w io.Writer, empty, header string, rows [][]any) error {
	if len(rows) == 0 && empty != "" {
		fmt.Fprintln(w, empty)
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if header != "" {
		fmt.Fprintln(tw, strings.ReplaceAll(header, "|", "\t"))
	}
	for _, row := range rows {
		for i, cell := range row {
			if i > 0 {
				fmt.Fprint(tw, "\t")
			}
			fmt.Fprint(tw, cell)
		}
		fmt.Fprintln(tw)
	}
	return tw.Flush()
}

// rows makes one row per item.
func rows[T any](items []T, row func(T) []any) [][]any {
	out := make([][]any, len(items))
	for i, item := range items {
		out[i] = row(item)
	}
	return out
}

func or(s, empty string) string {
	if s == "" {
		return empty
	}
	return s
}

func cut(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// minute and day shorten a stored time.
func minute(s string) string { return s[:min(len(s), 16)] }
func day(s string) string    { return s[:min(len(s), 10)] }

// shortTime renders a database timestamp for a table cell.
func shortTime(ts sql.NullString) string {
	if ts.String == "" {
		return "—"
	}
	if t, err := time.Parse(time.RFC3339, ts.String); err == nil {
		return t.UTC().Format("2006-01-02 15:04")
	}
	return minute(ts.String)
}

func check(on bool) string {
	if on {
		return "[x]"
	}
	return "--"
}

func yes(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func episodeTag(season, episode int) string { return fmt.Sprintf("S%02dE%02d", season, episode) }

// mediaTag names an item the way queue retry and evict take it.
func mediaTag(category string, tmdbID, season, episode int, mediaID int64) string {
	switch {
	case tmdbID == 0:
		return fmt.Sprintf("%s:%d", category, mediaID)
	case category == "movie":
		return fmt.Sprintf("movie:%d", tmdbID)
	}
	return fmt.Sprintf("episode:%d:%s", tmdbID, episodeTag(season, episode))
}

func formatSize(bytes int64) string {
	const mb, gb = 1 << 20, 1 << 30
	switch {
	case bytes == 0:
		return "-"
	case bytes >= gb:
		return fmt.Sprintf("%.1f GB", float64(bytes)/gb)
	}
	return fmt.Sprintf("%.0f MB", float64(bytes)/mb)
}

// phase marks a post-processing step, which is stored where errors are.
func phase(status, message string) string {
	switch message {
	case "par2 verify", "par2 repair", "rar extract", "importing", "cleanup":
		if status == "post_processing" {
			return "[phase] " + message
		}
	}
	return message
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
