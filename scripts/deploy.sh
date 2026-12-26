#!/bin/bash
# Deploy udl without ever leaving an unsigned binary on the live path.
#
# ~/bin/udl is shared: the daemon execs it, and so does every shadow agent that
# serves an NFS mount to Plex. Building straight onto that path is unsafe,
# because launchd's KeepAlive restarts an agent that exits — and a restarted
# agent execs whatever is there *now*. A binary whose signature was just
# replaced is ad-hoc signed, and an ad-hoc signature does not carry the TCC
# grant for /Volumes/Plex, so the mount would come up denied and Plex playback
# over the shadow would fail.
#
# So: build and sign a staging copy, then move it into place. rename(2) within
# a filesystem is atomic, so the live path holds a valid, signed binary at every
# instant. Activation then hands each running shadow over to the new binary; a
# stream reading from one stalls for a few seconds and carries on.
#
#   scripts/deploy.sh build      # build ~/bin/udl.new, print the sign command
#   scripts/deploy.sh sign       # sign it, from SSH too
#   scripts/deploy.sh activate   # swap it in and restart the daemon
set -euo pipefail

BIN="${UDL_BIN:-$HOME/bin/udl}"
STAGE="$BIN.new"
PLIST="${UDL_PLIST:-$HOME/Library/LaunchAgents/com.udl.daemon.plist}"
SHADOW_DIR="${UDL_SHADOW_DIR:-$HOME/.config/udl/shadow}"
SIGN_ID="${UDL_SIGN_ID:-UDL}"
MCP_LABEL="com.jokull.udl-mcp"

usage() {
    echo "usage: $0 {build|sign|activate|status}" >&2
    exit 2
}

# is_adhoc reports whether a binary carries only an ad-hoc signature.
is_adhoc() {
    codesign -dv "$1" 2>&1 | grep -q 'Signature=adhoc'
}

cmd_build() {
    echo "building $STAGE"
    go build -o "$STAGE" ./cmd/udl
    echo
    echo "Built and unsigned. Next: $0 sign, then $0 activate"
}

# cmd_sign signs the staged binary. The login keychain is unlocked only in the
# desktop session, so codesign runs there as a one-off launchd job; that works
# from SSH while the user is logged in. codesign must be on the key's "Always
# Allow" list, or a dialog waits on the screen and this gives up.
cmd_sign() {
    [[ -f "$STAGE" ]] || { echo "no staged binary at $STAGE — run '$0 build' first" >&2; exit 1; }
    local label="com.jokull.udl-sign" domain dir code=""
    domain="gui/$(id -u)"
    dir=$(mktemp -d)
    plutil -create xml1 "$dir/job.plist"
    plutil -insert Label -string "$label" "$dir/job.plist"
    plutil -insert RunAtLoad -bool true "$dir/job.plist"
    plutil -insert StandardOutPath -string "$dir/out" "$dir/job.plist"
    plutil -insert StandardErrorPath -string "$dir/out" "$dir/job.plist"
    plutil -insert ProgramArguments -json "[\"/usr/bin/codesign\",\"--force\",\"--identifier\",\"udl\",\"--sign\",\"$SIGN_ID\",\"$STAGE\"]" "$dir/job.plist"
    launchctl bootout "$domain/$label" 2>/dev/null || true
    launchctl bootstrap "$domain" "$dir/job.plist"
    for _ in $(seq 60); do
        sleep 1
        code=$(launchctl print "$domain/$label" 2>/dev/null | awk '/last exit code = [0-9]/ { print $5 }')
        [[ -n "$code" ]] && break
    done
    launchctl bootout "$domain/$label" 2>/dev/null || true
    if [[ "$code" != 0 ]] || is_adhoc "$STAGE" || ! codesign --verify "$STAGE"; then
        echo "not signed (exit ${code:-none}): $(cat "$dir/out" 2>/dev/null)" >&2
        echo "If a Keychain dialog is on the screen, choose Always Allow and run this again." >&2
        rm -rf "$dir"
        exit 1
    fi
    rm -rf "$dir"
    # A different certificate would lose the volume access macOS granted.
    if [[ -f "$BIN" && "$(requirement "$BIN")" != "$(requirement "$STAGE")" ]]; then
        echo "signed, but not with the installed binary's identity; do not activate" >&2
        exit 1
    fi
    echo "signed $STAGE"
}

