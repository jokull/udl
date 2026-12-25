package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/op"
	"github.com/jokull/udl/internal/quality"
)

func tv() []*op.Op {
	return []*op.Op{
		op.New(op.Def[daemon.TMDBSearchSeriesArgs, daemon.TMDBSearchSeriesReply]{
			Name:  "tv.search",
			Short: "Search TMDB for series, to find the ID that add takes",
			Class: op.Read, Remote: op.AsIs[daemon.TMDBSearchSeriesArgs],
			Run: ask[daemon.TMDBSearchSeriesArgs, daemon.TMDBSearchSeriesReply]("TMDBSearchSeries"),
			Render: func(w io.Writer, _ *daemon.TMDBSearchSeriesArgs, out *daemon.TMDBSearchSeriesReply) error {
				return renderFound(w, rows(out.Results, func(r daemon.TMDBSeriesResult) []any { return []any{r.TmdbID, r.Title, r.Year} }))
			},
		}),
		op.New(op.Def[daemon.AddSeriesArgs, daemon.AddSeriesReply]{
			Name:  "tv.add",
			Short: "Add a series and look for its episodes at once",
			Class: op.Change, Remote: op.AsIs[daemon.AddSeriesArgs], Timeout: 5 * time.Minute,
			Run: ask[daemon.AddSeriesArgs, daemon.AddSeriesReply]("AddSeries"),
			Render: func(w io.Writer, _ *daemon.AddSeriesArgs, out *daemon.AddSeriesReply) error {
				if out.AlreadyExists {
					fmt.Fprintf(w, "already exists: %s (%d) [tmdb=%d] — %s\n", out.Title, out.Year, out.TmdbID, out.Status)
					return nil
				}
				fmt.Fprintf(w, "added: %s (%d) [tmdb=%d] — %d episodes\n", out.Title, out.Year, out.TmdbID, out.EpisodeCount)
				if out.Grabbed > 0 {
					fmt.Fprintf(w, "  -> %d episodes enqueued for download\n", out.Grabbed)
				}
				return nil
			},
		}),
		op.New(op.Def[none, seriesList]{
			Name:  "tv.list",
			Short: "List series",
			Class: op.Read, Remote: op.AsIs[none],
			Run: listSeries,
			Render: func(w io.Writer, _ *none, out *seriesList) error {
				return table(w, "no series", "TMDB ID|TITLE|YEAR|LANG|STATUS|EPS|WANTED|HAVE",
					rows(out.Series, func(s seriesRow) []any {
						return []any{s.TmdbID, s.Title, s.Year, s.OriginalLanguage.String, s.Status, s.Episodes, s.Wanted, s.Have}
					}))
			},
		}),
		op.New(op.Def[daemon.SeriesInfoArgs, daemon.SeriesInfoReply]{
			Name:  "tv.info",
			Short: "Show a series' status, IDs, profile, seasons, downloads and history",
			Class: op.Read, Remote: op.AsIs[daemon.SeriesInfoArgs],
			Run: ask[daemon.SeriesInfoArgs, daemon.SeriesInfoReply]("SeriesInfo"), Render: renderSeriesInfo,
		}),
		op.New(op.Def[daemon.SeriesEpisodesArgs, daemon.SeriesEpisodesReply]{
			Name:  "tv.episodes",
			Short: "List a series' episodes and their state",
			Class: op.Read, Remote: op.AsIs[daemon.SeriesEpisodesArgs],
			Run: ask[daemon.SeriesEpisodesArgs, daemon.SeriesEpisodesReply]("SeriesEpisodes"), Render: renderEpisodes,
		}),
		op.New(op.Def[monitorArgs, daemon.MonitorSeasonReply]{
			Name:  "tv.monitor",
			Short: "Show or change which seasons of a series are monitored",
			Long: `Show or change which seasons are monitored for a series. Give one of season,
latest, all or none; with none of them the current state is shown.

Examples:
  udl tv monitor 1396                  # show monitoring status
  udl tv monitor "Breaking Bad" --all  # monitor everything
  udl tv monitor 1396 --season 3       # monitor S03
  udl tv monitor 1396 --season 3 --off # unmonitor S03
  udl tv monitor 1396 --latest         # only latest season
  udl tv monitor 1396 --none           # unmonitor everything`,
			Class: op.Change, Remote: op.AsIs[monitorArgs],
			Run: monitor, Render: renderMonitor,
		}),
		op.New(op.Def[profileArgs, daemon.SeriesProfileReply]{
			Name:  "tv.profile",
			Short: "Show or override the quality profile of a series, season or episode",
			Long: `Overrides the configured quality profile for a series, or for one season or
episode of it. The most specific override wins: episode, season, series, config.
"default" removes the override at that level. With no profile, lists them.

Profiles: ` + strings.Join(quality.ProfileNames(), ", ") + `. "4k" settles for 1080p if that is
what turns up first; "4k-only" waits for 4K.

Downloaded episodes are kept. Use 'udl tv delete' to fetch one again.

Examples:
  udl tv profile "Harry Potter"
  udl tv profile "Harry Potter" 4k-only
  udl tv profile "Harry Potter" 1080p -s 2
  udl tv profile "Harry Potter" default -s 2`,
			Class: op.Change, Remote: op.AsIs[profileArgs],
			Run: profile,
			Render: func(w io.Writer, _ *profileArgs, out *daemon.SeriesProfileReply) error {
				fmt.Fprintf(w, "%s (%d)\n", out.Title, out.Year)
				renderProfiles(w, out.Default, out.Overrides)
				return nil
			},
		}),
		op.New(op.Def[daemon.SearchEpisodeArgs, daemon.SearchEpisodeReply]{
			Name:  "tv.releases",
			Short: "Search the indexers and list an episode's releases, numbered for grab",
			Class: op.Read, Remote: op.AsIs[daemon.SearchEpisodeArgs], Timeout: 3 * time.Minute,
			Run: ask[daemon.SearchEpisodeArgs, daemon.SearchEpisodeReply]("SearchEpisode"),
			Render: func(w io.Writer, _ *daemon.SearchEpisodeArgs, out *daemon.SearchEpisodeReply) error {
				return renderReleases(w, out.Results, out.ExistingQuality)
			},
		}),
		op.New(op.Def[daemon.GrabEpisodeReleaseArgs, daemon.GrabEpisodeReleaseReply]{
			Name:  "tv.grab",
			Short: "Download one of the releases that tv releases lists",
			Class: op.Change, Remote: op.AsIs[daemon.GrabEpisodeReleaseArgs], Timeout: 5 * time.Minute,
			Run: ask[daemon.GrabEpisodeReleaseArgs, daemon.GrabEpisodeReleaseReply]("GrabEpisodeRelease"),
			Render: func(w io.Writer, _ *daemon.GrabEpisodeReleaseArgs, out *daemon.GrabEpisodeReleaseReply) error {
				fmt.Fprintf(w, "grabbed: %s %s\n  release: %s\n  quality: %s\n",
					out.SeriesTitle, episodeTag(out.Season, out.Episode), out.ReleaseName, out.Quality)
				return nil
			},
		}),
		op.New(op.Def[none, daemon.RefreshSeriesReply]{
			Name:  "tv.refresh",
			Short: "Fetch new episodes and air dates of all monitored series",
			Class: op.Change, Remote: op.AsIs[none], Timeout: 10 * time.Minute,
			Run: ask[none, daemon.RefreshSeriesReply]("RefreshSeries"),
			Render: func(w io.Writer, _ *none, out *daemon.RefreshSeriesReply) error {
				fmt.Fprintf(w, "checked %d series, %d new episodes, %d missing dates filled from TVMaze, %d marked ended\n",
					out.Checked, out.NewEpisodes, out.FallbackDates, out.Ended)
				return nil
			},
		}),
		op.New(op.Def[daemon.TVDeleteArgs, daemon.TVDeleteReply]{
			Name:  "tv.delete",
			Short: "Delete the files of a series, a season or an episode",
			Long: `Deletes downloaded files. Without a season, that is the whole series. One
episode goes back to wanted; a season or series also stops being monitored.`,
			Class: op.Destroy, Timeout: 5 * time.Minute,
			Remote: op.AsIs[daemon.TVDeleteArgs],
			Run: func(ctx context.Context, in *daemon.TVDeleteArgs) (*daemon.TVDeleteReply, error) {
				if in.Episode >= 0 && in.Season < 0 {
					return nil, errors.New("--episode requires --season")
				}
				out := &daemon.TVDeleteReply{}
				return out, daemon.Call(ctx, "TVDelete", in, out)
			},
			Render: renderTVDelete,
		}),
		op.New(op.Def[daemon.RemoveSeriesArgs, daemon.RemoveSeriesReply]{
			Name:   "tv.remove",
			Short:  "Forget a series and all its episodes; the files stay",
			Class:  op.Destroy,
			NoPlan: "no file is touched, and add brings the series back",
			Remote: op.AsIs[daemon.RemoveSeriesArgs],
			Run:    ask[daemon.RemoveSeriesArgs, daemon.RemoveSeriesReply]("RemoveSeries"),
			Render: func(w io.Writer, _ *daemon.RemoveSeriesArgs, out *daemon.RemoveSeriesReply) error {
				fmt.Fprintf(w, "removed: %s (%d) [tmdb=%d] (and all episodes)\n", out.Title, out.Year, out.TmdbID)
				return nil
			},
		}),
	}
}

