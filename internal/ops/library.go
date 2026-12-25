package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/op"
)

const libraryTimeout = 10 * time.Minute

func library() []*op.Op {
	return []*op.Op{
		op.New(op.Def[verifyArgs, daemon.LibraryVerifyReply]{
			Name:  "library.verify",
			Short: "Compare the database with the files on disk; exits with 1 if they differ",
			Class: op.Change, Remote: op.AsIs[verifyArgs], Timeout: libraryTimeout,
			Run: func(ctx context.Context, in *verifyArgs) (*daemon.LibraryVerifyReply, error) {
				out := &daemon.LibraryVerifyReply{}
				return out, daemon.Call(ctx, "LibraryVerify", &daemon.LibraryVerifyArgs{Fix: in.Fix}, out)
			},
			Render: renderVerify,
		}),
		op.New(op.Def[cleanupArgs, daemon.LibraryCleanupReply]{
			Name:  "library.cleanup",
			Short: "Find files that are misnamed, untracked or missing, and fix them",
			Class: op.Destroy, Remote: op.AsIs[cleanupArgs], Timeout: libraryTimeout,
			Run: func(ctx context.Context, in *cleanupArgs) (*daemon.LibraryCleanupReply, error) {
				out := &daemon.LibraryCleanupReply{}
				return out, daemon.Call(ctx, "LibraryCleanup", &daemon.LibraryCleanupArgs{
					Rename: in.Rename, Delete: in.Delete, Execute: in.Execute, Confirm: in.Confirm}, out)
			},
			Render: renderCleanup,
		}),
		op.New(op.Def[daemon.LibraryPruneArgs, daemon.LibraryPruneReply]{
			Name:  "library.prune",
			Short: "Delete the files of episodes that are no longer monitored",
			Class: op.Destroy, Remote: op.AsIs[daemon.LibraryPruneArgs], Timeout: libraryTimeout,
			Run: func(ctx context.Context, in *daemon.LibraryPruneArgs) (*daemon.LibraryPruneReply, error) {
				if !in.Unmonitored {
					return nil, errors.New("--unmonitored flag is required")
				}
				out := &daemon.LibraryPruneReply{}
				return out, daemon.Call(ctx, "LibraryPrune", in, out)
			},
			Render: func(w io.Writer, in *daemon.LibraryPruneArgs, out *daemon.LibraryPruneReply) error {
				return renderDeleted(w, out.Items, out.TotalBytes, in.Execute, false,
					"no unmonitored downloaded files found", "ACTION|SERIES|EPISODE|SIZE|PATH",
					func(item daemon.DeleteItem, episode string) []any { return []any{item.SeriesTitle, episode} })
			},
		}),
		op.New(op.Def[daemon.PruneIncompleteArgs, daemon.PruneIncompleteReply]{
			Name:  "library.prune-incomplete",
			Short: "Remove leftover folders of downloads that ended",
			Class: op.Destroy, Remote: op.AsIs[daemon.PruneIncompleteArgs], Timeout: libraryTimeout,
			Run: ask[daemon.PruneIncompleteArgs, daemon.PruneIncompleteReply]("LibraryPruneIncomplete"), Render: renderPruneIncomplete,
		}),
		op.New(op.Def[daemon.LibraryImportArgs, daemon.LibraryImportReply]{
			Name:  "library.import",
			Short: "Import media files from a folder into the library",
			Class: op.Destroy, Remote: importFromDownloads, Timeout: libraryTimeout,
			Run: func(ctx context.Context, in *daemon.LibraryImportArgs) (*daemon.LibraryImportReply, error) {
				// The daemon runs in another folder.
				dir, err := filepath.Abs(in.Dir)
				if err != nil {
					return nil, err
				}
				in.Dir = dir
				out := &daemon.LibraryImportReply{}
				return out, daemon.Call(ctx, "LibraryImport", in, out)
			},
			Render: renderImport,
		}),
	}
}

