package ops

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/op"
)

func nzbs() []*op.Op {
	return []*op.Op{
		op.New(op.Def[daemon.NZBSearchArgs, daemon.NZBSearchReply]{
			Name:  "nzb.search",
			Short: "Search the indexers for anything, with links that nzb grab takes",
			Class: op.Read, Remote: op.AsIs[daemon.NZBSearchArgs], Timeout: 3 * time.Minute,
			Run: ask[daemon.NZBSearchArgs, daemon.NZBSearchReply]("NZBSearch"), Render: renderNZBs,
		}),
		op.New(op.Def[daemon.NZBGrabArgs, daemon.NZBGrabReply]{
			Name:  "nzb.grab",
			Short: "Download an NZB to a folder, outside the library",
			Long:  "Fetches the NZB, downloads via NNTP, post-processes (PAR2/RAR), and puts files in the output directory.",
			Class: op.Change, Timeout: time.Hour,
			Remote: func(in *daemon.NZBGrabArgs) error {
				base, err := downloads()
				in.OutputDir = filepath.Join(base, "nzb-manual")
				return err
			},
			Run: func(ctx context.Context, in *daemon.NZBGrabArgs) (*daemon.NZBGrabReply, error) {
				dir, err := filepath.Abs(in.OutputDir)
				if err != nil {
					return nil, err
				}
				in.OutputDir = dir
				out := &daemon.NZBGrabReply{}
				return out, daemon.Call(ctx, "NZBGrab", in, out)
			},
			Render: func(w io.Writer, in *daemon.NZBGrabArgs, out *daemon.NZBGrabReply) error {
				fmt.Fprintf(w, "done — %d file(s) in %s:\n", len(out.Files), in.OutputDir)
				for _, f := range out.Files {
					fmt.Fprintf(w, "  %s\n", f)
				}
				return nil
			},
		}),
	}
}

func renderNZBs(w io.Writer, _ *daemon.NZBSearchArgs, out *daemon.NZBSearchReply) error {
	if len(out.Results) == 0 {
		fmt.Fprintln(w, "no results found")
		return nil
	}
	var list [][]any
	for i, r := range out.Results {
		title := r.Title
		if len(title) > 80 {
			title = title[:77] + "..."
		}
		list = append(list, []any{i + 1, title, formatSize(r.Size), r.Indexer})
	}
	if err := table(w, "", "#|TITLE|SIZE|INDEXER", list); err != nil {
		return err
	}
	fmt.Fprint(w, "\nTo download, copy the NZB URL and run:\n  udl nzb grab <nzb-url> -o /path/to/output/\n\n")
	for i, r := range out.Results {
		fmt.Fprintf(w, "  [%d] %s\n", i+1, r.Link)
	}
	return nil
}
