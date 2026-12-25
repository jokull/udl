package ops

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/op"
)

func system() []*op.Op {
	return []*op.Op{
		op.New(op.Def[none, daemon.StatusReply]{
			Name:  "status",
			Short: "Show daemon, queue, provider, indexer, library and disk health",
			Class: op.Read, Remote: op.AsIs[none],
			Run: ask[none, daemon.StatusReply]("Status"), Render: renderStatus,
		}),
		op.New(op.Def[none, daemon.DoctorReply]{
			Name:  "doctor",
			Short: "Check the whole install and say what to do about anything wrong",
			Long: "Runs every health check plus the operational ones that a status summary\n" +
				"hides — parked items, reclaimable partials, cooling friends, oversized\n" +
				"logs — and pairs each problem with the command that addresses it.",
			Class: op.Read, Remote: op.AsIs[none],
			Run: ask[none, daemon.DoctorReply]("Doctor"), Render: renderDoctor,
		}),
		op.New(op.Def[none, daemon.WantedReply]{
			Name:  "wanted",
			Short: "Show all wanted movies and episodes",
			Class: op.Read, Remote: op.AsIs[none],
			Run: ask[none, daemon.WantedReply]("Wanted"), Render: renderWanted,
		}),
		op.New(op.Def[daemon.ScheduleArgs, daemon.ScheduleReply]{
			Name:  "schedule",
			Short: "Show upcoming episodes",
			Class: op.Read, Remote: op.AsIs[daemon.ScheduleArgs],
			Run: ask[daemon.ScheduleArgs, daemon.ScheduleReply]("Schedule"), Render: renderSchedule,
		}),
		op.New(op.Def[daemon.ForceSearchArgs, daemon.ForceSearchReply]{
			Name:  "search-trigger",
			Short: "Search the indexers now instead of waiting for the scheduler",
			Long: `Force an immediate indexer search for wanted items.

Examples:
  udl search-trigger                              # search all wanted items
  udl search-trigger --tmdb 1057823               # search a specific movie
  udl search-trigger --tmdb 42282 --season 6 --episode 1  # search a specific episode
  udl search-trigger "Girls"                      # search by title`,
			Class: op.Change, Remote: op.AsIs[daemon.ForceSearchArgs],
			Run: ask[daemon.ForceSearchArgs, daemon.ForceSearchReply]("ForceSearch"),
			Render: func(w io.Writer, _ *daemon.ForceSearchArgs, out *daemon.ForceSearchReply) error {
				if out.Count == 1 {
					fmt.Fprintln(w, "triggered search for 1 item")
				} else {
					fmt.Fprintf(w, "triggered search for %d wanted items\n", out.Count)
				}
				return nil
			},
		}),
		op.New(op.Def[daemon.HistoryArgs, daemon.HistoryReply]{
			Name:  "history",
			Short: "Show download history",
			Class: op.Read, Remote: op.AsIs[daemon.HistoryArgs],
			Run: ask[daemon.HistoryArgs, daemon.HistoryReply]("History"), Render: renderHistory,
		}),
		op.New(op.Def[none, daemon.ConfigShowReply]{
			Name:  "config.show",
			Short: "Show the configuration the daemon runs with",
			Class: op.Read,
			Run:   ask[none, daemon.ConfigShowReply]("ConfigShow"), Render: renderConfig,
		}),
		op.New(op.Def[none, configPath]{
			Name:  "config.check",
			Short: "Validate the config file",
			Class: op.Read,
			Run: func(context.Context, *none) (*configPath, error) {
				cfg, err := config.Load()
				if err != nil {
					return nil, err
				}
				if err := cfg.Validate(); err != nil {
					return nil, err
				}
				return findConfig()
			},
			Render: func(w io.Writer, _ *none, _ *configPath) error {
				fmt.Fprintln(w, "config OK")
				return nil
			},
		}),
		op.New(op.Def[none, configPath]{
			Name:  "config.path",
			Short: "Print the config file path",
			Class: op.Read,
			Run:   func(context.Context, *none) (*configPath, error) { return findConfig() },
			Render: func(w io.Writer, _ *none, out *configPath) error {
				fmt.Fprintln(w, out.Path)
				return nil
			},
		}),
	}
}

type configPath struct{ Path string }

func findConfig() (*configPath, error) {
	path, err := config.Path()
	return &configPath{path}, err
}

const (
	ansiGreen  = "\033[32m"
	ansiYellow = "\033[33m"
	ansiRed    = "\033[31m"
	ansiReset  = "\033[0m"
)

func statusSymbol(status string) (symbol, color string) {
	switch status {
	case "ok":
		return "✓", ansiGreen
	case "warning":
		return "!", ansiYellow
	case "error":
		return "✗", ansiRed
	}
	return "?", ""
}

