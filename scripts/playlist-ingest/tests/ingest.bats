#!/usr/bin/env bats
# Tests for ingest.sh: orphan sweep, stale-cursor recovery, deferred
# cursor advance, and KB index regeneration.

load lib

@test "orphan sweep: stale dir without .processed entry is reclaimed and re-ingested" {
    # Arrange: pre-create an orphan dir for VID100----- with junk content.
    mkdir -p "$ROOT/VID100-----/.transcript"
    : > "$ROOT/VID100-----/meta.json"
    set_playlist "VID100-----"

    # Act
    run_ingest

    # Assert: orphan log fired, video re-ingested cleanly.
    [ "$status" -eq 0 ]
    [[ "$output" == *"orphan dirs from failed prior runs (queued for retry): VID100-----"* ]] || false
    grep -Fxq -- "VID100-----" "$ROOT/.processed"
    [ -f "$ROOT/VID100-----/mock-synopsis-VID100-----.md" ]
}

@test "orphan sweep: dir already in .processed is left alone" {
    mkdir -p "$ROOT/VID101-----"
    : > "$ROOT/VID101-----/mock-synopsis-VID101-----.md"
    mark_processed "VID101-----"
    set_playlist ""

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" != *"orphan dirs from failed prior runs"* ]] || false
    [ -d "$ROOT/VID101-----" ]
}

@test "orphan sweep: dry run reports the orphan but does not delete its dir" {
    mkdir -p "$ROOT/VID102-----/.transcript"
    : > "$ROOT/VID102-----/meta.json"
    set_playlist "VID102-----"

    run_ingest --dry-run

    [[ "$output" == *"orphan dirs from failed prior runs (queued for retry): VID102-----"* ]] || false
    [ -f "$ROOT/VID102-----/meta.json" ]
    # Not ingested and not marked processed — a dry run only reports.
    [ ! -f "$ROOT/VID102-----/mock-synopsis-VID102-----.md" ]
    ! grep -Fxq -- "VID102-----" "$ROOT/.processed" || false
}

@test "dry-run interleaves sources by rank after orphan recovery" {
    mkdir -p "$ROOT/ORPHAN-----"
    set_playlist PLAY1------ PLAY2------
    export YOUTUBE_INGEST_QUEUE="$BATS_TEST_TMPDIR/backfill.ids"
    printf '%s\n' 'PLAY1------ # duplicate' QUEUE1----- QUEUE2----- > "$YOUTUBE_INGEST_QUEUE"
    channels_with @beta @alpha
    set_channel alpha ALPHA1----- ALPHA2----- OLD1-------
    set_channel beta BETA1------ BETA2------ OLD2-------
    set_cursor alpha OLD1-------
    set_cursor beta OLD2-------
    mark_processed OLD1------- OLD2-------

    run_ingest --dry-run
    [ "$status" -eq 0 ]
    queue="$(awk '/^# download$/ { list=1; next } /^(#|\[)/ { list=0 } list { print }' <<<"$output")"
    expected="$(printf '%s\n' ORPHAN----- PLAY1------ ALPHA1----- BETA1------ PLAY2------ QUEUE1----- ALPHA2----- BETA2------ QUEUE2-----)"
    [ "$queue" = "$expected" ]
    [ -d "$ROOT/ORPHAN-----" ]
    [ ! -e "$ROOT/PLAY1------" ]
}

@test "installed ytt ingest enters Bash only for help" {
    prefix="$BATS_TEST_TMPDIR/prefix"
    scripts="$prefix/libexec/scripts/playlist-ingest"
    mkdir -p "$prefix/bin" "$scripts"
    cp "$YTT_GO_BIN" "$prefix/bin/ytt"
    cat > "$scripts/ingest.sh" <<'SCRIPT'
#!/bin/bash
if [[ "$1" == --help ]]; then
    printf 'help from bundled Bash\n'
    exit 0
fi
printf 'workflow entered Bash\n' >&2
exit 42
SCRIPT
    chmod +x "$scripts/ingest.sh"
    set_playlist GOARCH-----

    run "$prefix/bin/ytt" ingest
    [ "$status" -eq 0 ]
    grep -Fxq GOARCH----- "$ROOT/.processed"
    [ -s "$ROOT/GOARCH-----/mock-synopsis-GOARCH-----.md" ]

    run "$prefix/bin/ytt" ingest --help
    [ "$status" -eq 0 ]
    [ "$output" = 'help from bundled Bash' ]
}

@test "stale cursor (not in .processed): channel re-bootstraps from the newest upload" {
    channels_with "@stalechan"
    set_channel stalechan VIDA------- VIDB------- VIDC------- VIDD-------
    # Cursor points at VIDB------- but VIDB------- isn't in .processed — speculative leftover.
    set_cursor stalechan VIDB-------

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"cursor VIDB------- not in .processed; treating as stale and re-bootstrapping"* ]] || false
    # Walking past an untrusted cursor would backfill the whole channel.
    grep -Fxq -- "VIDA-------" "$ROOT/.processed"
    ! grep -Fxq -- "VIDC-------" "$ROOT/.processed" || false
    ! grep -Fxq -- "VIDD-------" "$ROOT/.processed" || false
    [ "$(cat "$ROOT/.channels/stalechan")" = VIDA------- ]
}

# A creator deleting, privating or members-locking the cursor video must not
# make the walk run to the end of the channel and ingest its history.
@test "a cursor video that leaves the feed does not backfill the channel" {
    channels_with "@gone"
    # Original feed: NEW1 CUR OLD1 OLD2 OLD3; CUR has since been deleted.
    set_channel gone NEW1------- OLD1------- OLD2------- OLD3-------
    mark_processed CUR--------
    set_cursor gone CUR--------

    run_ingest
    [ "$status" -eq 0 ]
    [[ "$output" == *"cursor CUR-------- is no longer in the feed"* ]] || false
    grep -Fxq NEW1------- "$ROOT/.processed"
    ! grep -Fxq OLD1------- "$ROOT/.processed" || false
    ! grep -Fxq OLD3------- "$ROOT/.processed" || false
    [ "$(cat "$ROOT/.channels/gone")" = NEW1------- ]

    # The next tick walks to the new cursor quietly.
    run_ingest
    [ "$status" -eq 0 ]
    ! grep -Fxq OLD1------- "$ROOT/.processed" || false
}

# With more than the walk limit of older uploads below a vanished cursor the
# walk used to be "truncated" on every tick, pinning the cursor while the
# whole history was ingested a batch at a time.
@test "a vanished cursor above a long history does not make every tick unhealthy" {
    channels_with "@big"
    ids="NEW1-------"
    for n in $(seq -w 10 70); do ids="$ids OLD$n------"; done
    set_channel big $ids
    mark_processed CUR--------
    set_cursor big CUR--------
    export YOUTUBE_INGEST_DOWNLOAD_BATCH=4

    run_ingest
    [ "$status" -eq 0 ]
    [ -z "$(reported | grep '^send problem')" ]
    grep -Fxq NEW1------- "$ROOT/.processed"
    ! grep -q '^OLD' "$ROOT/.processed" || false
}

