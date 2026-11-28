# Integrator 41 audit intake — 2026-11-28

This is ledger and file work only. No builds, tests, gates, Pueue tasks, merges, daemon operations or remote Git actions ran. Findings are report-backed readings, not fresh reproductions. Unlabelled operational documentation contradictions were classified medium at intake; cosmetic wording and explicitly low findings were not promoted. No target was achieved.

Owner decisions and live-use holds: T30, T31, T38, T55, T57. No policy choice was made. Context-only verdict notes do not choose those contracts.

## Filed findings

| Target | Desired state |
|---|---|
| 🎯T65 | Published documentation accurately states the contract for “A channel tick queues every newer video and then advances the cursor to the newest seen” |
| 🎯T66 | Published documentation accurately states the contract for “transcript.json on disk is an yt-dlp payload” |
| 🎯T67 | Published documentation accurately states the contract for “Synopsis calls Claudia Resolve once, in Task mode” |
| 🎯T68 | Published documentation accurately states the contract for “The synopsis file is the single non-transcript *.md” |
| 🎯T69 | Published documentation accurately states the contract for “There is still no json3 caption fixture” |
| 🎯T70 | Published documentation accurately states the contract for “Bare go test and make test-go both fail unless GOWORK is off” |
| 🎯T71 | Published documentation accurately states the contract for “If no synopsis provider is eligible, the download remains pending” |
| 🎯T72 | Published documentation accurately states the contract for “A channels file in the Homebrew prefix disappears and channel ingest becomes a no-op” |
| 🎯T73 | Published documentation accurately states the contract for “The network wait exists because the daily launchd tick fires in DarkWake” |
| 🎯T74 | Published documentation accurately states the contract for “The 2026-08-22 entropy audit still describes this tree” |
| 🎯T75 | Regression coverage for “A listed id recorded undownloadable after the walk does not pin the cursor” rejects the cited wrong behavior |
| 🎯T76 | Regression coverage for “A vanished cursor queues the newest upload and no earlier feed” rejects the cited wrong behavior |
| 🎯T77 | Published documentation accurately states the contract for “0” |
| 🎯T78 | Regression coverage for “A truncated walk does not pass an id it never listed, including beside an analyze tick” rejects the cited wrong behavior |
| 🎯T79 | Regression coverage for “A stale cursor re-bootstraps instead of walking the catalogue” rejects the cited wrong behavior |
| 🎯T80 | Regression coverage for “Playlist rank is the order yt-dlp emits under --playlist-reverse” rejects the cited wrong behavior |
| 🎯T81 | Regression coverage for “The backfill file is not rewritten; .processed is the drain” rejects the cited wrong behavior |
| 🎯T82 | Regression coverage for “A dry run does not write a cursor when a finished prefix would advance” rejects the cited wrong behavior |
| 🎯T83 | Regression coverage for “The scan-limit numbers are pinned, not taken from the constants under test” rejects the cited wrong behavior |
| 🎯T84 | Regression coverage for “A ledger reader waits because the writer holds the lock” rejects the cited wrong behavior |
| 🎯T85 | Regression coverage for “Cutting a feed short reaps the listing even when the tool ignores SIGPIPE” rejects the cited wrong behavior |
| 🎯T86 | Published documentation accurately states the contract for “1” |
| 🎯T87 | Published documentation accurately states the contract for “2” |
| 🎯T88 | Published documentation accurately states the contract for “254” |
| 🎯T89 | Published documentation accurately states the contract for “255” |
| 🎯T90 | Published documentation accurately states the contract for “The state directory default is one path” |
| 🎯T91 | Published documentation accurately states the contract for “The playlist URL is required for every ingest” |
| 🎯T92 | Published documentation accurately states the contract for “YOUTUBE_INGEST_REQUIRE_DAEMON=1 checks only --analyze” |

## Ledger verdicts

Changed existing records: . Stale/duplicate rows already set aside retain that verdict; achieved-in-code rows were not achieved on an unrun check.

## Source reports

- filler/audit-all-2026-11-28; mcp:launch:694c76701b6d432a08135b7fd9a87ad0845102cccc43b2ff0c92c2f0eac2e158. Reports: `doc-drift-2026-11-28.md`, `ledger-2026-11-28.md`, `test-honesty-2026-11-28.md`. Copied from committed blobs without changing report bytes.

Ledger structural validation completed without errors; advisory graph warnings remain where reported. No command checks were executed.