// downloads is the only folder remote callers may import from or download to.
// It is set where the MCP server is started; without it they can do neither.
func downloads() (string, error) {
	dir := os.Getenv("UDL_MCP_DOWNLOADS")
	if !filepath.IsAbs(dir) {
		return "", errors.New("not available: UDL_MCP_DOWNLOADS is not set to a folder where the MCP server runs")
	}
	return filepath.Clean(dir), nil
}

func importFromDownloads(in *daemon.LibraryImportArgs) error {
	base, err := downloads()
	if err != nil {
		return err
	}
	// Links count as where they lead, so the folder must exist.
	if base, err = filepath.EvalSymlinks(base); err != nil {
		return err
	}
	dir := in.Dir
	if !filepath.IsAbs(dir) {
		return errors.New("dir must be a full path")
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return err
	}
	if dir != base && !strings.HasPrefix(dir, base+string(filepath.Separator)) {
		return fmt.Errorf("dir must be inside %s", base)
	}
	in.Dir = dir
	return nil
}

type verifyArgs struct {
	Fix bool `doc:"Claim untracked files that match something wanted or failed"`
	All bool `doc:"List every untracked file instead of a summary per folder"`
}

func renderVerify(w io.Writer, in *verifyArgs, out *daemon.LibraryVerifyReply) error {
	if out.Claimed > 0 {
		fmt.Fprintf(w, "claimed %d orphan(s)\n", out.Claimed)
	}
	if len(out.Findings) == 0 && out.Claimed == 0 {
		fmt.Fprintln(w, "library OK: no issues found")
		return nil
	}
	if err := renderFindings(w, out.Findings, in.All, false); err != nil {
		return err
	}
	fmt.Fprintf(w, "%d orphans, %d misnamed, %d missing\n", out.Orphans, out.Misnamed, out.Missing)
	if out.Orphans+out.Misnamed+out.Missing > 0 {
		return op.ErrFound
	}
	return nil
}

type cleanupArgs struct {
	Rename  bool `doc:"Fix the names of misnamed files"`
	Delete  bool `doc:"Delete files UDL does not track"`
	Execute bool `doc:"Do it, and set missing files back to wanted; without it nothing changes"`
	Confirm int  `min:"0" remote:"-" doc:"How many untracked files may be deleted, needed for more than 10"`
	All     bool `doc:"List every untracked file instead of a summary per folder"`
}

func renderCleanup(w io.Writer, in *cleanupArgs, out *daemon.LibraryCleanupReply) error {
	if err := renderFindings(w, out.Findings, in.All, in.Execute); err != nil {
		return err
	}
	fmt.Fprintf(w, "%d scanned, %d ok, %d orphans, %d misnamed, %d missing",
		out.Scanned, out.Scanned-out.Orphans-out.Misnamed, out.Orphans, out.Misnamed, out.Missing)
	if out.EmptyDirsRemoved > 0 {
		fmt.Fprintf(w, ", %d empty dirs removed", out.EmptyDirsRemoved)
	}
	fmt.Fprintln(w)
	return nil
}