# A busy channel (more new uploads than the walk limit, cursor still listed)
# stays a truncated walk: the cursor pins and nothing is skipped.
@test "more new uploads than the walk limit still pins the listed cursor" {
    channels_with "@busy"
    ids=""
    for n in $(seq -w 10 70); do ids="$ids NEW$n------"; done
    set_channel busy $ids PREV-------
    mark_processed PREV-------
    set_cursor busy PREV-------
    export YOUTUBE_INGEST_DOWNLOAD_BATCH=4

    run_ingest --download
    [ "$status" -eq 1 ]
    [[ "$output" == *"feed walk stopped at 50 new videos"* ]] || false
    [ "$(cat "$ROOT/.channels/busy")" = PREV------- ]
}

@test "trusted cursor (in .processed): walk stops at cursor" {
    channels_with "@trustchan"
    set_channel trustchan NEW1------- NEW2------- OLD1------- OLD2-------
    mark_processed "OLD1-------"
    set_cursor trustchan OLD1-------

    run_ingest

    [ "$status" -eq 0 ]
    grep -Fxq -- "NEW1-------" "$ROOT/.processed"
    grep -Fxq -- "NEW2-------" "$ROOT/.processed"
    # OLD2------- sits below the cursor and must NOT be picked up.
    ! grep -Fxq -- "OLD2-------" "$ROOT/.processed" || false
}

@test "deferred cursor advance: cursor stays put when oldest discovery fails" {
    # Feed: NEW-------- (newest) → OLD-------- (oldest, just above cursor PREV-------).
    # NEW-------- lands but OLD-------- fails. New cursor should stay at PREV------- because
    # advancement requires contiguous-from-old-cursor landings.
    channels_with "@defchan"
    set_channel defchan NEW-------- OLD-------- PREV-------
    mark_processed "PREV-------"
    set_cursor defchan PREV-------
    export MOCK_CLAUDE_FAIL="OLD--------"

    run_ingest

    [ "$status" -eq 1 ]
    grep -Fxq -- "NEW--------" "$ROOT/.processed"
    ! grep -Fxq -- "OLD--------" "$ROOT/.processed" || false
    # Cursor unchanged: still PREV-------. OLD-------- will be retried next run.
    [ "$(cat "$ROOT/.channels/defchan")" = "PREV-------" ]
    [[ "$output" == *"cursor unchanged"* ]] || false
}

@test "deferred cursor advance: cursor moves to newest when all land" {
    channels_with "@allchan"
    set_channel allchan NEWEST----- MIDDLE----- OLDEST----- PREV-------
    mark_processed "PREV-------"
    set_cursor allchan PREV-------

    run_ingest

    [ "$status" -eq 0 ]
    grep -Fxq -- "NEWEST-----" "$ROOT/.processed"
    grep -Fxq -- "MIDDLE-----" "$ROOT/.processed"
    grep -Fxq -- "OLDEST-----" "$ROOT/.processed"
    [ "$(cat "$ROOT/.channels/allchan")" = "NEWEST-----" ]
    [[ "$output" == *"cursor → NEWEST-----"* ]] || false
}

@test "spend limit: backlog is deferred without an unhealthy or recovery alert" {
    set_playlist "SPEND1-----"
    export MOCK_CLAUDE_SPEND_LIMIT="SPEND1-----"
    set_last_ingest_days_ago 15

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"deferred (synopsis providers at capacity"* ]] || false
    [[ "$output" != *"UNHEALTHY"* ]] || false
    [ -z "$(reported)" ]
    ! grep -Fxq -- "SPEND1-----" "$ROOT/.processed" 2>/dev/null || false
    # Marker is cleaned up by ingest.sh after detecting it.
    [ ! -f "$ROOT/.spend-limit" ]

    # The scheduled analyze-only tick must be quiet too, including when its
    # liveness stamp is old because capacity has prevented any landing.
    run_ingest --analyze
    [ "$status" -eq 0 ]
    [[ "$output" == *"deferred (synopsis providers at capacity"* ]] || false
    [[ "$output" != *"UNHEALTHY"* ]] || false
    [ -z "$(reported)" ]
}

@test "run watchdog: caps the fan-out and reports termination" {
    # A worker that outlives a tiny run cap forces the watchdog to fire.
    set_playlist "SLOW1------"
    export MOCK_CLAUDE_SLEEP=3
    export YOUTUBE_INGEST_RUN_TIMEOUT=1

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$output" == *"run watchdog: analyze fan-out exceeded 1s"* ]] || false
}

@test "missing coreutils timeout aborts before discovery and worker dispatch" {
    no_timeout="$BATS_TEST_TMPDIR/no-timeout"
    mkdir "$no_timeout"
    for tool in awk bash basename cat comm cut date dirname find grep head jq mkdir mktemp mv rm sed sleep sort tail tee touch tr uniq wc xargs yq; do
        ln -s "$(command -v "$tool")" "$no_timeout/$tool"
    done
    set_playlist "VID200-----"
    PATH="$no_timeout:$MOCKS_DIR" run_ingest --download
    [[ "$status" -eq 1 && "$output" == *"install GNU coreutils (timeout or gtimeout)"* ]] || {
        printf 'status=%s\n%s\n' "$status" "$output"
        return 1
    }
    [ ! -e "$ROOT/VID200-----" ]

    PATH="$no_timeout:$MOCKS_DIR" run_ingest_one --download VID200-----
    [[ "$status" -eq 1 && "$output" == *"install GNU coreutils (timeout or gtimeout)"* ]] || false
    [ ! -e "$ROOT/VID200-----" ]
}

@test "runner, standalone worker, and index use the same default ingest root" {
    export HOME="$BATS_TEST_TMPDIR/home"
    unset YOUTUBE_INGEST_ROOT
    root="$HOME/think/knowledge/youtube"

    run_ingest_one --download VID200-----
    [ "$status" -eq 0 ]
    [ -s "$root/VID200-----/.transcript/transcript.json" ]
    run_ingest --analyze
    [ "$status" -eq 0 ]
    grep -Fxq 'VID200-----' "$root/.processed"
    run "$YTT_GO_BIN" build-index
    [ "$status" -eq 0 ]
    [ -s "$root/youtube-knowledge-base.md" ]
}

@test "build-index runs after a successful pass" {
    set_playlist "VID200-----"

    run_ingest

    [ "$status" -eq 0 ]
    grep -Fxq -- "VID200-----" "$ROOT/.processed"
    [ -f "$ROOT/youtube-knowledge-base.md" ]
    [[ "$output" == *"index refreshed"* ]] || false
}

@test "build-index does NOT run when nothing was ingested" {
    set_playlist "VID201-----"
    mark_processed "VID201-----"

    run_ingest

    [ "$status" -eq 0 ]
    [ ! -f "$ROOT/youtube-knowledge-base.md" ]
    [[ "$output" != *"index refreshed"* ]] || false
}

@test "bootstrap: latest already in .processed adopts cursor without ingesting" {
    channels_with "@bootchan"
    set_channel bootchan ALREADY----
    mark_processed "ALREADY----"

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"bootstrapped, cursor=ALREADY---- (already processed)"* ]] || false
    [ "$(cat "$ROOT/.channels/bootchan")" = "ALREADY----" ]
}

@test "bootstrap: latest not yet processed → cursor deferred until ingest lands" {
    channels_with "@newchan"
    set_channel newchan FRESH------

    run_ingest

    [ "$status" -eq 0 ]
    grep -Fxq -- "FRESH------" "$ROOT/.processed"
    [ "$(cat "$ROOT/.channels/newchan")" = "FRESH------" ]
}

