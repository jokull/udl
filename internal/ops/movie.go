package ops

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/op"
	"github.com/jokull/udl/internal/shadow"
)

func movies() []*op.Op {
	return []*op.Op{
		op.New(op.Def[daemon.TMDBSearchMovieArgs, daemon.TMDBSearchMovieReply]{
			Name:  "movie.search",
			Short: "Search TMDB for movies, to find the ID that add takes",
			Class: op.Read, Remote: op.AsIs[daemon.TMDBSearchMovieArgs],
			Run: ask[daemon.TMDBSearchMovieArgs, daemon.TMDBSearchMovieReply]("TMDBSearchMovie"),
			Render: func(w io.Writer, _ *daemon.TMDBSearchMovieArgs, out *daemon.TMDBSearchMovieReply) error {
				return renderFound(w, rows(out.Results, func(r daemon.TMDBMovieResult) []any { return []any{r.TmdbID, r.Title, r.Year} }))
			},
		}),
		op.New(op.Def[daemon.AddMovieArgs, daemon.AddMovieReply]{
			Name:  "movie.add",
			Short: "Add a movie and look for a release at once",
			Class: op.Change, Remote: op.AsIs[daemon.AddMovieArgs], Timeout: 5 * time.Minute,
			Run: ask[daemon.AddMovieArgs, daemon.AddMovieReply]("AddMovie"), Render: renderMovieAdd,
		}),
		op.New(op.Def[daemon.OwnMovieArgs, daemon.OwnMovieReply]{
			Name:  "movie.own",
			Short: "Download a movie that a shadow already provides",
			Long: `Explicitly download a movie that a shadow already provides. The default
for a monitored and shadow-covered movie is to NOT download it (status
"shadow" — available via the mount). This command opts into owning it
locally: status becomes "wanted" and the indexers are searched immediately.`,
			Class: op.Change, Remote: op.AsIs[daemon.OwnMovieArgs], Timeout: 5 * time.Minute,
			Run: ask[daemon.OwnMovieArgs, daemon.OwnMovieReply]("OwnMovie"), Render: renderMovieOwn,
		}),
		op.New(op.Def[none, daemon.MovieListReply]{
			Name:  "movie.list",
			Short: "List movies",
			Class: op.Read, Remote: op.AsIs[none],
			Run: ask[none, daemon.MovieListReply]("ListMovies"), Render: renderMovies,
		}),
		op.New(op.Def[daemon.MovieInfoArgs, movieInfo]{
			Name:  "movie.info",
			Short: "Show a movie's status, file, IDs, download, history and blocklist",
			Class: op.Read, Remote: op.AsIs[daemon.MovieInfoArgs],
			Run: func(ctx context.Context, in *daemon.MovieInfoArgs) (*movieInfo, error) {
				out := &movieInfo{}
				if err := daemon.Call(ctx, "MovieInfo", in, &out.MovieInfoReply); err != nil {
					return nil, err
				}
				out.Shadows, _ = shadow.Covered(out.TmdbID, out.ImdbID) // none are built
				return out, nil
			},
			Render: renderMovieInfo,
		}),
		op.New(op.Def[daemon.SearchMovieArgs, daemon.SearchMovieReply]{
			Name:  "movie.releases",
			Short: "Search the indexers and list a movie's releases, numbered for grab",
			Class: op.Read, Remote: op.AsIs[daemon.SearchMovieArgs], Timeout: 3 * time.Minute,
			Run: ask[daemon.SearchMovieArgs, daemon.SearchMovieReply]("SearchMovie"),
			Render: func(w io.Writer, _ *daemon.SearchMovieArgs, out *daemon.SearchMovieReply) error {
				return renderReleases(w, out.Results, out.ExistingQuality)
			},
		}),
		op.New(op.Def[daemon.GrabMovieReleaseArgs, daemon.GrabMovieReleaseReply]{
			Name:  "movie.grab",
			Short: "Download one of the releases that movie releases lists",
			Class: op.Change, Remote: op.AsIs[daemon.GrabMovieReleaseArgs], Timeout: 5 * time.Minute,
			Run: ask[daemon.GrabMovieReleaseArgs, daemon.GrabMovieReleaseReply]("GrabMovieRelease"),
			Render: func(w io.Writer, _ *daemon.GrabMovieReleaseArgs, out *daemon.GrabMovieReleaseReply) error {
				fmt.Fprintf(w, "grabbed: %s (%d)\n  release: %s\n  quality: %s\n", out.Title, out.Year, out.ReleaseName, out.Quality)
				return nil
			},
		}),
		op.New(op.Def[daemon.MovieDeleteArgs, daemon.MovieDeleteReply]{
			Name:  "movie.delete",
			Short: "Delete a movie's file and set it back to wanted",
			Class: op.Destroy, Remote: op.AsIs[daemon.MovieDeleteArgs], Timeout: 5 * time.Minute,
			Run: ask[daemon.MovieDeleteArgs, daemon.MovieDeleteReply]("MovieDelete"), Render: renderMovieDelete,
		}),
		op.New(op.Def[daemon.RemoveMovieArgs, daemon.RemoveMovieReply]{
			Name:   "movie.remove",
			Short:  "Forget a movie and delete its files, unless keep-files is set",
			Class:  op.Destroy,
			NoPlan: "it has always acted at once; adding a dry run changes what scripts get",
			Remote: op.AsIs[daemon.RemoveMovieArgs],
			Run:    ask[daemon.RemoveMovieArgs, daemon.RemoveMovieReply]("RemoveMovie"),
			Render: func(w io.Writer, _ *daemon.RemoveMovieArgs, out *daemon.RemoveMovieReply) error {
				fmt.Fprintf(w, "removed: %s (%d) [tmdb=%d]\n", out.Title, out.Year, out.TmdbID)
				return nil
			},
		}),
		op.New(op.Def[reconcileArgs, reconcileReply]{
			Name:  "movie.reconcile",
			Short: "Set downloaded movies to shadow or wanted, by what the movies shadow carries",
			Class: op.Change,
			Run:   reconcile, Render: renderReconcile,
		}),
	}
}

