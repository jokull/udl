package shadow

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// The production failure: a friend's Plex listed a film at the size it had
// halfway through being copied, and no rebuild ever corrected it.
func TestCheckSizesCorrectsWhatPlexGotWrong(t *testing.T) {
	now := time.Now()
	at := func(url string, size int64, age time.Duration) Item {
		return Item{URL: url, Source: "Vader", Size: size, AddedAt: now.Add(-age)}
	}
	const old = 30 * 24 * time.Hour
	real := map[string]int64{
		"http://new/1/file.mkv?t=x":       642,
		"http://new/recent/file.mkv?t=x":  900,
		"http://new/correct/file.mkv?t=x": 700,
	}
	prev := &Manifest{Items: []Item{
		at("http://old/settled/file.mkv", 100, old), // same file, the friend's address moved
		at("http://new/recent/file.mkv", 200, time.Hour),
		at("http://new/correct/file.mkv", 700, old), // corrected by an earlier rebuild
		at("http://new/down/file.mkv", 800, old),    // likewise, but its server is down now
	}}
	next := &Manifest{BuiltAt: now, Items: []Item{
		at("http://new/settled/file.mkv?t=x", 100, 0),
		at("http://new/recent/file.mkv?t=x", 200, 0),
		at("http://new/correct/file.mkv?t=x", 300, 0),
		at("http://new/down/file.mkv?t=x", 400, 0),
		at("http://new/1/file.mkv?t=x", 283, 0),
		at("http://new/unknown/file.mkv?t=x", 50, 0), // new, cannot be asked about
	}}
	var mu sync.Mutex
	asked := map[string]bool{}
	checkSizes(context.Background(), prev, next, func(_ context.Context, url string) (int64, error) {
		mu.Lock()
		defer mu.Unlock()
		asked[url] = true
		if size, ok := real[url]; ok {
			return size, nil
		}
		return 0, errors.New("down")
	})
	var total int64
	for i, want := range []int64{100, 900, 700, 800, 642, 50} {
		if got := next.Items[i].Size; got != want {
			t.Errorf("%s: size %d, want %d", next.Items[i].URL, got, want)
		}
		total += want
	}
	if asked["http://new/settled/file.mkv?t=x"] {
		t.Error("asked about a settled file")
	}
	if next.Stats.TotalSize != total {
		t.Errorf("total %d, want %d", next.Stats.TotalSize, total)
	}
}
