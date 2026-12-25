package organize

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/jokull/udl/internal/quality"
)

// mediaExtensions lists common video file extensions.
var mediaExtensions = map[string]bool{
	".mkv":  true,
	".mp4":  true,
	".avi":  true,
	".wmv":  true,
	".ts":   true,
	".m4v":  true,
	".flv":  true,
	".mov":  true,
	".webm": true,
	".mpg":  true,
	".mpeg": true,
}

// subtitleExtensions lists common subtitle file extensions.
var subtitleExtensions = map[string]bool{
	".srt": true,
	".sub": true,
	".idx": true,
	".ssa": true,
	".ass": true,
	".vtt": true,
}

// problematicChars are characters that cause issues on common filesystems.
var problematicChars = strings.NewReplacer(
	"/", "",
	"\\", "",
	":", "",
	"*", "",
	"?", "",
	"\"", "",
	"<", "",
	">", "",
	"|", "",
)

// MoviePath returns the canonical path for a movie file.
// Example: "/library/movies/Dune Part Two (2024)/Dune.Part.Two.2024.WEBDL-1080p.mkv"
func MoviePath(root, title string, year int, q quality.Quality, ext string) string {
	title = SanitizeTitle(title)
	if title == "" {
		title = "Unknown"
	}
	folder := fmt.Sprintf("%s (%d)", title, year)
	filename := fmt.Sprintf("%s.%d.%s%s", dotSeparated(title), year, q.String(), ext)
	return filepath.Join(root, folder, filename)
}

// EpisodePath returns the canonical path for a TV episode file.
// Example: "/library/tv/Severance (2022)/Season 02/Severance.S02E01.Hello.Ms.Cobel.WEBDL-1080p.mkv"
func EpisodePath(root, series string, year, season, episode int, epTitle string, q quality.Quality, ext string) string {
	series = SanitizeTitle(series)
	if series == "" {
		series = "Unknown"
	}
	epTitle = SanitizeTitle(epTitle) // may be empty (optional)
	seriesFolder := fmt.Sprintf("%s (%d)", series, year)
	seasonFolder := fmt.Sprintf("Season %02d", season)

	var filename string
	prefix := fmt.Sprintf("%s.S%02dE%02d", dotSeparated(series), season, episode)
	suffix := "." + q.String() + ext
	// A long episode title gives way; the parts that identify the file do not.
	epTitle = truncateBytes(dotSeparated(epTitle), max(0, maxFilename-len(prefix)-1-len(suffix)))
	if epTitle != "" {
		filename = prefix + "." + epTitle + suffix
	} else {
		filename = prefix + suffix
	}

	return filepath.Join(root, seriesFolder, seasonFolder, filename)
}

// SubtitlePath returns the path for a subtitle file alongside its media file.
// Example: "TV/Show (2022)/Season 01/Show.S01E01.Title.WEBDL-1080p.en.srt"
func SubtitlePath(mediaPath, lang, subExt string) string {
	ext := filepath.Ext(mediaPath)
	base := strings.TrimSuffix(mediaPath, ext)
	return fmt.Sprintf("%s.%s%s", base, lang, subExt)
}

// ErrDestExists is returned when Import would overwrite an existing file.
var ErrDestExists = fmt.Errorf("organize: destination already exists")

// Import moves a file from src to dst, creating directories as needed.
// Tries rename first (instant on same filesystem, works on exFAT),
// then hardlink, then copy+delete as last resort.
// An existing file at dst is replaced, but only once the new one is complete:
// a failed import must not cost the copy already in the library.
func Import(src, dst string) error {
	return ImportCtx(context.Background(), src, dst)
}

// ImportCtx is Import with context cancellation support. The context is
// honored during the cross-device copy fallback: a cancelled context aborts
// the copy and removes the partial destination. Rename/hardlink paths are
// atomic and effectively instantaneous, so they never block long enough to
// observe cancellation.
func ImportCtx(ctx context.Context, src, dst string) error {
	// Create parent directories.
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("organize: mkdir %s: %w", filepath.Dir(dst), err)
	}

	// Try rename first (instant on same filesystem, works on exFAT).
	if err := os.Rename(src, dst); err == nil {
		return nil
	}

	// Try hardlink (instant, keeps original until removed).
	if err := os.Link(src, dst); err == nil {
		os.Remove(src)
		return nil
	}

	// Both failed (cross-device). Fall back to copy+delete.
	return copyAndDeleteCtx(ctx, src, dst)
}