// renderFound lists the first TMDB results.
func renderFound(w io.Writer, found [][]any) error {
	return table(w, "no results found", "TMDB ID|TITLE|YEAR", found[:min(len(found), 20)])
}

func renderMovieAdd(w io.Writer, _ *daemon.AddMovieArgs, out *daemon.AddMovieReply) error {
	if out.AlreadyExists {
		fmt.Fprintf(w, "already exists: %s (%d) [tmdb=%d] — %s\n", out.Title, out.Year, out.TmdbID, out.Status)
		if out.Grabbed {
			fmt.Fprintln(w, "  -> re-searched and enqueued for download")
		}
	} else {
		fmt.Fprintf(w, "added: %s (%d) [tmdb=%d]\n", out.Title, out.Year, out.TmdbID)
		switch {
		case out.ShadowStatus:
			fmt.Fprintf(w, "  -> available via shadow (%s) — nothing to download; 'udl movie own %d' to download locally\n", out.ShadowNames, out.TmdbID)
		case out.Grabbed:
			fmt.Fprintln(w, "  -> release found and enqueued for download")
		default:
			fmt.Fprintln(w, "  -> no matching release found on indexers")
		}
	}
	if out.ShadowNames != "" && !out.ShadowStatus {
		fmt.Fprintf(w, "  note: also available via shadow (%s) — a different version (e.g. dubbed)\n", out.ShadowNames)
	}
	return nil
}

func renderMovieOwn(w io.Writer, _ *daemon.OwnMovieArgs, out *daemon.OwnMovieReply) error {
	title := fmt.Sprintf("%s (%d) [tmdb=%d]", out.Title, out.Year, out.TmdbID)
	switch {
	case out.Status == "downloaded":
		fmt.Fprintln(w, "already owned locally:", title)
	case out.Status != "wanted":
		fmt.Fprintf(w, "owning: %s (status %s)\n", title, out.Status)
	case out.Grabbed:
		fmt.Fprintf(w, "owning: %s\n  -> release found and enqueued for download\n", title)
	default:
		fmt.Fprintf(w, "owning: %s\n  -> no matching release found on indexers; will retry in the search cycle\n", title)
	}
	return nil
}

