package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jokull/udl/internal/plex"
	"github.com/jokull/udl/internal/shadow"
	"github.com/jokull/udl/internal/shadowfs"
	"github.com/spf13/cobra"
)

// A shadow agent serves for weeks. Everything that changes while it
// runs — the manifest, the friends' files — has to be absorbed in place, and
// everything that goes wrong has to be written down where the daemon can see
// it. This loop does both.

const (
	// manifestPollEvery is how often the agent checks its manifest file.
	manifestPollEvery = time.Minute
	// heartbeatQuiet is the longest the log goes without a heartbeat line.
	heartbeatQuiet = time.Hour
)

// shadowAgent is the background half of a serving shadow.
type shadowAgent struct {
	def     *shadow.Def
	fs      *shadowfs.UnionFS
	cache   *shadowfs.BlockCache
	started time.Time

	manifestMod     time.Time
	manifestBuiltAt time.Time
	lastReload      time.Time
	lastReloadErr   string
	deferred        int

	// stale carries files whose real size is not the manifest's from the read
	// path to run, which corrects them; corrected is when each last was.
	stale     chan staleFile
	corrected map[string]time.Time

	// mountPath and port are set when this agent owns its mount (daemon
	// mode); the agent then checks the mount from the client side and
	// replaces it when it stops working.
	mountPath  string
	port       int
	mountOK    atomic.Bool
	mountErr   atomic.Value // string
	tuningErr  atomic.Value // string; why Plex may still read whole files
	mountFails int
	remounts   int
}

type staleFile struct {
	url  string
	size int64
}

// correctEvery is how often one file's size is corrected. A file that is still
// being copied to the friend's server has a new size at every look.
const correctEvery = 5 * time.Minute

// mountProbeTimeout bounds one client-side check of the mount.
const mountProbeTimeout = 10 * time.Second

// mountFailsBeforeRemount is how many consecutive failed checks trigger a
// remount, so one slow listing during a Plex scan is not mistaken for death.
const mountFailsBeforeRemount = 2

func newShadowAgent(def *shadow.Def, fs *shadowfs.UnionFS, cache *shadowfs.BlockCache, m *shadow.Manifest) *shadowAgent {
	a := &shadowAgent{def: def, fs: fs, cache: cache, started: time.Now(), manifestBuiltAt: m.BuiltAt,
		stale: make(chan staleFile, 16), corrected: make(map[string]time.Time)}
	a.mountOK.Store(true)
	a.mountErr.Store("")
	a.tuningErr.Store("")
	if path, err := shadow.ManifestPath(def.Name); err == nil {
		if st, err := os.Stat(path); err == nil {
			a.manifestMod = st.ModTime()
		}
	}
	return a
}