@test "bootstrap: ingest fails → no cursor file written (next run re-bootstraps)" {
    channels_with "@failchan"
    set_channel failchan BROKEN-----
    export MOCK_CLAUDE_FAIL="BROKEN-----"

    run_ingest

    [ "$status" -eq 1 ]
    ! grep -Fxq -- "BROKEN-----" "$ROOT/.processed" 2>/dev/null || false
    [ ! -f "$ROOT/.channels/failchan" ]
}

@test "ytt without build-index aborts before discovery" {
    set_playlist "NOINDEX----"
    old_ytt="$BATS_TEST_TMPDIR/old-ytt"
    cat > "$old_ytt" <<'EOF'
#!/usr/bin/env bash
# Stand-in for Homebrew 0.11.0: argparse help, no build-index subcommand.
echo "usage: ytt [-h] [-t | --json] [VIDEO ...]"
exit 0
EOF
    chmod +x "$old_ytt"
    export YOUTUBE_INGEST_YTT_BIN="$old_ytt"

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$output" == *"does not implement build-index"* ]] || false
    [ ! -e "$ROOT/NOINDEX----" ]
}

@test "ytt without synopsis aborts before discovery" {
    set_playlist "NOSYN------"
    old_ytt="$BATS_TEST_TMPDIR/old-ytt"
    cat > "$old_ytt" <<'EOF'
#!/usr/bin/env bash
echo "ytt build-index    regenerate the knowledge-base index"
exit 0
EOF
    chmod +x "$old_ytt"
    export YOUTUBE_INGEST_YTT_BIN="$old_ytt"

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$output" == *"does not implement synopsis"* ]] || false
    [ ! -e "$ROOT/NOSYN------" ]
}

@test "--help prints usage and touches nothing" {
    run_ingest --help

    [ "$status" -eq 0 ]
    [[ "$output" == *"Usage: ingest.sh"* ]] || false
    [ ! -s "$ROOT/.processed" ]
}

@test "non-URL playlist argument is rejected (the --help-as-playlist incident)" {
    run_ingest --frobnicate

    [ "$status" -eq 2 ]
    [[ "$output" == *"playlist must be an http(s) URL"* ]] || false
}

@test "network gate: unreachable network gives up loudly instead of running blind" {
    export MOCK_CURL_FAIL=1
    export YOUTUBE_INGEST_NETWORK_WAIT=0
    set_playlist "VID300-----"

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$output" == *"network still unreachable"* ]] || false
    ! grep -Fxq -- "VID300-----" "$ROOT/.processed" 2>/dev/null || false
}

@test "network gate: run proceeds once connectivity returns" {
    export MOCK_CURL_FAIL_COUNT=2
    export YOUTUBE_INGEST_NETWORK_POLL=1
    set_playlist "VID301-----"

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"network up after"* ]] || false
    grep -Fxq -- "VID301-----" "$ROOT/.processed"
}

@test "playlist enumeration failure is loud — never mistaken for an empty playlist" {
    export MOCK_YT_DLP_PLAYLIST_FAIL=1

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$output" == *"playlist enumeration FAILED"* ]] || false
    [[ "$output" == *"discovery source(s) FAILED; results incomplete"* ]] || false
}

@test "channel bootstrap fetch failure skips the channel, not the run" {
    # Regression: a channel with no cursor whose feed fetch fails used to
    # abort the whole script (bare command-substitution assignment under
    # set -e) — killing every scheduled run the morning after a new channel
    # was added while the network was down.
    channels_with "@deadchan" "@livechan"
    export MOCK_YT_DLP_CHANNEL_FAIL="deadchan"
    set_channel livechan LIVE1------

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$output" == *"channel @deadchan: feed fetch FAILED"* ]] || false
    grep -Fxq -- "LIVE1------" "$ROOT/.processed"
    [ ! -f "$ROOT/.channels/deadchan" ]
}

@test "channel steady-state fetch failure is loud, not 'nothing new'" {
    channels_with "@flakychan"
    mark_processed "PREV-------"
    set_cursor flakychan PREV-------
    export MOCK_YT_DLP_CHANNEL_FAIL="flakychan"

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$output" == *"channel @flakychan: feed fetch FAILED"* ]] || false
    [[ "$output" != *"channel @flakychan: nothing new"* ]] || false
    [ "$(cat "$ROOT/.channels/flakychan")" = "PREV-------" ]
}

@test "junk ids from a corrupted source are dropped; real ones still ingest" {
    # "Options:"/"[OPTIONS]" fail the charset; "yt-dlp" is charset-valid but
    # not 11 chars — both classes of junk must be dropped before fan-out.
    set_playlist "GOOD1------ Options: [OPTIONS] yt-dlp"

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"dropping junk id from queue: Options:"* ]] || false
    [[ "$output" == *"dropping junk id from queue: [OPTIONS]"* ]] || false
    [[ "$output" == *"dropping junk id from queue: yt-dlp"* ]] || false
    grep -Fxq -- "GOOD1------" "$ROOT/.processed"
    [ ! -d "$ROOT/Options:" ]
}

@test "ingest-one rejects a malformed video id before touching the filesystem" {
    run_ingest_one "../escape"

    [ "$status" -eq 2 ]
    [[ "$output" == *"invalid video id"* ]] || false
    [ ! -e "$ROOT/../escape" ]
}

@test "truncated channel feed: discoveries ingest, cursor pins, next run recovers the rest" {
    # Feed (newest-first): TRNEW1, TRNEW2, PREV(=cursor). The feed dies after
    # emitting TRNEW1, so TRNEW2 sits unseen between cursor and truncation
    # point — advancing the cursor to TRNEW1 would skip it forever.
    channels_with "@truncchan"
    set_channel truncchan TRNEW1----- TRNEW2----- PREV-------
    mark_processed "PREV-------"
    set_cursor truncchan "PREV-------"
    export MOCK_YT_DLP_CHANNEL_TRUNCATE="truncchan:1"

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$output" == *"feed walk TRUNCATED"* ]] || false
    grep -Fxq -- "TRNEW1-----" "$ROOT/.processed"
    ! grep -Fxq -- "TRNEW2-----" "$ROOT/.processed" || false
    [ "$(cat "$ROOT/.channels/truncchan")" = "PREV-------" ]
    [[ "$output" == *"cursor unchanged (feed walk truncated"* ]] || false

    # A healthy walk next run rediscovers the unseen video and only then
    # advances the cursor, to the newest upload now that both have landed.
    unset MOCK_YT_DLP_CHANNEL_TRUNCATE
    run_ingest

    [ "$status" -eq 0 ]
    grep -Fxq -- "TRNEW2-----" "$ROOT/.processed"
    [ "$(cat "$ROOT/.channels/truncchan")" = "TRNEW1-----" ]
}

# The shipped schedule runs --download and --analyze as separate jobs. The
# download tick fetches; the analyze tick processes after it ends. The
# cursor must still advance, and only the download job's walk writes it.
@test "split download/analyze ticks advance the channel cursor" {
    channels_with "@split"
    set_channel split NEW1------- PREV-------
    mark_processed PREV-------
    set_cursor split PREV-------

    run_ingest --download
    [ "$status" -eq 0 ]
    run_ingest --analyze
    [ "$status" -eq 0 ]
    grep -Fxq NEW1------- "$ROOT/.processed"

    set_channel split NEW2------- NEW1------- PREV-------
    run_ingest --download
    [ "$status" -eq 0 ]
    [ "$(cat "$ROOT/.channels/split")" = NEW1------- ]
    run_ingest --analyze
    [ "$status" -eq 0 ]
    grep -Fxq NEW2------- "$ROOT/.processed"

    run_ingest --download
    [ "$status" -eq 0 ]
    [ "$(cat "$ROOT/.channels/split")" = NEW2------- ]
}

