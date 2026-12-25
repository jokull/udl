# AGENTS.md

## Project

UDL (Usenet Download Layer) — a single Go binary replacing Sonarr + Radarr + NZBGet for Usenet-based media automation. CLI-first, daemon-mode, opinionated defaults.

## Ownership

The owner has handed this project to its agents: code quality, git, issues and public
releases. Act on your own judgment and report what you did afterwards.

**Yours, without asking:**

- Fix problems you come across, in their own commits, with a test that fails without the fix.
- Commit and push to `main` once `go vet`, `go test ./...` and `go test -race ./...` pass,
  then see CI go green. The repo is public: read the diff for tokens and private details.
- Build, activate and verify on the live box (see Code Signing & Deploy).
- Triage, answer and close issues, each closure backed by evidence.
- Release when `main` holds something users should have. Run that exact commit live first,
  then tag it `vX.Y.Z` and run `goreleaser release --clean --release-notes <file>` on the
  live box with `GITHUB_TOKEN=$(gh auth token)`, which publishes to GitHub and
  `jokull/homebrew-tap`. Write the notes for users: what changes for them, what to do.
  Finish by downloading the release and checking it against its checksums.

**The owner's, so ask first:**

- Signing the binary: the Keychain prompt is theirs.
- Deleting, replacing or renaming media in the library, and adding or removing titles.
  Look at the files on disk before proposing it; the database alone can be wrong.
- Anything that interrupts playback, such as restarting a shadow mount with open files.
- Dropping a feature, or changing a default that users rely on.

A mistake that cost the owner something goes at the top of the report.

## Quick Reference

```bash
go build -o udl ./cmd/udl     # build
go test ./... -count=1         # all tests
go test -race ./... -count=1   # race detector
./udl daemon                   # start daemon (foreground)
./udl status                   # check daemon
./udl movie add "Title"        # add movie
./udl movie search "Title"     # search indexers
./udl movie list               # list movies
./udl tv add "Title"           # add TV series
./udl queue                    # show download queue
```

## Architecture

- **Single binary**, single config (`~/.config/udl/config.toml`), single db (`~/.config/udl/udl.db`)
- **CLI ↔ Daemon** via `net/rpc` over Unix socket (`~/.config/udl/udl.sock`)
- **Web UI** at `udl.plex.uno` (Caddy reverse proxy → localhost:9876), htmx + SSE
- **Daemon** runs: episode search (air-date-driven, 2m tick), movie search sweep (6h), downloader (polls queue every 5s)
- **Download pipeline:** fetch NZB → parse → NNTP segment download → yEnc decode → PAR2 verify/repair → RAR/7z extract → cleanup → import to library
- **Plex download pipeline:** probe → verified 2 MiB range blocks into a persistent `.part` (+ `.meta.json` resume sidecar) → exact-size check → rename → import. Interruptions resume from the last verified block; the partial is only discarded on terminal failures or after the retry budget is spent.
- **Status changes (`internal/database/lifecycle.go`):** the only file that may write a
  movie's or episode's `status` (a test enforces it). `transition` refuses illegal moves and
  logs every change with its reason (`udl queue log [title]`). Record what belongs together
  in one transaction (status + history + blocklist). Waiting for a retry is stored
  (`retry_at`, `retry_count`), never kept in memory. A running download is recognised by the
  worker that holds it (`Downloader.claim`), never by a timer.
- **Crash safety:** `crash_test.go` kills the pipeline after every `d.at("step")`, restarts it
  and checks the item is imported exactly once. A new pipeline step gets its own `d.at`.
  A shutdown (`stopping(ctx)`) must leave the item as it was: blame nothing, delete nothing.
- **Disk check (`libraryfiles.go`):** every 6h, "downloaded" items without a usable file are
  reported in `udl status`, never reset. An empty or missing library root is "offline".
- **Comparing library files:** by identity (`sameFile`, `identify`), never by path text. A
  library behind a link has two valid paths per file, and "path differs, so delete the old
  one" then deletes the only copy. Walk a library with `walkDir`; `filepath.WalkDir` does
  not enter a root that is a link. `library cleanup --delete` wants `--confirm <n>` above 10.
