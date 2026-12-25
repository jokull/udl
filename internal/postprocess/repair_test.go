package postprocess

import (
	"bytes"
	"context"
	"crypto/md5"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// damagedDownload makes a video with PAR2 recovery data under manifestName,
// then zeroes 60 KB at offset hole and leaves it on disk as diskName.
func damagedDownload(t *testing.T, manifestName, diskName string, hole int) (dir string, want [16]byte) {
	t.Helper()
	if !HasPar2() {
		t.Skip("par2 not installed")
	}
	dir = t.TempDir()
	data := make([]byte, 3_000_000)
	r := rand.NewChaCha8([32]byte{1})
	_, _ = r.Read(data)
	copy(data, "\x1a\x45\xdf\xa3")
	orig := filepath.Join(dir, manifestName)
	if err := os.WriteFile(orig, data, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("par2", "create", "-q", "-q", "-s65536", "-r20", filepath.Join(dir, "idx.par2"), orig)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("par2 create: %v: %s", err, out)
	}
	want = md5.Sum(data)
	clear(data[hole : hole+60_000])
	if err := os.WriteFile(orig, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(orig, filepath.Join(dir, diskName)); err != nil {
		t.Fatal(err)
	}
	return dir, want
}

func TestProcessImportsTheRepairedCopy(t *testing.T) {
	for _, tc := range []struct {
		name, manifest, disk string
		hole                 int
	}{
		{"scrambled name, start missing", "abc", "abc", 0},
		{"scrambled name, middle missing", "abc", "abc", 1_500_000},
		{"different name on disk, start missing", "real.mkv", "zzz", 0},
		{"different name on disk, middle missing", "abc", "zzz.mkv", 1_500_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, want := damagedDownload(t, tc.manifest, tc.disk, tc.hole)
			res, err := Process(context.Background(), dir, quiet, nil, Options{FailedSegments: 1})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.MediaFiles) != 1 {
				t.Fatalf("media files = %v, want only the repaired one", res.MediaFiles)
			}
			got, _ := os.ReadFile(res.MediaFiles[0])
			if md5.Sum(got) != want {
				t.Errorf("%s is the damaged copy", res.MediaFiles[0])
			}
		})
	}
}

func TestIrreparableDamageIsPermanent(t *testing.T) {
	dir, _ := damagedDownload(t, "real.mkv", "real.mkv", 0)
	data, _ := os.ReadFile(filepath.Join(dir, "real.mkv"))
	clear(data[:2_500_000])
	_ = os.WriteFile(filepath.Join(dir, "real.mkv"), data, 0o644)
	if _, err := Process(context.Background(), dir, quiet, nil, Options{FailedSegments: 9}); !IsPermanent(err) {
		t.Errorf("err = %v, want a permanent error so another release is tried", err)
	}
}

// testdata/video.7z holds one file, "scrambled", that starts like a Matroska
// video. Made with: bsdtar -cf video.7z --format 7zip scrambled
func TestProcessUnpacksSplit7z(t *testing.T) {
	archive, err := os.ReadFile("testdata/video.7z")
	if err != nil {
		t.Fatal(err)
	}
	third := len(archive) / 3
	volumes := map[string][]byte{"x.7z.001": archive[:third], "x.7z.002": archive[third : 2*third], "x.7z.003": archive[2*third:]}

	t.Run("complete", func(t *testing.T) {
		dir := t.TempDir()
		for name, data := range volumes {
			_ = os.WriteFile(filepath.Join(dir, name), data, 0o644)
		}
		res, err := Process(context.Background(), dir, quiet, nil, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.MediaFiles) != 1 || filepath.Base(res.MediaFiles[0]) != "scrambled.mkv" {
			t.Fatalf("media files = %v", res.MediaFiles)
		}
		data, _ := os.ReadFile(res.MediaFiles[0])
		if !bytes.HasPrefix(data, []byte("\x1a\x45\xdf\xa3")) || len(data) != 60_000 {
			t.Errorf("unpacked %d bytes", len(data))
		}
	})
	t.Run("last volume missing", func(t *testing.T) {
		dir := t.TempDir()
		for _, name := range []string{"x.7z.001", "x.7z.002"} {
			_ = os.WriteFile(filepath.Join(dir, name), volumes[name], 0o644)
		}
		if _, err := Process(context.Background(), dir, quiet, nil, Options{}); !IsPermanent(err) {
			t.Errorf("err = %v, want a permanent error", err)
		}
	})
}

// Runs a real download through the pipeline: UDL_REAL_DOWNLOAD=<dir>.
func TestRealDownload(t *testing.T) {
	dir := os.Getenv("UDL_REAL_DOWNLOAD")
	if dir == "" {
		t.Skip("UDL_REAL_DOWNLOAD not set")
	}
	res, err := Process(context.Background(), dir, slog.Default(), nil, Options{FailedSegments: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.MediaFiles {
		info, _ := os.Stat(f)
		t.Logf("media: %s %d bytes", f, info.Size())
	}
	if len(res.MediaFiles) == 0 {
		t.Error("no media files")
	}
}

// Volumes of another archive set often have the same size as a repaired file.
func TestRepairKeepsUnrelatedFilesOfTheSameSize(t *testing.T) {
	dir, _ := damagedDownload(t, "abc", "zzz", 1_500_000)
	other := filepath.Join(dir, "other.part2.dat")
	if err := os.WriteFile(other, bytes.Repeat([]byte("x"), 3_000_000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := par2Repair(context.Background(), filepath.Join(dir, "idx.par2"), quiet, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("deleted a file that has nothing to do with the repair")
	}
	if _, err := os.Stat(filepath.Join(dir, "zzz")); err == nil {
		t.Error("damaged original left behind")
	}
}