# An analyze tick runs beside the download job and must not touch channel
# state: earlier versions let it consume and delete the download walk's
# .discovered and .partial files, which could free the cursor to pass ids a
# truncated walk never listed.
@test "an analyze tick leaves channel cursor state untouched" {
    channels_with "@pinned"
    set_channel pinned NEW1------- PREV-------
    mark_processed PREV-------
    set_cursor pinned PREV-------
    run_ingest_one --download NEW1-------
    # Left by an older binary's truncated download walk.
    printf 'NEW1-------\n' > "$ROOT/.channels/pinned.discovered"
    : > "$ROOT/.channels/pinned.discovered.partial"
    snapshot() { (cd "$ROOT/.channels" && for f in * .*; do [ -f "$f" ] && printf '%s:%s\n' "$f" "$(cat "$f")"; done; true); }
    before="$(snapshot)"

    run_ingest --analyze
    [ "$status" -eq 0 ]
    grep -Fxq NEW1------- "$ROOT/.processed"
    [ "$(snapshot)" = "$before" ]
}

# --- the 2026-07-10 regression: config orphaned by pinning the install ------

@test "orphaned channels config (cursors exist, config gone) is loud, not a cheerful no-op" {
    # Reproduces the 15-day outage: the scheduler was pinned to the Homebrew
    # binary, so config resolution pointed into the Cellar where the gitignored
    # channels.yaml has never existed. Cursors prove channels WERE working.
    no_channels_config
    set_cursor natebjones "PREV-------"
    mark_processed "PREV-------"
    set_playlist ""

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$output" == *"channels config MISSING"* ]] || false
    [[ "$output" == *"the config was orphaned, not disabled"* ]] || false
    [[ "$output" == *"natebjones"* ]] || false
    [[ "$(reported)" == *"send problem ytt ingest unhealthy"* ]] || false
    [[ "$(reported)" == *"channels config MISSING"* ]] || false
}

@test "no channels config and no cursors is a legitimate playlist-only setup (silent, exit 0)" {
    # The same missing file must NOT alert when channel ingest was simply never
    # enabled — otherwise every playlist-only user is permanently 'unhealthy'.
    no_channels_config
    set_playlist ""

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"skipping channel ingest"* ]] || false
    [[ "$output" != *"config was orphaned"* ]] || false
    [[ "$(reported)" != *"send problem "* ]] || false
}

@test "channels config resolves from XDG config dir, not the install directory" {
    use_xdg_channels_config "@xdgchan"
    set_channel xdgchan XDGVID1----
    set_playlist ""

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"channel @xdgchan"* ]] || false
    grep -Fxq -- "XDGVID1----" "$ROOT/.processed"
}

@test "explicit YOUTUBE_CHANNELS_FILE still wins over the XDG config dir" {
    use_xdg_channels_config "@xdgchan"
    export YOUTUBE_CHANNELS_FILE="$BATS_TEST_TMPDIR/explicit.yaml"
    printf 'channels:\n  - handle: "@explicitchan"\n' > "$YOUTUBE_CHANNELS_FILE"
    set_channel explicitchan EXPVID1----
    set_channel xdgchan XDGVID1----
    set_playlist ""

    run_ingest

    [ "$status" -eq 0 ]
    grep -Fxq -- "EXPVID1----" "$ROOT/.processed"
    ! grep -Fxq -- "XDGVID1----" "$ROOT/.processed" || false
}

@test "extra-id queue: pending IDs are ingested through the paced workers" {
    set_playlist ""
    export YOUTUBE_INGEST_QUEUE="$BATS_TEST_TMPDIR/backfill.ids"
    printf '%s\n' "QID100-----" "# comment" "QID101-----" "" > "$YOUTUBE_INGEST_QUEUE"

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"queue=$YOUTUBE_INGEST_QUEUE pending=2"* ]] || false
    grep -Fxq -- "QID100-----" "$ROOT/.processed"
    grep -Fxq -- "QID101-----" "$ROOT/.processed"
}

@test "extra-id queue: already-processed IDs are skipped" {
    set_playlist ""
    mark_processed "QID200-----"
    export YOUTUBE_INGEST_QUEUE="$BATS_TEST_TMPDIR/backfill.ids"
    printf '%s\n' "QID200-----" "QID201-----" > "$YOUTUBE_INGEST_QUEUE"

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"pending=1"* ]] || false
    grep -Fxq -- "QID201-----" "$ROOT/.processed"
}

@test "extra-id queue: junk lines are dropped rather than dispatched" {
    set_playlist ""
    export YOUTUBE_INGEST_QUEUE="$BATS_TEST_TMPDIR/backfill.ids"
    printf '%s\n' "not-an-id" "QID300-----" "Options:" > "$YOUTUBE_INGEST_QUEUE"

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"dropping junk id from queue: not-an-id"* ]] || false
    [[ "$output" == *"dropping junk id from queue: Options:"* ]] || false
    grep -Fxq -- "QID300-----" "$ROOT/.processed"
}

@test "UC-id channel handle walks /channel/UC…/videos" {
    channels_with "UCabcdefghijklmnopqrstuv"
    set_channel UCabcdefghijklmnopqrstuv UCVID1-----
    set_playlist ""

    run_ingest

    [ "$status" -eq 0 ]
    grep -Fxq -- "UCVID1-----" "$ROOT/.processed"
    [ -f "$ROOT/.channels/UCabcdefghijklmnopqrstuv" ]
}

# --- staleness backstop: success that produces nothing, forever -------------

@test "staleness: idle analysis defers during a download cooldown without reporting recovery" {
    channels_with "@quietchan"
    set_last_ingest_days_ago 15
    printf 'HTTP Error 429\n' | "$YTT_GO_BIN" ingest-control download-failure || [ "$?" -eq 75 ]

    run_ingest --analyze

    [ "$status" -eq 0 ]
    [[ "$output" == *"idle analysis: YouTube download deferred until "*"after HTTP 429"* ]] || false
    [ ! -s "$BLURTER_LOG" ]
}

@test "staleness: a just-expired download cooldown waits for the recovery probe" {
    channels_with "@quietchan"
    set_last_ingest_days_ago 15
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --analyze

    [ "$status" -eq 0 ]
    [[ "$output" == *"freshness waits for the recovery probe"* ]] || false
    [[ "$output" != *"nothing ingested for"* ]] || false
    [ ! -s "$BLURTER_LOG" ]
}

@test "staleness: analysis that lands nothing during an active cooldown stays quiet" {
    channels_with "@quietchan"
    set_last_ingest_days_ago 15
    mkdir -p "$ROOT/PENDFAIL---/.transcript"
    printf '%s\n' '{"video_id":"PENDFAIL---"}' > "$ROOT/PENDFAIL---/.transcript/transcript.json"
    printf '%s\n' '{"id":"PENDFAIL---"}' > "$ROOT/PENDFAIL---/meta.json"
    export MOCK_CLAUDE_FAIL="PENDFAIL---"
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now + 3600 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --analyze

    [ "$status" -eq 1 ]
    [[ "$output" == *"YouTube download deferred until"* ]] || false
    [[ "$output" != *"nothing ingested for"* ]] || false
}

