package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/op"
	"github.com/jokull/udl/internal/plex"
	"github.com/jokull/udl/internal/shadow"
	"github.com/jokull/udl/internal/tmdb"
)

// The shadow operations work on files and need no daemon. Those that mount
// (mount, unmount, enable, disable) need sudo and a terminal, so they are
// plain commands in cmd/udl.
func shadows() []*op.Op {
	return []*op.Op{
		op.New(op.Def[shadowCreateArgs, none]{
			Name:  "shadow.create",
			Short: "Create a shadow library definition",
			Class: op.Change,
			Run:   shadowCreate,
			Render: func(w io.Writer, in *shadowCreateArgs, _ *none) error {
				fmt.Fprintf(w, "created shadow %q (%s) at %s — add libraries with 'udl shadow add %s <server> <section>'\n",
					in.Name, in.Type, in.Mount, in.Name)
				return nil
			},
		}),
		op.New(op.Def[shadowAddArgs, shadowAdded]{
			Name:  "shadow.add",
			Short: "Add a friend's library section to a shadow",
			Class: op.Change,
			Run:   shadowAdd,
			Render: func(w io.Writer, in *shadowAddArgs, out *shadowAdded) error {
				fmt.Fprintf(w, "added %s:%s to shadow %q (%d sources)\n", in.Server, in.Section, in.Shadow, out.Sources)
				return nil
			},
		}),
		op.New(op.Def[none, shadowList]{
			Name:  "shadow.list",
			Short: "List shadow libraries",
			Class: op.Read, Remote: op.AsIs[none],
			Run: func(context.Context, *none) (*shadowList, error) {
				defs, err := shadow.Load()
				return &shadowList{defs}, err
			},
			Render: func(w io.Writer, _ *none, out *shadowList) error {
				return table(w, "no shadow libraries configured (use 'udl shadow create')", "NAME|TYPE|MOUNT|SOURCES",
					rows(out.Shadows, func(d shadow.Def) []any {
						var sources []string
						for _, s := range d.Sources {
							sources = append(sources, s.Server+":"+s.Section)
						}
						return []any{d.Name, d.Type, d.Mount, strings.Join(sources, ", ")}
					}))
			},
		}),
		op.New(op.Def[shadowCoveredArgs, shadowCovered]{
			Name:  "shadow.covered",
			Short: "Show which shadows already provide a movie",
			Long: `Reports whether the built shadow manifests carry the movie (matched by
tmdb:// then imdb:// GUID). A covered movie is available via the mount
without a download; 'udl movie own' still downloads it locally if you
want to own it.`,
			Class: op.Read, Remote: op.AsIs[shadowCoveredArgs],
			Run: func(_ context.Context, in *shadowCoveredArgs) (*shadowCovered, error) {
				found, err := shadow.Covered(int(in.TmdbID), "")
				if err != nil {
					return nil, fmt.Errorf("load shadow manifests: %w", err)
				}
				return &shadowCovered{found}, nil
			},
			Render: func(w io.Writer, in *shadowCoveredArgs, out *shadowCovered) error {
				if len(out.Shadows) == 0 {
					fmt.Fprintf(w, "tmdb %d: not covered by any shadow\n", in.TmdbID)
				}
				for _, c := range out.Shadows {
					fmt.Fprintf(w, "%s: %s (%s)\n", c.Shadow, c.Title, c.GUID)
				}
				return nil
			},
		}),
		op.New(op.Def[shadowArgs, shadowSources]{
			Name:  "shadow.sources",
			Short: "Show friend servers and their sections available to add",
			Class: op.Read, Remote: op.AsIs[shadowArgs], Timeout: 5 * time.Minute,
			Run: func(ctx context.Context, in *shadowArgs) (*shadowSources, error) {
				_, def, err := loadShadow(in.Shadow)
				if err != nil {
					return nil, err
				}
				client, err := plexClient()
				if err != nil {
					return nil, err
				}
				servers, err := shadow.AvailableSections(ctx, client, def)
				return &shadowSources{def.Type, servers}, err
			},
			Render: renderShadowSources,
		}),
		op.New(op.Def[shadowManifestArgs, shadowManifest]{
			Name:  "shadow.manifest",
			Short: "Rebuild what a shadow carries from its sources",
			Long: `Scans every added source, dedupes candidates across sources, ranks by
resolution preference, and writes ~/.config/udl/shadow/<name>.json.`,
			Class: op.Change, Remote: op.AsIs[shadowManifestArgs], Timeout: 10 * time.Minute,
			Run: buildManifest, Render: renderManifest,
		}),
		op.New(op.Def[shadowExcludeArgs, shadowExcluded]{
			Name:  "shadow.exclude",
			Short: "Keep a title out of a shadow, whichever friend carries it",
			Long: `Excludes a title by TMDB ID, or every title containing some text with --title.
With neither, lists the shadow's exclusions.

The title leaves the mount within a minute (later if it is being played), and
rebuilds keep it out. Movies excluded from the 'movies' shadow are also refused
by 'udl movie add', Seerr requests and searches, so they are not downloaded
instead. Your own copy of a movie is not touched: use 'udl movie remove'.

Examples:
  udl shadow exclude movies
  udl shadow exclude movies 10437
  udl shadow exclude movies --title muppet`,
			Class: op.Change,
			Run:   exclude, Render: renderExcluded,
		}),
		op.New(op.Def[shadowExcludeArgs, shadowExcluded]{
			Name:  "shadow.include",
			Short: "Lift an exclusion made with 'udl shadow exclude'",
			Class: op.Change,
			Run:   include,
			Render: func(w io.Writer, in *shadowExcludeArgs, out *shadowExcluded) error {
				fmt.Fprintf(w, "no longer excluded from %q: %s\n", in.Shadow, out.Rule)
				fmt.Fprintf(w, "it returns on the next rebuild, or run 'udl shadow manifest %s' now\n", in.Shadow)
				return nil
			},
		}),
	}
}