func renderMovies(w io.Writer, _ *none, out *daemon.MovieListReply) error {
	return table(w, "no movies", "TMDB ID|TITLE|YEAR|LANG|STATUS|QUALITY|ADDED|FILE",
		rows(out.Movies, func(m database.Movie) []any {
			return []any{m.TmdbID, m.Title, m.Year, m.OriginalLanguage.String, m.Status, m.Quality.String,
				day(m.AddedAt.String), fileName(m.FilePath.String)}
		}))
}

func fileName(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Base(path)
}

func renderMovieDelete(w io.Writer, in *daemon.MovieDeleteArgs, out *daemon.MovieDeleteReply) error {
	verb := "would delete"
	if in.Execute {
		verb = "deleted"
	}
	fmt.Fprintf(w, "%s: %s (%d)\n  file: %s (%s)\n", verb, out.Title, out.Year, out.FilePath, formatSize(out.SizeBytes))
	if !in.Execute {
		fmt.Fprintln(w, "  (dry-run: use --execute to delete)")
	} else if in.Search {
		fmt.Fprintln(w, "  re-search triggered")
	}
	return nil
}

type movieInfo struct {
	daemon.MovieInfoReply
	Shadows []shadow.Coverage
}

func renderMovieInfo(w io.Writer, _ *daemon.MovieInfoArgs, out *movieInfo) error {
	fmt.Fprintf(w, "tmdb:%d  %s (%d)\n", out.TmdbID, out.Title, out.Year)
	fmt.Fprintf(w, "status:      %s\n", out.Status)
	if len(out.Shadows) > 0 {
		fmt.Fprintf(w, "shadow:      available via %s\n", shadow.FormatCoverage(out.Shadows))
	}
	if out.Quality != "" {
		fmt.Fprintf(w, "quality:     %s\n", out.Quality)
	}
	if out.FilePath != "" {
		fmt.Fprintf(w, "file:        %s\n", filepath.Base(out.FilePath))
	}
	canSearch := "yes"
	if !out.CanSearch {
		canSearch = "no (missing IMDB ID)"
	}
	fmt.Fprintf(w, "imdb:        %s   can-search: %s\n", or(out.ImdbID, "-"), canSearch)
	if out.AddedAt != "" {
		fmt.Fprintf(w, "added:       %s\n", day(out.AddedAt))
	}
	if out.NzbName != "" {
		fmt.Fprintf(w, "\ndownload:\n  nzb:       %s\n", out.NzbName)
		if out.SizeBytes > 0 {
			fmt.Fprintf(w, "  size:      %s\n", formatSize(out.SizeBytes))
		}
		fmt.Fprintf(w, "  progress:  %.0f%%\n", out.Progress)
		if out.Source != "" {
			fmt.Fprintf(w, "  source:    %s\n", out.Source)
		}
		if out.Error != "" {
			fmt.Fprintf(w, "  error:     %s\n", phase(out.Status, out.Error))
		}
	}
	if len(out.History) > 0 {
		fmt.Fprintln(w, "\nhistory:")
		if err := table(w, "", "EVENT|QUALITY|SOURCE|TIME", rows(out.History, func(h database.History) []any {
			return []any{h.Event, h.Quality.String, h.Source.String, minute(h.CreatedAt.String)}
		})); err != nil {
			return err
		}
	}
	if len(out.Blocklist) > 0 {
		fmt.Fprintf(w, "\nblocklist: %d entries\n", len(out.Blocklist))
		return table(w, "", "RELEASE|REASON|TIME", rows(out.Blocklist, func(b database.BlocklistEntry) []any {
			return []any{cut(b.ReleaseTitle, 50), b.Reason, minute(b.CreatedAt.String)}
		}))
	}
	return nil
}