@test "staleness: a cooldown with no probe for hours is still unhealthy" {
    channels_with "@quietchan"
    set_last_ingest_days_ago 15
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 3 * 3600 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --analyze

    [ "$status" -eq 1 ]
    [[ "$output" == *"nothing ingested for 15 days"* ]] || false
}

@test "rate-limit recovery probes one local id and does not walk YouTube" {
    channels_with "@quietchan"
    set_channel quietchan "CHAN1------"
    set_playlist "PLAY1------"
    export YOUTUBE_INGEST_QUEUE="$BATS_TEST_TMPDIR/backfill.ids"
    printf '%s\n' "QIDPROBE---" > "$YOUTUBE_INGEST_QUEUE"
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"skipping the YouTube catalogue"* ]] || false
    [[ "$output" != *"channel @"* ]] || false
    [[ "$output" != *"PLAY1------"* ]] || false
    [ -s "$ROOT/QIDPROBE---/.transcript/transcript.json" ]
    [ ! -s "$ROOT/CHAN1------/.transcript/transcript.json" ]
    [ ! -s "$ROOT/PLAY1------/.transcript/transcript.json" ]
}

@test "rate-limit recovery ignores ineligible queue entries and lists the playlist" {
    channels_with "@quietchan"
    set_playlist "PLAY1------"
    export YOUTUBE_INGEST_QUEUE="$BATS_TEST_TMPDIR/backfill.ids"
    printf '%s\n' "not-an-id" "REJECTED---" > "$YOUTUBE_INGEST_QUEUE"
    printf '%s\n' "REJECTED---" >> "$ROOT/.download-failed"
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"one playlist listing"* ]] || false
    [[ "$output" != *"skipping the YouTube catalogue"* ]] || false
    [ -s "$ROOT/PLAY1------/.transcript/transcript.json" ]
    [ ! -e "$ROOT/REJECTED---" ]
}

@test "rate-limit recovery probes the throttled video before the queue" {
    channels_with "@quietchan"
    set_playlist "PLAY1------"
    export YOUTUBE_INGEST_QUEUE="$BATS_TEST_TMPDIR/backfill.ids"
    printf '%s\n' "OTHERID----" > "$YOUTUBE_INGEST_QUEUE"
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000, probe: "QIDPROBE---"}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"probing QIDPROBE---, the video that was throttled"* ]] || false
    [[ "$output" != *"PLAY1------"* ]] || false
    [ -s "$ROOT/QIDPROBE---/.transcript/transcript.json" ]
    [ ! -e "$ROOT/OTHERID----/.transcript/transcript.json" ]
}

@test "rate-limit recovery lists one channel when nothing else is waiting" {
    channels_with "@a" "@b"
    set_channel a "CHANA------"
    set_channel b "CHANB------"
    set_playlist ""
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"listing channels until one video"* ]] || false
    [[ "$output" == *"channel @a:"* ]] || false
    [[ "$output" != *"channel @b:"* ]] || false
    [ -s "$ROOT/CHANA------/.transcript/transcript.json" ]
    [ ! -e "$ROOT/CHANB------/.transcript/transcript.json" ]
}

@test "rate-limit recovery does not retry a transient fetch" {
    channels_with "@quietchan"
    set_playlist "PLAY1------"
    export YOUTUBE_INGEST_QUEUE="$BATS_TEST_TMPDIR/backfill.ids"
    printf '%s\n' "QIDPROBE---" > "$YOUTUBE_INGEST_QUEUE"
    export YOUTUBE_INGEST_FETCH_RETRIES=5
    export MOCK_YTT_FAIL="QIDPROBE---"
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --download

    [ "$status" -eq 1 ]
    ! grep -q "will retry" "$ROOT/.ingest.log" || false
    grep -q "after 1 attempt" "$ROOT/.ingest.log"
}

@test "rate-limit recovery does not walk channels after a playlist 429" {
    channels_with "@a" "@b"
    set_channel a "CHANA------"
    set_channel b "CHANB------"
    set_playlist ""
    export MOCK_YT_DLP_PLAYLIST_FAIL=429
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"YouTube download deferred until"* ]] || false
    [[ "$output" != *"channel @"* ]] || false
    [[ "$output" != *"UNHEALTHY"* ]] || false
    [ ! -e "$ROOT/CHANA------/.transcript/transcript.json" ]
    [ ! -e "$ROOT/CHANB------/.transcript/transcript.json" ]
}

@test "rate-limit recovery continues past a channel with nothing left to download" {
    channels_with "@a" "@b"
    set_channel a "CHANA------"
    set_channel b "CHANB------"
    set_playlist ""
    mkdir -p "$ROOT/CHANA------/.transcript"
    printf '%s\n' '{"video_id":"CHANA------"}' > "$ROOT/CHANA------/.transcript/transcript.json"
    printf '%s\n' '{"id":"CHANA------"}' > "$ROOT/CHANA------/meta.json"
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"channel @b:"* ]] || false
    [ -s "$ROOT/CHANB------/.transcript/transcript.json" ]
}

@test "a rate limit on the first orphan leaves the next orphan directory in place" {
    mkdir -p "$ROOT/ORPHANA----" "$ROOT/ORPHANB----"
    printf 'junk\n' > "$ROOT/ORPHANA----/meta.json"
    printf 'junk\n' > "$ROOT/ORPHANB----/meta.json"
    set_playlist ""
    export YOUTUBE_INGEST_CONCURRENCY=1
    export MOCK_YTT_RATE_LIMIT="ORPHANA----,ORPHANB----"

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"downloads deferred after YouTube throttling"* ]] || false
    remaining=0
    if [ -f "$ROOT/ORPHANA----/meta.json" ]; then remaining=$((remaining + 1)); fi
    if [ -f "$ROOT/ORPHANB----/meta.json" ]; then remaining=$((remaining + 1)); fi
    [ "$remaining" -eq 1 ]
}

@test "a fresh incomplete directory rediscovered from the playlist is not deleted" {
    mkdir -p "$ROOT/FRESHID----"
    printf 'keep\n' > "$ROOT/FRESHID----/marker"
    export YOUTUBE_INGEST_ORPHAN_MIN=60
    set_playlist "FRESHID----"

    run_ingest --download

    [ "$status" -eq 0 ]
    [ -f "$ROOT/FRESHID----/marker" ]
    [ -s "$ROOT/FRESHID----/.transcript/transcript.json" ]
}

@test "a failed fetch leaves a fresh incomplete directory in place" {
    mkdir -p "$ROOT/FRESHID----"
    printf 'keep\n' > "$ROOT/FRESHID----/marker"
    export YOUTUBE_INGEST_ORPHAN_MIN=60
    export MOCK_YTT_FAIL="FRESHID----"
    set_playlist "FRESHID----"

    run_ingest --download

    [ -f "$ROOT/FRESHID----/marker" ]
    grep -F -q '[FRESHID----] download start' "$ROOT/.ingest.log"
    grep -F -q 'forced failure for FRESHID----' "$ROOT/.ingest.log"
    [ ! -s "$ROOT/FRESHID----/.transcript/transcript.json" ]
}

