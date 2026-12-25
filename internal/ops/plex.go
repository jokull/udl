package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/op"
	"github.com/jokull/udl/internal/plex"
)

func plexOps() []*op.Op {
	return []*op.Op{
		op.New(op.Def[none, daemon.PlexServersReply]{
			Name:  "plex.servers",
			Short: "List friends' Plex servers",
			Class: op.Read, Remote: op.AsIs[none],
			Run: ask[none, daemon.PlexServersReply]("PlexServers"),
			Render: func(w io.Writer, _ *none, out *daemon.PlexServersReply) error {
				if !out.Enabled {
					fmt.Fprintln(w, "plex integration not configured (set plex.token in config or PLEX_TOKEN env var)")
					return nil
				}
				return table(w, "no shared servers found", "NAME|URI",
					rows(out.Servers, func(s daemon.PlexServerInfo) []any { return []any{s.Name, s.URI} }))
			},
		}),
		op.New(op.Def[daemon.PlexCheckArgs, daemon.PlexCheckReply]{
			Name:  "plex.check",
			Short: "Check which friends have a movie or series",
			Class: op.Read, Remote: op.AsIs[daemon.PlexCheckArgs], Timeout: 5 * time.Minute,
			Run: ask[daemon.PlexCheckArgs, daemon.PlexCheckReply]("PlexCheck"), Render: renderPlexCheck,
		}),
		op.New(op.Def[plexCleanupArgs, daemon.PlexCleanupReply]{
			Name:  "plex.cleanup",
			Short: "Report old unwatched media, from Plex watch history; deletes nothing",
			Class: op.Read, Remote: op.AsIs[plexCleanupArgs], Timeout: 10 * time.Minute,
			Run: plexCleanup, Render: renderPlexCleanup,
		}),
		op.New(op.Def[plexProbeArgs, daemon.PlexProbeReply]{
			Name:  "plex.probe",
			Short: "Measure each Plex friend's current speed and reliability",
			Long: "Reads a small range from a file each friend is known to have, through the\n" +
				"same transport downloads use. Reputation is otherwise learned only from\n" +
				"traffic, so a friend that is never chosen is never measured.",
			Class: op.Read,
			Run: func(ctx context.Context, in *plexProbeArgs) (*daemon.PlexProbeReply, error) {
				out := &daemon.PlexProbeReply{}
				return out, daemon.Call(ctx, "PlexProbe", &daemon.PlexProbeArgs{Server: in.Server, Bytes: int64(in.MB) << 20}, out)
			},
			Render: renderPlexProbe,
		}),
		op.New(op.Def[plexLibrariesArgs, plexLibraries]{
			Name:  "plex.libraries",
			Short: "Map all Plex libraries: type, download access, audio languages",
			Long: `Lists every library section on your own and friends' Plex servers with
its media type and whether this account can download from it (offline sync).

By default this makes one request to plex.tv plus one per reachable server.
Additive flags are each rate-limited to --rate requests/second:
  --counts  fetch per-section item counts (1 request per section)
  --audio   scan items for audio track languages (1 request per item scanned,
            capped by --items, so use it sparingly)`,
			Class: op.Read, Remote: op.AsIs[plexLibrariesArgs], Timeout: 5 * time.Minute,
			Run: mapPlexLibraries, Render: renderPlexLibraries,
		}),
	}
}

// plexClient connects with the token from the config or PLEX_TOKEN.
func plexClient() (*plex.Client, error) {
	token := os.Getenv("PLEX_TOKEN")
	if cfg, err := config.Load(); err == nil && cfg.Plex.Token != "" {
		token = cfg.Plex.Token
	}
	if token == "" {
		return nil, errors.New("plex token not configured (set plex.token in config or PLEX_TOKEN env var)")
	}
	return plex.New(token), nil
}

func renderPlexCheck(w io.Writer, in *daemon.PlexCheckArgs, out *daemon.PlexCheckReply) error {
	if len(out.Matches) == 0 {
		fmt.Fprintf(w, "%s %q (%d) not found on any friend's server (tmdb=%d)\n", out.MediaType, out.Title, out.Year, in.TmdbID)
		return nil
	}
	if out.MediaType != "tv" {
		return table(w, "", "SERVER|TITLE|YEAR|RESOLUTION|QUALITY", rows(out.Matches, func(m plex.MediaMatch) []any {
			return []any{m.ServerName, m.Title, m.Year, m.Resolution, m.Quality}
		}))
	}
	slices.SortFunc(out.Matches, func(a, b plex.MediaMatch) int {
		return cmp.Or(cmp.Compare(a.ServerName, b.ServerName), cmp.Compare(a.Season, b.Season), cmp.Compare(a.Episode, b.Episode))
	})
	return table(w, "", "SERVER|SERIES|S/E|RESOLUTION|QUALITY", rows(out.Matches, func(m plex.MediaMatch) []any {
		return []any{m.ServerName, m.Title, episodeTag(m.Season, m.Episode), m.Resolution, m.Quality}
	}))
}

