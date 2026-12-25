package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/jokull/udl/internal/mcpserver"
	"github.com/jokull/udl/internal/ops"
)

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Offer the commands to agents over MCP",
	Long: `Serves the commands as MCP tools over HTTP, for a reverse proxy to publish.

Every request needs the bearer token, from UDL_MCP_TOKEN or else the login
keychain: security add-generic-password -a "$USER" -s udl-mcp-token -w

Settings, from the environment:
  UDL_MCP_HOST        address to listen on (127.0.0.1)
  UDL_MCP_PORT        port to listen on (9877)
  UDL_MCP_PUBLIC_URL  address agents use (http://localhost:PORT/mcp)
  UDL_MCP_ORIGINS     sites whose pages may call, separated by commas
  UDL_MCP_DOWNLOADS   the only folder that library import may read and nzb grab
                      may write; without it agents have neither`,
	Args: cobra.NoArgs,
	RunE: runMCP,
}

func runMCP(cmd *cobra.Command, _ []string) error {
	cmd.SilenceUsage = true
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	token, err := mcpToken()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	port := cmp.Or(os.Getenv("UDL_MCP_PORT"), "9877")
	cfg := mcpserver.Config{
		Version:   version,
		PublicURL: cmp.Or(os.Getenv("UDL_MCP_PUBLIC_URL"), "http://localhost:"+port+"/mcp"),
		Token:     token,
		Audit:     &mcpserver.Audit{Path: filepath.Join(home, ".local/state/udl-mcp/audit.jsonl")},
		Log:       log,
	}
	if o := os.Getenv("UDL_MCP_ORIGINS"); o != "" {
		cfg.Origins = strings.Split(o, ",")
	}
	handler, err := mcpserver.New(cfg, ops.All())
	if err != nil {
		return err
	}
	// Calls may take an hour, so only the headers have a deadline.
	srv := &http.Server{
		Addr:              net.JoinHostPort(cmp.Or(os.Getenv("UDL_MCP_HOST"), "127.0.0.1"), port),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Info("mcp: listening", "address", srv.Addr, "public", cfg.PublicURL, "version", version)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func mcpToken() (string, error) {
	if token := os.Getenv("UDL_MCP_TOKEN"); token != "" {
		return token, nil
	}
	out, err := exec.Command("/usr/bin/security", "find-generic-password", "-a", os.Getenv("USER"), "-s", "udl-mcp-token", "-w").Output()
	if err != nil {
		return "", fmt.Errorf("no MCP token: set UDL_MCP_TOKEN, or add udl-mcp-token to the login keychain (see 'udl mcp --help')")
	}
	return strings.TrimSpace(string(out)), nil
}
