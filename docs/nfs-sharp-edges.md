# Shadow libraries over NFS — the sharp edges

Everything learned building `udl shadow` (manifest → judge → NFS union → Plex) on
macOS 26.5.2 (mini-1975, Apple Silicon). Each section: symptom, root cause, fix.
This file exists so the next person does not re-dig these holes.

## The working architecture (TL;DR)

- **Manifest**: `udl shadow manifest <name>` — CLI-direct, writes
  `~/.config/udl/shadow/<name>.json` (no daemon restart).
- **Serve**: per-user LaunchAgent (`~/Library/LaunchAgents/com.jokull.udl-shadow-<name>`)
  running `udl shadow mount <name> --daemon` — fixed NFS port (first free from
  2055, saved in shadow.toml), KeepAlive restart on crash.
- **Mount**: the agent attempts `sudo -n mount` at login (passwordless sudoers
  rule: `jokull ALL=(root) NOPASSWD: /sbin/mount, /sbin/umount` in
  `/etc/sudoers.d/udl-shadow`), bounded to 20s with 3 retries because System
  Policy intermittently stalls agent mounts (below). A mount made by any
  approved process survives agent restarts — if the agent's attempt stalls,
  mounting once from a terminal fixes it until the next reboot. The long-term
  fix is signing the binary with a stable developer certificate so the System
  Policy identity stops changing per rebuild.
- **Upper layer**: local files live in `~/.udl-shadow/<name>` on the **boot
  volume** — never under a volume that contains NFS mounts (see System Policy
  below). `<mount>.upper` is the historical default; override per shadow with
  `upper = "..."` in shadow.toml.
- **PMS tuning**: `GenerateBIFBehavior=never` (global) and per-section
  `enableIntroMarkerGeneration` / `enableCreditsMarkerGeneration` /
  `enableAdMarkerGeneration` / `enableBIFGeneration` / `enableVoiceActivityGeneration`
  = 0 on the shadow's own library sections.

## macOS 26 System Policy — the big one

Symptom: a launchd-spawned process (LaunchDaemon *or* per-user LaunchAgent)
reads a path under `/Volumes/Plex` and **hangs in `open(2)` forever**. Kernel log:

```
System Policy: udl(-1) deny(4) file-read-data /Volumes/Plex/...
System Policy: mount_nfs(8594) deny(1) file-mount /Volumes/Plex/dubbed-tv
```

Root causes, in order of discovery:

1. **System-domain LaunchDaemons are denied everything on `/Volumes`** —
   `file-mount` (mounts) and `file-read-data` (reading files) both. Terminal
   `sudo mount` works because user-session processes are approved. This is why
   the daemon could not mount *or* serve.