type seriesRow struct {
	database.Series
	Episodes, Wanted, Have int
}

type seriesList struct{ Series []seriesRow }

func listSeries(ctx context.Context, in *none) (*seriesList, error) {
	var reply daemon.SeriesListReply
	if err := daemon.Call(ctx, "ListSeries", in, &reply); err != nil {
		return nil, err
	}
	out := &seriesList{}
	for _, s := range reply.Series {
		n := reply.Counts[s.ID]
		out.Series = append(out.Series, seriesRow{s, n[0], n[1], n[2]})
	}
	return out, nil
}

type monitorArgs struct {
	Series daemon.MediaRef `arg:"series" doc:"TMDB ID or title"`
	Season int             `short:"s" default:"-1" min:"0" doc:"Monitor this season"`
	Off    bool            `doc:"With season: stop monitoring it"`
	Latest bool            `doc:"Monitor only the latest season"`
	All    bool            `doc:"Monitor all seasons"`
	None   bool            `doc:"Monitor no season"`
}

func monitor(ctx context.Context, in *monitorArgs) (*daemon.MonitorSeasonReply, error) {
	var modes []string
	for mode, on := range map[string]bool{"latest": in.Latest, "all": in.All, "none": in.None,
		"on": in.Season >= 0 && !in.Off, "off": in.Off} {
		if on {
			modes = append(modes, mode)
		}
	}
	args := &daemon.MonitorSeasonArgs{Series: in.Series, Season: in.Season}
	switch {
	case len(modes) > 1:
		return nil, errors.New("give only one of season, latest, all and none")
	case in.Off && in.Season < 0:
		return nil, errors.New("off needs a season")
	case len(modes) == 1:
		args.Mode = modes[0]
	}
	out := &daemon.MonitorSeasonReply{}
	return out, daemon.Call(ctx, "MonitorSeason", args, out)
}

