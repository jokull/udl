package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/migrate"
	"github.com/jokull/udl/internal/tmdb"
)

var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Create a starter config file",
	Long:  "Creates ~/.config/udl/config.toml with a documented template. Will not overwrite an existing file.",
	RunE:  runInit,
}

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Import media from Sonarr/Radarr",
}

var migrateRadarrCmd = &cobra.Command{
	Use:   "radarr",
	Short: "Import movies from Radarr",
	Long:  "Fetches all monitored movies from Radarr and adds them to UDL.\nDry-run by default; use --execute to write to the database.",
	RunE:  runMigrateRadarr,
}

var migrateSonarrCmd = &cobra.Command{
	Use:   "sonarr",
	Short: "Import series from Sonarr",
	Long:  "Fetches all monitored series from Sonarr, resolves TVDB→TMDB IDs,\nand adds series + episodes to UDL.\nDry-run by default; use --execute to write to the database.",
	RunE:  runMigrateSonarr,
}

func init() {
	migrateRadarrCmd.Flags().String("url", "", "Radarr base URL (e.g. http://localhost:7878)")
	migrateRadarrCmd.Flags().String("apikey", "", "Radarr API key")
	migrateRadarrCmd.Flags().Bool("execute", false, "Actually write to database (default is dry-run)")
	migrateRadarrCmd.MarkFlagRequired("url")
	migrateRadarrCmd.MarkFlagRequired("apikey")
	migrateSonarrCmd.Flags().String("url", "", "Sonarr base URL (e.g. http://localhost:8989)")
	migrateSonarrCmd.Flags().String("apikey", "", "Sonarr API key")
	migrateSonarrCmd.Flags().Bool("execute", false, "Actually write to database (default is dry-run)")
	migrateSonarrCmd.MarkFlagRequired("url")
	migrateSonarrCmd.MarkFlagRequired("apikey")
	migrateCmd.AddCommand(migrateRadarrCmd, migrateSonarrCmd)
}

func runInit(cmd *cobra.Command, args []string) error {
	p, err := config.Path()
	if err != nil {
		return err
	}

	// Don't overwrite existing config.
	if _, err := os.Stat(p); err == nil {
		return fmt.Errorf("config already exists at %s\nEdit it directly or run: udl config check", p)
	}

	// Create config directory.
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}

	if err := os.WriteFile(p, []byte(configTemplate), 0o600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}

	fmt.Printf("Created %s\n\n", p)
	fmt.Println("Next steps:")
	fmt.Println("  1. Edit the config file and fill in your credentials")
	fmt.Println("  2. Run: udl config check")
	fmt.Println("  3. Run: udl daemon")
	return nil
}

const configTemplate = `# UDL configuration
# Docs: https://github.com/jokull/udl

# ── Library paths (where Plex/Jellyfin reads from) ──
[library]
tv = ""      # e.g. "/media/tv" or "/Users/you/Plex/media/tv"
movies = ""  # e.g. "/media/movies" or "/Users/you/Plex/media/movies"

# ── Working directories (temporary, can be on a different drive) ──
[paths]
incomplete = ""  # active downloads
complete = ""    # post-processed, before import to library

# ── Quality profile ──
# Presets: "720p", "1080p" (default), "4k", "4k-only", "remux"
# Or set min/preferred/upgrade_until individually.
[quality]
profile = "1080p"
# must_not_contain = ["CAM", "HDTS", "TELECINE"]
# preferred_words = ["FLUX", "NTb"]
# preferred_codecs = ["hevc", "h264"]   # bonus score for releases using these codecs
# blocked_codecs = ["av1"]              # hard-reject releases using these codecs

# ── TMDB (required) ──
# Get a free API key at https://www.themoviedb.org/settings/api
[tmdb]
apikey = ""

# ── Usenet providers ──
# At least one provider is required. Most providers offer plans at
# https://www.reddit.com/r/usenet/wiki/providers
[[usenet.providers]]
name = ""          # e.g. "newshosting"
host = ""          # e.g. "news.newshosting.com"
port = 563
tls = true
username = ""
password = ""
connections = 20   # check your plan's limit
# level = 0        # 0 = primary (default), 1+ = fill/backup

# ── Indexers (Newznab-compatible) ──
# At least one indexer is required. Popular options:
# DOGnzb, NZBgeek, Nzb.su, omgwtfnzbs
[[indexers]]
name = ""      # e.g. "DOGnzb"
url = ""       # e.g. "https://api.dognzb.cr"
apikey = ""

# ── Optional: Plex integration ──
# Check friends' servers before downloading. Get your token:
# https://support.plex.tv/articles/204059436-finding-an-authentication-token-x-plex-token/
# [plex]
# token = ""
# watchlist = true  # add new Universal Watchlist gaps; existing Plex/friend copies are skipped

# ── Optional: Web UI ──
# [web]
# port = 9876   # 0 = disabled (default)
# bind = "127.0.0.1"

# ── Optional: Usenet retention ──
# [usenet]
# retention_days = 4000  # reject articles older than this
`

func openDBDirect() (*database.DB, error) {
	dataDir, err := config.DataDir()
	if err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dataDir, "udl.db")
	return database.Open(dbPath)
}

func runMigrateRadarr(cmd *cobra.Command, args []string) error {
	url, _ := cmd.Flags().GetString("url")
	apiKey, _ := cmd.Flags().GetString("apikey")
	execute, _ := cmd.Flags().GetBool("execute")

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	db, err := openDBDirect()
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	mode := "dry-run"
	if execute {
		mode = "execute"
	}
	fmt.Printf("migrating from Radarr (%s) [%s]\n\n", url, mode)

	res, err := migrate.RunRadarr(db, url, apiKey, execute, log)
	if err != nil {
		return err
	}

	fmt.Printf("\nresults: %d added, %d skipped, %d with files, %d wanted\n",
		res.Added, res.Skipped, res.Files, res.Wanted)
	if len(res.Errors) > 0 {
		fmt.Printf("errors (%d):\n", len(res.Errors))
		for _, e := range res.Errors {
			fmt.Printf("  %s\n", e)
		}
	}
	if !execute && res.Added > 0 {
		fmt.Println("\nuse --execute to write to database")
	}
	return nil
}

func runMigrateSonarr(cmd *cobra.Command, args []string) error {
	url, _ := cmd.Flags().GetString("url")
	apiKey, _ := cmd.Flags().GetString("apikey")
	execute, _ := cmd.Flags().GetBool("execute")

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config (need TMDB API key): %w", err)
	}

	tmdbClient, err := tmdb.New(cfg.TMDB.APIKey)
	if err != nil {
		return fmt.Errorf("init TMDB client: %w", err)
	}

	db, err := openDBDirect()
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	mode := "dry-run"
	if execute {
		mode = "execute"
	}
	fmt.Printf("migrating from Sonarr (%s) [%s]\n\n", url, mode)

	res, err := migrate.RunSonarr(db, tmdbClient, url, apiKey, execute, log)
	if err != nil {
		return err
	}

	fmt.Printf("\nresults: %d series added, %d skipped, %d episode files, %d episodes wanted\n",
		res.Added, res.Skipped, res.Files, res.Wanted)
	if len(res.Errors) > 0 {
		fmt.Printf("errors (%d):\n", len(res.Errors))
		for _, e := range res.Errors {
			fmt.Printf("  %s\n", e)
		}
	}
	if !execute && res.Added > 0 {
		fmt.Println("\nuse --execute to write to database")
	}
	return nil
}