@test "a playlist 429 leaves an unselected orphan directory in place" {
    mkdir -p "$ROOT/ORPHANKEEP-" "$ROOT/REJECTED---"
    printf 'junk\n' > "$ROOT/ORPHANKEEP-/meta.json"
    printf 'junk\n' > "$ROOT/REJECTED---/meta.json"
    printf '%s\n' "REJECTED---" >> "$ROOT/.download-failed"
    channels_with "@a"
    set_channel a "CHANA------"
    export MOCK_YT_DLP_PLAYLIST_FAIL=429

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"orphan dirs from failed prior runs (queued for retry): ORPHANKEEP-"* ]] || false
    [[ "$output" == *"YouTube download deferred until"* ]] || false
    [[ "$output" != *"channel @"* ]] || false
    [ -f "$ROOT/ORPHANKEEP-/meta.json" ]
    [ ! -e "$ROOT/REJECTED---" ]
}

@test "a listing 429 during dry-run does not persist a cooldown" {
    channels_with "@a"
    set_channel a "CHANA------"
    set_playlist ""
    set_last_ingest_days_ago 15
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"
    cp "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json" "$BATS_TEST_TMPDIR/backoff.before"
    export MOCK_YT_DLP_PLAYLIST_FAIL=429

    run_ingest --dry-run

    [ "$status" -eq 0 ]
    [[ "$output" == *"dry run: would defer downloads after a listing rate limit"* ]] || false
    [[ "$output" != *"nothing ingested for"* ]] || false
    [[ "$output" != *"channel @"* ]] || false
    cmp "$BATS_TEST_TMPDIR/backoff.before" "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"
    ! grep -q "ytt-ingest-download-stall" "$BLURTER_LOG" || false
}

@test "dry-run analysis stays quiet during a download cooldown" {
    channels_with "@quietchan"
    set_last_ingest_days_ago 15
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now + 3600 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --analyze --dry-run

    [ "$status" -eq 0 ]
    [[ "$output" == *"YouTube download deferred until"* ]] || false
    [[ "$output" != *"nothing ingested for"* ]] || false
}

@test "dry-run analysis stays quiet during recovery grace" {
    channels_with "@quietchan"
    set_last_ingest_days_ago 15
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --analyze --dry-run

    [ "$status" -eq 0 ]
    [[ "$output" == *"freshness waits for the recovery probe"* ]] || false
    [[ "$output" != *"nothing ingested for"* ]] || false
}

@test "a playlist listing that exits 0 with HTTP 429 still stops discovery" {
    channels_with "@a"
    set_channel a "CHANA------"
    set_playlist "PLAY1------"
    export MOCK_YT_DLP_PLAYLIST_FAIL=429:0

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"YouTube download deferred until"* ]] || false
    [[ "$output" != *"channel @"* ]] || false
    [ ! -e "$ROOT/PLAY1------" ]
    [ ! -e "$ROOT/CHANA------" ]
}

@test "a listing 429 past the first mebibyte still persists the cooldown" {
    channels_with "@a"
    set_channel a "CHANA------"
    set_playlist ""
    export MOCK_YT_DLP_PLAYLIST_FAIL=429:padded

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"YouTube download deferred until"* ]] || false
    [[ "$output" != *"could not persist download cooldown"* ]] || false
    [[ "$output" != *"channel @"* ]] || false
    [ -s "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json" ]
}

@test "a channel listing 429 stops the rest of discovery" {
    channels_with "@a" "@b"
    set_channel a "CHANA------"
    set_channel b "CHANB------"
    set_playlist ""
    export MOCK_YT_DLP_CHANNEL_429=a
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"YouTube download deferred until"* ]] || false
    [[ "$output" != *"channel @b:"* ]] || false
    [ ! -e "$ROOT/CHANB------/.transcript/transcript.json" ]
}

@test "a channel listing that exits 0 with HTTP 429 still stops discovery" {
    channels_with "@a" "@b"
    set_channel a "CHANA------"
    set_channel b "CHANB------"
    set_playlist ""
    export MOCK_YT_DLP_CHANNEL_429="a:0"

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"YouTube download deferred until"* ]] || false
    [[ "$output" != *"channel @b:"* ]] || false
    [ ! -e "$ROOT/CHANB------" ]
    [ -s "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json" ]
}

@test "a failed recovery probe during the grace period does not raise freshness" {
    channels_with "@quietchan"
    set_last_ingest_days_ago 15
    export YOUTUBE_INGEST_QUEUE="$BATS_TEST_TMPDIR/backfill.ids"
    printf '%s\n' "QIDPROBE---" > "$YOUTUBE_INGEST_QUEUE"
    export MOCK_YTT_FAIL="QIDPROBE---"
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest

    [[ "$output" == *"freshness waits for the recovery probe"* ]] || false
    [[ "$output" != *"nothing ingested for"* ]] || false
}

@test "a failed recovery probe after the grace period is still unhealthy" {
    channels_with "@quietchan"
    set_last_ingest_days_ago 15
    export YOUTUBE_INGEST_QUEUE="$BATS_TEST_TMPDIR/backfill.ids"
    printf '%s\n' "QIDPROBE---" > "$YOUTUBE_INGEST_QUEUE"
    export MOCK_YTT_FAIL="QIDPROBE---"
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 3 * 3600 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$output" == *"nothing ingested for 15 days"* ]] || false
}

@test "a recovery probe that is rate-limited again does not raise the freshness alarm" {
    channels_with "@quietchan"
    set_last_ingest_days_ago 15
    export YOUTUBE_INGEST_QUEUE="$BATS_TEST_TMPDIR/backfill.ids"
    printf '%s\n' "QIDPROBE---" > "$YOUTUBE_INGEST_QUEUE"
    export MOCK_YTT_RATE_LIMIT="QIDPROBE---"
    mkdir -p "$YOUTUBE_INGEST_STATE_DIR"
    jq -n '{until: (now - 60 | todate), delay: 86400000000000}' \
        > "$YOUTUBE_INGEST_STATE_DIR/download-backoff.json"

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"deferred"* ]] || false
    [[ "$output" != *"nothing ingested for"* ]] || false
    ! grep -q "nothing ingested for" "$BLURTER_LOG" || false
}

@test "staleness: tracked channels producing nothing for too long is unhealthy" {
    channels_with "@quietchan"
    set_channel quietchan "OLD--------"
    mark_processed "OLD--------"
    set_cursor quietchan "OLD--------"
    set_playlist ""
    set_last_ingest_days_ago 15

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$output" == *"nothing ingested for 15 days"* ]] || false
    [[ "$output" == *"reporting success while producing nothing"* ]] || false
    [[ "$(reported)" == *"send problem ytt ingest unhealthy"* ]] || false
}

@test "staleness: quiet playlist-only setup never trips the check" {
    # No channels file ⇒ going quiet is the expected steady state.
    no_channels_config
    set_playlist ""
    set_last_ingest_days_ago 90

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" != *"nothing ingested for"* ]] || false
    [[ "$(reported)" != *"send problem "* ]] || false
}

@test "staleness: threshold is configurable and 0 disables it" {
    channels_with "@quietchan"
    set_channel quietchan "OLD--------"
    mark_processed "OLD--------"
    set_cursor quietchan "OLD--------"
    set_playlist ""
    set_last_ingest_days_ago 30

    YOUTUBE_INGEST_STALE_DAYS=0 run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" != *"nothing ingested for"* ]] || false
}

