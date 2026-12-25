package daemon

import (
	"bytes"
	"reflect"
	"testing"
)

func shape(t reflect.Type) string {
	var b bytes.Buffer
	describe(&b, t, nil)
	return b.String()
}

func TestDescribeSeesRenamedFields(t *testing.T) {
	type before struct{ Target struct{ ID int } }
	type renamed struct{ Target struct{ TmdbID int } }
	type retyped struct{ Target struct{ ID string } }
	type same struct{ Target struct{ ID int } }
	if shape(reflect.TypeFor[before]()) != shape(reflect.TypeFor[same]()) {
		t.Error("the same shape differs")
	}
	for _, other := range []reflect.Type{reflect.TypeFor[renamed](), reflect.TypeFor[retyped]()} {
		if shape(reflect.TypeFor[before]()) == shape(other) {
			t.Errorf("%s looks the same as before", other)
		}
	}
	type loop struct{ Next *loop }
	shape(reflect.TypeFor[loop]()) // ends
}

func TestTargets(t *testing.T) {
	for text, want := range map[string]MediaTarget{
		"movie:5":            {Category: "movie", TmdbID: 5},
		"episode:7:S00E01":   {Category: "episode", TmdbID: 7, Episode: 1},
		"episode:7:s2e130":   {Category: "episode", TmdbID: 7, Season: 2, Episode: 130},
		"episode:7":          {},
		"movie:5:S01E01":     {},
		"movie:":             {},
		"":                   {},
		"xmovie:5":           {},
		"episode:7:S01E01 x": {},
	} {
		var got MediaTarget
		if err := got.UnmarshalText([]byte(text)); got != want || (err == nil) != (want.Category != "") {
			t.Errorf("%q: %+v, %v", text, got, err)
		}
	}
}
