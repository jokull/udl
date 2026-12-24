package shadow

import (
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// Exclude keeps a title out of a shadow no matter which friend carries it.
// Set either TitleContains, or TMDB with the title and year it resolved to.
// The title and year catch copies a friend never matched to TMDB.
type Exclude struct {
	TMDB          int    `toml:"tmdb,omitzero"`
	Title         string `toml:"title,omitempty"`
	Year          int    `toml:"year,omitzero"`
	TitleContains string `toml:"title_contains,omitempty"`
}

func (e Exclude) String() string {
	if e.TitleContains != "" {
		return fmt.Sprintf("title contains %q", e.TitleContains)
	}
	if e.Title == "" {
		return fmt.Sprintf("tmdb:%d", e.TMDB)
	}
	return fmt.Sprintf("tmdb:%d  %s (%d)", e.TMDB, e.Title, e.Year)
}

// Same reports whether two rules exclude by the same criterion.
func (e Exclude) Same(o Exclude) bool {
	return e.TMDB == o.TMDB && foldTitle(e.TitleContains) == foldTitle(o.TitleContains)
}

// foldTitle makes titles comparable while keeping accented letters: friends'
// servers mix composed and decomposed forms of the same Icelandic title.
func foldTitle(s string) string {
	return strings.ToLower(norm.NFC.String(strings.TrimSpace(s)))
}

func (e Exclude) matches(title string, year, tmdbID int) bool {
	if want := foldTitle(e.TitleContains); want != "" {
		return strings.Contains(foldTitle(title), want)
	}
	if e.TMDB == 0 {
		return false
	}
	if tmdbID != 0 {
		return tmdbID == e.TMDB
	}
	want := normTitle(stripYear(e.Title))
	return want != "" && want == normTitle(stripYear(title)) &&
		(year == 0 || e.Year == 0 || year == e.Year)
}

// Excluded reports whether any rule matches. tmdbID is 0 when unknown.
func Excluded(rules []Exclude, title string, year, tmdbID int) bool {
	for _, r := range rules {
		if r.matches(title, year, tmdbID) {
			return true
		}
	}
	return false
}

// MovieExcluded reports whether the named shadow's rules exclude a movie.
func MovieExcluded(name, title string, year, tmdbID int) (bool, error) {
	defs, err := Load()
	if err != nil {
		return false, err
	}
	def := Get(defs, name)
	return def != nil && Excluded(def.Exclude, title, year, tmdbID), nil
}

func tmdbOf(guids ...string) int {
	for _, g := range guids {
		if id, ok := strings.CutPrefix(g, "tmdb://"); ok {
			if n, err := strconv.Atoi(id); err == nil {
				return n
			}
		}
	}
	return 0
}

func itemExcluded(rules []Exclude, it *Item) bool {
	return Excluded(rules, showOf(it), it.Year, tmdbOf(it.GUID))
}

// dropExcluded removes excluded candidates before judging, so another friend's
// copy cannot take the place of a dropped one. An unmatched copy sharing its
// title and year with an excluded one goes too: the judge would have treated
// them as the same work.
func dropExcluded(cands []candidate, rules []Exclude) []candidate {
	if len(rules) == 0 {
		return cands
	}
	workKey := func(c *candidate) string {
		return fmt.Sprintf("%s|%d", normTitle(c.title), c.year)
	}
	blocked := make(map[string]bool)
	for i := range cands {
		c := &cands[i]
		if normTitle(c.title) != "" && Excluded(rules, c.title, c.year, tmdbOf(c.guids...)) {
			blocked[workKey(c)] = true
		}
	}
	out := make([]candidate, 0, len(cands))
	for i := range cands {
		c := &cands[i]
		if Excluded(rules, c.title, c.year, tmdbOf(c.guids...)) ||
			(guidKeyOf(c) == "" && blocked[workKey(c)]) {
			continue
		}
		out = append(out, *c)
	}
	return out
}

// ApplyExcludes drops excluded items from a built manifest, remembers the
// rules so Merge does not carry the items back in, and returns the virtual
// paths it removed.
func (m *Manifest) ApplyExcludes(rules []Exclude) []string {
	m.exclude = rules
	var removed []string
	kept := make([]Item, 0, len(m.Items))
	for i := range m.Items {
		if itemExcluded(rules, &m.Items[i]) {
			removed = append(removed, m.Items[i].VirtualPath)
			m.Stats.TotalSize -= m.Items[i].Size
			continue
		}
		kept = append(kept, m.Items[i])
	}
	m.Items = kept
	m.Stats.Kept = len(kept)
	return removed
}
