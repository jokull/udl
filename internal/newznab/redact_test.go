package newznab

import (
	"errors"
	"strings"
	"testing"
)

func TestErrorsDoNotLeakKeys(t *testing.T) {
	err := WrapRetryable("search", errors.New(`Get "https://api.example.com/getnzb/abc.nzb&i=12&r=SECRET": EOF; https://x.test/api?apikey=SECRET&t=search`))
	if msg := err.Error(); strings.Contains(msg, "SECRET") || !strings.Contains(msg, "api.example.com/getnzb/abc.nzb") {
		t.Error(msg)
	}
}