func renderStatus(w io.Writer, _ *none, out *daemon.StatusReply) error {
	fmt.Fprintln(w, "daemon: running")
	fmt.Fprintf(w, "queue: %d items (%d downloading)\n", out.QueueSize, out.Downloading)
	fmt.Fprintf(w, "indexers: %d   movies: %d   series: %d\n", out.IndexerCount, out.MovieCount, out.SeriesCount)
	fmt.Fprintf(w, "library: %s, %s\n", out.LibraryMovies, out.LibraryTV)
	if out.FailedCount > 0 || out.BlockedActiveCount > 0 || out.ParkedCount > 0 {
		fmt.Fprintf(w, "failed (24h): %d   blocklisted: %d active   parked: %d\n",
			out.FailedCount, out.BlockedActiveCount, out.ParkedCount)
		if out.ParkedCount > 0 {
			fmt.Fprintln(w, "parked items burned the grab cap; see 'udl queue' or retry with 'udl queue retry'")
		}
	}
	if len(out.Checks) == 0 {
		return nil
	}
	fmt.Fprintln(w, "\nhealth:")
	color := isTerminal(w)
	for _, c := range out.Checks {
		symbol, ansi := statusSymbol(c.Status)
		if color && ansi != "" {
			fmt.Fprintf(w, "  %s%s %s%s — %s\n", ansi, symbol, c.Name, ansiReset, c.Message)
		} else {
			fmt.Fprintf(w, "  %s %s — %s\n", symbol, c.Name, c.Message)
		}
	}
	return nil
}

func renderDoctor(w io.Writer, _ *none, out *daemon.DoctorReply) error {
	if len(out.Findings) == 0 {
		fmt.Fprintln(w, "nothing to check")
		return nil
	}
	for _, f := range out.Findings {
		symbol, _ := statusSymbol(f.Status)
		fmt.Fprintf(w, "  %s %s — %s\n", symbol, f.Name, f.Message)
		if f.Hint != "" && f.Status != "ok" {
			for line := range strings.SplitSeq(f.Hint, "\n") {
				fmt.Fprintf(w, "      %s\n", strings.TrimSpace(line))
			}
		}
	}
	fmt.Fprintln(w)
	switch {
	case out.Errors > 0:
		fmt.Fprintf(w, "%d error(s), %d warning(s), %d ok\n", out.Errors, out.Warnings, out.Healthy)
	case out.Warnings > 0:
		fmt.Fprintf(w, "%d warning(s), %d ok\n", out.Warnings, out.Healthy)
	default:
		fmt.Fprintf(w, "all %d checks ok\n", out.Healthy)
	}
	return nil
}

func renderWanted(w io.Writer, _ *none, out *daemon.WantedReply) error {
	var list [][]any
	for _, item := range out.Items {
		searchable := "yes"
		if !item.CanSearch {
			searchable = "NO (missing ID)"
		}
		list = append(list, []any{item.Category, item.TmdbID, item.Title, or(item.AirDate.String, "-"),
			or(minute(item.LastSearchedAt.String), "-"), searchable})
	}
	return table(w, "nothing wanted", "TYPE|TMDB|TITLE|AIR DATE|LAST SEARCHED|SEARCHABLE", list)
}

func renderSchedule(w io.Writer, _ *daemon.ScheduleArgs, out *daemon.ScheduleReply) error {
	var list [][]any
	for _, ep := range out.Episodes {
		list = append(list, []any{ep.SeriesTitle, episodeTag(ep.Season, ep.Episode), ep.Title.String,
			or(ep.AirDate.String, "-"), check(ep.Monitored), ep.Status})
	}
	return table(w, "no upcoming episodes", "SERIES|S/E|TITLE|AIR DATE|MON|STATUS", list)
}

func renderHistory(w io.Writer, _ *daemon.HistoryArgs, out *daemon.HistoryReply) error {
	var list [][]any
	for _, h := range out.Events {
		list = append(list, []any{mediaTag(h.MediaType, h.TmdbID, h.Season, h.EpisodeNum, h.MediaID),
			h.Title, h.Event, h.Quality.String, h.Source.String, or(minute(h.CreatedAt.String), "—")})
	}
	return table(w, "no history", "ID|TITLE|EVENT|QUALITY|SOURCE|TIME", list)
}

func renderConfig(w io.Writer, _ *none, out *daemon.ConfigShowReply) error {
	list := [][]any{
		{"Quality Profile", out.ProfileName},
		{"Min Quality", out.MinQuality},
		{"Preferred", out.Preferred},
		{"Upgrade Until", out.UpgradeUntil},
	}
	if len(out.MustNotContain) > 0 {
		list = append(list, []any{"Must Not Contain", strings.Join(out.MustNotContain, ", ")})
	}
	if len(out.PreferredWords) > 0 {
		list = append(list, []any{"Preferred Words", strings.Join(out.PreferredWords, ", ")})
	}
	if out.RetentionDays > 0 {
		list = append(list, []any{"Retention", fmt.Sprintf("%d days", out.RetentionDays)})
	}
	list = append(list, []any{"Indexers", strings.Join(out.Indexers, ", ")})
	for _, p := range out.Providers {
		list = append(list, []any{"Provider", p})
	}
	list = append(list, []any{"Library TV", out.LibraryTV}, []any{"Library Movies", out.LibraryMovies},
		[]any{"Incomplete", out.IncompletePath}, []any{"Plex", out.PlexEnabled}, []any{"Seerr", out.SeerrEnabled})
	if out.WebPort > 0 {
		list = append(list, []any{"Web Port", out.WebPort})
	}
	return table(w, "", "", list)
}
