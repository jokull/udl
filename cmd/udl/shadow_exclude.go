package main

import (
	"fmt"
	"os"
	"slices"
	"strconv"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/shadow"
	"github.com/jokull/udl/internal/tmdb"
	"github.com/spf13/cobra"
)

var shadowExcludeCmd = &cobra.Command{
	Use:   "exclude [shadow] [tmdb-id]",
	Short: "Keep a title out of a shadow, whichever friend carries it",
	Long: `Excludes a title by TMDB ID, or every title containing some text with --title.
With neither, lists the shadow's exclusions.

The title leaves the mount within a minute (later if it is being played), and
rebuilds keep it out. Movies excluded from the 'movies' shadow are also refused
by 'udl movie add', Seerr requests and searches, so they are not downloaded
instead. Your own copy of a movie is not touched: use 'udl movie remove'.`,
	Example: "  udl shadow exclude movies\n" +
		"  udl shadow exclude movies 10437\n" +
		"  udl shadow exclude movies --title muppet",
	Args:         cobra.RangeArgs(1, 2),
	RunE:         runShadowExclude,
	SilenceUsage: true,
}

var shadowIncludeCmd = &cobra.Command{
	Use:          "include [shadow] [tmdb-id]",
	Short:        "Lift an exclusion made with 'udl shadow exclude'",
	Args:         cobra.RangeArgs(1, 2),
	RunE:         runShadowInclude,
	SilenceUsage: true,
}

func init() {
	shadowExcludeCmd.Flags().String("title", "", "Exclude every title containing this text")
	shadowIncludeCmd.Flags().String("title", "", "Lift the exclusion for this title text")
}

// excludeRule reads the rule named on the command line; ok is false when none was.
func excludeRule(cmd *cobra.Command, args []string) (rule shadow.Exclude, ok bool, err error) {
	title, _ := cmd.Flags().GetString("title")
	switch {
	case len(args) == 2 && cmd.Flags().Changed("title"):
		return rule, false, fmt.Errorf("give a TMDB ID or --title, not both")
	case cmd.Flags().Changed("title"):
		if len([]rune(title)) < 3 {
			return rule, false, fmt.Errorf("--title needs at least 3 characters")
		}
		return shadow.Exclude{TitleContains: title}, true, nil
	case len(args) == 2:
		id, err := strconv.Atoi(args[1])
		if err != nil || id <= 0 {
			return rule, false, fmt.Errorf("TMDB ID must be a number (to match by name, use --title %q)", args[1])
		}
		return shadow.Exclude{TMDB: id}, true, nil
	}
	return rule, false, nil
}

func loadShadow(name string) ([]shadow.Def, *shadow.Def, error) {
	defs, err := shadow.Load()
	if err != nil {
		return nil, nil, err
	}
	def := shadow.Get(defs, name)
	if def == nil {
		return nil, nil, fmt.Errorf("no shadow named %q (see 'udl shadow list')", name)
	}
	return defs, def, nil
}

// resolveExclude fills in the title and year of a TMDB rule.
func resolveExclude(rule *shadow.Exclude, mediaType string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	client, err := tmdb.New(cfg.TMDB.APIKey)
	if err != nil {
		return err
	}
	if mediaType == "show" {
		s, err := client.GetSeries(rule.TMDB)
		if err != nil {
			return err
		}
		rule.Title, rule.Year = s.Title, s.Year
		return nil
	}
	m, err := client.GetMovie(rule.TMDB)
	if err != nil {
		return err
	}
	rule.Title, rule.Year = m.Title, m.Year
	return nil
}

func runShadowExclude(cmd *cobra.Command, args []string) error {
	rule, ok, err := excludeRule(cmd, args)
	if err != nil {
		return err
	}
	defs, def, err := loadShadow(args[0])
	if err != nil {
		return err
	}
	if !ok {
		if len(def.Exclude) == 0 {
			fmt.Printf("nothing excluded from %q\n", def.Name)
		}
		for _, e := range def.Exclude {
			fmt.Println(e)
		}
		return nil
	}

	if slices.ContainsFunc(def.Exclude, rule.Same) {
		fmt.Printf("already excluded from %q: %s\n", def.Name, rule)
	} else {
		if rule.TMDB != 0 {
			if err := resolveExclude(&rule, def.Type); err != nil {
				return fmt.Errorf("look up tmdb %d: %w", rule.TMDB, err)
			}
		}
		def.Exclude = append(def.Exclude, rule)
		if err := shadow.Save(defs); err != nil {
			return err
		}
		fmt.Printf("excluded from %q: %s\n", def.Name, rule)
	}

	// Filter the manifest in place rather than wait for a rebuild.
	m, err := shadow.LoadManifest(def.Name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	removed := m.ApplyExcludes(def.Exclude)
	if len(removed) == 0 {
		fmt.Println("the shadow carries nothing that matches; future rebuilds will keep it out")
		return nil
	}
	if err := shadow.WriteManifest(m); err != nil {
		return err
	}
	for _, p := range removed {
		fmt.Printf("  - %s\n", p)
	}
	fmt.Println("a running shadow drops these within a minute; Plex follows on its next library scan")
	return nil
}

func runShadowInclude(cmd *cobra.Command, args []string) error {
	rule, ok, err := excludeRule(cmd, args)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("give a TMDB ID or --title")
	}
	defs, def, err := loadShadow(args[0])
	if err != nil {
		return err
	}
	before := len(def.Exclude)
	def.Exclude = slices.DeleteFunc(def.Exclude, rule.Same)
	if len(def.Exclude) == before {
		return fmt.Errorf("%s is not an exclusion of %q", rule, def.Name)
	}
	if err := shadow.Save(defs); err != nil {
		return err
	}
	fmt.Printf("no longer excluded from %q: %s\n", def.Name, rule)
	fmt.Printf("it returns on the next rebuild, or run 'udl shadow manifest %s' now\n", def.Name)
	return nil
}