requirement() { codesign -d -r- "$1" 2>&1 | grep '^designated'; }

cmd_activate() {
    [[ -f "$STAGE" ]] || { echo "no staged binary at $STAGE — run '$0 build' first" >&2; exit 1; }

    if ! codesign -dv "$STAGE" >/dev/null 2>&1; then
        echo "refusing to activate: $STAGE is not signed" >&2
        exit 1
    fi
    if is_adhoc "$STAGE"; then
        echo "refusing to activate: $STAGE is ad-hoc signed." >&2
        echo "An ad-hoc signature changes every build, so it does not carry the" >&2
        echo "existing TCC grant for /Volumes/Plex and the daemon and shadow" >&2
        echo "agents would lose access. Sign it with the '$SIGN_ID' identity:" >&2
        echo "    codesign --force --sign \"$SIGN_ID\" \"$STAGE\"" >&2
        exit 1
    fi

    echo "stopping the daemon"
    launchctl unload "$PLIST" 2>/dev/null || true

    # Atomic swap: the live path is never a partially written or unsigned file.
    mv -f "$STAGE" "$BIN"
    echo "installed $BIN ($(codesign -dv "$BIN" 2>&1 | grep -m1 '^Identifier=' || true))"

    echo "starting the daemon"
    launchctl load "$PLIST"

    sleep 2
    # The MCP server talks to the daemon, which only answers its own build.
    if launchctl list "$MCP_LABEL" >/dev/null 2>&1; then
        echo "restarting $MCP_LABEL"
        launchctl kickstart -k "gui/$(id -u)/$MCP_LABEL"
    fi
    hand_over_shadows
    cmd_status
}

# shadow_started prints when a shadow's server started, from its own report: a
# handover keeps the process, so neither its pid nor its age shows one.
shadow_started() {
    local report="$SHADOW_DIR/$1.health"
    grep -q "\"pid\": $2," "$report" 2>/dev/null || return 0
    sed -n 's/.*"started_at": "\([^"]*\)".*/\1/p' "$report"
}

shadow_pid() { launchctl list | awk -v l="$1" '$3 == l && $1 ~ /^[0-9]+$/ { print $1 }'; }

