package daemon

import (
	"fmt"
	"strings"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/quality"
)

// SeriesProfileArgs shows or changes a series' quality profile overrides.
type SeriesProfileArgs struct {
	TmdbID  int
	Title   string
	Season  int // database.AnyNumber for the whole series
	Episode int // database.AnyNumber for the whole season
	Change  bool
	Profile string // with Change: the new profile, or "" to remove the override
}

// SeriesProfileReply lists the overrides in force after any change.
type SeriesProfileReply struct {
	Title     string
	Year      int
	Default   string
	Overrides []database.ProfileOverride
}

// SeriesProfile shows, sets or removes a quality profile override.
func (s *Service) SeriesProfile(args *SeriesProfileArgs, reply *SeriesProfileReply) error {
	series, err := s.resolveSeries(args.TmdbID, args.Title)
	if err != nil {
		return fmt.Errorf("SeriesProfile: %w", err)
	}
	if args.Change {
		if err := s.setSeriesProfile(series, args); err != nil {
			return fmt.Errorf("SeriesProfile: %w", err)
		}
	}
	reply.Title = series.Title
	reply.Year = series.Year
	reply.Default = profileLabel(s.cfg)
	if reply.Overrides, err = s.db.ProfileOverrides(series.ID); err != nil {
		return fmt.Errorf("SeriesProfile: %w", err)
	}
	return nil
}

func (s *Service) setSeriesProfile(series *database.Series, args *SeriesProfileArgs) error {
	if args.Season < database.AnyNumber || args.Episode < database.AnyNumber {
		return fmt.Errorf("season and episode cannot be negative")
	}
	if args.Episode != database.AnyNumber && args.Season == database.AnyNumber {
		return fmt.Errorf("an episode needs a season")
	}
	if args.Profile != "" {
		if _, ok := quality.LookupProfile(args.Profile); !ok {
			return fmt.Errorf("unknown quality profile %q (available: %s)",
				args.Profile, strings.Join(quality.ProfileNames(), ", "))
		}
		if args.Episode != database.AnyNumber {
			ep, err := s.db.FindEpisode(series.ID, args.Season, args.Episode)
			if err != nil {
				return err
			}
			if ep == nil {
				return fmt.Errorf("%s has no S%02dE%02d", series.Title, args.Season, args.Episode)
			}
		}
	}
	if err := s.db.SetProfileOverride(series.ID, database.ProfileOverride{
		Season: args.Season, Episode: args.Episode, Profile: args.Profile,
	}); err != nil {
		return err
	}
	s.log.Info("quality profile override changed", "series", series.Title,
		"season", args.Season, "episode", args.Episode, "profile", args.Profile)
	return nil
}

// profileLabel names the configured profile, which may be custom tiers.
func profileLabel(cfg *config.Config) string {
	if cfg.Quality.Profile != "" {
		return cfg.Quality.Profile
	}
	return fmt.Sprintf("%s to %s", cfg.Prefs.Min, cfg.Prefs.UpgradeUntil)
}

// episodeConfig is the config to search and grab an episode with: the daemon's
// own, with the quality range swapped if an override covers the episode.
//
// Errors are returned rather than falling back to the default, which would
// download the quality the override exists to avoid.
func (s *Service) episodeConfig(seriesID int64, season, episode int) (*config.Config, error) {
	name, err := s.db.EpisodeProfile(seriesID, season, episode)
	if err != nil {
		return nil, fmt.Errorf("quality profile override: %w", err)
	}
	if name == "" {
		return s.cfg, nil
	}
	profile, ok := quality.LookupProfile(name)
	if !ok {
		return nil, fmt.Errorf("quality profile override: unknown profile %q", name)
	}
	cfg := *s.cfg
	cfg.Quality.Profile = name
	cfg.Prefs = profile.Prefs
	return &cfg, nil
}

// configFor is episodeConfig for a grab. Movies have no overrides.
func (s *Service) configFor(ctx GrabContext) (*config.Config, error) {
	if ctx.Category != "episode" {
		return s.cfg, nil
	}
	ep, err := s.db.GetEpisode(ctx.MediaID)
	if err != nil {
		return nil, fmt.Errorf("quality profile override: episode %d: %w", ctx.MediaID, err)
	}
	return s.episodeConfig(ep.SeriesID, ep.Season, ep.Episode)
}
