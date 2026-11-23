#!/usr/bin/env bats

load lib

use_scheduled_broker() {
    export YOUTUBE_INGEST_REQUIRE_DAEMON=1
    export CLAUDIA_BIN="$BATS_TEST_TMPDIR/broker"
    export MOCK_BROKER_LOG="$BATS_TEST_TMPDIR/broker-calls"
    cat > "$CLAUDIA_BIN" <<'BROKER'
#!/bin/sh
set -eu
[ "$*" = 'broker status' ]
echo status >> "$MOCK_BROKER_LOG"
BROKER
    chmod +x "$CLAUDIA_BIN"
}

# Logical clock only: each invocation is a new real supervisor/runner/worker
# tree with the suite's fake YouTube, synopsis, network and alert commands.
@test "the shipped 20m download and 10m analyze cadence advances cursors" {
    use_scheduled_broker
    download_plist="$SCRIPT_DIR/launchd/com.marcelocantos.youtube-ingest.plist"
    analyze_plist="$SCRIPT_DIR/launchd/com.marcelocantos.youtube-analyze.plist"
    download_interval="$(awk '/<key>StartInterval/ {getline; gsub(/[^0-9]/, ""); print; exit}' "$download_plist")"
    analyze_interval="$(awk '/<key>StartInterval/ {getline; gsub(/[^0-9]/, ""); print; exit}' "$analyze_plist")"
    [ "$download_interval" = 1200 ]
    [ "$analyze_interval" = 600 ]
    grep -q '<string>--download</string>' "$download_plist"
    grep -q '<string>--analyze</string>' "$analyze_plist"
    channels_with "@scheduled"
    mark_processed PREV-------
    set_cursor scheduled PREV-------
    set_channel scheduled NEW1------- PREV-------

    # Analyze can fire first at RunAtLoad. No discovery or cursor writes.
    run_ingest --analyze
    [ "$status" -eq 0 ]
    for tick in 0 1 2 3 4; do
        if [ "$((tick * analyze_interval % download_interval))" -eq 0 ]; then
            run_ingest --download
            [ "$status" -eq 0 ]
        fi
        before="$(cat "$ROOT/.channels/scheduled")"
        run_ingest --analyze
        [ "$status" -eq 0 ]
        [ "$(cat "$ROOT/.channels/scheduled")" = "$before" ]
        if [ "$tick" -eq 1 ]; then
            set_channel scheduled NEW2------- NEW1------- PREV-------
        fi
        case "$tick" in
            0|1) [ "$before" = PREV------- ] ;;
            2|3) [ "$before" = NEW1------- ] ;;
            4) [ "$before" = NEW2------- ] ;;
        esac
    done
    grep -Fxq NEW1------- "$ROOT/.processed"
    grep -Fxq NEW2------- "$ROOT/.processed"
    [ -s "$ROOT/youtube-knowledge-base.md" ]
    [ "$(wc -l < "$MOCK_BROKER_LOG" | tr -d ' ')" -eq 6 ]
}

@test "a vanished cursor re-bootstraps across separate scheduled jobs" {
    use_scheduled_broker
    channels_with "@scheduled"
    mark_processed PREV-------
    set_cursor scheduled PREV-------
    set_channel scheduled NEW1------- OLD1------- OLD2-------
    run_ingest --download
    [ "$status" -eq 0 ]
    [ ! -e "$ROOT/.channels/scheduled" ]
    [ ! -e "$ROOT/OLD1-------" ]
    export MOCK_CLAUDE_FAIL=NEW1-------
    run_ingest --analyze
    [ "$status" -eq 1 ]
    [ ! -e "$ROOT/.channels/scheduled" ]
    unset MOCK_CLAUDE_FAIL
    run_ingest --analyze
    [ "$status" -eq 0 ]
    grep -Fxq NEW1------- "$ROOT/.processed"
    [ ! -e "$ROOT/.channels/scheduled" ]
    run_ingest --download
    [ "$status" -eq 0 ]
    [ "$(cat "$ROOT/.channels/scheduled")" = NEW1------- ]
    run_ingest --analyze
    [ "$status" -eq 0 ]
    run grep -q '^OLD' "$ROOT/.processed"
    [ "$status" -eq 1 ]
    [ ! -e "$ROOT/OLD2-------" ]
    [ "$(grep -c '^send problem' "$BLURTER_LOG")" -eq 1 ]
}
