#!/usr/bin/env bats
# The bats PATH prepends tests/mocks. These doubles were left behind from
# the notifier and `claude -p` era. Nothing in the ingest scripts may
# resolve them, and the curl stub must stay a network probe only.

load lib

@test "removed notifier and claude doubles stay off the bats PATH" {
    [ ! -e "$MOCKS_DIR/claude" ]
    [ ! -e "$MOCKS_DIR/terminal-notifier" ]

    # A PATH that contains only the mocks must not resolve either name.
    run /bin/bash -c 'export PATH="$1"; command -v claude || true; command -v terminal-notifier || true' _ "$MOCKS_DIR"
    [ "$status" -eq 0 ]
    [ -z "$output" ]

    # No test reads the old Slack webhook log, so the probe mock must not grow it back.
    run grep -n 'MOCK_CURL_POST_LOG' "$MOCKS_DIR/curl"
    [ "$status" -eq 1 ]

    # Shipped scripts and the remaining doubles must not name the removed ones.
    # This file is the ratchet, so it is not part of the search.
    run grep -E -n 'terminal-notifier|mocks/claude' \
        "$SCRIPT_DIR/ingest.sh" \
        "$SCRIPT_DIR/ingest-one.sh" \
        "$MOCKS_DIR/curl" \
        "$MOCKS_DIR/ytt" \
        "$MOCKS_DIR/yt-dlp" \
        "$MOCKS_DIR/blurter"
    [ "$status" -eq 1 ]
    [ -z "$output" ]
}
