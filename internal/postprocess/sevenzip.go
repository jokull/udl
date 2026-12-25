package postprocess

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bodgit/sevenzip"
)

// sevenZipVolume matches one volume of a split archive: .7z.001, .7z.002, ...
var sevenZipVolume = regexp.MustCompile(`(?i)\.7z\.\d+$`)

// find7zFiles returns the 7-Zip archives in dir, first volumes only.
func find7zFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, e := range entries {
		if !e.Type().IsRegular() || isAppleDouble(e.Name()) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		switch strings.ToLower(filepath.Ext(e.Name())) {
		case ".7z":
			found = append(found, path)
		case ".001":
			// Also used by other splitters, so check the content.
			if sevenZipVolume.MatchString(e.Name()) || detectExtension(path) == ".7z" {
				found = append(found, path)
			}
		}
	}
	return found, nil
}

// extract7z unpacks an archive into dir. For a split archive, pass the first
// volume; the rest are found by number.
func extract7z(ctx context.Context, archive, dir, password string, progress func(written int64)) ([]string, error) {
	r, err := sevenzip.OpenReaderWithPassword(archive, password)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	defer r.Close()

	var extracted []string
	var written int64
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := filepath.FromSlash(strings.ReplaceAll(f.Name, "\\", "/"))
		if !filepath.IsLocal(name) {
			return extracted, fmt.Errorf("unsafe path in archive: %q", f.Name)
		}
		dst := filepath.Join(dir, name)
		if err := extract7zFile(ctx, f, dst, &progressWriter{total: &written, progressFn: progress}); err != nil {
			return extracted, fmt.Errorf("extract %s: %w", f.Name, err)
		}
		extracted = append(extracted, dst)
	}
	return extracted, nil
}

func extract7zFile(ctx context.Context, f *sevenzip.File, dst string, progress io.Writer) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := f.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, io.TeeReader(&ctxReader{ctx, in}, progress))
	return errors.Join(err, out.Close())
}

// ctxReader stops a long copy when the context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// is7zPermanent reports whether unpacking failed because of the archive itself.
// Everything but our own disk and shutdown is: the bytes will not change.
func is7zPermanent(err error) bool {
	var pathErr *fs.PathError
	return !errors.As(err, &pathErr) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, fs.ErrNotExist) // a volume is missing
}