func renderReleases(w io.Writer, releases []daemon.ScoredRelease, existing string) error {
	if len(releases) == 0 {
		fmt.Fprintln(w, "no releases found")
		return nil
	}
	if existing != "" {
		fmt.Fprintf(w, "Current quality: %s\n\n", existing)
	}
	var list [][]any
	for i, r := range releases[:min(len(releases), 20)] {
		size := formatSize(r.Release.Size)
		if r.Release.Size == 0 {
			size = "0 MB"
		}
		status := ""
		if r.Rejected {
			status = r.RejectionReason
		}
		list = append(list, []any{i + 1, r.Release.Title, r.Quality, or(r.Parsed.Source, "-"), size,
			age(r.Release.PubDate), or(r.Parsed.Group, "-"), or(r.Indexer, "-"), r.Score, status})
	}
	return table(w, "", "#|TITLE|QUALITY|SOURCE|SIZE|AGE|GROUP|INDEXER|SCORE|STATUS", list)
}

// age turns an indexer's publication date into days.
func age(published string) string {
	for _, layout := range []string{time.RFC1123Z, time.RFC1123} {
		if t, err := time.Parse(layout, published); err == nil {
			return fmt.Sprintf("%dd", int(time.Since(t).Hours()/24))
		}
	}
	return "-"
}

type reconcileArgs struct {
	Execute bool `doc:"Change the statuses; without it nothing changes"`
}

type reconcileChange struct {
	Title string
	Year  int
	To    string
}

type reconcileReply struct {
	Tracked, Wanted int
	Changes         []reconcileChange
}

func reconcile(_ context.Context, in *reconcileArgs) (*reconcileReply, error) {
	dir, err := config.DataDir()
	if err != nil {
		return nil, err
	}
	db, err := database.Open(filepath.Join(dir, "udl.db"))
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	list, err := db.ListMovies()
	if err != nil {
		return nil, err
	}
	manifest, err := shadow.LoadManifest("movies")
	if err != nil {
		return nil, fmt.Errorf("movies shadow manifest not built — run 'udl shadow manifest movies' first: %w", err)
	}
	carried := map[string]bool{}
	for _, item := range manifest.Items {
		carried[item.GUID] = true
	}

	out := &reconcileReply{Tracked: len(list)}
	for _, m := range list {
		if m.Status == "wanted" {
			out.Wanted++
		}
		if m.Status != "downloaded" {
			continue
		}
		to := "wanted"
		if carried["tmdb://"+strconv.Itoa(m.TmdbID)] || m.ImdbID.Valid && carried["imdb://"+m.ImdbID.String] {
			to = "shadow"
		}
		if in.Execute {
			if err := db.UpdateMovieStatus(m.ID, to, m.Quality.String, ""); err != nil {
				return nil, fmt.Errorf("%s: %w", m.Title, err)
			}
		}
		out.Changes = append(out.Changes, reconcileChange{m.Title, m.Year, to})
	}
	return out, nil
}

func renderReconcile(w io.Writer, in *reconcileArgs, out *reconcileReply) error {
	var toShadow int
	var sample strings.Builder
	for i, c := range out.Changes {
		if c.To == "shadow" {
			toShadow++
		}
		if i < 15 {
			fmt.Fprintf(&sample, "  %s (%d) -> %s\n", c.Title, c.Year, c.To)
		}
	}
	fmt.Fprintf(w, "movies: %d tracked (%d wanted, %d downloaded)\n", out.Tracked, out.Wanted, len(out.Changes))
	fmt.Fprintf(w, "shadow covers: %d downloaded -> shadow (available via mount)\n", toShadow)
	fmt.Fprintf(w, "not covered:   %d downloaded -> wanted (re-download via usenet)\n", len(out.Changes)-toShadow)
	if sample.Len() > 0 {
		fmt.Fprintf(w, "sample:\n%s", sample.String())
	}
	if in.Execute {
		fmt.Fprintf(w, "applied: %d movies updated\n", len(out.Changes))
	} else {
		fmt.Fprintln(w, "dry-run — use --execute to apply")
	}
	return nil
}
