<p align="center">
  <img src="docs/logo.png" alt="UDL" width="300">
</p>

<h1 align="center">UDL</h1>

<p align="center"><em>
Usenet Download Layer<br>
Usenet Data Liberator<br>
Unpacks Decrypts Loads<br>
Unattended Download Loop<br>
Unified Download Logic<br>
Usenet Decode Line<br>
Usenet Download Launcher<br>
Ultimate Data Leecher<br>
Unrar Deobfuscate Librarify<br>
Usenet Daemon Lite<br>
</em></p>

A single Go binary that replaces Sonarr + Radarr + NZBGet for Usenet-based media
automation. CLI-first, daemon mode, opinionated defaults.

## Install

### Homebrew (macOS)

```bash
brew tap jokull/tap
brew install udl
```

### Go install

```bash
go install github.com/jokull/udl/cmd/udl@latest
```

### From source

```bash
go build -o udl ./cmd/udl
```

### Download binary

Pre-built binaries for macOS and Linux (amd64 + arm64) are available on the
[releases page](https://github.com/jokull/udl/releases).

### Dependencies

Requires `par2` for PAR2 verify/repair:

```bash
brew install par2
```

## Quick Start

```bash
udl init              # creates ~/.config/udl/config.toml with documented template
# edit config.toml — fill in TMDB key, Usenet provider, and indexer credentials
udl config check      # validate your config
udl daemon            # start the daemon (foreground)
```

In another terminal:

```bash
udl movie search "Alien"    # search TMDB
udl movie add 945961        # add by TMDB ID — searches indexers immediately
udl queue                   # watch download progress
udl queue log "title"       # what happened to it, and why
```

## Running on macOS

UDL runs as a LaunchAgent for always-on background operation. The binary needs code signing because it accesses removable volumes (e.g. `/Volumes/Plex`) which require macOS TCC permission — ad-hoc signing pins to CDHash which changes every build, so a self-signed certificate provides a stable identity.

### Setup

1. Create a self-signed certificate named "UDL" in Keychain Access (login keychain, Code Signing)
2. Build and sign:
   ```bash
   go build -o ~/bin/udl ./cmd/udl
   codesign --force --sign "UDL" -i udl ~/bin/udl
   ```
3. Install the LaunchAgent plist at `~/Library/LaunchAgents/com.udl.daemon.plist`:
   ```xml
   <?xml version="1.0" encoding="UTF-8"?>
   <!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
     "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
   <plist version="1.0">
   <dict>
       <key>Label</key>
       <string>com.udl.daemon</string>
       <key>ProgramArguments</key>
       <array>
           <string>/Users/you/bin/udl</string>
           <string>daemon</string>
       </array>
       <key>RunAtLoad</key>
       <true/>
       <key>KeepAlive</key>
       <true/>
       <key>ProcessType</key>
       <string>Interactive</string>
       <key>StandardOutPath</key>
       <string>/Users/you/Library/Logs/udl.log</string>
       <key>StandardErrorPath</key>
       <string>/Users/you/Library/Logs/udl.log</string>
       <key>EnvironmentVariables</key>
       <dict>
           <key>HOME</key>
           <string>/Users/you</string>
           <key>PATH</key>
           <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string>
       </dict>
   </dict>
   </plist>
   ```
   `ProcessType = Interactive` prevents macOS App Nap from throttling the daemon during idle periods — without it, the first web request after inactivity stalls for several seconds.
4. Load:
   ```bash
   launchctl load ~/Library/LaunchAgents/com.udl.daemon.plist
   ```

### Updating

```bash
./scripts/deploy.sh build      # builds ~/bin/udl.new
./scripts/deploy.sh sign       # signs it; choose Always Allow the first time
./scripts/deploy.sh activate   # swaps it in, restarts the daemon and shadows, checks health
```

Do **not** build straight onto `~/bin/udl`. That path is shared: the daemon runs
it, and so does every shadow agent serving an NFS mount to Plex. Building there
leaves an unsigned (or, worse, ad-hoc signed) binary on a path that launchd's
`KeepAlive` may re-exec at any moment — and an ad-hoc signature does not carry
the TCC grant for `/Volumes/Plex`, so a shadow that restarted in that window
would come up denied and playback over the mount would fail.

`scripts/deploy.sh build` stages the build at `~/bin/udl.new` instead, so the
live path keeps a valid signed binary the whole time; `activate` refuses to
install anything ad-hoc signed, and swaps the file in with a rename, which is
atomic. `./scripts/deploy.sh status` reports the daemon, each shadow mount
(with a timeout, so a hung mount cannot stall it), and whether the installed
binary is properly signed.
### Why the signing identity matters (TCC)

macOS gates removable-volume access (`/Volumes/…`) behind TCC. TCC does **not**
remember "this app path is allowed" — it records the binary's *designated
requirement* at grant time and rejects any binary whose requirement no longer
matches. Two signing modes:

- **Ad-hoc** (`codesign -s -`): requirement is pinned to the binary's CDHash,
  which changes on **every rebuild** → the TCC grant silently dies after each
  build → downloads hang forever in `mkdir` (the daemon waits on a TCC prompt
  nobody sees). This is the trap.
- **Self-signed certificate** (this README's setup): requirement is pinned to
  `certificate leaf = H"…"` — the cert's hash, stable across rebuilds. Sign
  with the **same cert** every time and the grant survives forever.

### Is signing required? What does it unlock?

Signing is **not required to run** — an unsigned binary works, and for media
paths outside `/Volumes` it needs no grants at all. But the moment a launchd-
spawned process touches macOS-sensitive paths, the ad-hoc identity becomes a
liability. Beyond the TCC grant above, on recent macOS (Sequoia and later)
the **System Policy kernel extension** evaluates launchd-spawned processes
against the same identity and **stalls** — a hang, not an error — when they
read paths under volumes that contain NFS mounts
(`System Policy: udl(-1) deny(4) file-read-data …` in the kernel log), and
intermittently stalls their `mount_nfs` (`deny(4) file-mount`). With a stable
certificate the identity stops changing per rebuild, the evaluation is granted
once, and both classes of stall disappear.

Signing **unlocks**:

- **Grants survive rebuilds.** TCC and System Policy record the designated
  requirement; the cert's leaf hash is stable, the CDHash is not. No
  re-prompting, no silent denial after every `go build`.
- **Union upper layers may live under volumes containing NFS mounts.** The
  shadow NFS feature (see `docs/nfs-sharp-edges.md`) normally requires upper
  layers on the boot volume because an unsigned agent stalls reading them
  under `/Volumes/Plex`. Signed, the upper can be the daemon's actual import
  directory on the media volume — so newly downloaded media appears in the
  shadow union (and Plex) automatically.
- **Deterministic mounts at boot.** The shadow agents mount their NFS exports
  via passwordless sudo at login. Unsigned, that mount can stall
  intermittently and needs a one-time terminal fallback; signed, it just
  works.
- **No per-build churn.** Rebuild → re-sign with the same cert → nothing else
  changes.

Rule of thumb: **unsigned = fine for a manually-run CLI; signed = required
for always-on daemons, anything touching `/Volumes`, or the shadow NFS
feature.**

After changing the signing identity (or re-signing a previously ad-hoc binary),
macOS may re-prompt once: either a system dialog ("udl wants to access files on
a removable volume" — click Allow) or a System Settings → Privacy & Security →
Removable Volumes → udl → off/on toggle. Do it once; with the cert it never
happens again.

**From SSH, sign with `./scripts/deploy.sh sign`.** The login keychain is locked
outside the desktop session, so a plain `codesign` over SSH fails with
`errSecInternalComponent`. The script runs it as a one-off job in the desktop
session instead, which works while you are logged in there.

## Agent-Optimized CLI

The CLI is designed for deterministic, non-interactive use. Every command takes
TMDB IDs (the universal movie/TV identifier), and every list command outputs
TMDB IDs as the first column so output can be piped into the next command. This
makes UDL ideal for scripting and LLM agent workflows — no guessing, no
interactive prompts, no internal database IDs, just TMDB IDs from search to
grab to remove. Some commands also accept titles for convenience (e.g. `tv delete "Industry"`).

**Workflow: search TMDB, then add by TMDB ID, then check releases — same ID throughout.**

```bash
$ udl movie search "Dog"
TMDB ID  TITLE          YEAR
838240   Dog            2022
1025468  The Dog        2024

$ udl movie add 838240
added: Dog (2022) [tmdb=838240]
  -> release found and enqueued for download

$ udl movie releases 838240
#  TITLE                          QUALITY        SIZE      SCORE
1  Dog.2022.1080p.BluRay-GROUP    Bluray-1080p   8.5 GB    1200

$ udl movie grab 838240 1
grabbed: Dog (2022) [tmdb=838240]
  release: Dog.2022.1080p.BluRay-GROUP
  quality: Bluray-1080p
```

Every command uses the same TMDB ID — no internal database IDs exposed.
Queue shows `movie:<tmdb-id>` and `episode:<tmdb-id>:S01E02` — matching the retry syntax.

## Usage

```bash
udl daemon                   # start daemon (foreground)
udl status                   # check daemon status

udl movie own <tmdb-id>      # download locally past shadow status

# TV — same pattern, all by TMDB ID
udl tv search "Title"        # search TMDB for series
udl tv add <tmdb-id>         # add by TMDB ID
udl tv list                  # list series (shows TMDB IDs)
udl tv releases <tmdb-id> -s 1 -e 1  # search indexers for episode releases
udl tv grab <tmdb-id> -s 1 -e 1 <#>  # grab release # for an episode
udl tv remove <tmdb-id>      # remove from monitoring
udl tv delete <title-or-id>  # delete files for a series, season, or episode
udl tv monitor <tmdb-id>     # show/change season monitoring
udl tv profile <tmdb-id>     # show/override the quality profile
udl tv refresh               # refresh episode metadata from TMDB

# Delete & re-download
udl tv delete "Industry" -s 4 -e 8           # dry-run single episode
udl tv delete "Industry" -s 4 -e 8 --execute # delete file, reset to wanted
udl tv delete "Industry" -s 4 -e 8 --execute --search  # + blocklist old NZB & re-search
udl tv delete "Industry" -s 4 --execute      # delete entire season

# Quality profile overrides: episode beats season beats series beats config
udl tv profile "Harry Potter" 4k-only        # wait for 4K, never take 1080p
udl tv profile "Harry Potter" 1080p -s 2     # except season 2
udl tv profile "Harry Potter" default -s 2   # drop that exception

# Queue & history
udl queue                                    # show queue
udl queue retry                              # retry all failed
udl queue retry movie:838240                 # retry failed movie by TMDB ID
udl queue retry episode:94997:S02E01         # retry failed episode
udl queue pause                              # pause all downloads
udl queue resume                             # resume all downloads
udl queue clear                              # clear all queued entries
udl history                                  # show download history
udl doctor                                   # check everything, say what to do
udl blocklist                                # show blocks in force
udl blocklist --all                          # include lapsed cooldowns
udl blocklist remove <id>                    # remove a specific entry
udl blocklist remove --media movie:1419406   # remove every entry for one item
udl blocklist remove --reason 'HTTP 403'     # remove entries by cause (e.g. a bug)
udl blocklist clear                          # clear all blocklist entries

# Library management
udl library import <dir>              # identify and import media (dry-run)
udl library import <dir> --execute    # actually perform the import
udl library cleanup                   # find orphan/misnamed files (dry-run)
udl library cleanup --execute         # relink found files, put missing ones back on the wanted list
udl library cleanup --rename --execute  # also rename misnamed files
udl library cleanup --delete --execute  # also delete files udl does not track (asks for --confirm above 10)
udl library verify                    # read-only DB/disk consistency check
udl library prune                     # delete files for unmonitored episodes
udl library prune-incomplete          # find stale download dirs (dry-run)

udl plex libraries           # map all libraries: type, download access, audio languages
udl plex cleanup             # delete candidates: unwatched, older than 90 days (read-only)
udl plex cleanup --days 30   # shorter age threshold
udl plex cleanup --verbose   # also show kept items with reasons
udl plex probe               # measure each friend's speed and reliability
udl plex probe --server kari --mb 8   # one friend, larger sample

# Shadows — virtual NFS libraries of friends' Plex media
udl shadow list              # list shadows (dubbed, dubbed-tv, movies)
udl shadow covered <tmdb-id> # which shadows already provide a movie
udl shadow exclude movies    # list titles kept out of a shadow
udl shadow exclude movies <tmdb-id>        # never carry this title, from any friend
udl shadow exclude movies --title "text"   # ...or any title containing this text
udl shadow include movies <tmdb-id>        # lift an exclusion (also takes --title)
```

## Web UI

Enable the optional web dashboard by adding a `[web]` section to config:

```toml
[web]
port = 9876
bind = "127.0.0.1"
```

The dashboard shows library stats, active downloads with live progress (via SSE), queue status, wanted items, series schedule, and download history. Navigation: Queue, Movies, Series, Wanted, Schedule, History.

![UDL Dashboard](docs/dashboard.png)

Pages use htmx for dynamic updates — the queue refreshes automatically via server-sent events.

Read-only delete-candidate report for AI handoff. Queries your owned Plex server's watch history and lists items never watched, added more than N days ago, with per-row watch count, last-watched, size, and safety hints (shadow coverage, rarity, holiday viewing, ...). Nothing is ever deleted by this command — `udl tv delete` / `udl movie delete` are the only deleters.

```bash
udl plex cleanup                 # all candidates (read-only)
udl plex cleanup --days 30       # items older than 30 days (default: 90)
udl plex cleanup --verbose       # also show kept items with reasons
```

Output:
```
ACTION  TYPE    TITLE                QUALITY       AGE   SIZE   WATCH COUNT  LAST WATCHED  WATCHED BY  HINTS
delete  movie   Late Night (2024)    WEBDL-1080p   120d  4.2 GB  0             -             -           -
delete  episode Bluey S03E12         1080p          140d  900 MB  0             -             -           shadow-covered:dubbed
...
12 delete candidates (169 GB reclaimable), 340 kept — read-only report for AI handoff
```

## Agents (MCP)

`udl mcp` offers the commands as MCP tools over HTTP. A command and its tool are one definition, so they take the same arguments: `udl tv delete Industry -s 4` is `tv_delete` with `{"series": "Industry", "season": 4}`. Tools that delete files show what they would do until `execute` is true, except `movie_remove`, whose description says that it acts at once. An argument the tool does not know is an error, never ignored. Every command also takes `--json`.

```bash
export UDL_MCP_TOKEN=$(openssl rand -hex 32)   # or keep it in the login keychain, see udl mcp --help
export UDL_MCP_PUBLIC_URL=https://media.example.com/mcp
export UDL_MCP_DOWNLOADS=/path/to/downloads    # the only folder agents may import from or download to
udl mcp                                        # listens on 127.0.0.1:9877
```

Put a TLS reverse proxy in front and give the agent the address and the token (`Authorization: Bearer ...`). `/healthz` needs no token. Calls are logged to `~/.local/state/udl-mcp/audit.jsonl`. Commands that set up shadows, show the configuration or need `sudo` are not offered.

## Plex Libraries

Map every library section on your own and friends' Plex servers: media type, whether your account can download from it (offline sync), and — on request — which audio track languages appear in each library.

### Which friend gets the download

When several friends have an item, UDL picks between them by **derived reputation**, not by whoever answers first:

- Every transfer attempt against a friend's server is recorded (outcome, failure class, bytes, duration) in the `server_attempts` table.
- A server's score is its Beta-smoothed success rate over a 30-day window plus its measured throughput. Ranking is by reliability band first, then speed — a reliably slow friend beats a fast one that keeps dropping connections, and quality is never traded for reliability.
- Only **transport** failures count against a server. A misconfigured share (`permission`), a vanished file (`missing`), or a file that will not post-process (`content`) is attributed to the cause, not the friend.
- After consecutive transport failures a server is parked for 30 minutes (a derived circuit breaker that self-heals), and 10% of picks explore within the best band so a friend that improved is not starved by old data.
- Existing history is backfilled once, so ranking is informed immediately rather than starting cold.

`udl status` shows the current board:

```
plex:brunnur      84% success · 12.4 MB/s · 41 attempts (30d)
plex:Stradivarius 43% success · 1.6 MB/s · 123 attempts (30d) · cooling after 4 transport failures
```

Use `[[plex.servers]]` in the config only for what observation cannot know — `deny` to retire a dead server, `prefer`/`bias` to favour one. A hand-maintained ranking is deliberately not the mechanism: friends change disks, ISPs and load, and a static order rots.

`udl doctor` pairs every failing check with the command that fixes it, and reports the
operational facts a status line hides: parked items, reclaimable partials, cooling
friends, and logs that rotation is not keeping up with.

`udl plex probe` exists because reputation is learned from real transfers, so a friend
that is never chosen is never measured. It reads a 2 MiB window from the middle of a
file each friend is known to have, through the same transport downloads use, and
reports the speed. Readings are not recorded as attempts — they are a snapshot, not
evidence.

### What gets remembered

Blocks are classified by **why** the attempt failed, and only a release that arrived
wrong is blocked permanently:

| Class | Meaning | Effect |
|---|---|---|
| `content` | Corrupt, passworded, failed repair or unpack | **Permanent** block |
| `manual` | You deleted a file to force a different release | **Permanent** block |
| `missing` | 404/410, expired articles, resource changed | 24 h |
| `transport` | Short read, EOF, 5xx, timeout | 6 h |
| `permission` | 401/403 — the source refused the request | 1 h |
| `local` | Full disk, unwritable path, closed database | **no entry** |
| `client` | Our own request or bookkeeping was wrong | **no entry** |

The rule that matters: *never block a release for a failure that was ours.* A full disk
or a malformed request says nothing about the release, so no entry is written and the
retry budget is not spent. Every non-permanent block lapses, because a failed transfer
is usually about the moment — and a blocklist entry is the one decision that cannot be
walked back by waiting.

The commands below map libraries:

```bash
udl plex libraries                           # cheap: discovery + sections
udl plex libraries --counts                  # + per-section item counts
udl plex libraries --audio                   # + scan audio languages (rate-limited)
udl plex libraries --audio --shows           # include TV sections (walks episodes)
udl plex libraries --audio --items 10        # cap scans at 10 items per section
udl plex libraries --server kari --json      # one server, machine-readable
```

The default run costs one request to plex.tv plus one per reachable server. `--counts` adds one request per section; `--audio` adds one request per item scanned (Plex only exposes per-track languages via the per-item metadata endpoint), capped by `--items` and throttled to `--rate` requests/second (default 3) so scans stay well under Plex's request limits. Show sections are skipped unless `--shows` is given — each show costs one episode-list request plus one per episode examined (`--per-show`, default 3). The download column reflects what the shared-library owner has allowed for your account (`allowSync`/`allowDownloads`).

## Migrating from Sonarr/Radarr

## Migrating from Sonarr/Radarr

UDL can import your monitored media directly from running Sonarr and Radarr instances. The migrate commands talk to their APIs, resolve all metadata via TMDB, and populate UDL's database with the correct status and file paths. No daemon required.

### 1. Back up

```bash
cp ~/.config/udl/udl.db ~/.config/udl/udl.db.pre-migrate
```

### 2. Dry-run

Preview what will be imported without writing anything:

```bash
udl migrate radarr --url http://localhost:7878 --apikey YOUR_RADARR_API_KEY
udl migrate sonarr --url http://localhost:8989 --apikey YOUR_SONARR_API_KEY
```

The Sonarr migration resolves TVDB IDs to TMDB IDs (one API call per series with 250ms rate limiting). For ~100 series this takes about 30 seconds.

### 3. Execute

```bash
udl migrate radarr --url http://localhost:7878 --apikey YOUR_RADARR_API_KEY --execute
udl migrate sonarr --url http://localhost:8989 --apikey YOUR_SONARR_API_KEY --execute
```

For each monitored movie/series:
- Skips items already in UDL (by TMDB ID)
- Movies with files are marked `downloaded` with quality and absolute file path
- Movies without files are left as `wanted`
- Episodes in season 0 (specials) are skipped
- Quality names are mapped automatically (WEB-DL, WEBRip, Bluray, Remux, etc.)

### 4. Verify and rename

```bash
udl library verify                          # should show 0 missing
udl library cleanup                         # dry-run: preview renames
udl library cleanup --rename --execute      # rename to UDL conventions
```

This renames files from Sonarr's `Show - S01E01 - Title Quality.mkv` to UDL's `Show.S01E01.Title.Quality.mkv` and restructures series folders to include the year (e.g., `The Bear` becomes `The Bear (2022)`). Trigger a Plex library scan afterward.

### 5. Decommission old services

Once you've confirmed UDL is working (check `udl status`), stop the old services:

```bash
# macOS
launchctl unload ~/Library/LaunchAgents/com.sonarr.agent.plist
launchctl unload ~/Library/LaunchAgents/com.radarr.agent.plist
launchctl unload ~/Library/LaunchAgents/homebrew.mxcl.nzbget.plist
```

Keep Jackett running if Overseerr uses it.

## Configuration

Single config file at `~/.config/udl/config.toml`:

```toml
[library]
movies = "/path/to/movies"
tv = "/path/to/tv"

[paths]
incomplete = "/path/to/downloads/incomplete"
complete = "/path/to/downloads/complete"

[quality]
profile = "1080p"   # 720p, 1080p, 4k, 4k-only, remux

[tmdb]
apikey = "your-tmdb-api-key"

[[usenet.providers]]
name = "primary"
host = "news.example.com"
port = 563
tls = true
username = "user"
password = "pass"
connections = 30

[[indexers]]
name = "MyIndexer"
url = "https://indexer.example.com"
apikey = "key"

[plex]
token = "your-plex-token"  # optional, enables friend library checking + cleanup
watchlist = true            # optional: add new Watchlist gaps; local/shadow/friend copies are skipped

# Optional per-server overrides. Reputation is derived automatically from
# observed transfers (success rate and measured throughput); these entries are
# only for what observation cannot know.
[[plex.servers]]
name = "SomeDeadServer"
deny = true          # never use this server

[[plex.servers]]
name = "BestFriend"
prefer = true        # tried ahead of servers without this flag
bias = 25            # optional nudge, in percent of reliability

[seerr]
url = "https://requests.example.com"  # optional, Overseerr/Jellyseerr URL
apikey = "your-seerr-api-key"         # auto-approves requests and adds to UDL

[web]
port = 9876          # optional, enables web dashboard
bind = "127.0.0.1"   # default: localhost only
```

## Library Import

UDL can scan an existing media directory, identify files via TMDB, and import them
into the library with canonical naming. Handles edge cases that trip up simpler parsers:

- **Year-in-title movies**: `2001.A.Space.Odyssey.1968.1080p.BluRay` → title="2001 A Space Odyssey", year=1968
- **Edition tags**: `Blade.Runner.The.Final.Cut.1982.1080p.BluRay` → title="Blade Runner", edition="The Final Cut"
- **Noise tokens**: `Movie.PROPER.REPACK.2024.1080p.WEB-DL` → title="Movie"
- **Year-as-season** (Plex annual shows): `S2024E02` → season=2024, episode=2
- **Diacritic folding**: Shōgun → Shogun, Fóstbræður → Fostbraedur (ð→d, þ→th, æ→ae, ō→o)
- **Fuzzy year matching**: accepts ±1 year offset between release and TMDB (production vs release year)

Tested against a real Plex library: 104/107 movies and 1067/1072 TV episodes identified
correctly. Remaining gaps are TMDB coverage issues, not parser failures.

## File Naming

Hardcoded, Plex-compatible. Folders use spaces (human-readable), filenames use dots (scene-style).

**Movies:**
```
{library}/Movie Title (Year)/Movie.Title.Year.Quality.ext
```
Example:
```
movies/Die Hard (1988)/Die.Hard.1988.Bluray-1080p.mkv
movies/Dune Part Two (2024)/Dune.Part.Two.2024.WEBDL-1080p.mkv
```

**TV:**
```
{library}/Show Name (Year)/Season 01/Show.Name.S01E01.Episode.Title.Quality.ext
```
Example:
```
tv/The Bear (2022)/Season 01/The.Bear.S01E01.System.WEBDL-1080p.mkv
tv/Severance (2022)/Season 02/Severance.S02E01.Hello.Ms.Cobel.WEBDL-1080p.mkv
```

Quality tags: `SDTV`, `HDTV-720p`, `WEBDL-1080p`, `Bluray-1080p`, `WEBDL-2160p`, `Bluray-2160p`, `Remux-1080p`, `Remux-2160p`.

No configurable naming templates. This is the way.

## Download Pipeline

```
Search indexers → Score & filter releases (or LLM pick) → Fetch NZB
  → NNTP segment download (connection pooling, retry, backoff)
  → yEnc decode → PAR2 verify/repair → RAR/7z extract
  → Magic byte detection (handles obfuscated filenames)
  → Import to library with canonical naming
```

Failed downloads are automatically blocklisted so re-search picks a different release.
A download that a restart interrupted continues where it stopped. Disk space is checked before starting (2x + 1GB).

## Testing

```bash
make test                                         # all tests
make test-race                                    # race detector pass
go test ./... -count=1                            # all tests
go test -race ./... -count=1                      # race detector pass
go test ./internal/parser/ -v                     # parser edge cases
go test ./internal/daemon/ -run TestPipeline -v   # integration tests
go test ./internal/daemon/ -run TestLibrary -v    # library management tests
```

## Architecture

- **Single binary**, single config (`~/.config/udl/config.toml`), single SQLite database (`~/.config/udl/udl.db`)
- **CLI ↔ Daemon** via `net/rpc` over Unix socket
- **Scheduler** runs air-date-driven episode search (every 2m) and movie search sweeps (every 6h)
- **Plex integration** checks friend libraries before downloading (optional)
- **Seerr integration** auto-approves Overseerr/Jellyseerr requests and adds them to the library
- **LLM-assisted release selection** — when `codex` or `claude` CLI is in PATH, asks the LLM to pick the best release instead of pure score-ordering. Falls back to scoring when unavailable or on error
- **Quality profiles:** 720p, 1080p (default), 4k, 4k-only, remux — each with min/preferred/upgrade tiers, overridable per series, season or episode
- **Original language tracking** — stores TMDB original language for movies and series, displayed in CLI and web UI

## Design Principles

- Usenet only — no torrents
- Optional web dashboard — CLI is the primary interface
- No custom naming templates
- Minimal config surface — provider credentials, indexer keys, library paths
- A release with broken content is blocklisted for good; a failure that may pass, such as a lost connection, only blocks it for a while
- Atomic file imports (write to tmp, fsync, rename)