// runShadowAgent serves a shadow for launchd, for weeks at a time, and keeps it
// mounted.
//
//	SIGHUP         becomes the installed binary in place and leaves the mount;
//	               the next server honours every handle this one gave out, so
//	               streams stall for a moment and carry on
//	crash          the same, but launchd starts the next server, about 10 s
//	               later if the binary was updated since login
//	SIGTERM        unmounts, as at logout: a hard mount with no server coming
//	               back hangs whatever reads it
//
// It runs in the user's session, which macOS System Policy approves for the
// library volume and for mounting, unlike launchd's system domain.
func runShadowAgent(cmd *cobra.Command, name string) (err error) {
	ctx := cmd.Context()
	defs, err := shadow.Load()
	if err != nil {
		return err
	}
	def := shadow.Get(defs, name)
	if def == nil {
		return fmt.Errorf("no shadow named %q (see 'udl shadow list')", name)
	}
	real, mounted, err := resolveMount(def.Mount)
	if err != nil {
		return fmt.Errorf("check mount table: %w", err)
	}
	port, _ := cmd.Flags().GetString("port")
	if port == "" {
		port = strconv.Itoa(def.Port)
	}
	// Holding the port means no other server is behind the mount.
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		return fmt.Errorf("shadow agent: %w", err)
	}
	defer func() {
		if err != nil && mounted {
			fmt.Printf("cannot serve; unmounting %s so nothing hangs on it\n", real)
			if out, uerr := unmountShadow(context.WithoutCancel(ctx), real); uerr != nil {
				fmt.Printf("unmount failed: %v %s\n", uerr, out)
			}
		}
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)

	m, err := shadow.LoadManifest(def.Name)
	if err != nil {
		return fmt.Errorf("manifest for %q not built — run 'udl shadow manifest %s' first: %w", def.Name, def.Name, err)
	}
	if len(m.Items) == 0 {
		return fmt.Errorf("manifest for %q is empty — rebuild it with 'udl shadow manifest %s'", def.Name, def.Name)
	}
	cacheDir, err := shadow.CacheDir(def.Name)
	if err != nil {
		return err
	}
	statePath, err := shadow.HandlesPath(def.Name)
	if err != nil {
		return err
	}
	upper := def.Upper
	if upper == "" {
		upper = real + ".upper"
	}
	if err := os.MkdirAll(upper, 0o755); err != nil {
		return err
	}
	cacheGB, _ := cmd.Flags().GetInt("cache-size")
	cache := shadowfs.NewBlockCache(cacheDir, int64(cacheGB)<<30)
	fs := shadowfs.NewUnion(upper, m.Items, cache)
	fs.Health = shadowfs.NewHealth(os.Stdout)
	a := newShadowAgent(def, fs, cache, m)
	fs.OnStale = a.noteStale
	served := make(chan error, 1)
	go func() { served <- shadowfs.Serve(ln, fs, statePath) }()
	fmt.Printf("%s serving %s: %d items on %s, local files in %s\n",
		time.Now().UTC().Format(time.RFC3339), def.Name, fs.Len(), ln.Addr(), upper)

	a.mountPath, a.port = real, ln.Addr().(*net.TCPAddr).Port
	a.takeMount(ctx, mounted)
	if noTuning, _ := cmd.Flags().GetBool("no-tuning"); !noTuning && plexToken() != "" {
		go keepShadowPlexTuned(ctx, def, a)
	}
	go a.run(ctx)

	select {
	case serr := <-served:
		return fmt.Errorf("NFS server stopped: %w", serr)
	case sig := <-stop:
		if sig == syscall.SIGHUP {
			fmt.Println("handing over to the next server; the mount stays")
			fmt.Printf("  cannot start it in place: %v\n", becomeInstalled())
			os.Exit(1) // launchd restarts an agent only after a failure
		}
		fmt.Printf("unmounting %s\n", real)
		_ = exec.Command("sudo", "-n", "umount", real).Run()
		return nil
	}
}

// becomeInstalled replaces this process with the binary now at its path, and
// returns only if it cannot. Exiting for launchd to restart is much slower after
// an update: launchd pins a job to the binary it last ran, so macOS kills the
// first start of a new one and the next waits out a 10 s throttle.
func becomeInstalled() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return syscall.Exec(exe, os.Args, os.Environ())
}

// takeMount keeps the mount an earlier server left if it still works, and
// replaces it if it does not. The client may need some seconds to reconnect.
func (a *shadowAgent) takeMount(ctx context.Context, mounted bool) {
	if mounted {
		err := shadowfs.ProbeMount(a.mountPath, 30*time.Second)
		if err == nil {
			fmt.Printf("  kept the mount at %s\n", a.mountPath)
			return
		}
		fmt.Printf("  replacing the mount: %v\n", err)
		if out, err := unmountShadow(ctx, a.mountPath); err != nil {
			fmt.Printf("  unmount failed: %v %s\n", err, out)
		}
	}
	if err := mountShadow(ctx, a.mountPath, a.port); err != nil {
		fmt.Printf("  mount failed: %v\n  mount it once from a terminal to recover:\n    sudo mount -o %s -t nfs 127.0.0.1:/ %s\n",
			err, shadowMountOpts(a.port), a.mountPath)
		return
	}
	fmt.Printf("  mounted at %s\n", a.mountPath)
}

// run reports, reloads and logs until ctx ends.
func (a *shadowAgent) run(ctx context.Context) {
	report := time.NewTicker(shadowfs.ReportEvery)
	poll := time.NewTicker(manifestPollEvery)
	beat := time.NewTicker(15 * time.Second)
	defer report.Stop()
	defer poll.Stop()
	defer beat.Stop()

	a.writeReport()
	var lastLine string
	var lastBeat time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-report.C:
			a.checkMount(ctx)
			a.writeReport()
		case <-poll.C:
			a.pollManifest(ctx)
		case f := <-a.stale:
			a.correctSize(ctx, f)
		case now := <-beat.C:
			// Print only when something moved, plus an hourly line so a
			// quiet mount still shows it is alive. The old every-15s line
			// filled the log with identical rows and carried no time, so a
			// stall could not be dated.
			hits, misses, bytes := a.cache.Stats()
			line := fmt.Sprintf("serving: %s streamed, %d cache hits, %d fetches, %d prefetched, %d slow reads, %d revalidations, %d read errors, %d items",
				formatSize(bytes), hits, misses, a.cache.Prefetched(), a.cache.SlowReads(), a.cache.Revalidations(), a.fs.Health.Errors(), a.fs.Len())
			if line != lastLine || now.Sub(lastBeat) >= heartbeatQuiet {
				fmt.Printf("%s %s\n", now.UTC().Format(time.RFC3339), line)
				lastLine, lastBeat = line, now
			}
		}
	}
}