@test "staleness: a landed video refreshes the liveness stamp" {
    channels_with "@livechan"
    set_channel livechan "LIVE1------"
    set_last_ingest_days_ago 30

    run_ingest

    [ "$status" -eq 0 ]
    grep -Fxq -- "LIVE1------" "$ROOT/.processed"
    # Stamp must now be ~now, so the next run doesn't inherit the stale verdict.
    stamp="$(cat "$YOUTUBE_INGEST_STATE_DIR/last-ingest")"
    (( $(date -u +%s) - stamp < 300 ))
}

# --- alert coverage ---------------------------------------------------------

@test "a healthy run alerts nobody" {
    set_playlist "HEALTHY1---"

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$(reported)" == *"send ok ytt ingest healthy"* ]] || false
    [[ "$(reported)" != *"send problem "* ]] || false
}

@test "per-video ingest failures are alerted, not just logged" {
    set_playlist "FAILVID1---"
    export MOCK_CLAUDE_FAIL="FAILVID1---"

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$(reported)" == *"send problem ytt ingest unhealthy"* ]] || false
    [[ "$(reported)" == *"analyze(s) failed this tick and stay on disk"* ]] || false
}

@test "a ytt missing synopsis alerts before discovery" {
    old_ytt="$BATS_TEST_TMPDIR/old-ytt"
    cat > "$old_ytt" <<'EOF'
#!/usr/bin/env bash
echo "ytt build-index    regenerate the knowledge-base index"
exit 0
EOF
    chmod +x "$old_ytt"
    export YOUTUBE_INGEST_YTT_BIN="$old_ytt"
    set_playlist "VID300-----"

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$(reported)" == *"send problem ytt ingest aborted before discovery"* ]] || false
    [[ "$(reported)" == *"does not implement synopsis"* ]] || false
}

@test "network give-up alerts instead of dying into the log" {
    export MOCK_CURL_FAIL=1
    export YOUTUBE_INGEST_NETWORK_WAIT=1
    export YOUTUBE_INGEST_NETWORK_POLL=1

    run_ingest

    [ "$status" -eq 1 ]
    [[ "$(reported)" == *"send problem ytt ingest aborted before discovery"* ]] || false
    [[ "$(reported)" == *"network still unreachable"* ]] || false
}

# --- dry run ---------------------------------------------------------------

@test "--dry-run reports the queue without ingesting or alerting" {
    channels_with "@drychan"
    set_channel drychan DRY1------- DRY2-------
    set_playlist "DRYPL1-----"

    run_ingest --dry-run

    [ "$status" -eq 0 ]
    # Bootstrap takes only the channel's latest upload, so: 1 playlist + 1 channel.
    [[ "$output" == *"dry run: 2 video(s) would be downloaded"* ]] || false
    [[ "$output" == *"DRY1-------"* ]] || false
    # Nothing ingested, nothing recorded, nobody paged.
    [ ! -s "$ROOT/.processed" ]
    [ ! -d "$ROOT/DRY1-------" ]
    [ -z "$(reported)" ]
}

@test "orphan sweep: complete download waiting for analysis is kept" {
    mkdir -p "$ROOT/PENDID-----/.transcript"
    printf '{"video_id":"PENDID-----"}\n' > "$ROOT/PENDID-----/.transcript/transcript.json"
    printf '{"title":"pending","id":"PENDID-----"}\n' > "$ROOT/PENDID-----/meta.json"
    set_playlist ""

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" != *"orphan dirs from failed prior runs"* ]] || false
    grep -Fxq -- "PENDID-----" "$ROOT/.processed"
    [ -f "$ROOT/PENDID-----/mock-synopsis-PENDID-----.md" ]
}

@test "--download fetches without analyzing" {
    set_playlist "DLONLY-----"

    run_ingest --download

    [ "$status" -eq 0 ]
    [ -s "$ROOT/DLONLY-----/.transcript/transcript.json" ]
    [ -s "$ROOT/DLONLY-----/meta.json" ]
    [ ! -f "$ROOT/DLONLY-----/mock-synopsis-DLONLY-----.md" ]
    ! grep -Fxq -- "DLONLY-----" "$ROOT/.processed" 2>/dev/null || false
    [[ "$(reported)" == *"ytt-ingest-download-problem"* ]] || false
    [[ "$(reported)" != *"ytt-ingest-analyze-"* ]] || false
}

@test "--analyze synopses on-disk downloads and skips YouTube discovery" {
    mkdir -p "$ROOT/ANONLY-----/.transcript"
    printf '{"video_id":"ANONLY-----"}\n' > "$ROOT/ANONLY-----/.transcript/transcript.json"
    printf '{"title":"on disk","id":"ANONLY-----"}\n' > "$ROOT/ANONLY-----/meta.json"
    set_playlist "SHOULDNT---"

    run_ingest --analyze

    [ "$status" -eq 0 ]
    grep -Fxq -- "ANONLY-----" "$ROOT/.processed"
    [ -f "$ROOT/ANONLY-----/mock-synopsis-ANONLY-----.md" ]
    [ ! -d "$ROOT/SHOULDNT---" ]
    [[ "$(reported)" == *"ytt-ingest-analyze-problem"* ]] || false
    [[ "$(reported)" != *"ytt-ingest-download-"* ]] || false
}

@test "analyze with REQUIRE_DAEMON dies when claudia broker is down" {
    export YOUTUBE_INGEST_REQUIRE_DAEMON=1
    export CLAUDIA_BIN=false
    mkdir -p "$ROOT/DAEMON-----/.transcript"
    printf '{"video_id":"DAEMON-----"}\n' > "$ROOT/DAEMON-----/.transcript/transcript.json"
    printf '{"title":"on disk","id":"DAEMON-----"}\n' > "$ROOT/DAEMON-----/meta.json"

    run_ingest --analyze

    [ "$status" -eq 1 ]
    [[ "$output" == *"claudia broker is not listening"* ]] || false
    [ ! -f "$ROOT/DAEMON-----/mock-synopsis-DAEMON-----.md" ]
}

@test "analyze with REQUIRE_DAEMON accepts claudia broker status" {
    export YOUTUBE_INGEST_REQUIRE_DAEMON=1
    export CLAUDIA_BIN="$ROOT/claudia-ok"
    printf '#!/bin/sh\n[ "$1" = broker ] && [ "$2" = status ]\n' > "$CLAUDIA_BIN"
    chmod +x "$CLAUDIA_BIN"
    mkdir -p "$ROOT/DAEMONOK---/.transcript"
    printf '{"video_id":"DAEMONOK---"}\n' > "$ROOT/DAEMONOK---/.transcript/transcript.json"
    printf '{"title":"on disk","id":"DAEMONOK---"}\n' > "$ROOT/DAEMONOK---/meta.json"

    run_ingest --analyze

    [ "$status" -eq 0 ]
    [ -f "$ROOT/DAEMONOK---/mock-synopsis-DAEMONOK---.md" ]
}

@test "undownloadable ids are recorded once and not retried" {
    set_playlist "FAILID----- GOODID-----"
    export MOCK_YTT_NO_TRANSCRIPT="FAILID-----"
    export YOUTUBE_INGEST_DOWNLOAD_BATCH=16

    run_ingest --download
    [ "$status" -eq 0 ]
    grep -Fxq -- "FAILID-----" "$ROOT/.download-failed"
    [ -s "$ROOT/GOODID-----/.transcript/transcript.json" ]
    [[ "$output" != *"UNHEALTHY"* ]] || false

    run_ingest --download
    [ "$status" -eq 0 ]
    [[ "$output" != *"[FAILID-----] download start"* ]] || false
    [[ "$output" != *"UNHEALTHY"* ]] || false
}

