package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/quality"
	"github.com/spf13/cobra"
)

var tvProfileCmd = &cobra.Command{
	Use:   "profile [tmdb-id-or-title] [profile]",
	Short: "Show or override the quality profile of a series, season or episode",
	Long: `Overrides the configured quality profile for a series, or for one season or
episode of it. The most specific override wins: episode, season, series, config.
"default" removes the override at that level. With no profile, lists them.

Profiles: ` + strings.Join(quality.ProfileNames(), ", ") + `. "4k" settles for 1080p if that is
what turns up first; "4k-only" waits for 4K.

Downloaded episodes are kept. Use 'udl tv delete' to fetch one again.`,
	Example: "  udl tv profile \"Harry Potter\"\n" +
		"  udl tv profile \"Harry Potter\" 4k-only\n" +
		"  udl tv profile \"Harry Potter\" 1080p -s 2\n" +
		"  udl tv profile \"Harry Potter\" default -s 2",
	Args:         cobra.RangeArgs(1, 2),
	RunE:         runTVProfile,
	SilenceUsage: true,
}

func init() {
	tvProfileCmd.Flags().IntP("season", "s", database.AnyNumber, "Only this season")
	tvProfileCmd.Flags().IntP("episode", "e", database.AnyNumber, "Only this episode (needs --season)")
	tvCmd.AddCommand(tvProfileCmd)
}

func runTVProfile(cmd *cobra.Command, args []string) error {
	rpcArgs := &daemon.SeriesProfileArgs{}
	rpcArgs.Season, _ = cmd.Flags().GetInt("season")
	rpcArgs.Episode, _ = cmd.Flags().GetInt("episode")
	if len(args) == 2 {
		rpcArgs.Change = true
		if args[1] != "default" {
			rpcArgs.Profile = args[1]
		}
	} else if cmd.Flags().Changed("season") || cmd.Flags().Changed("episode") {
		return fmt.Errorf("--season and --episode need a profile to set (or \"default\")")
	}
	if id, err := strconv.Atoi(args[0]); err == nil {
		rpcArgs.TmdbID = id
	} else {
		rpcArgs.Title = args[0]
	}

	client, err := daemon.Dial()
	if err != nil {
		return fmt.Errorf("cannot connect to daemon: %w", err)
	}
	defer client.Close()
	var reply daemon.SeriesProfileReply
	if err := client.Call("Service.SeriesProfile", rpcArgs, &reply); err != nil {
		return err
	}
	fmt.Printf("%s (%d)\n", reply.Title, reply.Year)
	printProfiles(reply.Default, reply.Overrides)
	return nil
}

// printProfiles shows the configured profile and what overrides it.
func printProfiles(def string, overrides []database.ProfileOverride) {
	fmt.Printf("profile:     %s (config)\n", def)
	for _, o := range overrides {
		scope := "series"
		if o.Season != database.AnyNumber {
			scope = fmt.Sprintf("S%02d", o.Season)
		}
		if o.Episode != database.AnyNumber {
			scope += fmt.Sprintf("E%02d", o.Episode)
		}
		fmt.Printf("  %-9s  %s\n", scope, o.Profile)
	}
}