type shadowArgs struct {
	Shadow string `arg:"shadow" doc:"Name of the shadow"`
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

type shadowCreateArgs struct {
	Name   string   `arg:"name" doc:"Name of the shadow"`
	Type   string   `doc:"media type: movie or show"`
	Mount  string   `doc:"local path the Plex library points at"`
	Prefer []string `doc:"resolution preference, highest first (e.g. 4k,1080,720)"`
}

func shadowCreate(_ context.Context, in *shadowCreateArgs) (*none, error) {
	if in.Type != "movie" && in.Type != "show" {
		return nil, errors.New("--type must be 'movie' or 'show'")
	}
	if in.Mount == "" {
		return nil, errors.New("--mount is required (the local path your Plex library points at)")
	}
	defs, err := shadow.Load()
	if err != nil {
		return nil, err
	}
	if shadow.Get(defs, in.Name) != nil {
		return nil, fmt.Errorf("shadow %q already exists", in.Name)
	}
	return &none{}, shadow.Save(append(defs, shadow.Def{Name: in.Name, Type: in.Type, Mount: in.Mount, Prefer: in.Prefer}))
}

type shadowAddArgs struct {
	Shadow  string `arg:"shadow" doc:"Name of the shadow"`
	Server  string `arg:"server" doc:"The friend's server"`
	Section string `arg:"section" doc:"Library section on it"`
}

type shadowAdded struct{ Sources int }

func shadowAdd(_ context.Context, in *shadowAddArgs) (*shadowAdded, error) {
	defs, def, err := loadShadow(in.Shadow)
	if err != nil {
		return nil, err
	}
	for _, s := range def.Sources {
		if s.Server == in.Server && strings.EqualFold(s.Section, in.Section) {
			return nil, fmt.Errorf("%s:%s already added to %q", in.Server, in.Section, in.Shadow)
		}
	}
	def.Sources = append(def.Sources, shadow.Source{Server: in.Server, Section: in.Section})
	return &shadowAdded{len(def.Sources)}, shadow.Save(defs)
}

type shadowList struct{ Shadows []shadow.Def }

type shadowCoveredArgs struct {
	TmdbID daemon.TMDBID `arg:"tmdb-id" doc:"TMDB ID of the movie"`
}

type shadowCovered struct{ Shadows []shadow.Coverage }

type shadowSources struct {
	Type    string
	Servers []shadow.AvailableSection
}

func renderShadowSources(w io.Writer, _ *shadowArgs, out *shadowSources) error {
	return table(w, "", "SERVER|REACHABLE|SECTIONS (this shadow type: "+out.Type+")",
		rows(out.Servers, func(a shadow.AvailableSection) []any {
			reachable := "yes"
			if !a.Reachable {
				reachable = "no (" + a.Error + ")"
			}
			var sections []string
			for _, name := range a.Sections {
				if slices.ContainsFunc(a.Added, func(added string) bool { return strings.EqualFold(name, added) }) {
					name += " [added]"
				}
				sections = append(sections, name)
			}
			return []any{a.Server, reachable, strings.Join(sections, ", ")}
		}))
}

type shadowManifestArgs struct {
	Shadow string `arg:"shadow" doc:"Name of the shadow"`
	Force  bool   `remote:"-" doc:"Write the manifest even if it lost more than 30% of its items"`
	DryRun bool   `doc:"Build it and compare with the current one, but write nothing"`
}

// shadowManifest leaves the items out: there are thousands, and their links
// carry friends' tokens. They are in the file at Path.
type shadowManifest struct {
	Name, Type, Mount string
	Sources           []shadow.SourceStatus
	Stats             shadow.Stats
	Changes           shadow.RebuildReport
	Refused           bool // a real run would refuse, having lost too much
	Path              string
}

func buildManifest(ctx context.Context, in *shadowManifestArgs) (*shadowManifest, error) {
	_, def, err := loadShadow(in.Shadow)
	if err != nil {
		return nil, err
	}
	if len(def.Sources) == 0 {
		return nil, fmt.Errorf("shadow %q has no sources — add some with 'udl shadow add %s <server> <section>'", def.Name, def.Name)
	}
	client, err := plexClient()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	out := &shadowManifest{}
	m, err := rebuild(ctx, client, def, in, out)
	if err != nil {
		return nil, err
	}
	out.Name, out.Type, out.Mount, out.Sources, out.Stats = m.Name, m.Type, m.Mount, m.Sources, m.Stats
	out.Path, err = shadow.ManifestPath(def.Name)
	return out, err
}

func rebuild(ctx context.Context, client *plex.Client, def *shadow.Def, in *shadowManifestArgs, out *shadowManifest) (m *shadow.Manifest, err error) {
	if !in.DryRun {
		m, out.Changes, err = shadow.Rebuild(ctx, client, def, in.Force)
		return m, err
	}
	if m, err = shadow.Build(ctx, client, def); err != nil {
		return nil, err
	}
	previous, _ := shadow.LoadManifest(def.Name)
	shadow.CheckSizes(ctx, previous, m)
	out.Changes = shadow.Merge(previous, m)
	out.Refused = shadow.Shrank(out.Changes)
	return m, nil
}

func renderManifest(w io.Writer, in *shadowManifestArgs, out *shadowManifest) error {
	c := out.Changes
	if in.DryRun {
		if out.Refused {
			fmt.Fprintf(w, "would REFUSE: %d → %d items\n", c.Previous, c.Items)
		}
		for _, group := range []struct {
			mark  string
			paths []string
		}{{"+", c.Added}, {"-", c.Removed}, {"~", c.Changed}} {
			for _, path := range group.paths {
				fmt.Fprintf(w, "  %s %s\n", group.mark, path)
			}
		}
	}
	fmt.Fprintf(w, "shadow %s (%s) mount=%s\n", out.Name, out.Type, out.Mount)
	if err := table(w, "", "SERVER|SECTION|STATUS|ITEMS", rows(out.Sources, func(s shadow.SourceStatus) []any {
		status := "ok"
		if !s.OK {
			status = "ERR: " + s.Error
		}
		return []any{s.Server, s.Section, status, s.Items}
	})); err != nil {
		return err
	}
	fmt.Fprintf(w, "candidates %d, kept %d, dupes dropped %d, failed %d, total %s\n",
		out.Stats.Candidates, out.Stats.Kept, out.Stats.Dupes, out.Stats.Failed, formatSize(out.Stats.TotalSize))
	fmt.Fprintf(w, "changes: +%d added, -%d removed, ~%d changed, %d carried over from unreachable sources\n",
		len(c.Added), len(c.Removed), len(c.Changed), c.Carried)
	note := "unchanged"
	if in.DryRun {
		note = "dry run, not written"
	} else if c.Written {
		note = "a running shadow reloads it within a minute"
	}
	fmt.Fprintf(w, "manifest: %s (%s)\n", out.Path, note)
	return nil
}

type shadowExcludeArgs struct {
	Shadow string        `arg:"shadow" doc:"Name of the shadow"`
	TmdbID daemon.TMDBID `arg:"tmdb-id" optional:"true" doc:"TMDB ID of the title"`
	Title  string        `doc:"Every title containing this text, instead of a TMDB ID"`
}

type shadowExcluded struct {
	Rule    string   `json:"rule,omitempty"` // the rule given, if any
	Rules   []string // all rules in force
	Known   bool     // it was excluded already
	Removed []string // what left the shadow
	Unbuilt bool     // there is no manifest yet
}

// rule reads the title named by the input; ok is false when none was.
func (in *shadowExcludeArgs) rule() (rule shadow.Exclude, ok bool, err error) {
	switch {
	case in.TmdbID != 0 && in.Title != "":
		return rule, false, errors.New("give a TMDB ID or --title, not both")
	case in.Title != "" && len([]rune(in.Title)) < 3:
		return rule, false, errors.New("--title needs at least 3 characters")
	}
	return shadow.Exclude{TMDB: int(in.TmdbID), TitleContains: in.Title}, in.TmdbID != 0 || in.Title != "", nil
}

func exclude(_ context.Context, in *shadowExcludeArgs) (*shadowExcluded, error) {
	rule, ok, err := in.rule()
	if err != nil {
		return nil, err
	}
	defs, def, err := loadShadow(in.Shadow)
	if err != nil {
		return nil, err
	}
	out := &shadowExcluded{}
	defer func() {
		for _, e := range def.Exclude {
			out.Rules = append(out.Rules, e.String())
		}
	}()
	if !ok {
		return out, nil
	}
	if out.Known = slices.ContainsFunc(def.Exclude, rule.Same); !out.Known {
		if rule.TMDB != 0 {
			if err := resolveExclude(&rule, def.Type); err != nil {
				return nil, fmt.Errorf("look up tmdb %d: %w", rule.TMDB, err)
			}
		}
		def.Exclude = append(def.Exclude, rule)
		if err := shadow.Save(defs); err != nil {
			return nil, err
		}
	}
	out.Rule = rule.String()

	// Filter the manifest in place rather than wait for a rebuild.
	m, err := shadow.LoadManifest(def.Name)
	if os.IsNotExist(err) {
		out.Unbuilt = true
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if out.Removed = m.ApplyExcludes(def.Exclude); len(out.Removed) == 0 {
		return out, nil
	}
	return out, shadow.WriteManifest(m)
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

func renderExcluded(w io.Writer, in *shadowExcludeArgs, out *shadowExcluded) error {
	switch {
	case out.Rule == "" && len(out.Rules) == 0:
		fmt.Fprintf(w, "nothing excluded from %q\n", in.Shadow)
		return nil
	case out.Rule == "":
		fmt.Fprintln(w, strings.Join(out.Rules, "\n"))
		return nil
	case out.Known:
		fmt.Fprintf(w, "already excluded from %q: %s\n", in.Shadow, out.Rule)
	default:
		fmt.Fprintf(w, "excluded from %q: %s\n", in.Shadow, out.Rule)
	}
	switch {
	case out.Unbuilt:
	case len(out.Removed) == 0:
		fmt.Fprintln(w, "the shadow carries nothing that matches; future rebuilds will keep it out")
	default:
		for _, path := range out.Removed {
			fmt.Fprintf(w, "  - %s\n", path)
		}
		fmt.Fprintln(w, "a running shadow drops these within a minute; Plex follows on its next library scan")
	}
	return nil
}

func include(_ context.Context, in *shadowExcludeArgs) (*shadowExcluded, error) {
	rule, ok, err := in.rule()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("give a TMDB ID or --title")
	}
	defs, def, err := loadShadow(in.Shadow)
	if err != nil {
		return nil, err
	}
	before := len(def.Exclude)
	def.Exclude = slices.DeleteFunc(def.Exclude, rule.Same)
	if len(def.Exclude) == before {
		return nil, fmt.Errorf("%s is not an exclusion of %q", rule, def.Name)
	}
	return &shadowExcluded{Rule: rule.String()}, shadow.Save(defs)
}