@test "transient ytt failures are not recorded and are retried next tick" {
    set_playlist "FAILID----- GOODID-----"
    export MOCK_YTT_FAIL="FAILID-----"
    export YOUTUBE_INGEST_DOWNLOAD_BATCH=16

    run_ingest --download
    [ "$status" -eq 0 ]
    ! grep -Fxq -- "FAILID-----" "$ROOT/.download-failed" 2>/dev/null || false
    [ -s "$ROOT/GOODID-----/.transcript/transcript.json" ]
    [[ "$output" != *"UNHEALTHY"* ]] || false
    [[ "$output" == *"video trouble, not pipeline unhealthy"* ]] || false
    [[ "$(reported)" == *"send ok ytt ingest healthy"* ]] || false
    [[ "$(reported)" != *"send problem "* ]] || false

    # A retry tick that only contains the sticky ID has no successful
    # neighbour — that is the lone-miss case. Keep a new success in the
    # batch so this still asserts "video trouble, pipeline fine".
    set_playlist "FAILID----- GOODID----- NEXTGOOD---"
    run_ingest --download
    [ "$status" -eq 0 ]
    [[ "$output" != *"UNHEALTHY"* ]] || false
    [[ "$output" == *"video trouble, not pipeline unhealthy"* ]] || false
    [ -s "$ROOT/NEXTGOOD---/.transcript/transcript.json" ]
    ! grep -Fxq -- "FAILID-----" "$ROOT/.download-failed" 2>/dev/null || false
    # Worker lines go to $ROOT/.ingest.log, not ingest.sh stdout.
    [ "$(grep -c '\[FAILID-----\] download start' "$ROOT/.ingest.log")" -ge 2 ]
}

@test "a lone download miss with no successful neighbour is pipeline unhealthy" {
    set_playlist "ONLYFAIL---"
    export MOCK_YTT_FAIL="ONLYFAIL---"

    run_ingest --download
    [ "$status" -ne 0 ]
    [[ "$output" == *"UNHEALTHY"* ]] || false
    [[ "$output" == *"failed this tick and stay pending"* ]] || false
    [[ "$(reported)" == *"send problem ytt ingest unhealthy"* ]] || false
}

@test "download misses that outnumber successes are pipeline unhealthy" {
    set_playlist "FAIL1------ FAIL2------ GOODID-----"
    export MOCK_YTT_FAIL="FAIL1------,FAIL2------"

    run_ingest --download
    [ "$status" -ne 0 ]
    [ -s "$ROOT/GOODID-----/.transcript/transcript.json" ]
    [[ "$output" == *"UNHEALTHY"* ]] || false
    [[ "$output" == *"2 of 3 download(s) failed this tick and stay pending"* ]] || false
    [[ "$(reported)" == *"send problem ytt ingest unhealthy"* ]] || false
}

@test "playlist members-only ids are skipped at discovery, not downloaded" {
    set_playlist "PUB1------- MEM1------- PUB2-------"
    export MOCK_YT_DLP_MEMBERS_ONLY="MEM1-------"

    run_ingest

    [ "$status" -eq 0 ]
    [[ "$output" == *"skipping subscriber_only MEM1------- at discovery"* ]] || false
    grep -Fxq -- "MEM1-------" "$ROOT/.download-failed"
    grep -Fxq -- "PUB1-------" "$ROOT/.processed"
    grep -Fxq -- "PUB2-------" "$ROOT/.processed"
    ! grep -Fxq -- "MEM1-------" "$ROOT/.processed" || false
    [ ! -d "$ROOT/MEM1-------" ]
    [[ "$output" != *"UNHEALTHY"* ]] || false
    [[ "$output" != *"[MEM1-------] download start"* ]] || false
}

@test "channel feed members-only ids are skipped; cursor still advances over public" {
    channels_with "@memchan"
    set_channel memchan NEW1------- MEM2------- CURSOR-----
    mark_processed "CURSOR-----"
    set_cursor memchan "CURSOR-----"
    export MOCK_YT_DLP_MEMBERS_ONLY="MEM2-------"

    run_ingest

    [ "$status" -eq 0 ]
    grep -Fxq -- "MEM2-------" "$ROOT/.download-failed"
    grep -Fxq -- "NEW1-------" "$ROOT/.processed"
    ! grep -Fxq -- "MEM2-------" "$ROOT/.processed" || false
    [ ! -d "$ROOT/MEM2-------" ]
    [ "$(cat "$ROOT/.channels/memchan")" = "NEW1-------" ]
    [[ "$output" != *"[MEM2-------] download start"* ]] || false
    [[ "$output" != *"UNHEALTHY"* ]] || false
}

@test "channel bootstrap whose latest upload is members-only starts at the newest public" {
    channels_with "@newmem"
    set_channel newmem MEM2------- BOOT1------
    export MOCK_YT_DLP_MEMBERS_ONLY="MEM2-------"

    run_ingest

    [ "$status" -eq 0 ]
    grep -Fxq -- "MEM2-------" "$ROOT/.download-failed"
    grep -Fxq -- "BOOT1------" "$ROOT/.processed"
    [ "$(cat "$ROOT/.channels/newmem")" = "BOOT1------" ]
    [[ "$output" != *"[MEM2-------] download start"* ]] || false
}

@test "--analyze does not wipe a fresh incomplete download dir" {
    mkdir -p "$ROOT/INFLIT-----/.transcript"
    : > "$ROOT/INFLIT-----/.transcript/transcript.raw.json"
    set_playlist ""

    run_ingest --analyze

    [ -d "$ROOT/INFLIT-----" ]
    [ -f "$ROOT/INFLIT-----/.transcript/transcript.raw.json" ]
}

@test "download tick fetches an id that starts with a dash" {
    set_playlist "-Gj0-EIyx6g"

    run_ingest --download

    [ "$status" -eq 0 ]
    [ -s "$ROOT/-Gj0-EIyx6g/.transcript/transcript.json" ]
    [[ "$output" != *"unknown flag"* ]] || false
    [[ "$output" != *"UNHEALTHY"* ]] || false
}

@test "download batch remainder is not reported as a failure" {
    set_playlist "BAT1------- BAT2------- BAT3-------"
    export YOUTUBE_INGEST_DOWNLOAD_BATCH=1

    run_ingest --download

    [ "$status" -eq 0 ]
    [[ "$output" == *"download batch cap: taking 1 of 3 pending fetches"* ]] || false
    [[ "$output" != *"UNHEALTHY"* ]] || false
    # Exactly one of the three was fetched this tick.
    n=0
    for id in BAT1------- BAT2------- BAT3-------; do
        [ -s "$ROOT/$id/.transcript/transcript.json" ] && n=$((n + 1))
    done
    [ "$n" -eq 1 ]
}

@test "--dry-run surfaces an orphaned config without touching alert state" {
    no_channels_config
    set_cursor natebjones "PREV-------"
    mark_processed "PREV-------"
    set_playlist ""

    run_ingest --dry-run

    [ "$status" -eq 1 ]
    [[ "$output" == *"channels config MISSING"* ]] || false
    [[ "$output" == *"dry run: would report [problem]"* ]] || false
    [ -z "$(reported)" ]
}