// noteStale hands a file with a wrong size to run. When run is behind the note
// is dropped; the next read of the file brings it back.
func (a *shadowAgent) noteStale(url string, size int64) {
	select {
	case a.stale <- staleFile{url, size}:
	default:
	}
}

// correctSize puts a file's real size in the manifest and serves it. Usually
// Plex's own scan of a new title is what finds the mismatch, so it is right
// before anyone presses play.
func (a *shadowAgent) correctSize(ctx context.Context, f staleFile) {
	if time.Since(a.corrected[f.url]) < correctEvery {
		return
	}
	title, err := shadow.CorrectSize(a.def.Name, f.url, f.size)
	stamp := time.Now().UTC().Format(time.RFC3339)
	if err != nil {
		fmt.Printf("%s size not corrected: %v\n", stamp, err)
		return
	}
	if title == "" {
		return
	}
	a.corrected[f.url] = time.Now()
	fmt.Printf("%s size corrected: %s is %s\n", stamp, title, formatSize(f.size))
	a.manifestMod = time.Time{} // reload even if the clock did not tick between writes
	a.pollManifest(ctx)
}

// pollManifest reloads the manifest when the file changed, and retries
// changes an earlier reload deferred because their paths were streaming.
func (a *shadowAgent) pollManifest(ctx context.Context) {
	path, err := shadow.ManifestPath(a.def.Name)
	if err != nil {
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		return
	}
	if !st.ModTime().After(a.manifestMod) && a.deferred == 0 {
		return
	}
	m, err := shadow.LoadManifest(a.def.Name)
	if err != nil {
		// Keep serving the current items; a bad file must not empty the mount.
		a.lastReloadErr = err.Error()
		fmt.Printf("%s manifest reload failed, keeping %d items: %v\n", time.Now().UTC().Format(time.RFC3339), a.fs.Len(), err)
		return
	}
	if len(m.Items) == 0 {
		a.lastReloadErr = "manifest is empty"
		fmt.Printf("%s manifest reload skipped: manifest is empty, keeping %d items\n", time.Now().UTC().Format(time.RFC3339), a.fs.Len())
		a.manifestMod = st.ModTime()
		return
	}
	res := a.fs.Reload(m.Items)
	a.manifestMod = st.ModTime()
	a.manifestBuiltAt = m.BuiltAt
	a.lastReload = time.Now()
	a.lastReloadErr = ""
	a.deferred = res.Deferred
	fmt.Printf("%s manifest reloaded: %d items (+%d added, -%d removed, ~%d changed, %d deferred while streaming)\n",
		a.lastReload.UTC().Format(time.RFC3339), a.fs.Len(), res.Added, res.Removed, res.Changed, res.Deferred)
	a.writeReport()
	if res.Visible() {
		go refreshShadowPlex(ctx, a.def)
	}
}

// checkMount asks the mount a question through the kernel, the way Plex sees
// it: this process can look healthy while the client side is dead.
func (a *shadowAgent) checkMount(ctx context.Context) {
	if a.mountPath == "" {
		return
	}
	if err := shadowfs.ProbeMount(a.mountPath, mountProbeTimeout); err != nil {
		a.mountFailed(ctx, err)
		return
	}
	a.mountFails = 0
	a.mountOK.Store(true)
	a.mountErr.Store("")
}

func (a *shadowAgent) mountFailed(ctx context.Context, err error) {
	a.mountFails++
	a.mountOK.Store(false)
	a.mountErr.Store(err.Error())
	stamp := time.Now().UTC().Format(time.RFC3339)
	fmt.Printf("%s mount check failed (%d/%d): %v\n", stamp, a.mountFails, mountFailsBeforeRemount, err)
	if a.mountFails < mountFailsBeforeRemount {
		return
	}
	fmt.Printf("%s remounting %s\n", stamp, a.mountPath)
	if out, uerr := unmountShadow(ctx, a.mountPath); uerr != nil {
		fmt.Printf("%s unmount failed: %v %s\n", stamp, uerr, out)
	}
	if merr := mountShadow(ctx, a.mountPath, a.port); merr != nil {
		fmt.Printf("%s remount failed: %v\n", stamp, merr)
		return
	}
	a.remounts++
	a.mountFails = 0
	fmt.Printf("%s remounted %s\n", time.Now().UTC().Format(time.RFC3339), a.mountPath)
}

