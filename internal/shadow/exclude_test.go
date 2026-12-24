package shadow

import (
	"reflect"
	"testing"
)

func TestExcludedRules(t *testing.T) {
	carol := []Exclude{{TMDB: 10437, Title: "The Muppet Christmas Carol", Year: 1992}}
	text := []Exclude{{TitleContains: "muppet"}}
	icelandic := []Exclude{{TitleContains: "Prúðu"}} // composed
	for _, c := range []struct {
		name  string
		rules []Exclude
		title string
		year  int
		tmdb  int
		want  bool
	}{
		{"id wins over a translated title", carol, "Jólasaga", 1992, 10437, true},
		{"unmatched copy falls back to title", carol, "The Muppet Christmas Carol", 1992, 0, true},
		{"same title, different work", carol, "The Muppet Christmas Carol", 1992, 99, false},
		{"same title, other year", carol, "The Muppet Christmas Carol", 2010, 0, false},
		{"text ignores case", text, "MUPPETS Most Wanted", 2014, 145220, true},
		{"text leaves others alone", text, "Pan's Labyrinth", 2006, 1417, false},
		{"text matches decomposed accents", icelandic, "Pru\u0301ðuleikararnir", 1979, 0, true},
		{"empty rule matches nothing", []Exclude{{}}, "Anything", 2000, 1, false},
		{"id-only rule ignores symbol titles", []Exclude{{TMDB: 5}}, "千と千尋", 2001, 0, false},
	} {
		if got := Excluded(c.rules, c.title, c.year, c.tmdb); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestDropExcludedTakesEveryCopy(t *testing.T) {
	got := dropExcluded([]candidate{
		{title: "Jólasaga", year: 1992, guids: []string{"imdb://tt1", "tmdb://10437"}},
		{title: "Jólasaga", year: 1992},                               // unmatched copy of the same work
		{title: "Jólasaga", year: 1992, guids: []string{"tmdb://77"}}, // a different film
		{title: "Heat", year: 1995, guids: []string{"tmdb://949"}},
	}, []Exclude{{TMDB: 10437, Title: "The Muppet Christmas Carol", Year: 1992}})
	if len(got) != 2 || got[0].guids[0] != "tmdb://77" || got[1].title != "Heat" {
		t.Fatalf("kept %+v", got)
	}
}

// An offline friend's items are carried over from the previous manifest; an
// excluded title must not ride back in that way.
func TestMergeDoesNotCarryExcludedItems(t *testing.T) {
	carol := item("m|1992", "M (1992).mkv", "http://vader/m", "Vader")
	carol.Title, carol.Year, carol.GUID = "The Muppet Christmas Carol", 1992, "tmdb://10437"
	heat := item("heat|1995", "Heat (1995).mkv", "http://vader/h", "Vader")
	heat.Title, heat.Year = "Heat", 1995
	next := &Manifest{Sources: []SourceStatus{{Server: "Vader", OK: false}}}
	next.ApplyExcludes([]Exclude{{TitleContains: "muppet"}})
	rep := Merge(&Manifest{Items: []Item{carol, heat}}, next)
	if rep.Carried != 1 || len(next.Items) != 1 || next.Items[0].Title != "Heat" {
		t.Fatalf("carried %+v", next.Items)
	}
}

func TestExcludesSurviveSaveAndApply(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	rules := []Exclude{{TMDB: 10437, Title: "The Muppet Christmas Carol", Year: 1992}, {TitleContains: "muppet"}}
	if err := WriteManifest(&Manifest{Name: "movies"}); err != nil { // creates the data dir
		t.Fatal(err)
	}
	if err := Save([]Def{{Name: "movies", Type: "movie", Exclude: rules}}); err != nil {
		t.Fatal(err)
	}
	defs, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(defs[0].Exclude, rules) {
		t.Fatalf("loaded %+v", defs[0].Exclude)
	}
	if hit, err := MovieExcluded("movies", "The Muppets", 2011, 64328); err != nil || !hit {
		t.Errorf("MovieExcluded = %v, %v", hit, err)
	}
	if hit, _ := MovieExcluded("dubbed", "The Muppets", 2011, 64328); hit {
		t.Error("rule leaked into another shadow")
	}
}
