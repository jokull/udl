package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jokull/udl/internal/op"
	"github.com/jokull/udl/internal/ops"
)

const token = "0123456789abcdef0123456789abcdef"

type echoArgs struct {
	Link    string `arg:"link" doc:"A link"`
	Execute bool   `doc:"Do it"`
}
type echoReply struct{ Link string }

func echo(name string, remote bool, run func(*echoArgs) error) *op.Op {
	d := op.Def[echoArgs, echoReply]{
		Name: name, Short: "Echo", Class: op.Destroy,
		Run: func(_ context.Context, in *echoArgs) (*echoReply, error) { return &echoReply{in.Link}, run(in) },
		Render: func(w io.Writer, in *echoArgs, _ *echoReply) error {
			_, err := fmt.Fprint(w, "echo "+in.Link)
			return err
		},
	}
	if remote {
		d.Remote = op.AsIs[echoArgs]
	}
	return op.New(d)
}

func serve(t *testing.T, list []*op.Op) (*httptest.Server, string) {
	t.Helper()
	audit := filepath.Join(t.TempDir(), "state", "audit.jsonl")
	h, err := New(Config{Version: "test", PublicURL: "https://media.example/mcp", Token: token, Origins: []string{"agent.example"},
		Audit: &Audit{Path: audit}, Log: slog.New(slog.DiscardHandler)}, list)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s, audit
}

type withToken struct{}

func (withToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "bearer "+token)
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, s *httptest.Server) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: s.URL + "/mcp", HTTPClient: &http.Client{Transport: withToken{}}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func TestTools(t *testing.T) {
	s, audit := serve(t, []*op.Op{
		echo("nzb.echo", true, func(*echoArgs) error { return nil }),
		echo("nzb.local", false, func(*echoArgs) error { return nil }),
		echo("nzb.fail", true, func(*echoArgs) error { return errors.New(`Get "https://idx.example/get?apikey=SECRET": refused`) }),
		echo("nzb.panic", true, func(*echoArgs) error { panic("boom") }),
	})
	session := connect(t, s)
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != 3 {
		t.Fatalf("tools: %v, %v", tools, err)
	}

	call := func(name string, args map[string]any) (string, bool, any) {
		t.Helper()
		r, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return r.Content[0].(*mcp.TextContent).Text, r.IsError, r.StructuredContent
	}
	link := map[string]any{"link": "https://idx.example/get?apikey=SECRET"}
	if text, bad, data := call("nzb_echo", link); bad || !strings.HasPrefix(text, "echo https") || data == nil {
		t.Errorf("echo: %q %v %v", text, bad, data)
	}
	if text, bad, _ := call("nzb_echo", map[string]any{"link": "x", "lnik": "y"}); !bad || !strings.Contains(text, "unknown argument") {
		t.Errorf("misspelled argument: %q", text)
	}
	if text, bad, _ := call("nzb_panic", link); !bad || !strings.Contains(text, "internal error") {
		t.Errorf("panic: %q", text)
	}
	call("nzb_fail", link)
	if _, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "nzb_local", Arguments: link}); err == nil {
		t.Error("a local operation can be called")
	}

	log, err := os.ReadFile(audit)
	if err != nil || strings.Count(string(log), "\n") != 4 || strings.Contains(string(log), "SECRET") {
		t.Errorf("audit log: %v\n%s", err, log)
	}
	if info, _ := os.Stat(audit); info.Mode().Perm() != 0o600 {
		t.Errorf("audit log is %v", info.Mode())
	}
}

// Every real definition must make a tool the protocol accepts.
func TestRealTools(t *testing.T) {
	s, _ := serve(t, ops.All())
	tools, err := connect(t, s).ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	remote := 0
	for _, o := range ops.All() {
		if o.Remote {
			remote++
		}
	}
	if len(tools.Tools) != remote {
		t.Errorf("%d tools, want %d", len(tools.Tools), remote)
	}
}

func TestDoor(t *testing.T) {
	s, _ := serve(t, nil)
	for name, c := range map[string]struct {
		path, host, origin, auth string
		status                   int
	}{
		"health":            {"/healthz", "", "", "", 200},
		"root":              {"/", "", "", "", 200},
		"unknown page":      {"/x", "", "", "", 404},
		"no token":          {"/mcp", "", "", "", 401},
		"wrong token":       {"/mcp", "", "", "Bearer " + token + "x", 401},
		"wrong scheme":      {"/mcp", "", "", "Basic " + token, 401},
		"empty token":       {"/mcp", "", "", "Bearer ", 401},
		"public host":       {"/mcp", "media.example", "", "", 401},
		"other host":        {"/healthz", "evil.example", "", "", 403},
		"other origin":      {"/healthz", "", "https://evil.example", "", 403},
		"null origin":       {"/healthz", "", "null", "", 403},
		"allowed origin":    {"/healthz", "", "https://agent.example", "", 200},
		"token, bad host":   {"/mcp", "evil.example", "", "Bearer " + token, 403},
		"token, bad origin": {"/mcp", "", "https://evil.example", "Bearer " + token, 403},
	} {
		r, _ := http.NewRequest("GET", s.URL+c.path, nil)
		if c.host != "" {
			r.Host = c.host
		}
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.auth != "" {
			r.Header.Set("Authorization", c.auth)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != c.status {
			t.Errorf("%s: %d, want %d", name, resp.StatusCode, c.status)
		}
	}
	big, _ := http.NewRequest("POST", s.URL+"/mcp", strings.NewReader(`{"x":"`+strings.Repeat("a", maxRequest)+`"}`))
	big.Header.Set("Authorization", "Bearer "+token)
	big.Header.Set("Content-Type", "application/json")
	big.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(big)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Errorf("a huge request got %d", resp.StatusCode)
	}
	if _, err := New(Config{PublicURL: "https://x/mcp", Token: "short"}, nil); err == nil {
		t.Error("a short token was accepted")
	}
}

func TestLimiter(t *testing.T) {
	var l limiter
	now := time.Unix(6000, 0)
	for range requestsPerMinute {
		if !l.allow("a", now) {
			t.Fatal("refused too early")
		}
	}
	if l.allow("a", now) || !l.allow("b", now) || !l.allow("a", now.Add(time.Minute)) {
		t.Error("the limit is per client and minute")
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-For", "made-up, 10.0.0.1")
	if client(r) != "10.0.0.1" {
		t.Errorf("client %q can be forged", client(r))
	}
}