# hand_over_shadows restarts the shadow agents onto the installed binary, one at
# a time. Only an agent whose own report says so can be restarted without
# breaking streams; one from an older build is left for cmd_status to report.
hand_over_shadows() {
    local label name pid before now report
    while read -r label; do
        name=${label#com.jokull.udl-shadow-}
        pid=$(shadow_pid "$label")
        report="$SHADOW_DIR/$name.health"
        [[ -n "$pid" ]] || continue
        grep -q "\"pid\": $pid," "$report" 2>/dev/null &&
            grep -q '"restart_safe": true' "$report" || continue
        before=$(shadow_started "$name" "$pid")
        echo "handing over $label"
        kill -HUP "$pid"
        now=""
        for _ in $(seq 60); do
            sleep 1
            now=$(shadow_started "$name" "$(shadow_pid "$label")")
            [[ -n "$now" && "$now" != "$before" ]] && break
        done
        if [[ -z "$now" || "$now" == "$before" ]]; then
            echo "$label did not come back; leaving the other shadows alone" >&2
            return 1
        fi
    done < <(launchctl list | awk '$3 ~ /^com\.jokull\.udl-shadow-/ { print $3 }')
}

cmd_status() {
    local result=0
    if pgrep -f 'udl daemon' >/dev/null; then
        echo "daemon: running"
    else
        echo "daemon: NOT running"
        result=1
    fi

    # Check the shadow mounts themselves, discovered from the mount table rather
    # than assumed: the mount points are not where the Plex library paths suggest.
    local any=0
    while read -r m; do
        [[ -n "$m" ]] || continue
        any=1
        if probe_path "$m"; then
            echo "shadow:  $m responsive$(in_use_note "$m")"
        else
            echo "shadow:  $m NOT RESPONDING"
            result=1
        fi
    done < <(nfs_mounts)
    [[ $any -eq 1 ]] || echo "shadow:  no shadow mounts found"

    if is_adhoc "$BIN"; then
        echo "binary:  $BIN (AD-HOC — TCC grants will not persist)"
        result=1
    else
        echo "binary:  $BIN (signed)"
    fi

    agent_versions || result=1
    return "$result"
}

# Replacing an executable does not update processes already running it. A start
# time before the installed binary's mtime is a conservative signal that an
# agent still runs the old code. A shadow reports its own start time; for the
# rest, and a shadow without a report, the process start time stands in.
agent_versions() {
    local installed listing pid status label started epoch result=0
    installed=$(stat -f '%m' "$BIN") || return 1
    listing=$(launchctl list) || return 1
    while read -r pid status label; do
        [[ "$label" == com.jokull.udl-shadow-* || "$label" == "$MCP_LABEL" ]] || continue
        if [[ ! "$pid" =~ ^[0-9]+$ ]]; then
            echo "agent:   $label NOT running"
            result=1
            continue
        fi
        started=$(shadow_started "${label#com.jokull.udl-shadow-}" "$pid")
        if [[ -n "$started" ]]; then
            epoch=$(date -j -u -f '%Y-%m-%dT%H:%M:%S' "${started:0:19}" '+%s' 2>/dev/null) || epoch=""
        else
            started=$(LC_ALL=C ps -p "$pid" -o lstart=) || started=""
            epoch=$(LC_ALL=C date -j -f '%a %b %e %T %Y' "$started" '+%s' 2>/dev/null) || epoch=""
        fi
        if [[ ! "$epoch" =~ ^[0-9]+$ ]]; then
            echo "agent:   $label start time unavailable; deployment not verified"
            result=1
        elif (( epoch < installed )); then
            echo "agent:   $label RESTART PENDING (process predates installed binary)"
            echo "         When nothing is playing: launchctl kickstart -k gui/$(id -u)/$label"
            result=1
        else
            echo "agent:   $label started after installed binary"
        fi
    done <<< "$listing"
    return "$result"
}

# nfs_mounts lists the shadow mounts, which are loopback NFS exports.
nfs_mounts() {
    mount | awk '/\(nfs/ && $1 ~ /^127\.0\.0\.1:/ { print $3 }'
}

# in_use_note reports whether anything has a file open under a mount, which
# decides whether unmounting that shadow is disruptive. Scoping lsof to the
# mount keeps this to a few hundred milliseconds; unscoped it takes tens of
# seconds.
in_use_note() {
    local n output result=0
    output=$(bounded 8 lsof -n "$1" 2>&1) || result=$?
    # lsof returns 1 with no output for no matches. Timeouts, diagnostics,
    # and other failures do not establish that a mount is idle.
    if (( result != 0 )) && ! { (( result == 1 )) && [[ -z "$output" ]]; }; then
        echo "  (open-file check failed; assume it is in use)"
        return
    fi
    n=$(printf '%s\n' "$output" | tail -n +2 | wc -l | tr -d ' ')
    if [[ "$n" -gt 0 ]]; then
        echo "  ⚠ $n open file(s) — unmounting would break them"
    else
        echo "  (idle)"
    fi
}

# bounded runs a command under a wall-clock alarm and returns its status, so a
# hung mount cannot stall this script.
bounded() {
    local secs="$1"
    shift
    if [[ -x /usr/bin/perl ]]; then
        # Do not inherit a locale that Perl cannot initialise. In particular,
        # launch/agent shells can carry C.UTF-8 even though macOS does not ship
        # that locale; Perl then exits before exec and every healthy mount is
        # reported as unresponsive.
        LC_ALL=C LANG=C /usr/bin/perl -e 'alarm shift; exec @ARGV' "$secs" "$@"
        return $?
    fi
    "$@"
}

# probe_path reports whether a path answers within a few seconds, so that a hung
# mount cannot stall this script. It must not rely on `timeout`: that is a shell
# function in an interactive session, not a program a script can exec, so a
# child shell fails with 127 and every mount looks dead.
probe_path() {
    bounded 5 ls "$1" >/dev/null 2>&1
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    case "${1:-}" in
        build) cmd_build ;;
        sign) cmd_sign ;;
        activate) cmd_activate ;;
        status) cmd_status ;;
        *) usage ;;
    esac
fi
