// Package mcpserver offers the operations of package ops to agents over MCP.
//
// It is reachable from the internet through a reverse proxy, so every request
// for /mcp must carry the bearer token, and only operations that opt in with
// Remote are offered.
package mcpserver

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jokull/udl/internal/op"
)

const (
	requestsPerMinute = 120
	maxRequest        = 128 << 10
	maxOutput         = 1 << 20
	minToken          = 32
)

// Config is what the server needs to know.
type Config struct {
	Version   string
	PublicURL string // the address agents use, such as https://host/mcp
	Token     string
	// Origins are sites whose browsers may call, besides the public host.
	Origins []string
	Audit   *Audit
	Log     *slog.Logger
}

// New returns the HTTP handler.
func New(cfg Config, ops []*op.Op) (http.Handler, error) {
	if len(cfg.Token) < minToken {
		return nil, fmt.Errorf("the MCP token must have at least %d characters", minToken)
	}
	public, err := url.Parse(cfg.PublicURL)
	if err != nil || public.Hostname() == "" {
		return nil, fmt.Errorf("the public address %q is not a URL", cfg.PublicURL)
	}
	hosts := map[string]bool{public.Hostname(): true, "localhost": true, "127.0.0.1": true}
	origins := map[string]bool{public.Hostname(): true, "localhost": true, "127.0.0.1": true}
	for _, o := range cfg.Origins {
		origins[o] = true
	}

	server := newServer(cfg, ops)
	tools := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		DisableLocalhostProtection: true, // the host is checked below, and is public
		MaxRequestBodyBytes:        maxRequest,
	})
	want := sha256.Sum256([]byte(cfg.Token))
	var limit limiter

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]any{"ok": true, "service": "udl", "version": cfg.Version})
	})
	mux.HandleFunc("/{$}", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]any{"name": "UDL", "transport": "streamable-http", "endpoint": "/mcp", "authentication": "bearer"})
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if !limit.allow(client(r), time.Now()) {
			w.Header().Set("Retry-After", "60")
			reply(w, http.StatusTooManyRequests, map[string]any{"error": "rate_limited"})
			return
		}
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		got := sha256.Sum256([]byte(token))
		if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			cfg.Log.Warn("mcp: refused a request without the right token", "client", client(r), "agent", r.UserAgent(), "has_token", token != "")
			w.Header().Set("WWW-Authenticate", `Bearer realm="udl"`)
			reply(w, http.StatusUnauthorized, map[string]any{"error": "invalid_token"})
			return
		}
		tools.ServeHTTP(w, r)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusNotFound, map[string]any{"error": "not_found"})
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hosts[hostname(r.Host)] {
			reply(w, http.StatusForbidden, map[string]any{"error": "invalid_host"})
			return
		}
		if o := r.Header.Get("Origin"); o != "" {
			if u, err := url.Parse(o); err != nil || !origins[u.Hostname()] {
				reply(w, http.StatusForbidden, map[string]any{"error": "invalid_origin"})
				return
			}
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func newServer(cfg Config, ops []*op.Op) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "udl", Version: cfg.Version}, &mcp.ServerOptions{
		Instructions: "Manages a personal media library: movies, series, downloads, Plex and shadow libraries. " +
			"Tools that delete describe what they would do unless execute is true: show that to the user before you set it. " +
			"The few that act at once say so.",
	})
	for _, o := range ops {
		if !o.Remote {
			continue
		}
		description := o.Description()
		if o.Class == op.Destroy && !o.Planned() {
			description += "\n\nActs at once: there is no dry run."
		}
		destroys, closed := o.Class == op.Destroy, false
		s.AddTool(&mcp.Tool{
			Name:        o.ToolName(),
			Description: description,
			InputSchema: o.Schema(),
			Annotations: &mcp.ToolAnnotations{
				ReadOnlyHint:    o.Class == op.Read,
				DestructiveHint: &destroys,
				IdempotentHint:  o.Class == op.Read,
				OpenWorldHint:   &closed,
			},
		}, call(cfg, o))
	}
	return s
}

// call runs one operation. A failure is a result the agent can read, not a
// protocol error.
func call(cfg Config, o *op.Op) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (_ *mcp.CallToolResult, _ error) {
		start := time.Now()
		text, data, err := run(ctx, o, req.Params.Arguments)
		if err := cfg.Audit.record(o.ToolName(), req.Params.Arguments, err, time.Since(start)); err != nil {
			cfg.Log.Error("mcp: write audit log", "error", err)
		}
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: o.Name + ": " + err.Error()}}}, nil
		}
		if len(text) > maxOutput {
			text = strings.ToValidUTF8(text[:maxOutput], "") + "\n[cut: too long]"
		}
		result := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
		if len(data) <= maxOutput {
			result.StructuredContent = json.RawMessage(data)
		}
		return result, nil
	}
}

func run(ctx context.Context, o *op.Op, args []byte) (text string, data []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("internal error: %v", p)
		}
	}()
	return o.Call(ctx, args)
}

func reply(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func hostname(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return host
	}
	return hostport
}

// client is the caller's address: the last one in X-Forwarded-For is the one
// our own proxy saw, the others are whatever the caller claims.
func client(r *http.Request) string {
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		return strings.TrimSpace(f[strings.LastIndex(f, ",")+1:])
	}
	return hostname(r.RemoteAddr)
}

// limiter counts requests per client in the current minute.
type limiter struct {
	mu     sync.Mutex
	minute int64
	counts map[string]int
}

func (l *limiter) allow(client string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if minute := now.Unix() / 60; minute != l.minute || l.counts == nil {
		l.minute, l.counts = minute, map[string]int{}
	}
	l.counts[client]++
	return l.counts[client] <= requestsPerMinute
}
