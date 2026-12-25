package organize

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jokull/udl/internal/quality"
)

func TestFailedImportKeepsExistingFile(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "lib", "a.mkv")
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	_ = os.WriteFile(dst, []byte("old"), 0o644)
	if err := Import(filepath.Join(dir, "missing.mkv"), dst); err == nil {
		t.Fatal("import of a missing file succeeded")
	}
	if got, _ := os.ReadFile(dst); string(got) != "old" {
		t.Errorf("library copy lost: %q", got)
	}
	src := filepath.Join(dir, "new.mkv")
	_ = os.WriteFile(src, []byte("new"), 0o644)
	if err := Import(src, dst); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "new" {
		t.Errorf("not replaced: %q", got)
	}
}

func TestAppleDoubleIsNotMedia(t *testing.T) {
	if IsMediaFile("/x/._Show.S01E01.mkv") || !IsMediaFile("/x/Show.S01E01.mkv") {
		t.Error("sidecar files must not count as videos")
	}
}

func TestLongTitlesFitTheFilesystem(t *testing.T) {
	for _, title := range []string{strings.Repeat("Long Title ", 40), strings.Repeat("伟大的长征", 40), strings.Repeat("þættir ", 60)} {
		name := filepath.Base(EpisodePath("/tv", title, 2024, 1, 2, title, quality.WEBDL1080p, ".mkv"))
		if len(name) > maxFilename || !utf8.ValidString(name) {
			t.Errorf("%d bytes, valid=%v: %s", len(name), utf8.ValidString(name), name)
		}
		if !strings.Contains(name, "S01E02") || !strings.HasSuffix(name, ".WEBDL-1080p.mkv") {
			t.Errorf("lost its identity: %s", name)
		}
	}
}
