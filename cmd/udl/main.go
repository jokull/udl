package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/daemon"
	"github.com/jokull/udl/internal/database"
	"github.com/jokull/udl/internal/logging"
	"github.com/jokull/udl/internal/op"
	"github.com/jokull/udl/internal/ops"
)

// Set by goreleaser ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

var rootCmd = &cobra.Command{
	Use:   "udl",
	Short: "Usenet Download Layer",
	Long:  "A single binary replacing Sonarr + Radarr + NZBGet for Usenet media automation.",
}

var daemonCmd = &cobra.Command{
	Use:   "daemon",
	Short: "Start the UDL daemon",
	RunE:  runDaemon,
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print version information",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Printf("udl %s (%s) built %s\n", version, commit, date)
	},
}

func init() {
	daemonCmd.Flags().String("log-file", "", "Log file to keep bounded (default ~/Library/Logs/udl.log)")
	rootCmd.AddCommand(daemonCmd, mcpCmd, versionCmd, initCmd, migrateCmd, shadowCmd)
}

// Every other command is an operation, defined in internal/ops and shared with
// the MCP server. What is here starts a process, needs a terminal, or prepares
// an install.
func main() {
	op.AddCommands(rootCmd, ops.All())
	for name, short := range ops.Groups {
		if cmd, _, err := rootCmd.Find([]string{name}); err == nil && cmd != rootCmd {
			cmd.Short = short
		}
	}
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

// rotateShadowLogs bounds the shadow agents' log files, which launchd holds open
// on their behalf. It rotates immediately, then on the same interval as the
// daemon's own log.
func rotateShadowLogs(ctx context.Context, dir string, log *slog.Logger) {
	rotate := func() {
		for _, p := range logging.ShadowLogPaths(dir) {
			rotated, err := (&logging.Rotator{Path: p}).Rotate()
			switch {
			case err != nil:
				log.Warn("shadow log rotation failed", "path", p, "error", err)
			case rotated:
				log.Info("rotated shadow log", "path", p, "backup", p+".1")
			}
		}
	}
	rotate()

	ticker := time.NewTicker(logging.DefaultInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rotate()
		}
	}
}

// defaultLogPath is where launchd redirects the daemon's output, and therefore
// the file that must be kept from growing without bound.
func defaultLogPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Library", "Logs", "udl.log")
}

func runDaemon(cmd *cobra.Command, args []string) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("validate config: %w", err)
	}

	dataDir, err := config.DataDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}

	dbPath := filepath.Join(dataDir, "udl.db")
	db, err := database.Open(dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	log.Info("starting udl daemon",
		"db", dbPath,
		"tv", cfg.Library.TV,
		"movies", cfg.Library.Movies,
		"providers", len(cfg.Usenet.Providers),
		"indexers", len(cfg.Indexers),
		"quality", cfg.Quality.Profile,
	)

	// Context cancelled on SIGINT/SIGTERM for clean shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Keep the log file bounded. launchd holds it open (the plist redirects
	// stdout and stderr here), so it is truncated in place rather than renamed —
	// see internal/logging for why that distinction matters.
	logPath, _ := cmd.Flags().GetString("log-file")
	if logPath == "" {
		logPath = defaultLogPath()
	}
	rotator := &logging.Rotator{
		Path: logPath,
		Notify: func(backup string) {
			log.Info("rotated log file", "path", logPath, "backup", backup)
		},
	}
	go rotator.Run(ctx)

	// The shadow agents' logs are rotated from here for the same reason, and
	// because they cannot be restarted cheaply: their NFS file handles live only
	// in memory, so a restart turns every handle the client holds into ESTALE
	// and drops whatever is streaming. Bounding the file from outside avoids
	// touching them at all.
	go rotateShadowLogs(ctx, filepath.Dir(logPath), log)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		log.Info("received signal, shutting down gracefully", "signal", sig)
		cancel()
		// Second signal forces immediate exit.
		sig = <-sigCh
		log.Error("received second signal, forcing exit", "signal", sig)
		os.Exit(1)
	}()

	return daemon.ServeWithContext(ctx, cfg, db, log)
}
