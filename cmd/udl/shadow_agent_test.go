package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jokull/udl/internal/shadow"
	"github.com/jokull/udl/internal/shadowfs"
)

// A film scanned while it was still being copied is listed at the wrong size.
// The first read fails, corrects the list, and the next open plays all of it.
func TestAgentCorrectsAFileThatIsNotTheListedSize(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PLEX_TOKEN", "")
	film := bytes.Repeat([]byte("film"), 1000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file.mkv", time.Unix(1, 0), bytes.NewReader(film))
	}))
	defer srv.Close()

	const name = "Ghost Soldier (2026).mkv"
	m := &shadow.Manifest{Name: "movies", BuiltAt: time.Now(), Items: []shadow.Item{
		{Key: "g", VirtualPath: name, Source: "Vader", URL: srv.URL + "/parts/1/file.mkv", Size: 1500},
		{Key: "o", VirtualPath: "Other (2001).mkv", Source: "Vader", URL: srv.URL + "/parts/2/file.mkv", Size: 4000},
	}}
	if err := shadow.WriteManifest(m); err != nil {
		t.Fatal(err)
	}
	cache := shadowfs.NewBlockCache(t.TempDir(), 1<<30)
	fs := shadowfs.NewUnion(t.TempDir(), m.Items, cache)
	fs.Health = shadowfs.NewHealth(io.Discard)
	a := newShadowAgent(&shadow.Def{Name: "movies", Type: "movie"}, fs, cache, m)
	fs.OnStale = a.noteStale

	held, err := fs.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 100)
	if _, err := held.Read(buf); !errors.Is(err, shadowfs.ErrManifestStale) {
		t.Fatalf("read of a file with the wrong size: %v", err)
	}
	select {
	case f := <-a.stale:
		a.correctSize(t.Context(), f)
	default:
		t.Fatal("the agent was not told")
	}

	f, err := fs.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(got, film) {
		t.Fatalf("after the correction: %d bytes, %v", len(got), err)
	}
	saved, err := shadow.LoadManifest("movies")
	if err != nil {
		t.Fatal(err)
	}
	if s := fmt.Sprint(saved.Items[0].Size, saved.Items[1].Size); s != "4000 4000" {
		t.Fatalf("saved sizes %s", s)
	}
}

// An update replaces the file a running agent was started from. The handover
// must run the new file, in the same process, so launchd sees no restart.
func TestHandoverRunsTheInstalledBinaryInPlace(t *testing.T) {
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin, next := filepath.Join(dir, "udl"), filepath.Join(dir, "udl.new")
	if err := os.WriteFile(bin, self, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next, []byte("#!/bin/sh\necho new $$ $1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "shadow-args")
	cmd.Env = append(os.Environ(), "UDL_TEST_AS_HANDOVER=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(out)
	if !lines.Scan() || lines.Text() != "up" {
		t.Fatalf("first server did not start: %q", lines.Text())
	}
	if err := os.Rename(next, bin); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	lines.Scan()
	if want := fmt.Sprintf("new %d shadow-args", cmd.Process.Pid); lines.Text() != want {
		t.Errorf("after the handover got %q, want %q", lines.Text(), want)
	}
	if err := cmd.Wait(); err != nil {
		t.Error(err)
	}
}