type plexCleanupArgs struct {
	Days    int  `default:"90" min:"1" max:"3650" doc:"Only media added at least this many days ago"`
	Verbose bool `doc:"Also list what would be kept"`
}

func plexCleanup(ctx context.Context, in *plexCleanupArgs) (*daemon.PlexCleanupReply, error) {
	out := &daemon.PlexCleanupReply{}
	if err := daemon.Call(ctx, "PlexCleanup", &daemon.PlexCleanupArgs{Days: in.Days}, out); err != nil {
		return nil, err
	}
	if !in.Verbose {
		out.Items = slices.DeleteFunc(out.Items, func(i daemon.PlexCleanupItem) bool { return i.Action == "keep" })
	}
	slices.SortStableFunc(out.Items, func(a, b daemon.PlexCleanupItem) int {
		return cmp.Or(cmp.Compare(a.Title, b.Title), cmp.Compare(a.Season, b.Season))
	})
	return out, nil
}

func renderPlexCleanup(w io.Writer, _ *plexCleanupArgs, out *daemon.PlexCleanupReply) error {
	if out.TotalDelete+out.TotalKeep == 0 {
		fmt.Fprintln(w, "no downloaded media found in Plex library")
		return nil
	}
	if err := table(w, "", "ACTION|TYPE|TITLE|QUALITY|AGE|SIZE|WATCH COUNT|LAST WATCHED|WATCHED BY|HINTS",
		rows(out.Items, func(item daemon.PlexCleanupItem) []any {
			action, title, age, count, last := item.Action, item.Title, "-", "-", "-"
			if action == "keep" {
				action = fmt.Sprintf("keep (%s)", item.Reason)
			}
			if item.Year > 0 {
				title = fmt.Sprintf("%s (%d)", title, item.Year)
			}
			if item.MediaType == "episode" {
				title += " " + episodeTag(item.Season, item.Episode)
			}
			if item.AddedDays > 0 {
				age = fmt.Sprintf("%dd", item.AddedDays)
			}
			if item.WatchCount > 0 {
				count = strconv.Itoa(item.WatchCount)
			}
			if item.LastWatchedAt > 0 {
				last = "today"
				if days := int(time.Since(time.Unix(item.LastWatchedAt, 0)).Hours() / 24); days > 0 {
					last = fmt.Sprintf("%dd ago", days)
				}
			}
			return []any{action, item.MediaType, title, item.Quality, age, formatSize(item.SizeBytes), count, last,
				or(strings.Join(slices.Sorted(slices.Values(item.WatchedBy)), ", "), "-"), or(strings.Join(item.Hints, ", "), "-")}
		})); err != nil {
		return err
	}
	fmt.Fprintf(w, "\n%d delete candidates (%s reclaimable), %d kept — read-only report for AI handoff\n",
		out.TotalDelete, formatSize(out.TotalSize), out.TotalKeep)
	return nil
}

type plexProbeArgs struct {
	Server string `doc:"Probe only this friend"`
	MB     int    `min:"0" doc:"Sample size in MiB per friend (default 2)"`
}

func renderPlexProbe(w io.Writer, _ *plexProbeArgs, out *daemon.PlexProbeReply) error {
	if err := table(w, "", "SERVER|RESULT|SPEED|SAMPLE|RELIABILITY", rows(out.Results, func(r daemon.PlexProbeResult) []any {
		result, speed, reliability := "ok", "—", "no history"
		if !r.OK {
			result = "FAILED: " + r.Failed
		} else if r.MBps > 0 {
			speed = fmt.Sprintf("%.1f MB/s", r.MBps)
		}
		if r.Attempts > 0 {
			reliability = fmt.Sprintf("%d%% of %d", r.Success, r.Attempts)
		}
		return []any{r.Server, result, speed, r.Sample, reliability}
	})); err != nil {
		return err
	}
	fmt.Fprintln(w, "\nreadings are not recorded as attempts; ranking learns from real transfers")
	return nil
}

type plexLibrariesArgs struct {
	Server  string  `doc:"Only servers whose name contains this"`
	Counts  bool    `doc:"Count the items per section (1 request per section)"`
	Probe   bool    `remote:"-" doc:"Verify a real file fetch per section (ranged GET on the first item)"`
	Audio   bool    `remote:"-" doc:"Scan audio track languages per section (1 request per item)"`
	Shows   bool    `remote:"-" doc:"Include TV sections in the audio scan (walks episodes)"`
	Items   int     `remote:"-" default:"25" min:"1" doc:"Items or episodes scanned per section for --audio"`
	PerShow int     `remote:"-" default:"3" min:"1" doc:"Episodes examined per show for --audio"`
	Rate    float64 `remote:"-" default:"3" min:"0" doc:"Requests per second to Plex servers (0 = unlimited)"`
}