func (a *shadowAgent) writeReport() {
	path, err := shadow.ReportPath(a.def.Name)
	if err != nil {
		return
	}
	hits, misses, bytes := a.cache.Stats()
	recent, byClass := a.fs.Health.Recent()
	r := &shadowfs.Report{
		Name:            a.def.Name,
		RestartSafe:     true,
		PID:             os.Getpid(),
		StartedAt:       a.started.UTC(),
		UpdatedAt:       time.Now().UTC(),
		Items:           a.fs.Len(),
		ManifestBuiltAt: a.manifestBuiltAt,
		LastReload:      a.lastReload.UTC(),
		LastReloadError: a.lastReloadErr,
		Deferred:        a.deferred,
		BytesServed:     bytes,
		CacheHits:       hits,
		Fetches:         misses,
		Revalidations:   a.cache.Revalidations(),
		Prefetched:      a.cache.Prefetched(),
		SlowReads:       a.cache.SlowReads(),
		ReadErrors:      a.fs.Health.Errors(),
		ErrorsByClass:   byClass,
		Recent:          recent,
		MountChecked:    a.mountPath != "",
		MountOK:         a.mountOK.Load(),
		MountError:      a.mountErr.Load().(string),
		TuningError:     a.tuningErr.Load().(string),
		Remounts:        a.remounts,
	}
	if a.lastReload.IsZero() {
		r.LastReload = time.Time{}
	}
	if err := shadowfs.WriteReport(path, r); err != nil {
		fmt.Printf("%s health report not written: %v\n", time.Now().UTC().Format(time.RFC3339), err)
	}
}

// refreshShadowPlex asks Plex to scan the library sections backed by this
// shadow's mount, so added titles show up and removed ones are marked
// unavailable without waiting for a scheduled scan.
func refreshShadowPlex(ctx context.Context, def *shadow.Def) {
	token := plexToken()
	if token == "" {
		return
	}
	client := plex.New(token)
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	srv, err := client.DiscoverOwnedServer()
	if err != nil {
		fmt.Printf("plex refresh skipped: %v\n", err)
		return
	}
	real, _, err := resolveMount(def.Mount)
	if err != nil {
		return
	}
	sections, err := client.LibrarySections(*srv)
	if err != nil {
		fmt.Printf("plex refresh skipped: %v\n", err)
		return
	}
	for _, s := range sections {
		if s.Type != def.Type {
			continue
		}
		for _, loc := range s.Locations {
			locReal, _, lerr := resolveMount(loc)
			if lerr != nil || locReal != real {
				continue
			}
			if err := client.RefreshSectionPath(cctx, *srv, s.Key, loc); err != nil {
				fmt.Printf("plex refresh of %q failed: %v\n", s.Title, err)
				continue
			}
			fmt.Printf("plex: scanning %q (%s) for shadow changes\n", s.Title, loc)
		}
	}
}

// shadowMountOpts is the mount_nfs option string for a shadow served on port.
func shadowMountOpts(port int) string {
	return fmt.Sprintf("port=%d,mountport=%d,vers=3,nolocks,resvport", port, port)
}

// mountShadow mounts the shadow at real via passwordless sudo. macOS 26's
// System Policy intermittently stalls mount_nfs for launchd-spawned
// processes (a hang, not an error), so each attempt is bounded and retried.
func mountShadow(ctx context.Context, real string, port int) error {
	var out []byte
	var err error
	for range 3 {
		mctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		out, err = exec.CommandContext(mctx, "sudo", "-n", "mount", "-o", shadowMountOpts(port), "-t", "nfs", "127.0.0.1:/", real).CombinedOutput()
		stalled := mctx.Err() != nil
		cancel()
		if err == nil {
			return nil
		}
		if stalled {
			fmt.Printf("  mount attempt stalled (%s) — retrying\n", strings.TrimSpace(string(out)))
		}
	}
	return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
}

// unmountShadow force-unmounts real. Force is right for the only callers: a
// mount whose server is gone, where every open handle is already dead.
func unmountShadow(ctx context.Context, real string) (string, error) {
	uctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(uctx, "sudo", "-n", "umount", "-f", real).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
