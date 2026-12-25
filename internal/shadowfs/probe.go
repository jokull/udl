package shadowfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ProbeMount asks the server behind a mount about a name nobody has asked for
// before, so the answer cannot come from the client's cache: a listing can,
// and looks healthy on a mount whose every handle is dead. The question may
// hang (the mounts are hard), so it runs on its own goroutine under a deadline.
func ProbeMount(dir string, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() {
		_, err := os.Lstat(filepath.Join(dir, fmt.Sprintf(".udl-probe-%d", time.Now().UnixNano())))
		done <- err
	}()
	select {
	case err := <-done:
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("probe %s: %w", dir, err)
	case <-time.After(timeout):
		return fmt.Errorf("%s did not answer within %s", dir, timeout)
	}
}