2. **Per-user LaunchAgents are approved — except under a volume that contains
   an NFS mount.** On this macOS build, System Policy intermittently stalls
   `file-read-data` for launchd-spawned processes on paths whose volume carries
   an NFS mount. `/Volumes/Plex` contains the dubbed-tv NFS mount, so every
   `.upper` dir on that volume was a lottery: an agent spawned early worked,
   every freshly-spawned agent hung (deny(4) stalls the syscall — a hang, not
   an error). The TCC grants `kTCCServiceSystemPolicyNetworkVolumes` and
   `...RemovableVolumes` for `/Users/jokull/bin/udl` (auth_value 2) do **not**
   fix it. The stall also hits the agent's own `mount_nfs` (`deny(4)
   file-mount`) intermittently — mounts made from a terminal always work, and
   the mount survives the mounting process exiting, so a single terminal mount
   recovers a stalled agent. Kernel-log evidence:
   `System Policy: udl(-1) deny(4) file-read-data ...` / `mount_nfs(...) deny(4)
   file-mount ...`.
3. **Fix: upper layers live on the boot volume** (`~/.udl-shadow/<name>`).
   The agent reads those fine. The mountpoints stay on `/Volumes/Plex` (PMS
   paths); only the union's *local* files move. (Constraint: the boot volume
   must have room — see the mv warning below.)
4. **Stable code signature lifts the restriction.** The stall is the System
   Policy identity changing per rebuild (adhoc signatures). Signing
   `~/bin/udl` with a stable identity — a self-signed Code Signing
   certificate created in Keychain Access (`udl-signer`, Code Signing type;
   `codesign --force --sign udl-signer ~/bin/udl`; re-sign after every
   rebuild) — makes the identity stable, and the upper layer can then live
   under the NFS-containing volume again. The `movies` shadow uses
   `/Volumes/Plex/media/movies.upper` (the daemon's import target) with the
   signed binary. (The Apple Development cert failed with
   `errSecInternalComponent` in every context — keychain ACL/chain state —
   hence the self-signed route; the chain warning on self-signed roots is
   expected and harmless.)

Related: re-signing `udl` (ad-hoc signatures change per build) can invalidate
TCC identity. If you ever see a privacy prompt for "udl", grant it. Signing
with a stable developer certificate would make the identity permanent.

## mount_nfs client details

- **`port=` is not enough — you must pass `mountport=` too.** Without
  `mountport`, mount_nfs asks the portmapper (port 111) for the MOUNT service;
  there is no portmap on localhost → "NFS server localhost not responding".
- **Use `127.0.0.1`, not `localhost`.** mount_nfs resolves `localhost` to `::1`
  first; the server binds IPv4 loopback only → connection refused → "not
  responding". (The go-nfs README's `localhost` example is a trap on macOS.)
- **`vers=3`** — go-nfs speaks NFSv3 only; macOS may negotiate v4.
- **`nolocks`** — go-nfs has no NLM; without it the client may stall on lock
  negotiation.
- **`resvport`** — harmless as root, standard for NFS.
- Full working option string:
  `mount -o port=N,mountport=N,vers=3,nolocks,resvport -t nfs 127.0.0.1:/ <path>`

## Server lifecycle

- **Installing a new binary does not update running shadows.** On October 12,
  2026, Plex crashed just after a Transformers One MP4 tail read failed. The
  movie shadow still ran its October 10 boot-time executable, predating the
  validated final-block fix in v0.2.3. A fresh NFS server using current code
  returned both head and tail byte-for-byte; the live mount failed ffprobe.
  A normal idle unmount followed by `launchctl kickstart -k` loaded the fix,
  remounted the export, and made that same ffprobe succeed. The Plex crash is
  confirmed by its crash uploader; the exact crash instruction is not diagnosed.
  `scripts/deploy.sh status` (also run by `activate`) now exits nonzero for
  shadow processes older than the installed binary. A responsive directory
  alone does not establish that a deployed read fix is running.
  Reproduce a particular file without risking another Plex crash with:

  ```sh
  UDL_SHADOW_TEST_LIBRARY=movies \
  UDL_SHADOW_TEST_FILE='exact virtual_path from manifest.mp4' \
    go test -tags integration ./internal/shadowfs \
      -run '^TestLiveSelectedShadowFile$' -v -timeout 3m
  ```

- **Plex's login item is not a crash supervisor.** `scripts/plex-watchdog.sh`
  can run every 60 seconds from a user LaunchAgent (with `RunAtLoad`), installed
  at a stable path outside the checkout. It uses LaunchServices to relaunch an
  absent main process. It leaves existing processes alone, so it does not fix
  hangs or interrupt playback. Log output records each recovery attempt.

- **The server must accept connections BEFORE mount_nfs runs.** mount_nfs blocks
  on its MNT RPC until the server answers; mounting after the server starts is
  a self-deadlock that looks like a hang.
- **Orphaned mounts are infectious.** Ctrl-C the serving process without a
  successful unmount → the mount table entry stays while the server is gone →
  every stat/readdir/readlink on that path hangs on RPC timeouts, wedging any
  process that touches it (including the next daemon, which hangs in
  `filepath.EvalSymlinks`). Never `EvalSymlinks` a path that might be a dead
  mount; resolve with readlink-only and check the mount table (`/sbin/mount`,
  which never blocks) first.
- **A restart is transparent if the mount stays and the port is the same.** The
  client blocks, reconnects and retries. Measured on macOS 26 with the production
  options and a 256 MiB read: killed and restarted at once, a 4 s stall; down for
  6 s, 10 s; down for 75 s, 76 s. No wrong or missing bytes. SIGHUP restarts an
  agent this way; SIGTERM unmounts, because at logout no server comes back.
- **launchd is slow to start an updated binary.** It pins a job loaded at login to the code
  hash it last ran (`managed LWCR` in `launchctl print`; a job bootstrapped by hand has
  none), so macOS kills the first start of a new build with "Launch Constraint Violation"
  and the retry waits out a 10 s throttle. On SIGHUP the agent execs the installed binary
  itself: 0.2 s, same pid. Tested with an explicit `SpawnConstraint`, which blocks a
  restart and `launchctl kickstart` but not exec; not yet seen with a managed one. After a
  crash, launchd does the start and the 10 s apply.
- **A listing does not prove a mount works.** The client answers it from its
  cache. `ProbeMount` looks up a name nobody has asked for.
- **autofs triggers hang the same way.** Stat'ing a path that is an autofs
  trigger makes automountd attempt the mount against whatever server it finds —
  if the server isn't up yet (the very process doing the stat), the stat blocks.
  Serve-only daemons must never touch the mountpoint path.

## File handles

go-nfs's own `CachingHandler` invents a random handle per path and keeps it in
memory, so a restart made every handle stale and killed whatever was playing. An
overflowing table did the same mid-scan, and Plex silently skipped shows. It
also scanned the whole table on every request. `handles.go` replaces it:

- A handle is a hash of the path and the exact version behind it: friend, part
  and size for a shadow item, inode for a local file. Any server computes the
  same one.
- Items come from the manifest at startup. Local files and directories cannot be
  derived without walking the library drive, so the ones given out are appended
  to `~/.config/udl/shadow/<name>.handles`. Deleting that file is safe when
  nothing is playing.
- A handle reads the version it was given out for, even after the manifest or a
  new local file replaced it. If that version is unknown after a restart, the
  reader gets ESTALE, never another file's bytes.
- `HandleLimit` must be large: go-nfs caps a listing reply at half of it.

## Changing things under a running shadow

A shadow absorbs change without a restart:

- **A friend's file changes validators** (Plex touches Last-Modified during a
  rescan; same bytes, same size). The cache used to keep the first probed
  identity for the life of the process, so every later uncached read of that
  file failed validation and reached Plex as EIO — a spinner with nothing in
  the log (2026-10-23, Honey Boy from kari). Now a validator mismatch drops
  the identity, re-probes once, purges that URL's cached blocks and refetches.
  Blocks on disk are pinned to an identity (`identity.json` beside them), so
  a restart cannot serve old-version blocks either; blocks with no pin are
  discarded on first use.
- **A friend's file is replaced** (different size). That is a different
  file: reads fail as `manifest-stale` until the manifest is rebuilt.
- **New or removed titles.** The daemon rebuilds every manifest every 6 h
  (first run 10 min after start); `udl shadow manifest <name>` does it now,
  `--dry-run` shows the diff. Each agent polls its manifest file every minute
  and swaps the item set in place, then asks Plex for a partial scan of the mount. A path
  read in the last 15 minutes keeps its current source until the stream goes
  quiet. A rebuild carries over items from friends that were unreachable and
  refuses to drop more than 30% of the manifest (`--force` overrides).
- **Seeing it.** Each agent logs failed reads (timestamped, per path, token
  redacted) and writes `~/.config/udl/shadow/<name>.health` every 30 s;
  `udl status` and `udl doctor` read it. `udl doctor` also samples three URLs
  per friend and reports files that no longer match the manifest.

## Streaming stalls from friend servers

A friend's server can go silent mid-response with the connection still open.
On 2026-10-24 one 2 MiB block of Anchorman hung for about a minute (only the
120 s client timeout would have ended it). Blocks were fetched only when Plex
asked for them, so the player hit the stall directly: spinner at 4:50, with
zero read errors logged.

- `rangefetch.Fetcher.IdleTimeout` (5 s in the shadow cache) abandons an
  attempt with no bytes arriving; `Fill` resumes inside the block on a new
  connection.
- The cache reads ahead of sequential readers: after two blocks in order the
  window grows to 32 blocks (64 MiB, ~12 s of a 40 Mbit/s remux), up to 4
  fetches in parallel. Scattered reads (scanners, seeks) prefetch nothing.
- Eviction runs in the background, never inside a read.
- A read that waits >2 s for a block is a `slow read`: counted in the report
  and `udl status`, logged (rate-limited), and flagged by
  `scripts/shadow-digest.sh`.
- `TestLiveStreamPaced` (`-tags integration`) plays a real item paced with a
  simulated player buffer and fails on any rebuffer.

## automountd (do not use)

`auto_master`/`auto_udl` direct maps look like the clean answer (System
Policy-approved, boot-safe) but on this macOS build automountd's NFS client
cannot complete the mount handshake with a loopback go-nfs server at all:
"NFS server 127.0.0.1 not responding" with a live server, correct
port/mountport, and explicit 127.0.0.1. Also: after a failed attempt the
trigger caches the failure and won't retry until `automount -u` + `-vc`, and
an armed trigger blocks the agent's own `mount` at the same path. The agent's
own `sudo -n mount` is the reliable path.

## launchd specifics

- **LaunchAgent bootstrap races the bootout**: rebooting an agent
  (`bootout` then immediately `bootstrap` the same label) fails with
  `Bootstrap failed: 5: Input/output error` while the old instance finishes
  shutting down. Retry the bootstrap a few times with a ~2s sleep.
- A launchd job whose process died in a kernel stall can linger as
  "running" in `launchctl print` with no visible process, holding its port —
  the socket is invisible to `lsof` and `ps` from the user session until
  launchd reaps it. `netstat -an` still shows the LISTEN.
- Serve-only daemons should create their upper dir at startup (an empty
  mountpoint/upper from a failed run is otherwise never created).

## Plex side

- **`allowSync`/`allowDownloads` lie about download capability.** Vader and
  kari report 0 yet stream fine; Plex reports 1 yet refuses ranged GETs.
  `udl plex libraries --probe` does a real ranged GET on the first item of each
  section — trust FETCH, not DOWNLOAD.
- **Plex's background analysis pulls whole files.** Until 2026-12-25 one shadow
  pulled about 400 GB a night from friends, 02:00-05:00, Plex's maintenance
  window. Two causes. `ButlerTaskDeepMediaAnalysis` (`Plex Media Scanner
  --analyze-deeply`) was never turned off. And the per-library settings were
  sent as one request including `enableIntroMarkerGeneration`, which only show
  libraries have, so Plex refused all of them for movies with a 400.
  `cmd/udl/shadow_plex.go` now asks which settings exist, repeats every 6 h,
  and `udl doctor` warns when it cannot. To check, add up the `serving:` lines
  per hour in the agent's log.
- **Scan symptoms**: a scan "stuck at 0%" with no reads flowing usually means
  the server is broken (see ESTALE and System Policy above), not that Plex is
  slow. Check the serving process's heartbeat, the cache block count, and the
  kernel log for `System Policy` denials.

## Boot volume — cache caps

Cap alone was not enough: eviction ran only every 64 fetches, so a fully
warm cache sat over its cap forever (13 GB under an 8 GB cap) and the disk
still filled. Fixed in `BlockCache`: trim on startup plus a 5-minute periodic
eviction, so over-cap caches converge without new fetches.

## Data safety — the mv trap

**A cross-volume `mv` unlinks each source file as it copies.** Moving a large
tree (29 GB) to a nearly-full volume (13 GB free) copied until ENOSPC — but
the already-copied files were deleted from the source as it went, and cleaning
up the partial copy destroyed the only remaining copies. Result: 138 local
files lost; no APFS snapshots or Time Machine existed. Rules:

- `cp` + verify counts + only then remove the source. Never `mv` big trees to
  constrained volumes.
- Check `df -h /` before copying to the boot volume.
- Recovery: check `tmutil listlocalsnapshots /` and
  `tmutil listbackups` FIRST — before deleting anything.

## Diagnostic playbook

- Who owns a port: `netstat -an | grep LISTEN` (lsof misses root-owned sockets
  from the user session).
- Is the server answering RPCs: the nfs-client probe
  (DialServiceAtPort → Mount → ReadDirPlus) — a working server returns entries
  in <1s.
- Where a hung process is stuck: `kill -QUIT <pid>` dumps Go goroutine stacks
  to the agent log; look for `syscall.wait4` (child hang), `open(2)` via
  `os.ReadDir` (System Policy stall), or `kevent` idle (nothing running).
- System Policy denials: `log show --last 10m --predicate 'eventMessage
  CONTAINS[c] "deny"'`.
