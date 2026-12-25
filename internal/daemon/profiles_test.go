package daemon

import (
	"os"
	"strings"
	"testing"

	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/quality"
)

const anyNum = database.AnyNumber

func profileTestSeries(t *testing.T, db *database.DB) int64 {
	t.Helper()
	id, err := db.AddSeries(224377, 1, "", "Harry Potter", 2026, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for ep := 1; ep <= 2; ep++ {
		if err := db.AddEpisode(id, 1, ep, "", "2026-12-25"); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func setProfile(t *testing.T, s *Service, season, episode int, profile string) SeriesProfileReply {
	t.Helper()
	var reply SeriesProfileReply
	if err := s.SeriesProfile(&SeriesProfileArgs{
		Series: MediaRef{TmdbID: 224377}, Season: season, Episode: episode, Change: true, Profile: profile,
	}, &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestMostSpecificProfileWins(t *testing.T) {
	s, db := grabTestService(t)
	id := profileTestSeries(t, db)
	other, _ := db.AddSeries(2, 2, "", "Other", 2020, "", "")
	setProfile(t, s, anyNum, anyNum, "4k-only")
	setProfile(t, s, 2, anyNum, "720p")
	setProfile(t, s, 1, 2, "remux")

	for _, tc := range []struct {
		series          int64
		season, episode int
		want            string
	}{
		{id, 1, 1, "4k-only"},
		{id, 1, 2, "remux"},
		{id, 2, 9, "720p"}, // not announced yet: still covered
		{id, 0, 1, "4k-only"},
		{other, 1, 1, ""},
	} {
		got, err := db.EpisodeProfile(tc.series, tc.season, tc.episode)
		if err != nil || got != tc.want {
			t.Errorf("S%02dE%02d = %q, %v; want %q", tc.season, tc.episode, got, err, tc.want)
		}
	}

	// Lifting one level falls back to the next, not to the config.
	reply := setProfile(t, s, 1, 2, "")
	if got, _ := db.EpisodeProfile(id, 1, 2); got != "4k-only" || len(reply.Overrides) != 2 {
		t.Errorf("after lifting: %q, %+v", got, reply.Overrides)
	}
	if s.cfg.Prefs != viabilityTestConfig().Prefs {
		t.Error("overrides must not change the daemon's own config")
	}
	if err := db.RemoveSeries(id); err != nil {
		t.Fatalf("RemoveSeries: %v", err)
	}
	if left, _ := db.ProfileOverrides(id); len(left) != 0 {
		t.Errorf("overrides outlived the series: %+v", left)
	}
}

func TestBadProfileChangesAreRefused(t *testing.T) {
	s, db := grabTestService(t)
	id := profileTestSeries(t, db)
	for _, args := range []SeriesProfileArgs{
		{Season: anyNum, Episode: anyNum, Profile: "8k"},
		{Season: anyNum, Episode: 1, Profile: "4k"},
		{Season: 1, Episode: 99, Profile: "4k"},
		{Season: -5, Episode: anyNum, Profile: "4k"},
	} {
		args.Series, args.Change = MediaRef{TmdbID: 224377}, true
		if err := s.SeriesProfile(&args, &SeriesProfileReply{}); err == nil {
			t.Errorf("%+v was accepted", args)
		}
	}
	if got, _ := db.ProfileOverrides(id); len(got) != 0 {
		t.Errorf("stored %+v", got)
	}
}

func TestOverrideMakesWantedEpisodesDue(t *testing.T) {
	s, db := grabTestService(t)
	id := profileTestSeries(t, db)
	for ep := 1; ep <= 2; ep++ {
		e, _ := db.FindEpisode(id, 1, ep)
		if err := db.UpdateEpisodeSearchedAt(e.ID); err != nil {
			t.Fatal(err)
		}
	}
	setProfile(t, s, 1, 1, "4k-only")
	eps, _ := db.EpisodesForSeries(id)
	if eps[0].LastSearchedAt.Valid || !eps[1].LastSearchedAt.Valid {
		t.Errorf("last searched = %v, %v; want only E01 cleared", eps[0].LastSearchedAt, eps[1].LastSearchedAt)
	}
}

// 4k-only must wait when only 1080p is posted, and take 4K when it arrives,
// whether the scorer or the LLM is choosing. Its neighbours keep the default.
func TestGrabFollowsTheEpisodesProfile(t *testing.T) {
	const hd = "Harry.Potter.S01E01.1080p.WEB-DL.H265-HD"
	const uhd = "Harry.Potter.S01E01.2160p.WEB-DL.H265-UHD"
	for _, llm := range []bool{false, true} {
		s, db := grabTestService(t)
		prompt := ""
		if llm {
			prompt = fakeLLM(t, s)
		}
		id := profileTestSeries(t, db)
		setProfile(t, s, 1, 1, "4k-only")
		grab := func(ep int, titles ...string) bool {
			e, _ := db.FindEpisode(id, 1, ep)
			ok, err := s.GrabBest(scoredTitles(s, titles...), GrabContext{
				Category: "episode", MediaID: e.ID, Title: "Harry Potter", Season: 1, Episode: ep,
			})
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		if grab(1, hd) {
			t.Errorf("llm=%v: took 1080p under 4k-only", llm)
		}
		if !grab(1, hd, uhd) {
			t.Errorf("llm=%v: did not take 4K", llm)
		}
		if llm {
			if text, _ := os.ReadFile(prompt); !strings.Contains(string(text), "Quality profile: 4k-only (min: WEBDL-2160p") {
				t.Errorf("prompt names the wrong profile:\n%s", text)
			}
		}
		if !grab(2, uhd, hd) {
			t.Errorf("llm=%v: E02 should follow the default", llm)
		}
		items, _ := db.PendingMedia()
		got := map[int]string{}
		for _, it := range items {
			got[it.EpisodeNum] = it.NzbName.String
		}
		if got[1] != uhd || got[2] != hd {
			t.Errorf("llm=%v: grabbed %v", llm, got)
		}
	}
}

func TestSearchScoresForTheOverride(t *testing.T) {
	s, db := grabTestService(t)
	id := profileTestSeries(t, db)
	setProfile(t, s, anyNum, anyNum, "4k-only")
	cfg, err := s.episodeConfig(id, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Prefs.Min != quality.WEBDL2160p || cfg.Prefs.Preferred != quality.WEBDL2160p {
		t.Errorf("prefs = %+v", cfg.Prefs)
	}
}