func renderMonitor(w io.Writer, _ *monitorArgs, out *daemon.MonitorSeasonReply) error {
	fmt.Fprintf(w, "%s (%d)\n\n", out.Title, out.Year)
	err := table(w, "", "SEASON|MONITORED|WANTED|COMPLETED|TOTAL", rows(out.Seasons, func(s database.SeasonMonitorInfo) []any {
		label := check(s.Monitored == s.Total)
		if s.Monitored > 0 && s.Monitored < s.Total {
			label = fmt.Sprintf("[%d/%d]", s.Monitored, s.Total)
		}
		return []any{fmt.Sprintf("S%02d", s.Season), label, s.Wanted, s.Completed, s.Total}
	}))
	if out.Affected > 0 {
		fmt.Fprintf(w, "\n%d episodes updated\n", out.Affected)
	}
	return err
}

type profileArgs struct {
	Series  daemon.MediaRef `arg:"series" doc:"TMDB ID or title"`
	Profile string          `arg:"profile" optional:"true" doc:"The new profile, or default to remove the override; leave out to show them"`
	Season  int             `short:"s" default:"-1" min:"0" doc:"Only this season"`
	Episode int             `short:"e" default:"-1" min:"0" doc:"Only this episode (needs a season)"`
}

func profile(ctx context.Context, in *profileArgs) (*daemon.SeriesProfileReply, error) {
	if in.Profile == "" && (in.Season >= 0 || in.Episode >= 0) {
		return nil, errors.New(`--season and --episode need a profile to set (or "default")`)
	}
	args := &daemon.SeriesProfileArgs{Series: in.Series, Season: in.Season, Episode: in.Episode, Change: in.Profile != ""}
	if in.Profile != "default" {
		args.Profile = in.Profile
	}
	out := &daemon.SeriesProfileReply{}
	return out, daemon.Call(ctx, "SeriesProfile", args, out)
}

