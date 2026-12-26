//go:build integration && darwin

package shadowfs

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5"
	"github.com/jokull/udl/internal/shadow"
	nfs "github.com/willscott/go-nfs"
	nfshelper "github.com/willscott/go-nfs/helpers"
)

// These tests mount a throwaway export through macOS's own NFS client, as an
// ordinary user, and kill the server process under it:
//
//	go test -tags integration ./internal/shadowfs -run TestKernel -v

// patternFetcher serves bytes that say which version and offset they are.
type patternFetcher struct{}

func patternAt(url string, block int64) (b [16]byte) {
	copy(b[:8], url[len(url)-2:])
	binary.BigEndian.PutUint64(b[8:], uint64(block))
	return b
}

func (patternFetcher) ReadAt(_ context.Context, url string, off, size int64) ([]byte, error) {
	time.Sleep(2 * time.Millisecond) // keep the read going across the restart
	out := make([]byte, 0, size+32)
	for block := off / 16; int64(len(out)) < size+16; block++ {
		b := patternAt(url, block)
		out = append(out, b[:]...)
	}
	skip := off % 16
	return out[skip : skip+size], nil
}

const kernelFileSize = 256 << 20

func kernelItems(version string) []shadow.Item {
	items := []shadow.Item{{VirtualPath: "Big/big.mkv", URL: "http://x/part/" + version, Size: kernelFileSize, Source: "s", AddedAt: time.Unix(1e9, 0)}}
	for i := range 1500 {
		items = append(items, shadow.Item{VirtualPath: fmt.Sprintf("Film %04d (2000)/Film.mkv", i), URL: fmt.Sprintf("http://x/f/%d", i), Size: 100, Source: "s", AddedAt: time.Unix(1e9, 0)})
	}
	return items
}