// renderFindings lists what a library check found. A long list of orphans is
// shown per folder, unless all is set.
func renderFindings(w io.Writer, findings []daemon.CleanupFinding, all, execute bool) error {
	const manyOrphans = 20
	type group struct {
		name  string
		files int
		size  int64
	}
	groups := map[string]*group{}
	orphans := 0
	for _, f := range findings {
		if f.Finding != "orphan" {
			continue
		}
		orphans++
		key := f.MediaType + "/" + f.Folder
		if groups[key] == nil {
			groups[key] = &group{name: f.Folder}
		}
		groups[key].files++
		groups[key].size += f.Size
	}
	summarize := !all && orphans > manyOrphans

	var list [][]any
	for _, f := range findings {
		if f.Finding == "orphan" && summarize {
			continue
		}
		path := f.FilePath
		if f.Finding == "misnamed" && f.ExpectedPath != "" {
			path = fmt.Sprintf("%s\n\t\t\t→ %s", f.FilePath, f.ExpectedPath)
		}
		switch {
		case f.Renamed:
			path += " (renamed)"
		case f.Deleted:
			path += " (deleted)"
		case f.Finding == "missing" && execute:
			path += " (reset to wanted)"
		case f.Finding == "unlinked" && execute:
			path += " (recorded again)"
		}
		list = append(list, []any{f.Finding, f.MediaType, f.Title, path})
	}
	if len(list) > 0 {
		if err := table(w, "", "FINDING|TYPE|TITLE|PATH", list); err != nil {
			return err
		}
		fmt.Fprintln(w)
	}
	if !summarize {
		return nil
	}
	sorted := slices.SortedFunc(maps.Values(groups), func(a, b *group) int {
		return cmp.Or(cmp.Compare(b.files, a.files), cmp.Compare(a.name, b.name))
	})
	err := table(w, "", "FILES UDL DOES NOT TRACK|FILES|SIZE", rows(sorted, func(g *group) []any {
		return []any{g.name, g.files, formatSize(g.size)}
	}))
	fmt.Fprintln(w, "\n(--all lists every file)")
	return err
}

func renderPruneIncomplete(w io.Writer, in *daemon.PruneIncompleteArgs, out *daemon.PruneIncompleteReply) error {
	if len(out.Findings) == 0 {
		fmt.Fprintln(w, "no orphan incomplete directories found")
		return nil
	}
	mb := func(size int64) string { return fmt.Sprintf("%.1f MB", float64(size)/(1<<20)) }
	unknown := 0
	if err := table(w, "", "REASON|SIZE|DIR", rows(out.Findings, func(f daemon.PruneIncompleteFinding) []any {
		dir := f.Dir
		if f.Pruned {
			dir += " (removed)"
		}
		if f.Reason == "unknown" {
			unknown++
		}
		return []any{f.Reason, mb(f.Size), dir}
	})); err != nil {
		return err
	}
	mode := "dry-run: use --execute to remove"
	if in.Execute {
		mode = fmt.Sprintf("removed %d of %d dirs", out.PrunedDirs, out.TotalDirs)
	}
	fmt.Fprintf(w, "\n%d orphan dirs (%s) — %s\n", out.TotalDirs, mb(out.TotalSize), mode)
	// Folders the daemon did not make are never removed, so say so.
	if unknown > 0 {
		fmt.Fprintf(w, "%d dir(s) with an unrecognized name were left in place; remove them by hand if you are sure\n", unknown)
	}
	return nil
}

func renderImport(w io.Writer, in *daemon.LibraryImportArgs, out *daemon.LibraryImportReply) error {
	fmt.Fprintf(w, "scanned %d media files\n\n", out.Scanned)
	if len(out.Actions) > 0 {
		if err := table(w, "", "ACTION|TYPE|TITLE|QUALITY|PATH", rows(out.Actions, func(a daemon.ImportAction) []any {
			return []any{a.Action, a.MediaType, a.Title, a.Quality, or(a.DestPath, a.Reason)}
		})); err != nil {
			return err
		}
		fmt.Fprintln(w)
	}
	if len(out.Errors) > 0 {
		fmt.Fprintf(w, "errors:\n  %s\n\n", strings.Join(out.Errors, "\n  "))
	}
	fmt.Fprintf(w, "%d to import", out.Imported)
	if out.Upgraded > 0 {
		fmt.Fprintf(w, ", %d upgrades", out.Upgraded)
	}
	mode := "dry-run: use --execute to perform"
	if in.Execute {
		mode = "executed"
	}
	fmt.Fprintf(w, ", %d skipped, %d errors (%s)\n", out.Skipped, len(out.Errors), mode)
	return nil
}
