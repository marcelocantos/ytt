#!/usr/bin/env bats

load lib

teardown() {
    if [ -n "${hold:-}" ]; then touch "$hold/release"; fi
    if [ -n "${first:-}" ]; then wait "$first" || true; fi
}

@test "overlapping analyze jobs pay for each synopsis once" {
    run_ingest_one --download TWICE------
    [ "$status" -eq 0 ]
    hold="$BATS_TEST_TMPDIR/hold"
    mkdir -p "$hold/bin"
    export MOCK_SYNOPSIS_HOLD="$hold"
    export REPO_YTT_MOCK="$MOCKS_DIR/ytt"
    cat > "$hold/bin/ytt" <<'PROVIDER'
#!/bin/sh
set -eu
if [ "${1:-}" = synopsis ] && [ "${2:-}" != --check ]; then
    echo call >> "$MOCK_SYNOPSIS_HOLD/calls"
    if mkdir "$MOCK_SYNOPSIS_HOLD/first" 2>/dev/null; then
        touch "$MOCK_SYNOPSIS_HOLD/ready"
        while [ ! -e "$MOCK_SYNOPSIS_HOLD/release" ]; do sleep 0.1; done
    fi
fi
exec "$REPO_YTT_MOCK" "$@"
PROVIDER
    chmod +x "$hold/bin/ytt"
    export PATH="$hold/bin:$PATH"
    "$YTT_GO_BIN" ingest --analyze > "$hold/first.out" 2>&1 &
    first=$!
    # Hold the first provider call across the entire second run. This does
    # not rely on the scheduler fitting two invocations inside a short sleep.
    timeout_bin="$(command -v gtimeout || command -v timeout)"
    run "$timeout_bin" 60 /bin/sh -c 'until [ -e "$1" ]; do sleep 0.1; done' _ "$hold/ready"
    [ "$status" -eq 0 ]
    run_ingest --analyze
    second_status="$status"
    second_output="$output"
    touch "$hold/release"
    wait "$first"
    first=""
    echo "synopsis calls=$(wc -l < "$hold/calls" | tr -d ' '); ledger lines=$(grep -c '^TWICE------$' "$ROOT/.processed")"
    [ "$second_status" -eq 0 ]
    [[ "$second_output" == *"another analyze batch is running"* ]] || false
    [ "$(wc -l < "$hold/calls" | tr -d ' ')" -eq 1 ]
    [ "$(grep -c '^TWICE------$' "$ROOT/.processed")" -eq 1 ]
    [ "$(find "$ROOT/TWICE------" -name '*.md' | wc -l | tr -d ' ')" -eq 1 ]
    [ -z "$(reported | grep '^send problem')" ]
    # The lock is released when the first batch exits; later work can run.
    run_ingest_one --download THIRD------
    [ "$status" -eq 0 ]
    run_ingest --analyze
    [ "$status" -eq 0 ]
    grep -Fxq THIRD------ "$ROOT/.processed"
    [ "$(wc -l < "$hold/calls" | tr -d ' ')" -eq 2 ]
}