// TestKernelServerProcess is the server the other tests start and kill.
func TestKernelServerProcess(t *testing.T) {
	addr := os.Getenv("UDL_KERNEL_TEST_ADDR")
	if addr == "" {
		t.Skip("helper process")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	u := NewUnion(os.Getenv("UDL_KERNEL_TEST_UPPER"), kernelItems(os.Getenv("UDL_KERNEL_TEST_VERSION")), patternFetcher{})
	t.Fatal(Serve(ln, u, os.Getenv("UDL_KERNEL_TEST_STATE")))
}

type kernelMount struct {
	t                       *testing.T
	addr, dir, upper, state string
	server                  *exec.Cmd
}

func (m *kernelMount) start(version string) {
	m.t.Helper()
	m.server = exec.Command(os.Args[0], "-test.run", "^TestKernelServerProcess$")
	m.server.Env = append(os.Environ(), "UDL_KERNEL_TEST_ADDR="+m.addr, "UDL_KERNEL_TEST_UPPER="+m.upper,
		"UDL_KERNEL_TEST_STATE="+m.state, "UDL_KERNEL_TEST_VERSION="+version)
	if err := m.server.Start(); err != nil {
		m.t.Fatal(err)
	}
	for range 100 {
		if c, err := net.Dial("tcp", m.addr); err == nil {
			c.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	m.t.Fatal("server did not start")
}

func (m *kernelMount) kill() {
	m.server.Process.Signal(syscall.SIGKILL)
	m.server.Wait()
}

func newKernelMount(t *testing.T) *kernelMount {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	base := t.TempDir()
	m := &kernelMount{t: t, addr: "127.0.0.1:" + strconv.Itoa(port), dir: filepath.Join(base, "mnt"), upper: filepath.Join(base, "upper"), state: filepath.Join(base, "handles")}
	os.MkdirAll(m.dir, 0o755)
	os.MkdirAll(m.upper, 0o755)
	if err := os.WriteFile(filepath.Join(m.upper, "mine.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.start("v1")
	t.Cleanup(m.kill)
	kernelMountAt(t, port, m.dir)
	return m
}

// kernelMountAt mounts the export on port at dir until the test ends.
func kernelMountAt(t *testing.T, port int, dir string) {
	t.Helper()
	// The production options, less resvport, which needs root.
	opts := fmt.Sprintf("port=%d,mountport=%d,vers=3,nolocks", port, port)
	if out, err := exec.Command("/sbin/mount", "-o", opts, "-t", "nfs", "127.0.0.1:/", dir).CombinedOutput(); err != nil {
		t.Fatalf("mount: %v %s", err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("/sbin/umount", "-f", dir).CombinedOutput(); err != nil {
			t.Errorf("umount: %v %s", err, out)
		}
	})
}

// A film listed at the wrong size is corrected by its first read. The next open
// must see all of it, not whatever the client remembers.
func TestKernelSeesACorrectedSizeAtOnce(t *testing.T) {
	data := filled(5<<20, 'a')
	o := &versionedOrigin{}
	o.set(data)
	item := shadow.Item{VirtualPath: "Film (2026).mkv", URL: o.start(t), Size: 2 << 20, Source: "Vader", AddedAt: time.Unix(1e9, 0)}
	c := newTestCache(t, t.TempDir())
	u := NewUnion(t.TempDir(), []shadow.Item{item}, c)
	u.Health = NewHealth(io.Discard)
	var corrected time.Time
	u.OnStale = func(_ string, size int64) {
		if corrected.IsZero() {
			corrected = time.Now()
			fixed := item
			fixed.Size, fixed.AddedAt = size, corrected
			u.Reload([]shadow.Item{fixed})
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go Serve(ln, u, filepath.Join(t.TempDir(), "handles"))
	dir := t.TempDir()
	kernelMountAt(t, ln.Addr().(*net.TCPAddr).Port, dir)

	path := filepath.Join(dir, "Film (2026).mkv")
	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if n, err := io.ReadFull(held, make([]byte, 4096)); err == nil {
		t.Fatalf("read %d bytes of a file listed at the wrong size", n)
	}
	for {
		got, err := os.ReadFile(path)
		if err == nil && len(got) == len(data) {
			break
		}
		if time.Since(corrected) > 90*time.Second {
			t.Fatalf("still %d bytes, %v", len(got), err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	waited := time.Since(corrected)
	t.Logf("the whole file was there after %s", waited.Round(time.Millisecond))
	if waited > 5*time.Second {
		t.Errorf("the client kept the wrong size for %s", waited)
	}
	if n, err := held.ReadAt(make([]byte, 4096), 1<<20); err == nil {
		t.Errorf("a reader from before the correction got %d more bytes", n)
	}
}

// check reads all of f and returns the version it saw and the longest stall.
func check(f *os.File, onHalf func()) (version string, stall time.Duration, err error) {
	buf := make([]byte, 1<<20)
	for off := int64(0); off < kernelFileSize; off += int64(len(buf)) {
		if off == kernelFileSize/2 && onHalf != nil {
			onHalf()
		}
		start := time.Now()
		if _, err := io.ReadFull(f, buf); err != nil {
			return version, stall, fmt.Errorf("at %d: %w", off, err)
		}
		stall = max(stall, time.Since(start))
		if version == "" {
			version = string(buf[:2])
		}
		for i := 0; i < len(buf); i += 16 {
			if want := patternAt(version, (off+int64(i))/16); [16]byte(buf[i:i+16]) != want {
				return version, stall, fmt.Errorf("wrong bytes at %d", off+int64(i))
			}
		}
	}
	return version, stall, nil
}

func TestKernelStreamSurvivesRestart(t *testing.T) {
	for _, down := range []time.Duration{0, 6 * time.Second, 75 * time.Second} {
		t.Run(down.String(), func(t *testing.T) {
			if down > 10*time.Second && testing.Short() {
				t.Skip("long outage")
			}
			t.Parallel()
			m := newKernelMount(t)
			f, err := os.Open(filepath.Join(m.dir, "Big", "big.mkv"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			mine, err := os.Open(filepath.Join(m.dir, "mine.txt"))
			if err != nil {
				t.Fatal(err)
			}
			defer mine.Close()
			restarted := make(chan struct{})
			_, stall, err := check(f, func() {
				m.kill()
				go func() {
					defer close(restarted)
					time.Sleep(down)
					m.start("v1")
				}()
			})
			<-restarted
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("down %s: %d MiB intact, longest stall %s", down, kernelFileSize>>20, stall.Round(10*time.Millisecond))
			if b, err := io.ReadAll(mine); err != nil || string(b) != "mine" {
				t.Errorf("open local file reads %q, %v", b, err)
			}
			if des, err := os.ReadDir(m.dir); err != nil || len(des) != 1502 {
				t.Errorf("listing after restart: %d entries, %v", len(des), err)
			}
			if err := ProbeMount(m.dir, 10*time.Second); err != nil {
				t.Errorf("probe of a working mount: %v", err)
			}
		})
	}
}

// If the friend's file changed while the server was down, the old stream
// fails. It must never continue on the new file's bytes.
func TestKernelChangedFileGoesStale(t *testing.T) {
	m := newKernelMount(t)
	path := filepath.Join(m.dir, "Big", "big.mkv")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	version, _, err := check(f, func() { m.kill(); m.start("v2") })
	if version != "v1" || !errors.Is(err, syscall.ESTALE) {
		t.Errorf("old stream: version %q, err %v; want v1 then ESTALE", version, err)
	}
	f2, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	if version, _, err := check(f2, nil); version != "v2" || err != nil {
		t.Errorf("new open: version %q, err %v", version, err)
	}
}

// A mount whose handles the server does not know is dead, however healthy the
// client's cached listing looks.
func TestKernelProbeFindsDeadMount(t *testing.T) {
	m := newKernelMount(t)
	if _, err := os.ReadDir(m.dir); err != nil {
		t.Fatal(err)
	}
	m.kill()
	os.Remove(m.state)
	forgetRoot(t, m)
	if err := ProbeMount(m.dir, 10*time.Second); err == nil {
		t.Error("probe passed on a mount with unknown handles")
	} else {
		t.Log("probe says:", err)
	}
}

// forgetRoot serves with a server that rejects every handle, like the ones
// before handles were computed.
func forgetRoot(t *testing.T, m *kernelMount) {
	ln, err := net.Listen("tcp", m.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go serveUnknownHandles(ln)
}

type unknownHandles struct{ nfs.Handler }

func (unknownHandles) FromHandle([]byte) (billy.Filesystem, []string, error) {
	return nil, nil, &nfs.NFSStatusError{NFSStatus: nfs.NFSStatusStale}
}

func serveUnknownHandles(ln net.Listener) {
	nfs.Serve(ln, unknownHandles{nfshelper.NewNullAuthHandler(nil)})
}
