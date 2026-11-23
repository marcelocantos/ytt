#!/usr/bin/env bash
# Ingest new videos from a YouTube playlist and from tracked channels.
#
# Usage: ingest.sh [--dry-run] [--download|--analyze] [PLAYLIST_URL]
#   PLAYLIST_URL defaults to $YOUTUBE_INGEST_PLAYLIST and must be an
#   http(s) URL, except for --analyze (disk scan only). -h/--help prints
#   this header.
#   --download  paced YouTube fetch only: transcript.json + meta.json.
#               Bounded per tick ($YOUTUBE_INGEST_DOWNLOAD_BATCH, default
#               16). Does not write synopses or .processed.
#   --analyze   unthrottled synopsis of every on-disk download that is
#               not yet in .processed. No YouTube discovery.
#   neither     download tick, then analyze tick (two fan-outs).
#   --dry-run   discovery + pending-analyze scan; prints the queues;
#               touches nothing.
#
# Sources:
#   1. The playlist named by PLAYLIST_URL / $YOUTUBE_INGEST_PLAYLIST.
#   2. The channels listed in the resolved channels file — $YOUTUBE_CHANNELS_FILE
#      if set, else $XDG_CONFIG_HOME/ytt/channels.yaml (i.e. normally
#      ~/.config/ytt/channels.yaml), else the copy beside this script.
#   3. A persistent extra-ID file ($YOUTUBE_INGEST_QUEUE, default
#      $STATE_DIR/backfill.ids). One video ID per line; comments (#) and
#      blanks skipped. Deduped against .processed each run, so this is the
#      backfill hopper: drop IDs here and the existing paced workers drain
#      them. The file is not rewritten — .processed is the drain cursor.
#
# Config location: the channels file must NOT be resolved from the install
# directory alone. This script is installed into a versioned, package-managed
# prefix (Homebrew: .../Cellar/ytt/<version>/libexec/...) which is replaced
# wholesale on upgrade and never contains the user's gitignored channels.yaml.
# Resolving config from $HERE silently disabled channel ingest for 15 days
# (2026-07-10 → 07-26) the moment the scheduler was pinned to the installed
# binary: the run found no channels file, logged it as "not enabled", and
# exited 0 every night. Hence the user-config-first search order above, and
# the orphaned-config check further down.
#
# All sources share $ROOT/.processed for dedup. For channels, a per-channel
# cursor file at $ROOT/.channels/<handle> records the most recent video ID
# from this channel that's landed in .processed — no backfill of older
# uploads beyond the cursor.
#
# Cursor invariant: a cursor file should ALWAYS name an ID present in
# .processed. Only a run that walks the channel (the download stage) moves
# it: each complete walk, and again after that run's fan-out, the cursor
# moves to the newest processed ID below which every listed ID is processed
# or recorded failed. A truncated walk never moves it. Failed ingests stay
# above the cursor and get retried next run. A cursor that is not in
# .processed (a relic of an older speculative-advance bug), or whose video
# has left the feed (deleted, privated, members-only), is dropped and the
# channel re-bootstraps from its newest upload: no backfill either way.
#
# Concurrency: $YOUTUBE_INGEST_CONCURRENCY (default 4).
# Queue file:  $YOUTUBE_INGEST_QUEUE    (default $STATE_DIR/backfill.ids)
# Output:      $YOUTUBE_INGEST_ROOT     (default ~/think/knowledge/youtube)
# Network:     the run waits for connectivity before discovery — the daily
#              launchd tick usually fires in a DarkWake maintenance window
#              with no Wi-Fi, where every DNS lookup fails.
#              $YOUTUBE_INGEST_NETWORK_WAIT caps the wait (default 14400s);
#              $YOUTUBE_INGEST_NETWORK_POLL sets the poll interval (default 60s).
# Alerts:      an unhealthy run reports a one-line verdict plus the offending
#              log lines to `blurter send`, which spools the event; the blurter
#              daemon owns delivery (Slack DM, desktop banner), dedup and
#              recovery notices. Nobody reads a log file daily, so a scheduled
#              job that can only complain into its own log is a job that fails
#              silently. blurter is a hard dependency; see its README for
#              configuration.
# Staleness:   a run is also unhealthy if channels are tracked but NOTHING has
#              been ingested for $YOUTUBE_INGEST_STALE_DAYS days (default 7,
#              0 disables). This is the backstop for the whole "every step
#              reported success and yet no knowledge arrived" failure class —
#              the one that survived every other check in this pipeline.

set -euo pipefail

case "${1:-}" in
    -h|--help)
        # The header comment doubles as the usage text.
        awk 'NR == 1 {next} !/^#/ {exit} {sub(/^# ?/, ""); print}' "$0"
        exit 0
        ;;
esac

# Compatibility for direct callers of the former workflow script.
exec "${YOUTUBE_INGEST_YTT_BIN:-ytt}" ingest "$@"