type plexSection struct {
	Title     string         `json:"title"`
	Key       string         `json:"key"`
	Type      string         `json:"type"`
	Download  bool           `json:"download"`
	Fetch     bool           `json:"fetch,omitempty"`
	Items     *int           `json:"items,omitempty"`
	Scanned   int            `json:"scanned,omitempty"`
	Languages map[string]int `json:"languages,omitempty"`
}

type plexLibrary struct {
	Server    string        `json:"server"`
	Owned     bool          `json:"owned"`
	Reachable bool          `json:"reachable"`
	Error     string        `json:"error,omitempty"`
	Sections  []plexSection `json:"sections,omitempty"`
}

type plexLibraries struct {
	Servers  []plexLibrary
	Warnings []string
}

func mapPlexLibraries(ctx context.Context, in *plexLibrariesArgs) (*plexLibraries, error) {
	client, err := plexClient()
	if err != nil {
		return nil, err
	}
	client.SetRateLimit(in.Rate)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()

	out := &plexLibraries{}
	warn := func(format string, args ...any) { out.Warnings = append(out.Warnings, fmt.Sprintf(format, args...)) }

	var servers []plex.Server
	if owned, err := client.DiscoverOwnedServer(); err != nil {
		warn("owned server: %v", err)
	} else {
		servers = append(servers, *owned)
	}
	friends, err := client.DiscoverServers()
	if err != nil {
		return nil, fmt.Errorf("discover friends' servers: %w", err)
	}
	for _, srv := range append(servers, friends...) {
		if !strings.Contains(strings.ToLower(srv.Name), strings.ToLower(in.Server)) {
			continue
		}
		entry := plexLibrary{Server: srv.Name, Owned: srv.Owned, Reachable: true}
		sections, err := client.LibrarySectionsAll(srv)
		if err != nil {
			entry.Reachable, entry.Error = false, err.Error()
		}
		for _, sec := range sections {
			row := plexSection{Title: sec.Title, Key: sec.Key, Type: sec.Type, Download: sec.Download}
			if in.Counts {
				if n, err := client.SectionTotalSize(srv, sec.Key); err == nil {
					row.Items = &n
				}
			}
			if in.Probe {
				if row.Fetch, err = client.ProbeDownload(ctx, srv, sec.Key); err != nil {
					warn("probe %s/%s: %v", srv.Name, sec.Title, err)
				}
			}
			if in.Audio && (sec.Type == "movie" || sec.Type == "show" && in.Shows) {
				stats, err := client.SectionLanguageStats(ctx, srv, sec, plex.ScanOptions{
					MaxItems: in.Items, MaxPerShow: in.PerShow, IncludeShows: in.Shows})
				if err != nil {
					warn("audio scan %s/%s: %v", srv.Name, sec.Title, err)
				} else {
					row.Languages, row.Scanned = stats.ByLanguage, stats.Scanned
				}
			}
			entry.Sections = append(entry.Sections, row)
		}
		out.Servers = append(out.Servers, entry)
	}
	return out, nil
}

func renderPlexLibraries(w io.Writer, in *plexLibrariesArgs, out *plexLibraries) error {
	header := "SERVER|OWNED|SECTION|TYPE|DOWNLOAD|FETCH|ITEMS|LANG"
	const fetch = 5 // the column shown only with --probe
	var list [][]any
	for _, server := range out.Servers {
		if !server.Reachable {
			list = append(list, []any{server.Server, "-", "-", "-", "-", "-", "-", "unreachable: " + server.Error})
			continue
		}
		for _, s := range server.Sections {
			items, languages := "-", []string{}
			if s.Items != nil {
				items = strconv.Itoa(*s.Items)
			} else if s.Scanned > 0 {
				items = fmt.Sprintf("scan:%d", s.Scanned)
			}
			for _, l := range slices.Sorted(maps.Keys(s.Languages)) {
				languages = append(languages, fmt.Sprintf("%s:%d", l, s.Languages[l]))
			}
			list = append(list, []any{server.Server, yes(server.Owned), s.Title, s.Type, yes(s.Download),
				yes(s.Fetch), items, or(strings.Join(languages, " "), "-")})
		}
	}
	if !in.Probe {
		header = strings.Replace(header, "|FETCH", "", 1)
		for i := range list {
			list[i] = slices.Delete(list[i], fetch, fetch+1)
		}
	}
	err := table(w, "", header, list)
	for _, warning := range out.Warnings {
		fmt.Fprintln(w, "warning:", warning)
	}
	return err
}
