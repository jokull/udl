package shadow

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/jokull/udl/internal/rangefetch"
)

// A Plex server that scans a file while it is still being copied records the
// size it had at that moment and keeps it until its next analysis. The shadow
// refuses a file whose size is not the promised one, so such a title was
// listed but could not be played, and every rebuild repeated the wrong size.
// The file server knows better: ask it about everything new, and again while
// the title is recent, because the copy may still have been running.

const (
	// settleFor is how long a new file's size is checked on every rebuild.
	settleFor = 48 * time.Hour
	// sizeCheckBudget bounds the whole check: a slow friend must not hold up
	// a rebuild. What is left unchecked is checked next time.
	sizeCheckBudget  = 3 * time.Minute
	sizeCheckTimeout = 15 * time.Second
	// sizeCheckParallel is low because a friend's server answers 503 to a
	// burst: eight at a time had one in fifty refused.
	sizeCheckParallel = 2
)

// sizeProbe returns the size a file's server reports for it.
type sizeProbe func(ctx context.Context, url string) (int64, error)

func probeSize(ctx context.Context, url string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, sizeCheckTimeout)
	defer cancel()
	res, err := rangefetch.New(http.DefaultClient).Probe(ctx, url)
	return res.Size, err
}

// partKey names a remote file regardless of the address it is reached at.
func partKey(it *Item) string {
	if u, err := url.Parse(it.URL); err == nil {
		return it.Source + "\x00" + u.Path
	}
	return it.Source + "\x00" + it.URL
}

// CheckSizes corrects next's file sizes; Rebuild does it by itself.
func CheckSizes(ctx context.Context, prev, next *Manifest) { checkSizes(ctx, prev, next, probeSize) }

// CorrectSize records the real size of the file at rawURL in a shadow's
// manifest and returns the title it changed, "" if none. A rebuild that writes in
// the same instant may win; the next read of the file then reports it again.
func CorrectSize(name, rawURL string, size int64) (path string, err error) {
	m, err := LoadManifest(name)
	if err != nil {
		return "", err
	}
	for i := range m.Items {
		it := &m.Items[i]
		if it.URL != rawURL || it.Size == size {
			continue
		}
		m.Stats.TotalSize += size - it.Size
		it.Size, it.AddedAt = size, time.Now()
		path = it.VirtualPath
	}
	if path == "" {
		return "", nil
	}
	return path, WriteManifest(m)
}

// checkSizes replaces the sizes Plex reports with the real ones for items that
// are new, recent, or disagree with prev. A file that cannot be asked about
// keeps the size prev had for it, which may be an earlier correction.
func checkSizes(ctx context.Context, prev, next *Manifest, probe sizeProbe) {
	known := make(map[string]*Item)
	if prev != nil {
		for i := range prev.Items {
			known[partKey(&prev.Items[i])] = &prev.Items[i]
		}
	}
	ctx, cancel := context.WithTimeout(ctx, sizeCheckBudget)
	defer cancel()
	slots := make(chan struct{}, sizeCheckParallel)
	var wg sync.WaitGroup
	for i := range next.Items {
		it := &next.Items[i]
		old := known[partKey(it)]
		if old != nil && old.Size == it.Size && next.BuiltAt.Sub(old.AddedAt) > settleFor {
			continue
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			size, err := probe(ctx, it.URL)
			switch {
			case err == nil && size > 0:
				it.Size = size
			case old != nil:
				it.Size = old.Size
			}
		})
	}
	wg.Wait()
	next.Stats.TotalSize = 0
	for i := range next.Items {
		next.Stats.TotalSize += next.Items[i].Size
	}
}
