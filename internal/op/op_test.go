package op

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

type ref struct{ Text string }

func (r *ref) UnmarshalText(b []byte) error {
	if string(b) == "bad" {
		return errors.New("bad reference")
	}
	r.Text = string(b)
	return nil
}

type args struct {
	Show    ref      `arg:"show" doc:"ID or title"`
	Season  int      `short:"s" default:"-1" min:"0" doc:"Season"`
	Kind    string   `enum:"a,b" doc:"Kind"`
	Tags    []string `doc:"Tags"`
	Force   bool     `remote:"-" doc:"Force"`
	Execute bool     `doc:"Do it"`
}

type inner struct{ ID int }

type result struct {
	Inner
	In     args
	Name   sql.NullString
	Size   sql.NullInt64
	Items  []inner
	Token  string `json:"-"`
	Counts map[int]int
	Level  level
}

type Inner struct{ TmdbID int }

type level int

func (level) String() string { return "high" }

func testOp(allow func(*args) error) *Op {
	return New(Def[args, result]{
		Name: "show.delete-files", Short: "Delete", Class: Destroy, Remote: allow,
		Run: func(_ context.Context, in *args) (*result, error) {
			return &result{In: *in, Token: "secret", Name: sql.NullString{String: "n", Valid: true}, Counts: map[int]int{2: 1}}, nil
		},
		Render: func(w io.Writer, in *args, _ *result) error {
			fmt.Fprintf(w, "%s season=%d kind=%q tags=%v force=%v execute=%v", in.Show.Text, in.Season, in.Kind, in.Tags, in.Force, in.Execute)
			return ErrFound
		},
	})
}

func TestCall(t *testing.T) {
	o := testOp(AsIs[args])
	if o.ToolName() != "show_delete_files" {
		t.Errorf("tool name %q", o.ToolName())
	}
	for _, c := range []struct{ in, text, err string }{
		{`{"show":"Lost"}`, `Lost season=-1 kind="" tags=[] force=false execute=false`, ""},
		{`{"show":12,"season":0,"kind":"b","tags":["x"],"execute":true}`, `12 season=0 kind="b" tags=[x] force=false execute=true`, ""},
		{``, "", "show is required"},
		{`[]`, "", "JSON object"},
		{`{"show":"bad"}`, "", "bad reference"},
		{`{"show":null}`, "", "text or a number"},
		{`{"show":true}`, "", "text or a number"},
		{`{"show":["a"]}`, "", "text or a number"},
		{`{"show":"x","season":-2}`, "", "at least 0"},
		{`{"show":"x","season":"1"}`, "", "must be a integer"},
		{`{"show":"x","season":null}`, "", "must not be null"},
		{`{"show":"x","kind":"c"}`, "", "not one of a, b"},
		// A misspelled argument must not widen what is deleted.
		{`{"show":"x","seasn":1}`, "", `unknown argument "seasn"`},
		{`{"show":"x","force":true}`, "", `unknown argument "force"`},
	} {
		text, _, err := o.Call(t.Context(), []byte(c.in))
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: error %v, want %q", c.in, err, c.err)
			}
		} else if err != nil || text != c.text {
			t.Errorf("%s: %q, %v; want %q", c.in, text, err, c.text)
		}
	}
}

func TestCallRemoteRules(t *testing.T) {
	if _, _, err := testOp(nil).Call(t.Context(), []byte(`{"show":"x"}`)); err == nil {
		t.Error("a local operation ran for a remote caller")
	}
	o := testOp(func(in *args) error {
		if in.Execute {
			return errors.New("refused")
		}
		in.Season = 7
		return nil
	})
	if _, _, err := o.Call(t.Context(), []byte(`{"show":"x","execute":true}`)); err == nil {
		t.Error("Remote could not refuse")
	}
	if text, _, _ := o.Call(t.Context(), []byte(`{"show":"x"}`)); !strings.Contains(text, "season=7") {
		t.Errorf("Remote could not rewrite: %s", text)
	}
}

func TestEncode(t *testing.T) {
	_, data, err := testOp(AsIs[args]).Call(t.Context(), []byte(`{"show":"x"}`))
	want := `{"tmdb_id":0,"in":{"show":{"text":"x"},"season":-1,"kind":"","tags":[],"force":false,"execute":false},"name":"n","items":[],"counts":{"2":1},"level":"high"}`
	if err != nil || string(data) != want {
		t.Errorf("got  %s\nwant %s\n%v", data, want, err)
	}
}

func TestCommand(t *testing.T) {
	root := &cobra.Command{Use: "udl"}
	AddCommands(root, []*Op{testOp(nil)})
	root.SetArgs([]string{"show", "delete-files", "Lost", "--season", "-3"})
	root.SetErr(io.Discard)
	root.SetOut(&bytes.Buffer{})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "--season: must be at least 0") {
		t.Errorf("error %v", err)
	}
	cmd, _, _ := root.Find([]string{"show", "delete-files"})
	if cmd.Use != "delete-files <show>" || cmd.Flags().ShorthandLookup("s") == nil {
		t.Errorf("usage %q", cmd.UsageString())
	}
}

func TestSchema(t *testing.T) {
	s := testOp(nil).Schema()
	props := s["properties"].(map[string]any)
	if props["force"] != nil || props["execute"] == nil || fmt.Sprint(s["required"]) != "[show]" {
		t.Errorf("schema %v", s)
	}
}

func TestNewRefusesBadDefinitions(t *testing.T) {
	run := func(context.Context, *inner) (*inner, error) { return nil, nil }
	render := func(io.Writer, *inner, *inner) error { return nil }
	type empty struct{}
	for name, define := range map[string]func(){
		"undocumented field": func() { New(Def[inner, inner]{Name: "x", Short: "x", Class: Read, Run: run, Render: render}) },
		"destroys at once": func() {
			New(Def[empty, inner]{Name: "x", Short: "x", Class: Destroy,
				Run:    func(context.Context, *empty) (*inner, error) { return nil, nil },
				Render: func(io.Writer, *empty, *inner) error { return nil }})
		},
		"no class": func() {
			New(Def[empty, inner]{Name: "x", Short: "x",
				Run:    func(context.Context, *empty) (*inner, error) { return nil, nil },
				Render: func(io.Writer, *empty, *inner) error { return nil }})
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: accepted", name)
				}
			}()
			define()
		}()
	}
}