// renderProfiles shows the configured profile and what overrides it.
func renderProfiles(w io.Writer, def string, overrides []database.ProfileOverride) {
	fmt.Fprintf(w, "profile:     %s (config)\n", def)
	for _, o := range overrides {
		scope := "series"
		if o.Season != database.AnyNumber {
			scope = fmt.Sprintf("S%02d", o.Season)
		}
		if o.Episode != database.AnyNumber {
			scope += fmt.Sprintf("E%02d", o.Episode)
		}
		fmt.Fprintf(w, "  %-9s  %s\n", scope, o.Profile)
	}
}

func renderEpisodes(w io.Writer, _ *daemon.SeriesEpisodesArgs, out *daemon.SeriesEpisodesReply) error {
	if len(out.Episodes) == 0 {
		fmt.Fprintln(w, "no episodes")
		return nil
	}
	fmt.Fprintf(w, "%s (%d)\n\n", out.SeriesTitle, out.Year)
	return table(w, "", "S/E|TITLE|AIR DATE|MON|STATUS|QUALITY|FILE|LAST SEARCHED", rows(out.Episodes, func(ep database.Episode) []any {
		file := or(fileName(ep.FilePath.String), cut(ep.NzbName.String, 50))
		return []any{episodeTag(ep.Season, ep.Episode), ep.Title.String, or(ep.AirDate.String, "-"), check(ep.Monitored),
			ep.Status, ep.Quality.String, file, or(minute(ep.LastSearchedAt.String), "-")}
	}))
}

func renderTVDelete(w io.Writer, in *daemon.TVDeleteArgs, out *daemon.TVDeleteReply) error {
	return renderDeleted(w, out.Items, out.TotalBytes, in.Execute, in.Search, "no downloaded files found", "ACTION|EPISODE|SIZE|PATH",
		func(item daemon.DeleteItem, episode string) []any { return []any{item.SeriesTitle + " " + episode} })
}

