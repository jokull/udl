package ops

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/op"
)

func TestDefinitions(t *testing.T) {
	names := map[string]bool{}
	for _, o := range All() {
		if names[o.ToolName()] {
			t.Errorf("%s is defined twice", o.Name)
		}
		names[o.ToolName()] = true
		if group, _, ok := strings.Cut(o.Name, "."); ok && Groups[group] == "" && !names[group] {
			t.Errorf("%s: group %s has no description", o.Name, group)
		}
	}
	op.AddCommands(&cobra.Command{Use: "udl"}, All()) // panics on a bad flag
}

// Local operations stay local on purpose: they write config that decides where
// media comes from, or show how the machine is set up.
func TestLocalOnly(t *testing.T) {
	want := map[string]bool{
		"config.show": true, "config.check": true, "config.path": true, "movie.reconcile": true, "plex.probe": true,
		"shadow.create": true, "shadow.add": true, "shadow.exclude": true, "shadow.include": true,
	}
	for _, o := range All() {
		if o.Remote == want[o.Name] {
			t.Errorf("%s: remote is %v; update this list if that is meant", o.Name, o.Remote)
		}
	}
}

// Arguments that lift a safety limit or aim at any folder are for the owner's
// own terminal.
func TestArgumentsAgentsDoNotGet(t *testing.T) {
	kept := map[string][]string{
		"library.cleanup": {"confirm"}, "nzb.grab": {"output_dir"},
		"shadow.manifest": {"force"}, "plex.libraries": {"audio", "probe", "rate"},
	}
	for _, o := range All() {
		offered := o.Schema()["properties"].(map[string]any)
		for _, name := range kept[o.Name] {
			if offered[name] != nil {
				t.Errorf("%s offers %s to agents", o.Name, name)
			}
		}
		delete(kept, o.Name)
	}
	if len(kept) > 0 {
		t.Errorf("no such operations: %v", kept)
	}
}

// Results are printed as JSON and sent to remote callers. Links from indexers
// and friends' servers carry their keys, so no field that sounds like one may
// be shown unless it is listed here.
func TestResultsHoldNoSecrets(t *testing.T) {
	allowed := map[string]bool{
		"nzb.search .Results.Link":  true, // nzb grab needs it
		"plex.servers .Servers.URI": true, // an address without a token
	}
	secret := regexp.MustCompile(`(?i)token|api_?key|password|secret|url|uri|link`)
	var walk func(name, path string, typ reflect.Type, seen []reflect.Type)
	walk = func(name, path string, typ reflect.Type, seen []reflect.Type) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Map {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct || len(seen) > 10 {
			return
		}
		for i := range typ.NumField() {
			f := typ.Field(i)
			if !f.IsExported() || f.Tag.Get("json") == "-" {
				continue
			}
			at := path + "." + f.Name
			if key := name + " " + at; secret.MatchString(f.Name) && !allowed[key] {
				t.Errorf("%s would show %s", name, at)
			}
			walk(name, at, f.Type, append(seen, typ))
		}
	}
	for _, o := range All() {
		walk(o.Name, "", o.Output, nil)
	}
}

func TestRemoteFolders(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "downloads")
	for _, dir := range []string{base, base + "/show", base + "-other", root + "/private"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(root+"/private", base+"/link"); err != nil {
		t.Fatal(err)
	}

	t.Setenv("UDL_MCP_DOWNLOADS", "")
	if err := importFromDownloads(&daemon.LibraryImportArgs{Dir: base}); err == nil {
		t.Error("import allowed without a downloads folder")
	}
	t.Setenv("UDL_MCP_DOWNLOADS", base)
	for dir, ok := range map[string]bool{
		base: true, base + "/show": true, base + "/show/../show": true, base + "/missing": false,
		"/": false, "": false, "show": false, base + "-other": false, base + "/../private": false, base + "/link": false,
	} {
		if err := importFromDownloads(&daemon.LibraryImportArgs{Dir: dir}); (err == nil) != ok {
			t.Errorf("%q: %v, want allowed=%v", dir, err, ok)
		}
	}
}
