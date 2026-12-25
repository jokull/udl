package mcpserver

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Audit appends one line per tool call to a file.
type Audit struct {
	Path string
	mu   sync.Mutex
}

func (a *Audit) record(tool string, args []byte, failed error, took time.Duration) error {
	entry := map[string]any{
		"timestamp": time.Now().UTC().Format(time.RFC3339), "tool": tool, "input": redact(args),
		"ok": failed == nil, "durationMs": took.Milliseconds(),
	}
	if failed != nil {
		entry["error"] = shorten(failed.Error())
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(a.Path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(a.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// redact keeps the arguments readable but drops the query of links, which
// holds the indexer's API key.
func redact(args []byte) map[string]any {
	var in map[string]any
	if json.Unmarshal(args, &in) != nil {
		return nil
	}
	for name, value := range in {
		if s, ok := value.(string); ok {
			in[name] = shorten(s)
		}
	}
	return in
}

func shorten(s string) string {
	words := strings.Split(s, " ")
	for i, word := range words {
		if !strings.Contains(word, "://") {
			continue
		}
		words[i] = "[link]"
		if u, err := url.Parse(strings.Trim(word, `":`)); err == nil {
			words[i] = u.Scheme + "://" + u.Host + u.Path
		}
	}
	if s = strings.Join(words, " "); len(s) > 300 {
		s = strings.ToValidUTF8(s[:300], "") + "…"
	}
	return s
}
