package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/jokull/udl/internal/shadow"
)

func TestRebuildWarning(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		name string
		r    shadowRebuildResult
		want string
	}{
		{"checked recently, nothing changed", shadowRebuildResult{At: now.Add(-time.Hour), Report: shadow.RebuildReport{Items: 5}}, ""},
		{"failed", shadowRebuildResult{At: now.Add(-time.Hour), Err: "boom"}, "failed: boom"},
		{"loop stopped", shadowRebuildResult{At: now.Add(-72 * time.Hour)}, "not being picked up"},
	} {
		got := rebuildWarning(tc.r, now)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
