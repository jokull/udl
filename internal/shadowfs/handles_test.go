package shadowfs

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jokull/udl/internal/shadow"
)

// urlFetcher serves each URL's own name over and over, so a test can tell
// which version it is reading.
type urlFetcher struct{}

func (urlFetcher) ReadAt(_ context.Context, url string, off, size int64) ([]byte, error) {
	b := bytes.Repeat([]byte(url+"|"), int(off+size)/len(url)+1)
	return b[off : off+size], nil
}

func film(url string, size int64) []shadow.Item {
	return []shadow.Item{{VirtualPath: "Film (2020)/Film.mkv", URL: url, Size: size, Source: "kari", AddedAt: time.Unix(1e9, 0)}}
}

func open(t *testing.T, u *UnionFS, state string) *handler {
	t.Helper()
	h, err := newHandler(u, state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.state.Close() })
	return h
}

func mint(h *handler, p string) []byte {
	if p == "" {
		return h.ToHandle(h.fs, nil)
	}
	return h.ToHandle(h.fs, strings.Split(p, "/"))
}

// read returns the first bytes behind a handle the way go-nfs does, or an error.
func read(h *handler, id []byte) (string, error) {
	fs, p, err := h.FromHandle(id)
	if err != nil {
		return "", err
	}
	f, err := fs.Open(fs.Join(p...))
	if err != nil {
		return "", err
	}
	defer f.Close()
	b := make([]byte, 10)
	n, err := f.ReadAt(b, 0)
	return string(b[:n]), err
}

func TestHandlesSurviveARestart(t *testing.T) {
	upper, state := t.TempDir(), filepath.Join(t.TempDir(), "h")
	if err := os.MkdirAll(filepath.Join(upper, "Mine (2021)"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, "Mine (2021)", "a \"b\"\n.mkv"), []byte("local bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	paths := []string{"", "Film (2020)", "Film (2020)/Film.mkv", "Mine (2021)", "Mine (2021)/a \"b\"\n.mkv"}

	h1 := open(t, NewUnion(upper, film("http://old-host/part/1?t=a", 100), urlFetcher{}), state)
	ids := map[string][]byte{}
	for _, p := range paths {
		ids[p] = mint(h1, p)
	}
	h1.state.WriteString("77 \"cut sho") // the crash landed mid-append

	// Same file, new address and token: still the same handle.
	h2 := open(t, NewUnion(upper, film("http://new-host/part/1?t=b", 100), urlFetcher{}), state)
	for _, p := range paths {
		fs, elem, err := h2.FromHandle(ids[p])
		if err != nil || strings.Join(elem, "/") != p {
			t.Errorf("%q after restart: %v, %v", p, elem, err)
			continue
		}
		if _, err := fs.Lstat(fs.Join(elem...)); err != nil {
			t.Errorf("%q does not stat: %v", p, err)
		}
		if !bytes.Equal(mint(h2, p), ids[p]) {
			t.Errorf("%q got a new handle", p)
		}
	}
	if got, err := read(h2, ids[paths[2]]); err != nil || got != "http://new" {
		t.Errorf("shadow item reads %q, %v", got, err)
	}
	if got, err := read(h2, ids[paths[4]]); err != nil || got != "local byte" {
		t.Errorf("local file reads %q, %v", got, err)
	}
	mint(h2, "Mine (2021)")
	h3 := open(t, h2.fs, state)
	if len(h3.targets) != 4 { // root, two directories, one local file
		t.Errorf("remembered %d handles, want 4", len(h3.targets))
	}
}

// A handle never reads the bytes of a file it was not given out for.
func TestHandleNeverSwitchesFiles(t *testing.T) {
	const p = "Film (2020)/Film.mkv"
	upper, state := t.TempDir(), filepath.Join(t.TempDir(), "h")
	u := NewUnion(upper, film("http://v1/part/1", 100), urlFetcher{})
	h := open(t, u, state)
	v1 := mint(h, p)

	// The manifest moves on: the open handle finishes on the old copy.
	u.Reload(film("http://v2/part/2", 100))
	v2 := mint(h, p)
	if bytes.Equal(v1, v2) {
		t.Fatal("a new version kept the old handle")
	}
	for id, want := range map[string]string{string(v1): "http://v1/", string(v2): "http://v2/"} {
		if got, err := read(h, []byte(id)); err != nil || got != want {
			t.Errorf("read %q, %v; want %q", got, err, want)
		}
	}

	// A local copy arrives: new opens get it, the stream keeps its bytes.
	local := filepath.Join(upper, filepath.FromSlash(p))
	os.MkdirAll(filepath.Dir(local), 0o755)
	os.WriteFile(local, []byte("local copy"), 0o644)
	mine := mint(h, p)
	if got, err := read(h, mine); err != nil || got != "local copy" {
		t.Errorf("local copy reads %q, %v", got, err)
	}
	if got, err := read(h, v2); err != nil || got != "http://v2/" {
		t.Errorf("open stream reads %q, %v", got, err)
	}

	// The local file is replaced, then removed: its handle goes stale.
	os.WriteFile(local+".new", []byte("other file"), 0o644)
	os.Rename(local+".new", local)
	if got, err := read(h, mine); err == nil {
		t.Errorf("replaced local file reads %q", got)
	}
	os.Remove(local)
	if got, err := read(h, mine); err == nil {
		t.Errorf("removed local file reads %q", got)
	}

	// After a restart the version the manifest dropped is gone, not swapped.
	h = open(t, NewUnion(upper, film("http://v2/part/2", 100), urlFetcher{}), state)
	if got, err := read(h, v1); err == nil {
		t.Errorf("dropped version reads %q", got)
	}
	if got, err := read(h, v2); err != nil || got != "http://v2/" {
		t.Errorf("current version reads %q, %v", got, err)
	}
}

// A handle that promises a size since found wrong goes stale at once, so the
// client opens the file again and no film ends where the wrong size did.
func TestHandleGoesStaleWhenItsSizeWasWrong(t *testing.T) {
	const p = "Film (2020)/Film.mkv"
	u := NewUnion(t.TempDir(), film("http://v1/part/1", 100), urlFetcher{})
	h := open(t, u, filepath.Join(t.TempDir(), "h"))
	wrong := mint(h, p)
	u.Reload(film("http://v1/part/1", 250))
	if got, err := read(h, wrong); err == nil {
		t.Errorf("handle with the wrong size reads %q", got)
	}
	if got, err := read(h, mint(h, p)); err != nil || got != "http://v1/" {
		t.Errorf("corrected file reads %q, %v", got, err)
	}
}

func TestMtimesSurviveARestart(t *testing.T) {
	stat := func() (file, dir time.Time) {
		u := NewUnion(t.TempDir(), film("http://x/part/1", 10), urlFetcher{})
		f, _ := u.Lstat("Film (2020)/Film.mkv")
		d, _ := u.Lstat("Film (2020)")
		return f.ModTime(), d.ModTime()
	}
	f1, d1 := stat()
	f2, d2 := stat()
	if !f1.Equal(time.Unix(1e9, 0)) || !f1.Equal(f2) || !d1.Equal(d2) {
		t.Errorf("mtimes moved: file %v → %v, directory %v → %v", f1, f2, d1, d2)
	}
}
