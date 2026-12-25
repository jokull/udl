package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/op"
)

func queue() []*op.Op {
	return []*op.Op{
		op.New(op.Def[none, daemon.QueueReply]{
			Name:  "queue",
			Short: "Show the download queue",
			Class: op.Read, Remote: op.AsIs[none],
			Run: ask[none, daemon.QueueReply]("Queue"), Render: renderQueue,
		}),
		op.New(op.Def[daemon.StatusLogArgs, daemon.StatusLogReply]{
			Name:  "queue.log",
			Short: "Show how items changed status, and why",
			Class: op.Read, Remote: op.AsIs[daemon.StatusLogArgs],
			Run: ask[daemon.StatusLogArgs, daemon.StatusLogReply]("StatusLog"),
			Render: func(w io.Writer, _ *daemon.StatusLogArgs, out *daemon.StatusLogReply) error {
				return table(w, "no status changes recorded", "", rows(out.Entries, func(e database.Transition) []any {
					return []any{e.At, e.Title, e.From + " -> " + e.To, e.Reason}
				}))
			},
		}),
		op.New(op.Def[none, none]{
			Name:  "queue.pause",
			Short: "Pause all downloads",
			Class: op.Change, Remote: op.AsIs[none],
			Run: ask[none, none]("PauseAll"), Render: says[none, none]("downloads paused"),
		}),
		op.New(op.Def[none, none]{
			Name:  "queue.resume",
			Short: "Resume all downloads",
			Class: op.Change, Remote: op.AsIs[none],
			Run: ask[none, none]("ResumeAll"), Render: says[none, none]("downloads resumed"),
		}),
		op.New(op.Def[daemon.RetryDownloadArgs, daemon.RetryDownloadReply]{
			Name:  "queue.retry",
			Short: "Retry one failed download, or all of them",
			Class: op.Change, Remote: op.AsIs[daemon.RetryDownloadArgs], Timeout: 3 * time.Minute,
			Run: ask[daemon.RetryDownloadArgs, daemon.RetryDownloadReply]("RetryDownload"),
			Render: func(w io.Writer, _ *daemon.RetryDownloadArgs, out *daemon.RetryDownloadReply) error {
				if out.Count == 0 {
					fmt.Fprintln(w, "no failed downloads to retry")
				} else {
					fmt.Fprintf(w, "retried %d download(s)\n", out.Count)
				}
				return nil
			},
		}),
		op.New(op.Def[daemon.EvictQueueArgs, daemon.EvictQueueReply]{
			Name:  "queue.evict",
			Short: "Cancel one download and set the item back to wanted",
			Class: op.Change, Remote: op.AsIs[daemon.EvictQueueArgs],
			Run: ask[daemon.EvictQueueArgs, daemon.EvictQueueReply]("EvictQueue"),
			Render: func(w io.Writer, _ *daemon.EvictQueueArgs, out *daemon.EvictQueueReply) error {
				fmt.Fprintf(w, "evicted %q from queue\n", out.Title)
				return nil
			},
		}),
		op.New(op.Def[daemon.ClearQueueArgs, daemon.ClearQueueReply]{
			Name:   "queue.clear",
			Short:  "Cancel every download, or only those of unmonitored episodes",
			Class:  op.Destroy,
			NoPlan: "it has always acted at once, and queue retry brings the items back",
			Remote: op.AsIs[daemon.ClearQueueArgs],
			Run:    ask[daemon.ClearQueueArgs, daemon.ClearQueueReply]("ClearQueue"),
			Render: func(w io.Writer, in *daemon.ClearQueueArgs, out *daemon.ClearQueueReply) error {
				if in.Unmonitored {
					fmt.Fprintf(w, "cleared %d unmonitored downloads\n", out.Cleared)
				} else {
					fmt.Fprintf(w, "cleared %d downloads\n", out.Cleared)
				}
				return nil
			},
		}),
		op.New(op.Def[blocklistArgs, blocklist]{
			Name:  "blocklist",
			Short: "Show the releases that may not be downloaded again",
			Class: op.Read, Remote: op.AsIs[blocklistArgs],
			Run: listBlocked, Render: renderBlocklist,
		}),
		op.New(op.Def[daemon.BlocklistRemoveArgs, none]{
			Name:  "blocklist.remove",
			Short: "Remove blocklist entries by id, media, or reason",
			Long: "Removes one entry by id, or every matching entry by filter.\n\n" +
				"  udl blocklist remove 518\n" +
				"  udl blocklist remove --media movie:1419406\n" +
				"  udl blocklist remove --reason 'HTTP 403'",
			Class: op.Change, Remote: op.AsIs[daemon.BlocklistRemoveArgs],
			Run: func(ctx context.Context, in *daemon.BlocklistRemoveArgs) (*none, error) {
				if in.ID == 0 && in.Media == "" && in.Reason == "" {
					return nil, errors.New("give an id, or one of --media/--reason")
				}
				return &none{}, daemon.Call(ctx, "BlocklistRemove", in, &none{})
			},
			Render: func(w io.Writer, in *daemon.BlocklistRemoveArgs, _ *none) error {
				if in.ID != 0 {
					fmt.Fprintf(w, "removed blocklist entry %d\n", in.ID)
				} else {
					fmt.Fprintf(w, "removed blocklist entries matching media=%q reason=%q\n", in.Media, in.Reason)
				}
				return nil
			},
		}),
		op.New(op.Def[none, daemon.BlocklistClearReply]{
			Name:   "blocklist.clear",
			Short:  "Remove every blocklist entry",
			Class:  op.Destroy,
			NoPlan: "it has always acted at once; at worst a bad release is tried again",
			Remote: op.AsIs[none],
			Run:    ask[none, daemon.BlocklistClearReply]("BlocklistClear"),
			Render: func(w io.Writer, _ *none, out *daemon.BlocklistClearReply) error {
				fmt.Fprintf(w, "cleared %d blocklist entries\n", out.Cleared)
				return nil
			},
		}),
	}
}

