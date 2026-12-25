package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/jokull/udl/internal/config"
	"github.com/jokull/udl/internal/shadow"
	"github.com/jokull/udl/internal/shadowfs"
)

var shadowCmd = &cobra.Command{
	Use:   "shadow",
	Short: "Virtual shadow libraries from friends' Plex servers",
}

var shadowMountCmd = &cobra.Command{
	Use:          "mount [shadow]",
	Short:        "Mount a shadow as a local NFS filesystem",
	Long:         "Serves the union of your local files (moved to <mount>.upper) and the shadow manifest over NFSv3, then mounts it at the shadow's mount path so Plex sees both layers. Directory names merge; your files win name collisions. The mount itself needs sudo; Ctrl-C unmounts.",
	Args:         cobra.ExactArgs(1),
	RunE:         runShadowMount,
	SilenceUsage: true,
}

var shadowUnmountCmd = &cobra.Command{
	Use:          "unmount [shadow]",
	Short:        "Unmount a mounted shadow",
	Args:         cobra.ExactArgs(1),
	RunE:         runShadowUnmount,
	SilenceUsage: true,
}

var shadowEnableCmd = &cobra.Command{
	Use:   "enable [shadow]",
	Short: "Serve and mount a shadow at boot via a LaunchAgent",
	Long: "Installs a per-user LaunchAgent that serves the shadow and mounts it at the\n" +
		"shadow's mount path when the machine boots, restarting it if it crashes. The\n" +
		"mount survives reboots. Uses sudo for the install; remove with 'udl shadow\n" +
		"disable <name>'.\n\n" +
		"Reinstalling unmounts the shadow for a moment, so check that nothing is playing\n" +
		"from it first ('./scripts/deploy.sh status' reports this in a checkout).",
	Args:         cobra.ExactArgs(1),
	RunE:         runShadowEnable,
	SilenceUsage: true,
}

var shadowDisableCmd = &cobra.Command{
	Use:          "disable [shadow]",
	Short:        "Remove a shadow's LaunchAgent and unmount it",
	Args:         cobra.ExactArgs(1),
	RunE:         runShadowDisable,
	SilenceUsage: true,
}

func init() {
	shadowMountCmd.Flags().String("port", "", "NFS port (default: auto-assigned)")
	shadowMountCmd.Flags().Int("cache-size", 50, "block cache size in GiB")
	shadowMountCmd.Flags().Bool("no-tuning", false, "skip disabling Plex preview thumbnails")
	shadowMountCmd.Flags().Bool("daemon", false, "run as a root daemon: serve only, no mount (for launchd + automount)")
	shadowEnableCmd.Flags().String("port", "", "fixed NFS port for the serve daemon (default: first free from 2055)")
	shadowCmd.AddCommand(shadowMountCmd, shadowUnmountCmd, shadowEnableCmd, shadowDisableCmd)
}