- **Failure taxonomy (`internal/failure`):** every failure carries a class — `content`,
  `manual`, `missing`, `transport`, `permission`, `local`, `client`, `unknown`. Only
  `content`/`manual` block a release permanently; `local`/`client` record nothing at all
  (our fault is not the release's), and the rest cool down and lapse. `BlamesSource()`
  decides whether a failure counts against a friend, `BlamesUs()` whether it spends the
  retry budget. Classify from typed errors (`rangefetch.HTTPError`, `newznab.Error.Kind`,
  `nntp.IsArticleNotFound`), never from message text.
- **Friend-server selection:** derived from `server_attempts` (Beta-smoothed success rate + measured MB/s over 30 days), ranked reliability-band first then speed, with a derived transport-failure circuit breaker and 10% exploration. `[[plex.servers]]` in config carries only deny/prefer/bias overrides.

## Package Map

```
cmd/udl/main.go          CLI entry (cobra commands, thin RPC wrappers)
internal/
  config/                 TOML config loading + validation
  database/               SQLite schema, models, CRUD (WAL mode, foreign keys)
  daemon/
    daemon.go             RPC service (AddMovie, ListSeries, SearchMovie, etc.)
    downloader.go         Download queue processor
    scheduler.go          Air-date-driven episode search + movie search sweep
    searcher.go           Release scoring, cleanTitle() for movie matching, year validation
    serverrank.go         Plex friend ranking (reliability band, speed, exploration, breaker)
    doctor.go             `udl doctor` — health checks plus parked/partial/log findings
    plexprobe.go          `udl plex probe` — measures each friend through the real transport
  backoff/                Exponential backoff: Policy (delay per failure) and Gate (pause one
                          service). Use it for any retry pacing; do not hand-roll another
  failure/                Failure classes and what each one justifies (blocking, cooldown,
                          whose fault) — shared by blocklist, retry budget and reputation
  logging/                Log rotation: truncate-in-place, because launchd holds the fd
  newznab/                Newznab API client (search, NZB fetch)
  nntp/
    conn.go               NNTP protocol (connect, auth, body fetch)
    pool.go               Connection pooling per provider
    engine.go             Multi-file download coordination
  nzb/                    NZB XML parser
  parser/                 Release title parser (regex: title, year, S/E, quality, group)
  quality/                Quality tier enum (SDTV→Remux-2160p), profiles, ShouldGrab()
  rangefetch/             Validated, resumable HTTP byte-range transport shared by
                          shadow streaming and Plex downloads (strict 206/Content-Range
                          checks, resource identity, per-block resume sidecar)
  organize/               File renaming + import (hardcoded Plex-compatible naming)
  par2/                   PAR2 binary parser (FileDesc packets, hash16k matching)
  postprocess/            PAR2 rename + verify (par2), RAR (rardecode) and 7z (sevenzip) unpacking, cleanup
  tmdb/                   TMDB API wrapper (movies, TV, TVDB/IMDB cross-refs)
  plex/                   Plex friend-server availability check
  migrate/                Sonarr/Radarr import commands
  web/                    Embedded HTTP server (htmx templates, SSE queue updates)
  yenc/                   yEnc binary-to-text decoder with CRC32 verification
```

## Key Dependencies

- Go 1.24, `modernc.org/sqlite` (pure Go, no CGo), `spf13/cobra`, `cyruzin/golang-tmdb`
- `nwaples/rardecode` v2 for RAR, `bodgit/sevenzip` for 7z, `golang.org/x/text` for unicode normalization
- External: `par2` (brew install) for PAR2 verify/repair

## Production Environment

- **Binary:** `~/bin/udl`, LaunchAgent `com.udl.daemon.plist`
- **Library:** `/Users/jokull/Plex/media/{tv,movies}`
- **Downloads:** `/Volumes/Plex/downloads/` (external exFAT volume)
- **Logs:** `~/Library/Logs/udl.log` (bounded: the daemon truncates it past 64 MiB every
  15 min, keeping an 8 MiB `.1`. launchd owns the descriptor, so rotation truncates in
  place — a rename would leave launchd appending to the rotated file)
- **Old Sonarr/Radarr/NZBGet:** unloaded, configs preserved at `~/mediaserver/.config/{radarr,sonarr}/`
- See [CURRENT-SETUP.md](CURRENT-SETUP.md) for API keys and legacy setup details

## Code Signing & Deploy

The binary accesses `/Volumes/Plex` (removable volume) which requires macOS TCC permission.
A self-signed "UDL" certificate in the login keychain provides a stable signing identity so
TCC grants persist across rebuilds (ad-hoc `--sign -` pins to CDHash which changes every build).

**Deploy flow — Claude stages, human signs, Claude activates:**
1. Agent: `./scripts/deploy.sh build` (builds `~/bin/udl.new`, never the live path)
2. **Human runs in terminal:** `codesign --force --sign "UDL" ~/bin/udl.new`
3. Agent: `./scripts/deploy.sh activate` (atomic swap + restart + health check)

**Never build directly onto `~/bin/udl`.** That path is shared by the daemon and
every shadow agent serving an NFS mount to Plex. A build there leaves an
unsigned/ad-hoc binary where a `KeepAlive` restart can exec it, and an ad-hoc
signature has lost the TCC grant for `/Volumes/Plex` — the shadow would come up
denied and break playback. `activate` refuses to install an ad-hoc binary for
the same reason.

Checking on the box (`./scripts/deploy.sh status` does all of this, with
timeouts so a hung mount cannot stall you):
- Note that `timeout` is a shell function in an interactive session, **not** a
  program: a script that execs it fails with 127 and misreports. Use
  `/usr/bin/perl -e 'alarm N; exec @ARGV'` inside scripts.

The codesign step requires Keychain access to the private key which triggers a macOS dialog —
this cannot be automated from Claude Code's sandbox without storing the login password in
plaintext (`security set-key-partition-list`), which we don't do.

## Diagnosing a live install

`udl doctor` runs everything below and attaches the fix to each finding. By hand:

```bash
udl status                 # daemon, queue, failed (24h), blocklisted (active), parked
udl doctor                 # all checks + parked items, partials, cooling friends, log size
udl queue log [title]      # recent status changes and why
udl queue                  # downloads, including failed ones with their error
udl blocklist              # blocks in force (--all includes lapsed cooldowns)
udl plex probe             # measure friends now instead of waiting for traffic
tail -f ~/Library/Logs/udl.log
```

Traps this codebase has already fallen into, worth remembering:

- **The HTTP User-Agent.** NZBFinder answers Go's default `Go-http-client/1.1` with a
  Cloudflare 403 that looks like a dead release. Every outbound request goes through
  `internal/httpclient` (or `newznab.Client`, which is the indexer choke point).
- **Timestamp types.** `modernc.org/sqlite` decodes a direct `TIMESTAMP` column reference
  as `time.Time`, but an aggregate like `MAX(created_at)` as text. Scan the first into
  `sql.NullTime` and the second into a string; parsing the wrong rendering fails silently
  because callers ignore the error.
- **Never delete what you did not create.** `library prune-incomplete` only removes
  directories whose name parses as one of the daemon's own layouts, and reports anything
  else instead of removing it.
- **Never restart a shadow that is in use.** Its NFS file handles are random UUIDs held
  in one process's memory, so a restart turns every handle a client already holds into
  ESTALE and whatever is streaming from that mount fails (the mounts are `hard,nointr`,
  so the read blocks first and then errors). `udl shadow enable`/`disable` both do this;
  `./scripts/deploy.sh status` reports each mount's open file count. For the same reason
  the daemon bounds the shadow logs by truncating them in place — do not give a shadow
  agent its own `--log-file`, since that could only take effect on a restart.
  `docs/nfs-sharp-edges.md` has the mechanism.

## Conventions

- **Quality profiles:** 720p, 1080p (default), 4k, 4k-only, remux — each sets min/preferred/upgrade_until
- **File naming is hardcoded** — folders use spaces, filenames use dots: `Movie.Year.Quality.ext`, `Show.S01E01.Title.Quality.ext`
- **No torrents, no custom naming templates** — permanent scope exclusions
- **Title matching:** `cleanTitle()` in searcher.go strips to pure alphanumeric lowercase, exact equality
- **Year validation:** movie searches reject releases with wrong parsed year

## Planning Documents

- [OVERVIEW.md](OVERVIEW.md) — philosophy, feature overview
- [ARCHITECTURE.md](ARCHITECTURE.md) — system design, components, database schema, RPC methods
- [PIPELINE.md](PIPELINE.md) — download + post-processing pipeline design
- [RESEARCH.md](RESEARCH.md) — Go library ecosystem analysis, dependency decisions
- [CURRENT-SETUP.md](CURRENT-SETUP.md) — legacy Sonarr/Radarr/NZBGet setup

## Indexers

Config: `~/.config/udl/config.toml` — DOGnzb, omgwtf, Nzb.su (3 active). omgwtf frequently hits daily API limits.