// says prints a fixed line.
func says[In, Out any](line string) func(io.Writer, *In, *Out) error {
	return func(w io.Writer, _ *In, _ *Out) error {
		_, err := fmt.Fprintln(w, line)
		return err
	}
}

func renderQueue(w io.Writer, _ *none, out *daemon.QueueReply) error {
	return table(w, "queue empty", "ID|TITLE|STATUS|PROGRESS|SIZE|ERROR", rows(out.Items, func(d database.QueueItem) []any {
		return []any{mediaTag(d.Category, d.TmdbID, d.Season, d.EpisodeNum, d.MediaID), d.Title, d.Status,
			fmt.Sprintf("%.0f%%", min(d.Progress, 100)), formatSize(d.SizeBytes.Int64), cut(phase(d.Status, d.ErrorMsg.String), 60)}
	}))
}

type blocklistArgs struct {
	All bool `doc:"Include blocks whose cooldown has lapsed"`
}

type blocklist struct {
	Entries []database.BlocklistEntry
	Active  int
	Lapsed  int
}

func listBlocked(ctx context.Context, in *blocklistArgs) (*blocklist, error) {
	var reply daemon.BlocklistReply
	if err := daemon.Call(ctx, "Blocklist", &none{}, &reply); err != nil {
		return nil, err
	}
	out := &blocklist{}
	for _, e := range reply.Entries {
		if e.Active {
			out.Active++
		} else {
			out.Lapsed++
		}
		if e.Active || in.All {
			out.Entries = append(out.Entries, e)
		}
	}
	return out, nil
}

func renderBlocklist(w io.Writer, in *blocklistArgs, out *blocklist) error {
	if len(out.Entries) == 0 {
		if out.Lapsed == 0 {
			fmt.Fprintln(w, "blocklist empty")
		} else {
			fmt.Fprintf(w, "no active blocks (%d lapsed; use --all to see them)\n", out.Lapsed)
		}
		return nil
	}
	err := table(w, "", "ID|MEDIA|RELEASE|CLASS|UNTIL|REASON|TIME", rows(out.Entries, func(e database.BlocklistEntry) []any {
		until := "permanent"
		if e.ExpiresAt.Valid {
			until = shortTime(e.ExpiresAt)
			if !e.Active {
				until = "lapsed " + until
			}
		}
		return []any{e.ID, mediaTag(e.MediaType, e.TmdbID, e.Season, e.EpisodeNum, e.MediaID), e.ReleaseTitle,
			or(string(e.FailureClass), "—"), until, cut(e.Reason, 48), shortTime(e.CreatedAt)}
	}))
	fmt.Fprintf(w, "%d active block(s)", out.Active)
	if in.All && out.Lapsed > 0 {
		fmt.Fprintf(w, ", %d lapsed", out.Lapsed)
	}
	fmt.Fprintln(w)
	return err
}