func runShadowMount(cmd *cobra.Command, args []string) error {
	if daemon, _ := cmd.Flags().GetBool("daemon"); daemon {
		return runShadowAgent(cmd, args[0])
	}
	defs, err := shadow.Load()
	if err != nil {
		return err
	}
	def := shadow.Get(defs, args[0])
	if def == nil {
		return fmt.Errorf("no shadow named %q (see 'udl shadow list')", args[0])
	}
	m, err := shadow.LoadManifest(def.Name)
	if err != nil {
		return fmt.Errorf("manifest for %q not built — run 'udl shadow manifest %s' first: %w", def.Name, def.Name, err)
	}
	if len(m.Items) == 0 {
		return fmt.Errorf("manifest for %q is empty — rebuild it with 'udl shadow manifest %s'", def.Name, def.Name)
	}

	var totalSize int64
	for _, it := range m.Items {
		totalSize += it.Size
	}
	fmt.Printf("shadow %s (%s): %d items, %s\n", def.Name, m.Type, len(m.Items), formatSize(totalSize))

	// Resolve the real mountpoint (following symlinks like media/dubbed-tv).
	// A mount whose server died (Ctrl-C'd foreground process, crash) becomes
	// an orphan: every stat/readdir hangs on RPC timeouts. Only the mount
	// table is consulted — never the path itself, which would hang.
	real, mounted, err := resolveMount(def.Mount)
	if err != nil {
		return fmt.Errorf("check mount table: %w", err)
	}
	if mounted {
		return fmt.Errorf("%s is already mounted — unmount it first ('udl shadow unmount %s' or 'sudo umount -f %s')", real, def.Name, real)
	}

	upper := real + ".upper"
	if def.Upper != "" {
		upper = def.Upper
	}

	// One-time move of existing local files into the upper layer so the mount
	// point can be taken over without losing the user's own files. The upper
	// dir is created only after the move decision so a fresh run never skips
	// it.
	moved := false
	if st, err := os.Stat(real); err == nil && st.IsDir() && !dirEmpty(real) {
		if _, uerr := os.Stat(upper); os.IsNotExist(uerr) || (uerr == nil && dirEmpty(upper)) {
			if uerr == nil {
				if err := os.Remove(upper); err != nil {
					return fmt.Errorf("remove stale %s: %w", upper, err)
				}
			}
			fmt.Printf("  moving local files: %s -> %s\n", real, upper)
			if err := os.Rename(real, upper); err != nil {
				return fmt.Errorf("move %s to %s: %w", real, upper, err)
			}
			moved = true
		} else {
			fmt.Printf("  note: %s still has files and %s exists — those files are hidden by the mount\n", real, upper)
		}
	}
	if err := os.MkdirAll(real, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(upper, 0o755); err != nil {
		return err
	}
	fmt.Printf("  upper layer: %s\n", upper)

	cacheDir, err := shadow.CacheDir(def.Name)
	if err != nil {
		return err
	}
	statePath, err := shadow.HandlesPath(def.Name)
	if err != nil {
		return err
	}
	cacheGB, _ := cmd.Flags().GetInt("cache-size")
	cache := shadowfs.NewBlockCache(cacheDir, int64(cacheGB)<<30)
	fs := shadowfs.NewUnion(upper, m.Items, cache)
	fs.Health = shadowfs.NewHealth(os.Stdout)
	fmt.Printf("  block cache: %s (%d GiB)\n", cacheDir, cacheGB)

	// Port resolution: --port flag wins, then the def's fixed port (set by
	// 'udl shadow enable' for automount), then auto-assigned.
	portFlag, _ := cmd.Flags().GetString("port")
	port := portFlag
	if port == "" && def.Port > 0 {
		port = strconv.Itoa(def.Port)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		return fmt.Errorf("shadowfs: listen: %w", err)
	}
	tcpAddr := ln.Addr().(*net.TCPAddr)
	fmt.Printf("  NFS server: 127.0.0.1:%d\n", tcpAddr.Port)

	// The server must accept connections BEFORE mount_nfs runs — mount_nfs
	// blocks on its MNT RPC until the server answers, so starting it after
	// the mount would deadlock.
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- shadowfs.Serve(ln, fs, statePath)
	}()

	ctx, cancel := context.WithTimeout(cmd.Context(), 120*time.Second)
	defer cancel()
	opts := fmt.Sprintf("port=%d,mountport=%d,vers=3,nolocks,resvport", tcpAddr.Port, tcpAddr.Port)
	fmt.Printf("  mounting: sudo mount -o %s -t nfs 127.0.0.1:/ %s\n", opts, real)
	fmt.Println("  (enter your password when prompted)")
	mnt := exec.CommandContext(ctx, "sudo", "mount", "-o", opts, "-t", "nfs", "127.0.0.1:/", real)
	mnt.Stdin, mnt.Stdout, mnt.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := mnt.Run(); err != nil {
		ln.Close()
		if moved {
			// macOS filesystem events (Spotlight) may briefly hold the
			// moved dirs, so retry; fall back to per-entry moves.
			fmt.Printf("restoring local files: %s -> %s\n", upper, real)
			var rerr error
			for range 10 {
				if rerr = os.Rename(upper, real); rerr == nil {
					break
				}
				time.Sleep(500 * time.Millisecond)
			}
			if rerr != nil {
				des, derr := os.ReadDir(upper)
				if derr == nil {
					restored := 0
					for _, e := range des {
						if err := os.Rename(filepath.Join(upper, e.Name()), filepath.Join(real, e.Name())); err == nil {
							restored++
						}
					}
					if restored == len(des) {
						_ = os.Remove(upper)
						rerr = nil
					} else {
						rerr = fmt.Errorf("moved %d/%d entries back", restored, len(des))
					}
				}
			}
			if rerr != nil {
				fmt.Printf("  warning: could not restore automatically (%v) — files remain at %s\n", rerr, upper)
			} else {
				fmt.Println("  local files restored")
			}
		}
		if ctx.Err() != nil {
			return fmt.Errorf("mount at %s timed out after 120s (sudo mount did not complete) — try again", real)
		}
		return fmt.Errorf("mount at %s failed (sudo): %w", real, err)
	}
	// Confirm the mount actually happened and the union is visible.
	des, rerr := os.ReadDir(real)
	if rerr != nil || len(des) == 0 {
		fmt.Printf("  warning: mount reported success but %s shows %v entries — check 'mount'\n", real, len(des))
	} else {
		fmt.Printf("  mounted: %d entries visible at %s\n", len(des), real)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		fmt.Printf("\nunmounting %s...\n", real)
		um := exec.Command("sudo", "umount", real)
		um.Stdin, um.Stdout, um.Stderr = os.Stdin, os.Stdout, os.Stderr
		_ = um.Run()
		os.Exit(0)
	}()

	// Heartbeat, health report, and manifest hot-reload.
	agent := newShadowAgent(def, fs, cache, m)
	go agent.run(cmd.Context())
	if noTuning, _ := cmd.Flags().GetBool("no-tuning"); !noTuning && plexToken() != "" {
		go keepShadowPlexTuned(cmd.Context(), def, agent)
	}

	fmt.Println("serving — Ctrl-C to unmount")
	return <-serveErr
}

