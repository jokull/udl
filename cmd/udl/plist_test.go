package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The shadow agent's plist deliberately carries no log-file flag.
//
// An agent rotating its own log could only change how it does so by restarting.
// The daemon rotates the shadow logs from outside instead.
func TestShadowPlistCarriesNoLogFlag(t *testing.T) {
	plist := shadowPlist("com.jokull.udl-shadow-tv", "/usr/local/bin/udl", "tv", "/Users/example")
	logPath := filepath.Join("/Users/example", "Library", "Logs", "com.jokull.udl-shadow-tv.log")

	if strings.Contains(plist, "--log-file") {
		t.Error("shadow plist passes --log-file, which would require restarting the mount to take effect")
	}
	// The streams are still redirected to the file the daemon rotates.
	if n := strings.Count(plist, "<string>"+logPath+"</string>"); n != 2 {
		t.Errorf("log path appears %d times, want 2 (both redirects)", n)
	}
}

func TestDefaultLogPath(t *testing.T) {
	path := defaultLogPath()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	want := filepath.Join(home, "Library", "Logs", "udl.log")
	if path != want {
		t.Errorf("defaultLogPath() = %q, want %q", path, want)
	}
}
