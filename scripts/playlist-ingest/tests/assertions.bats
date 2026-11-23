#!/usr/bin/env bats

load lib

@test "failed conditional and negated assertions fail Bats on Bash 3.2" {
    fixture="$BATS_TEST_TMPDIR/failing.bats"
    cat > "$fixture" <<'FIXTURE'
@test "false conditional" {
    [[ a == b ]] || false
    echo must-not-run
}
@test "false negation" {
    ! printf 'bad\n' | grep -q bad || false
    echo must-not-run
}
FIXTURE
    run bats "$fixture"
    [ "$status" -eq 1 ]
    [ "$(printf '%s\n' "$output" | grep -c '^not ok ')" -eq 2 ]
    [[ "$output" != *"must-not-run"* ]] || false
}

@test "suite assertions do not rely on Bash 3.2 ERR traps for conditionals" {
    run awk '/^[[:space:]]*\[\[.*\]\]$/ || (/^[[:space:]]*! / && !/\|\| false$/) { print FILENAME ":" FNR ":" $0; found=1 } END { exit !found }' "$TESTS_DIR"/*.bats
    [ "$status" -eq 1 ]
}