func runShadowUnmount(cmd *cobra.Command, args []string) error {
	defs, err := shadow.Load()
	if err != nil {
		return err
	}
	def := shadow.Get(defs, args[0])
	if def == nil {
		return fmt.Errorf("no shadow named %q (see 'udl shadow list')", args[0])
	}
	real, _, err := resolveMount(def.Mount)
	if err != nil {
		return fmt.Errorf("check mount table: %w", err)
	}
	um := exec.Command("sudo", "umount", real)
	um.Stdin, um.Stdout, um.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := um.Run(); err != nil {
		return fmt.Errorf("unmount %s failed: %w", real, err)
	}
	fmt.Printf("unmounted %s\n", real)
	return nil
}

// shadowLabel returns the launchd label for a shadow. The agent is installed as
// a per-user LaunchAgent; the label is also used to clear a legacy system-domain
// LaunchDaemon install of the same name.
func shadowLabel(name string) string {
	return "com.jokull.udl-shadow-" + name
}

// shadowPlist renders the per-user LaunchAgent plist for a shadow. The agent
// runs in the user's session (approved by macOS System Policy for /Volumes
// access — system-domain daemons are denied file-read-data there) with the
// user's own HOME, so config/cache resolve naturally. KeepAlive restarts it
// unless it exits cleanly, so crashes self-heal.
func shadowPlist(label, exe, name, home string) string {
	logPath := filepath.Join(home, "Library", "Logs", label+".log")
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>shadow</string>
		<string>mount</string>
		<string>%s</string>
		<string>--daemon</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`, label, exe, name, logPath, logPath)
}

func runShadowEnable(cmd *cobra.Command, args []string) error {
	defs, err := shadow.Load()
	if err != nil {
		return err
	}
	def := shadow.Get(defs, args[0])
	if def == nil {
		return fmt.Errorf("no shadow named %q (see 'udl shadow list')", args[0])
	}
	if _, err := shadow.LoadManifest(def.Name); err != nil {
		return fmt.Errorf("manifest for %q not built — run 'udl shadow manifest %s' first: %w", def.Name, def.Name, err)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	label := shadowLabel(def.Name)

	sudoRun := func(args ...string) error {
		ex := exec.Command("sudo", args...)
		ex.Stdin, ex.Stdout, ex.Stderr = os.Stdin, os.Stdout, os.Stderr
		return ex.Run()
	}
	// Clear any previous install first: an old system LaunchDaemon can linger
	// as a zombie holding the NFS port, and its socket is not visible or
	// killable from the user session until launchd reaps it.
	_ = sudoRun("launchctl", "bootout", "system/"+label)
	_ = sudoRun("rm", "-f", "/Library/LaunchDaemons/"+label+".plist")
	_ = runQuiet("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), label))

	// Fixed NFS port for the serve daemon: --port wins, then the def's, then
	// the first free port from 2055. Persisted so automount and the daemon
	// agree. The def's saved port is only reused if it is actually free now.
	portFlag, _ := cmd.Flags().GetString("port")
	port := 0
	if portFlag != "" {
		port, err = strconv.Atoi(portFlag)
		if err != nil {
			return fmt.Errorf("invalid --port %q: %w", portFlag, err)
		}
	} else if def.Port > 0 && portFree(def.Port) {
		port = def.Port
	}
	if port == 0 {
		port = pickFreePort(2055)
		if port == 0 {
			return fmt.Errorf("no free NFS port found in 2055-2154")
		}
	}
	if def.Port != port {
		def.Port = port
		if err := shadow.Save(defs); err != nil {
			return err
		}
		fmt.Printf("  fixed NFS port: %d (saved to shadow.toml)\n", port)
	}

	// The server is a per-user LaunchAgent: macOS System Policy denies
	// system-domain daemons file-read-data and file-mount on /Volumes/Plex,
	// but user-session processes are approved. The agent mounts itself via
	// passwordless sudo at login. (automountd is NOT used: its NFS client
	// cannot complete the mount handshake with a loopback server on this
	// macOS build.)
	if err := writeAutoMaps(nil, "", 0, sudoRun); err != nil {
		return err
	}
	if err := sudoRun("automount", "-vc"); err != nil {
		return fmt.Errorf("automount reload failed: %w", err)
	}
	fmt.Println("  automount map removed (agent mounts via sudo instead)")

	// Per-user LaunchAgent: serves the union in the user's session (approved
	// for /Volumes access), restarts on crash, runs at login.
	uid := os.Getuid()
	agentDir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		return err
	}
	plistPath := filepath.Join(agentDir, label+".plist")
	if err := os.WriteFile(plistPath, []byte(shadowPlist(label, exe, def.Name, home)), 0o644); err != nil {
		return err
	}
	// The bootout above leaves the previous instance shutting down for a
	// moment; bootstrapping the same label immediately can race it with
	// "Input/output error". Retry briefly.
	var bootErr error
	for range 5 {
		bootErr = runQuiet("launchctl", "bootstrap", fmt.Sprintf("gui/%d", uid), plistPath)
		if bootErr == nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if bootErr != nil {
		return fmt.Errorf("bootstrap LaunchAgent failed: %w", bootErr)
	}
	for range 5 {
		if err := runQuiet("launchctl", "kickstart", fmt.Sprintf("gui/%d/%s", uid, label)); err == nil {
			break
		}
		time.Sleep(1 * time.Second)
	}
	fmt.Printf("enabled %s — serves at login on port %d, restarts on failure\n", def.Name, port)
	fmt.Printf("log: %s\n", filepath.Join(home, "Library", "Logs", label+".log"))
	fmt.Println("for the automatic mount at login, add a passwordless sudo rule once:")
	fmt.Println("  echo '$(whoami) ALL=(root) NOPASSWD: /sbin/mount, /sbin/umount' | sudo tee /etc/sudoers.d/udl-shadow")
	fmt.Printf("remove with: udl shadow disable %s\n", def.Name)
	return nil
}

func runShadowDisable(cmd *cobra.Command, args []string) error {
	defs, err := shadow.Load()
	if err != nil {
		return err
	}
	def := shadow.Get(defs, args[0])
	if def == nil {
		return fmt.Errorf("no shadow named %q (see 'udl shadow list')", args[0])
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	label := shadowLabel(def.Name)
	agentPlist := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
	sysPlist := filepath.Join("/Library/LaunchDaemons", label+".plist")

	sudoRun := func(args ...string) error {
		ex := exec.Command("sudo", args...)
		ex.Stdin, ex.Stdout, ex.Stderr = os.Stdin, os.Stdout, os.Stderr
		return ex.Run()
	}
	// bootout sends SIGTERM; the server exits 0 (graceful). Clean both the
	// per-user agent and any older system-daemon install.
	_ = runQuiet("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), label))
	_ = sudoRun("launchctl", "bootout", "system/"+label)
	_ = sudoRun("rm", "-f", sysPlist)
	// Remove the automount entry (rebuild the map from the remaining defs;
	// the disabled shadow stays in shadow.toml but its map entry must go).
	var remaining []shadow.Def
	for _, d := range defs {
		if d.Name == def.Name {
			continue
		}
		remaining = append(remaining, d)
	}
	if err := writeAutoMaps(remaining, "", 0, sudoRun); err != nil {
		return err
	}
	if err := sudoRun("automount", "-vc"); err != nil {
		return fmt.Errorf("automount reload failed: %w", err)
	}
	if err := os.Remove(agentPlist); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s failed: %w", agentPlist, err)
	}
	fmt.Printf("disabled %s — serve agent and automount entry removed\n", def.Name)
	return nil
}

// runQuiet runs a command with output to the terminal but ignores failure
// (used for best-effort cleanup steps).
func runQuiet(name string, args ...string) error {
	ex := exec.Command(name, args...)
	ex.Stdin, ex.Stdout, ex.Stderr = os.Stdin, os.Stdout, os.Stderr
	return ex.Run()
}

// writeAutoMaps regenerates /etc/auto_udl from the defs (plus the given
// extra entry) and ensures /etc/auto_master references it. Called with the
// current defs; pass the shadow's own real path and port to add it, or empty
// to rebuild from defs only (removing it).
func writeAutoMaps(defs []shadow.Def, real string, port int, sudoRun func(...string) error) error {
	entries := []string{}
	seen := map[string]bool{}
	entry := func(r string, p int) string {
		// 127.0.0.1, not "localhost": mount_nfs resolves localhost to ::1
		// first, and the server binds IPv4 loopback only, so the mount never
		// connects. mountport must match port: mount_nfs resolves the MOUNT
		// protocol via portmap unless mountport is given, and there is no
		// portmap on loopback.
		return fmt.Sprintf("%s -fstype=nfs,nolocks,resvport,vers=3,port=%d,mountport=%d 127.0.0.1:/", r, p, p)
	}
	if real != "" {
		entries = append(entries, entry(real, port))
		seen[real] = true
	}
	for _, d := range defs {
		if d.Port == 0 {
			continue
		}
		r, _, err := resolveMount(d.Mount)
		if err != nil {
			continue
		}
		if seen[r] {
			continue
		}
		seen[r] = true
		entries = append(entries, entry(r, d.Port))
	}
	sort.Strings(entries)

	tmp, err := os.CreateTemp("", "auto_udl-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	for _, e := range entries {
		if _, err := tmp.WriteString(e + "\n"); err != nil {
			tmp.Close()
			return err
		}
	}
	tmp.Close()
	if len(entries) == 0 {
		// No shadows left: drop the map and its auto_master reference.
		_ = sudoRun("rm", "-f", "/etc/auto_udl")
		return removeAutoMasterLine(sudoRun)
	}
	if err := sudoRun("install", "-m", "644", tmpName, "/etc/auto_udl"); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("install /etc/auto_udl failed: %w", err)
	}
	os.Remove(tmpName)
	return ensureAutoMasterLine(sudoRun)
}

// ensureAutoMasterLine appends the direct-map reference to /etc/auto_master
// if it is not already there.
func ensureAutoMasterLine(sudoRun func(...string) error) error {
	data, err := os.ReadFile("/etc/auto_master")
	if err != nil {
		return err
	}
	if strings.Contains(string(data), "/etc/auto_udl") {
		return nil
	}
	ex := exec.Command("sudo", "sh", "-c", `echo "/- /etc/auto_udl" >> /etc/auto_master`)
	ex.Stdin, ex.Stdout, ex.Stderr = os.Stdin, os.Stdout, os.Stderr
	return ex.Run()
}

// removeAutoMasterLine drops the auto_udl reference from /etc/auto_master.
func removeAutoMasterLine(sudoRun func(...string) error) error {
	data, err := os.ReadFile("/etc/auto_master")
	if err != nil {
		return err
	}
	var kept []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "/etc/auto_udl") {
			continue
		}
		kept = append(kept, line)
	}
	out := strings.Join(kept, "\n")
	if out == string(data) {
		return nil
	}
	tmp, err := os.CreateTemp("", "auto_master-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(out); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	if err := sudoRun("install", "-m", "644", tmpName, "/etc/auto_master"); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("install /etc/auto_master failed: %w", err)
	}
	os.Remove(tmpName)
	return nil
}

// pickFreePort returns the first free TCP port starting at start.
func pickFreePort(start int) int {
	for p := start; p < start+100; p++ {
		if portFree(p) {
			return p
		}
	}
	return 0
}

// portFree reports whether a TCP port can be bound on loopback.
func portFree(p int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

// plexToken returns the configured Plex token, from config or PLEX_TOKEN.
func plexToken() string {
	cfg, err := config.Load()
	if err == nil && cfg.Plex.Token != "" {
		return cfg.Plex.Token
	}
	return os.Getenv("PLEX_TOKEN")
}

// dirEmpty reports whether a directory has no entries.
func dirEmpty(dir string) bool {
	des, err := os.ReadDir(dir)
	return err == nil && len(des) == 0
}

// isMounted reports whether path is currently a mountpoint, by scanning the
// mount table. Reading /sbin/mount never blocks, unlike touching the path
// itself when the mount's server is dead.
func isMounted(path string) (bool, error) {
	out, err := exec.Command("/sbin/mount").Output()
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, " on "+path) {
			return true, nil
		}
	}
	return false, nil
}

// resolveMount resolves the real path for a shadow mount point and reports
// whether anything is mounted there. It never stats or readlinks a path
// that could be a dead NFS mount: the directory prefix is resolved with
// readlink only, the mount table is checked before the final component is
// touched, and the final symlink (e.g. media/dubbed-tv -> ../dubbed-tv) is
// only read once its resolved parent is known not to be the mount.
func resolveMount(p string) (real string, mounted bool, err error) {
	clean := filepath.Clean(p)
	dir := resolveDir(filepath.Dir(clean))
	real = filepath.Join(dir, filepath.Base(clean))
	mounted, err = isMounted(real)
	if err != nil || mounted {
		return real, mounted, err
	}
	target, rerr := os.Readlink(real)
	if rerr != nil {
		return real, false, nil // not a symlink — nothing else to resolve
	}
	if filepath.IsAbs(target) {
		real = filepath.Clean(target)
	} else {
		real = filepath.Clean(filepath.Join(dir, target))
	}
	mounted, err = isMounted(real)
	return real, mounted, err
}

// resolveDir resolves symlinks in a directory path using only readlink on
// each component as it is reached. It never descends into a final mount:
// callers only pass parent directories of configured mount points.
func resolveDir(dir string) string {
	cur := filepath.Clean(dir)
	for range 10 {
		t, err := os.Readlink(cur)
		if err == nil {
			if filepath.IsAbs(t) {
				cur = filepath.Clean(t)
			} else {
				cur = filepath.Clean(filepath.Join(filepath.Dir(cur), t))
			}
			continue
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cur
		}
		t, err = os.Readlink(parent)
		if err == nil {
			if filepath.IsAbs(t) {
				cur = filepath.Clean(filepath.Join(t, filepath.Base(cur)))
			} else {
				cur = filepath.Clean(filepath.Join(filepath.Dir(parent), t, filepath.Base(cur)))
			}
			continue
		}
		return cur
	}
	return cur
}

func formatSize(bytes int64) string {
	if bytes == 0 {
		return "-"
	}
	gb := float64(bytes) / (1024 * 1024 * 1024)
	if gb >= 1.0 {
		return fmt.Sprintf("%.1f GB", gb)
	}
	mb := float64(bytes) / (1024 * 1024)
	return fmt.Sprintf("%.0f MB", mb)
}