// copyAndDelete copies src to dst atomically then removes src.
// Writes to a .udl-tmp file, fsyncs, then renames to prevent
// corrupt library files on crash.
func copyAndDelete(src, dst string) error {
	return copyAndDeleteCtx(context.Background(), src, dst)
}

// copyAndDeleteCtx is copyAndDelete with context cancellation: the copy loop
// checks ctx every 256KB chunk and aborts (removing the partial destination)
// when the context is cancelled. This is what prevents a wedged or extremely
// slow destination filesystem from blocking a download worker forever.
func copyAndDeleteCtx(ctx context.Context, src, dst string) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("organize: open src %s: %w", src, err)
	}
	defer srcFile.Close()

	tmpDst := dst + ".udl-tmp"
	dstFile, err := os.Create(tmpDst)
	if err != nil {
		return fmt.Errorf("organize: create tmp %s: %w", tmpDst, err)
	}

	buf := make([]byte, 256*1024) // 256KB chunks; same size as the HTTP read loop
	for {
		if err := ctx.Err(); err != nil {
			dstFile.Close()
			os.Remove(tmpDst)
			return fmt.Errorf("organize: copy %s -> %s cancelled: %w", src, dst, err)
		}
		n, readErr := srcFile.Read(buf)
		if n > 0 {
			if _, writeErr := dstFile.Write(buf[:n]); writeErr != nil {
				dstFile.Close()
				os.Remove(tmpDst)
				return fmt.Errorf("organize: copy %s -> %s: %w", src, dst, writeErr)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			dstFile.Close()
			os.Remove(tmpDst)
			return fmt.Errorf("organize: copy %s -> %s: %w", src, dst, readErr)
		}
	}
	if err := dstFile.Sync(); err != nil {
		dstFile.Close()
		os.Remove(tmpDst)
		return fmt.Errorf("organize: fsync %s: %w", tmpDst, err)
	}
	dstFile.Close()

	if err := os.Rename(tmpDst, dst); err != nil {
		os.Remove(tmpDst)
		return fmt.Errorf("organize: rename %s -> %s: %w", tmpDst, dst, err)
	}

	// Fsync the parent directory to ensure the rename is durable on crash.
	if dir, err := os.Open(filepath.Dir(dst)); err == nil {
		dir.Sync()
		dir.Close()
	}

	os.Remove(src)
	return nil
}

// CleanStaleTmpFiles removes leftover .udl-tmp files from a directory tree.
// Called on daemon startup to clean up from previous crashes.
func CleanStaleTmpFiles(roots ...string) int {
	var cleaned int
	for _, root := range roots {
		filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if !info.IsDir() && strings.HasSuffix(path, ".udl-tmp") {
				os.Remove(path)
				cleaned++
			}
			return nil
		})
	}
	return cleaned
}

// IsMediaFile returns true for common video file extensions.
// macOS "._" sidecars carry the video's extension but hold only metadata.
func IsMediaFile(path string) bool {
	if strings.HasPrefix(filepath.Base(path), "._") {
		return false
	}
	ext := strings.ToLower(filepath.Ext(path))
	return mediaExtensions[ext]
}

// IsSubtitleFile returns true for common subtitle file extensions.
func IsSubtitleFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return subtitleExtensions[ext]
}

// SanitizeTitle cleans a title for use in folder/file names.
// Removes characters that are problematic on filesystems: / \ : * ? " < > |
// Caps at 200 chars. May return empty string for empty input.
func SanitizeTitle(title string) string {
	result := strings.TrimSpace(problematicChars.Replace(title))
	return truncateBytes(result, 200)
}

// maxFilename leaves room under the filesystem's 255 bytes for the suffixes
// added later: ".en.srt" and the temporary name used while copying.
const maxFilename = 235

// truncateBytes cuts s to at most n bytes without splitting a character.
func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimRight(s[:n], " .")
}

// dotSeparated converts a space-separated title to dot-separated for filenames.
// Strips commas and periods since dots are the separator character.
func dotSeparated(title string) string {
	title = strings.NewReplacer(",", "", ".", "").Replace(title)
	return strings.Join(strings.Fields(title), ".")
}