// renderDeleted lists episode files that were or would be deleted.
func renderDeleted(w io.Writer, items []daemon.DeleteItem, total int64, execute, search bool, empty, header string,
	name func(item daemon.DeleteItem, episode string) []any) error {
	if len(items) == 0 {
		fmt.Fprintln(w, empty)
		return nil
	}
	if err := table(w, "", header, rows(items, func(item daemon.DeleteItem) []any {
		action := "delete"
		if item.Deleted {
			action = "deleted"
		}
		episode := strings.TrimSpace(episodeTag(item.Season, item.Episode) + " " + item.EpTitle)
		return append(append([]any{action}, name(item, episode)...), formatSize(item.SizeBytes), item.FilePath)
	})); err != nil {
		return err
	}
	if !execute {
		fmt.Fprintf(w, "\n%d files, %s total (dry-run: use --execute to delete)\n", len(items), formatSize(total))
		return nil
	}
	// A file that could not be removed is listed, but it is not deleted.
	deleted, freed := 0, int64(0)
	for _, item := range items {
		if item.Deleted {
			deleted++
			freed += item.SizeBytes
		}
	}
	fmt.Fprintf(w, "\n%d files deleted, %s reclaimed\n", deleted, formatSize(freed))
	if deleted < len(items) {
		fmt.Fprintf(w, "%d files could not be deleted\n", len(items)-deleted)
	}
	if search {
		fmt.Fprintln(w, "re-search triggered")
	}
	return nil
}

func renderSeriesInfo(w io.Writer, _ *daemon.SeriesInfoArgs, out *daemon.SeriesInfoReply) error {
	fmt.Fprintf(w, "tmdb:%d   %s (%d)\n", out.TmdbID, out.Title, out.Year)
	canSearch, tvdb := "yes", "-"
	if !out.CanSearch {
		canSearch = "no (missing TVDB ID)"
	}
	if out.TvdbID != 0 {
		tvdb = strconv.Itoa(out.TvdbID)
	}
	fmt.Fprintf(w, "tvdb:%s   can-search: %s\nstatus:      %s\n", tvdb, canSearch, out.Status)
	if out.AddedAt != "" {
		fmt.Fprintf(w, "added:       %s\n", day(out.AddedAt))
	}
	renderProfiles(w, out.DefaultProfile, out.ProfileOverrides)

	fmt.Fprintf(w, "\nepisodes: total=%d  wanted=%d  downloaded=%d", out.EpisodeTotal, out.EpisodeWanted, out.EpisodeHave)
	if out.EpisodeFailed > 0 {
		fmt.Fprintf(w, "  failed=%d", out.EpisodeFailed)
	}
	fmt.Fprintln(w)
	if len(out.Seasons) > 0 {
		fmt.Fprintln(w)
		if err := table(w, "", "SEASON|MON|TOTAL|WANTED|HAVE", rows(out.Seasons, func(s database.SeasonMonitorInfo) []any {
			return []any{fmt.Sprintf("S%02d", s.Season), check(s.Monitored > 0), s.Total, s.Wanted, s.Completed}
		})); err != nil {
			return err
		}
	}
	if len(out.ActiveDownloads) > 0 {
		failed := 0
		for _, d := range out.ActiveDownloads {
			if d.Status == "failed" {
				failed++
			}
		}
		status := "active"
		switch {
		case failed == len(out.ActiveDownloads):
			status = fmt.Sprintf("%d failed", failed)
		case failed > 0:
			status = fmt.Sprintf("%d active, %d failed", len(out.ActiveDownloads)-failed, failed)
		}
		fmt.Fprintf(w, "\nactive downloads: %s\n", status)
		if err := table(w, "", "ID|TITLE|STATUS|PROGRESS|ERROR", rows(out.ActiveDownloads, func(d database.QueueItem) []any {
			return []any{mediaTag(d.Category, d.TmdbID, d.Season, d.EpisodeNum, d.MediaID), d.Title, d.Status,
				fmt.Sprintf("%.0f%%", d.Progress), cut(d.ErrorMsg.String, 50)}
		})); err != nil {
			return err
		}
	}
	if len(out.History) > 0 {
		fmt.Fprintf(w, "\nhistory (last %d):\n", len(out.History))
		return table(w, "", "EVENT|SOURCE|TIME", rows(out.History, func(h database.History) []any {
			return []any{h.Event, h.Source.String, minute(h.CreatedAt.String)}
		}))
	}
	return nil
}
