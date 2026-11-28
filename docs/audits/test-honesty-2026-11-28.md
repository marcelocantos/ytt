# Test honesty: queue and cursor (2026-11-28)

By reading. Nothing was compiled, tested, or sent to YouTube.

Scope is the download queue and the channel cursor, as named by the
launching message. That is the extra-id hopper (`YOUTUBE_INGEST_QUEUE`,
default `$STATE/backfill.ids`), the interleaved download list, the
per-channel cursor under `$ROOT/.channels/<handle>`, and `.processed` as
the hopper's drain. Synopsis, the knowledge-base index, and transcript
parsing are out of scope except where they seal `.processed` and thereby
move a cursor.

The question: can the suite fail when this behaviour is wrong?

## Checklist

Ticked only after a full read.

- [x] `ingest_discovery.go`
- [x] `ingest_disk.go`
- [x] `ingest_run.go`
- [x] `ingest_batch.go`
- [x] `ingest_worker.go`
- [x] `ingest_process.go`
- [x] `ingest_control.go`
- [x] `ingest_control_test.go`
- [x] `defect_hunt_test.go`
- [x] `hunt_20261126_1_test.go`
- [x] `hunt_20261126_5_test.go`
- [x] `scripts/playlist-ingest/ingest.sh`
- [x] `scripts/playlist-ingest/channels.example.yaml`
- [x] `scripts/playlist-ingest/tests/ingest.bats`
- [x] `scripts/playlist-ingest/tests/schedule.bats`
- [x] `scripts/playlist-ingest/tests/noise.bats`
- [x] `scripts/playlist-ingest/tests/lib.bash`
- [x] `scripts/playlist-ingest/tests/mocks/yt-dlp`
- [x] `scripts/playlist-ingest/tests/mocks/ytt`
- [x] `scripts/playlist-ingest/launchd/com.marcelocantos.youtube-ingest.plist`
- [x] `scripts/playlist-ingest/launchd/com.marcelocantos.youtube-analyze.plist`
- [x] `Makefile`
- [x] `.github/workflows/ci.yml`

Not in this checklist: `synopsis.go`, `index.go`, `transcript.go`,
`main.go`, their tests, `ingest_stop.go`, the other bats files, and
`scripts/playlist-ingest/tests/mocks/{blurter,curl}`. They were not part
of the queue or the cursor.

## Findings

### 1. A listed id recorded undownloadable after the walk does not pin the cursor

Severity: high. The cursor contract says a complete walk moves to the
newest processed id below which every listed id is processed or recorded
failed (`scripts/playlist-ingest/ingest.sh` lines 43–47). That rule is
`channelCursor` (`ingest_discovery.go` lines 50–58): a rejected id is
stepped over, an id that is neither processed nor rejected stops the
scan. No test builds a listed id that is rejected only afterwards.

Members-only rows never enter `listed`. `listingID` returns `""` for
them (`ingest_discovery.go` lines 187–203), and the walk continues
(`ingest_discovery.go` lines 349–351). Ids already in the rejected map
are dropped before `listed` is appended (`ingest_discovery.go` lines
357–359). The bats test "channel feed members-only ids are skipped;
cursor still advances over public" (`scripts/playlist-ingest/tests/ingest.bats`
lines 974–990) and the fifty `R##########` rows in
`TestChannelWalkBoundariesAndResume` (`defect_hunt_test.go` lines 44–49)
both take those paths. Deleting the `!rejected[id]` arm in
`channelCursor` leaves every one of them green. The cursor would then
stick on the first permanent download failure forever, and every newer
upload would be re-walked on every tick.

Smallest honest test:

```go
func TestCursorAdvancesOverUndownloadableListedID(t *testing.T) {
	listed := []string{"NEWEST00001", "DEADEND0001", "OLDEST00001"}
	processed := map[string]bool{"NEWEST00001": true, "OLDEST00001": true}
	rejected := map[string]bool{"DEADEND0001": true}
	if got := channelCursor(listed, processed, rejected); got != "NEWEST00001" {
		t.Fatalf("cursor = %q, want NEWEST00001", got)
	}
	delete(processed, "NEWEST00001")
	if got := channelCursor(listed, processed, rejected); got != "OLDEST00001" {
		t.Fatalf("open video above a rejection pinned wrong: %q", got)
	}
}
```

A follow-on that fails if `advanceCursors` passes the wrong map: walk a
public feed `NEWEST00001`, `DEADEND0001`, `OLDEST00001`, `CURSOR00001`,
append `DEADEND0001` to `.download-failed` and the two public ids to
`.processed` after `discoverChannel` returns, call `advanceCursors`, and
require the marker to read `NEWEST00001`.

### 2. A vanished cursor queues the newest upload and no earlier feed

Severity: high. Re-bootstrap exists so a deleted cursor video does not
ingest the channel's history (`ingest_discovery.go` lines 381–426).
`TestChannelWalkVanishedCursor` (`defect_hunt_test.go` lines 895–918)
asserts `lastWalk`, which is only `r.feeds[len-1]` (`defect_hunt_test.go`
lines 142–146). The scan fills `pending` with the history before the
bootstrap block returns (`ingest_discovery.go` lines 364–372, then
406–426). That block appends one feed and returns. A regression that
appends `pending` first, then the one-id bootstrap feed, still has
`lastWalk().ids == [NEWEST00001]`. This is the
only test whose history exceeds `channelWalkLimit+channelScanLimit`.
The bats vanished-cursor tests would catch a short backfill that
actually downloads, and they do not reach the scan limit (`seq -w 10 70`
is 61 ids; `scripts/playlist-ingest/tests/ingest.bats` lines 141–155).

Smallest change, in place of the `lastWalk` comparison:

```go
var queued []string
for _, feed := range r.feeds {
	queued = append(queued, feed.ids...)
}
if !slices.Equal(queued, []string{"NEWEST00001"}) || len(r.feeds) != 1 {
	t.Fatalf("feeds = %d, queued %v, want one feed of the newest only", len(r.feeds), queued)
}
```

### 3. A truncated walk does not pass an id it never listed, including beside an analyze tick

Severity: medium. The single-threaded form of this rule can fail, in
`TestChannelWalkLimitDoesNotSkipUnseenVideos` (`defect_hunt_test.go`
lines 156–210) and in the bats test "truncated channel feed"
(`ingest.bats` lines 493–519). The test that claims the concurrent form
cannot.

`TestTruncatedWalkBesideAnalyzeTickKeepsCursor` (`defect_hunt_test.go`
lines 832–889) says `beyond` is past the walk limit and never listed,
and that an analyze tick must not delete a partial marker and free the
cursor (comment at lines 828–831). The fixture marks `newest`, `next`,
and `fillers[:channelWalkLimit-1]` processed, so the unprocessed
prefix is two ids: the last filler and `beyond`. Both are appended to
`pending` and `listed` (`ingest_discovery.go` lines 364–372). The walk
is complete. `channelCursor` then stops on `beyond` because it is the
oldest listed id and it is not processed (`ingest_discovery.go` lines
50–58), so the cursor stays put even with no truncation guard.

The analyze side is `analyze.advanceCursors()` on a run that never
walked. `len(r.feeds) == 0` returns immediately (`ingest_disk.go` lines
92–95). Fifty iterations repeat that no-op. Deleting the goroutine, or
deleting the `if !walk.complete` guard in `moveCursor`, still passes.

The bats snapshot "an analyze tick leaves channel cursor state
untouched" (`ingest.bats` lines 554–569) does fail if `--analyze`
writes under `.channels/`. It plants the files before the tick. It
does not race them with a walk.

Replace the fixture with `channelWalkLimit` unprocessed ids, then
`beyond`, then the cursor, and assert all of:

```go
walk := lastWalk(download)
if walk.complete || slices.Contains(walk.listed, beyond) || slices.Contains(walk.ids, beyond) {
	t.Fatalf("beyond was listed on a truncated walk: complete=%v ids=%d listed=%d",
		walk.complete, len(walk.ids), len(walk.listed))
}
```

Keep the cursor-file assertion. Drop the analyze goroutine, or make it
a real `runIngestPipeline([]string{"--analyze"}, ...)` on the same root
and assert the marker bytes are unchanged across it. An empty
`advanceCursors` does not lock the comment's fault.

### 4. A stale cursor re-bootstraps instead of walking the catalogue

Severity: medium. The real bats test can fail ("stale cursor (not in
.processed)", `ingest.bats` lines 98–113): the feed has older public
ids, and the test requires they stay out of `.processed`.

`TestBootstrapQueuesPastTwentyRejectedOrNonPublicRows` with `stale=true`
(`hunt_20261126_1_test.go` lines 78–125) cannot. The stale id is absent
from the processed map and absent from the feed. Every row above
`PUBLIC00001` is already rejected or members-only, so a walk, a
vanished-cursor re-bootstrap, and the stale-cursor path all queue
`[PUBLIC00001]`. The test does not read the marker or the log line.
The `stale=false` cases can still fail if a 20-row window hides
`PUBLIC00001`. The stale dimension cannot.

Drop `stale` from that test. The bound test
(`TestBootstrapScansRejectedAndJunkRowsWithinBound`, same file lines
129–172) already fails the stale case if a feed is queued or the marker
is left behind. Extend the bats stale test's feed with one public id
older than the cursor and keep the `! grep` on it. That assertion is
already the honest one.

### 5. Playlist rank is the order yt-dlp emits under `--playlist-reverse`

Severity: medium. Discovery passes `--playlist-reverse`
(`ingest_discovery.go` line 207) and treats stdout order as rank order.
The mock accepts the flag and does not reverse (`scripts/playlist-ingest/tests/mocks/yt-dlp`
lines 31–33 and 71–79). `set_playlist` is documented as newest-first
(`lib.bash` lines 75–78), which is the order the mock prints. Removing
the flag keeps `dry-run interleaves sources by rank` (`ingest.bats`
lines 50–69) and every other playlist test green, and flips which
videos occupy the paced batch in production.

`lib.bash` `set_playlist` should store oldest-first, the order a
playlist has before the flag. The mock should reverse only when
`--playlist-reverse` is present:

```bash
ids=( ${MOCK_YT_DLP_PLAYLIST_IDS:-} )
if [[ "$PLAYLIST_REVERSED" == 1 ]]; then
    # reverse in place
    for (( i = 0, j = ${#ids[@]} - 1; i < j; i++, j-- )); do
        tmp="${ids[i]}"; ids[i]="${ids[j]}"; ids[j]="$tmp"
    done
fi
```

Set `PLAYLIST_REVERSED=1` in the existing `--playlist-reverse` arm.
Point the interleave fixture's playlist at `PLAY2------ PLAY1------`
(oldest first) and keep the expected queue starting `PLAY1------` then
later `PLAY2------`. Dropping the flag then emits `PLAY2` at rank 0 and
the equality fails.

The same mock's `--playlist-end` arm is how
`TestDefect20261126MembersOnlyWindowHidesPublicVideo` and
`TestBootstrapQueuesPastTwentyRejectedOrNonPublicRows` remember the old
window (`hunt_20261126_1_test.go` lines 28–39 and 97–108). Current
discovery does not pass `--playlist-end`. Those two tests still fail if
the walk itself stops before the public id, because the fake cats the
whole file unless the flag is present. Leave them. They are not this
finding.

### 6. The backfill file is not rewritten; `.processed` is the drain

Severity: medium. `discover` only reads the hopper (`ingest_discovery.go`
lines 84–98). `ingest.sh` lines 22–26 state the file is not rewritten.
The three bats tests (`ingest.bats` lines 634–671) check the pending
count, `.processed`, and the junk log. None compares the file after the
run. A rewrite that deleted the unprocessed tail, or that truncated the
file at the batch cap, still exits 0 with those ids in `.processed`
whenever the fetched subset landed.

`YOUTUBE_INGEST_DOWNLOAD_BATCH` is applied to the interleaved list
(`ingest_discovery.go` lines 144–146), not by editing the hopper. The
batch test (`ingest.bats` lines 1029–1044) uses a playlist, so a hopper
rewrite stays invisible there too.

Add to "extra-id queue: pending IDs are ingested":

```bash
before="$(cat "$YOUTUBE_INGEST_QUEUE")"
run_ingest
[ "$status" -eq 0 ]
[ "$(cat "$YOUTUBE_INGEST_QUEUE")" = "$before" ]
```

And a batch case: three hopper ids, `YOUTUBE_INGEST_DOWNLOAD_BATCH=1`,
one download this tick, file bytes identical, the other two absent from
`.processed`.

### 7. A dry run does not write a cursor when a finished prefix would advance

Severity: medium. `moveCursor` logs and returns when `r.dry` is set
(`ingest_discovery.go` lines 486–488). Dry-run returns before
`advanceCursors` (`ingest_run.go` lines 105–121), so the only write
site on that path is `moveCursor` during discovery, plus the bootstrap
writes, which are also under `if !r.dry`.

`TestDryRunChannelWalkWritesNoCursor` (`defect_hunt_test.go` lines
483–541) covers a first bootstrap (no marker) and a truncated walk of
51 ids (cursor must stay). Neither walk has a finished prefix:
`channelCursor` returns `""` until something in `listed` is processed.
A complete walk whose newest already-processed id is above the stored
cursor would call the dry-run branch. No test does. Deleting `if r.dry`
then writes the marker on that walk and every current dry-run test
still passes.

Add a third count, or a sibling test: cursor `CURSOR00001` processed,
feed `DONE0000001` then `CURSOR00001`, `DONE0000001` already in
`.processed`, `--dry-run --download`. Require the marker still
`CURSOR00001`, exit 0, and stderr containing `cursor would move to DONE0000001`.

### 8. The scan-limit numbers are pinned, not taken from the constants under test

Severity: medium. `channelWalkLimit` is 50 and `channelScanLimit` is
500 (`ingest_discovery.go` lines 25–31). Several tests use the literal
50 (`TestChannelWalkLimitDoesNotSkipUnseenVideos` slices `ids[:50]`;
`TestChannelWalkBoundariesAndResume` compares with `50`). Those fail if
the constant moves and the walk does not.

`TestChannelWalkVanishedCursor` does not. The long fixture and the
expected issue are both `channelWalkLimit + channelScanLimit`
(`defect_hunt_test.go` lines 896 and 922–924), and the code issues when
`scanned >= channelScanLimit` (`ingest_discovery.go` lines 390–391).
Setting both constants to 5 keeps that test green and changes production.
The executor owns the threshold.

Pin them once, next to the test:

```go
func TestChannelWalkLimitsAreThePinnedBounds(t *testing.T) {
	if channelWalkLimit != 50 || channelScanLimit != 500 {
		t.Fatalf("walk=%d scan=%d, want 50 and 500", channelWalkLimit, channelScanLimit)
	}
}
```

Changing a bound is then a deliberate edit of this test.

### 9. An inline `#` comment in the hopper is stripped before interleave

Severity: low. Full-line comments are real: `# comment` between two ids
makes `pending=2` (`ingest.bats` lines 634–644). A line that is not
stripped becomes a third pending id, because the count happens before
the junk drop (`ingest_discovery.go` lines 91–98).

The interleave fixture's `PLAY1------ # duplicate` (`ingest.bats` line
54) does not. `strings.Cut` on `#` (`ingest_discovery.go` line 92)
yields `PLAY1------`, which dedup then drops against the playlist's
`PLAY1------`. If the cut is removed, the line is longer than 11
characters, `add` drops it as junk (`ingest_discovery.go` lines
124–126), and it occupied rank 0 of the queue. `QUEUE1-----` stays at
rank 1 either way. The expected queue (`ingest.bats` line 65) is
identical. Dedup itself can fail this test: a second `PLAY1------`
would show up. The comment cannot.

Put the comment on an id whose position changes if it survives as junk,
for example a third playlist id that should be rank 2 only when the
queue's rank 0 is the stripped duplicate rather than a dropped junk
slot. Or assert `dropping junk id` is absent and that the hopper line
`PLAY1------ # note` does not appear in the printed queue.

### 10. A ledger reader waits because the writer holds the lock

Severity: medium. `.processed` is the hopper drain and the cursor's
trust check (`ingest_discovery.go` lines 313–318). `readIngestSet` and
`appendIngestID` take `LOCK_SH` and `LOCK_EX` (`ingest_disk.go` lines
52–55, `ingest_worker.go` lines 117–120).

`TestLedgerReaderAndAppenderWaitForWriter` (`hunt_20261126_5_test.go`
lines 124–158) treats "no result for 100ms" as "blocked on the lock".
A fast reader that ignores the lock fails, because it observes `DEADEND`
before the test appends `0001` and the first `select` receives it. A
reader that ignores the lock and starts after that 100ms window
observes the completed line and passes. The final `DEADEND0001` check
does not prove the read started under the lock.

Fail if `readIngestSet` returns while the test holds `LOCK_EX`, and
treat "blocked" as the goroutine's stack sitting in `syscall.Flock`,
not as a clock. `runtime/pprof` already dumps goroutine stacks:

```go
func TestReadIngestSetWaitsForExclusiveLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".processed")
	mustReview(t, os.WriteFile(path, []byte("DEADEND0001\n"), 0o644))
	hold, err := os.Open(path)
	mustReview(t, err)
	defer hold.Close()
	mustReview(t, syscall.Flock(int(hold.Fd()), syscall.LOCK_EX))

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		ids, err := readIngestSet(path)
		if err != nil || !ids["DEADEND0001"] {
			t.Errorf("read = %v, %v", ids, err)
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		select {
		case <-returned:
			t.Fatal("readIngestSet returned while LOCK_EX was held")
		default:
		}
		var stacks bytes.Buffer
		_ = pprof.Lookup("goroutine").WriteTo(&stacks, 1)
		if bytes.Contains(stacks.Bytes(), []byte("readIngestSet")) &&
			bytes.Contains(stacks.Bytes(), []byte("syscall.Flock")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("readIngestSet did not reach Flock")
		}
		runtime.Gosched()
	}
	mustReview(t, syscall.Flock(int(hold.Fd()), syscall.LOCK_UN))
	<-returned
}
```

Deleting `LOCK_SH` from `readIngestSet` makes the goroutine return
before the stack shows `Flock`, and the test fails. The 2 second bound
fires only when the call neither returns nor reaches `Flock`.

### 11. Cutting a feed short reaps the listing even when the tool ignores SIGPIPE

Severity: medium. `streamIngestFeed` SIGTERMs the process, closes the
pipe, and waits (`ingest_discovery.go` lines 540–544). The command is
`timeout --kill-after=10 <secs> yt-dlp ...` (`ingest_process.go` lines
43–45). Every Go walk test installs this fake (`defect_hunt_test.go`
lines 780–783):

```sh
#!/bin/sh
shift 2
exec "$@"
```

`shift 2` matches today's two prefix arguments and then `exec`s
yt-dlp, so the timeout binary is gone before any kill-after can run.
The walks that stop at the cursor use `cat` of a finite file. `cat`
exits when the pipe closes even if the `Signal` line is deleted. A
listing tool that ignores SIGPIPE and SIGTERM hangs in `cmd.Wait`, and
no current test installs one. The run watchdog wraps the worker
fan-out (`ingest_batch.go` lines 18–23), not `streamIngestFeed`.

Assert the fake's argv contains `--kill-after=10` and the duration, and
add one walk whose yt-dlp traps SIGTERM and SIGPIPE and exits only when
it receives `SIGKILL`. Drive it with the real `timeout` if present, and
skip that one case with `t.Skip` only when `timeout` is absent — the
existing bats test "missing coreutils timeout aborts before discovery"
(`ingest.bats` lines 261–277) already fails the missing-binary path.
Do not skip the argv assertion. That one needs no `timeout` binary: the
fake records `"$0 $*"` and the test requires `--kill-after=10` and
`120` (the `fetchCallTimeout` passed from `discoverChannel`).

## Ranked untested paths

Silent failure, worst first. Items 1–7 are the findings above; the rest
have no test at all.

1. Vanished-cursor history queued in a feed the test does not look at
   (finding 2). A long channel is ingested a batch at a time. The
   product's own comment calls that the bug (`defect_hunt_test.go`
   lines 892–894).
2. Cursor stuck on, or jumped over, a listed id that becomes a
   `.download-failed` row during the tick (finding 1). Permanent
   re-walk, or a hole swallowed without a retry.
3. Hopper file replaced or truncated (finding 6). Ids the operator
   dropped in `backfill.ids` disappear. `.processed` cannot name them
   if they were never fetched.
4. `--playlist-reverse` removed or doubled (finding 5). The paced
   window of 16 fetches the wrong end of the playlist on every tick.
5. Dry-run catch-up writes the cursor (finding 7). A reported queue
   moves production state.
6. Listing process that ignores SIGPIPE is not reaped (finding 11).
   The download job stays in `streamIngestFeed` until something outside
   the test kills it. launchd's plists set `StartInterval` and do not
   set a time limit (`com.marcelocantos.youtube-ingest.plist` line 77).
7. Scan bounds edited in place (finding 8). The long vanished-cursor
   test follows the constants.
8. A 429 deferral leaves cursors and the hopper untouched. The next
   download tick returns in `preflight` before discovery (`ingest_run.go`
   lines 262–270). `noise.bats` lines 51–58 require that `playlist=` is
   absent, so discovery-during-cooldown can fail. They use a playlist,
   not a hopper or a cursor file. A cooldown path that still called
   `advanceCursors` on feeds from a previous shape is not what the code
   does today (feeds start empty). The untested piece is a cursor file
   and a `backfill.ids` whose bytes are compared across the quiet tick.
9. A cursor file that is not one bare id (`ID \n`, `ID\nID\n`, a
   trailing CR). `TrimRight(..., "\n")` (`ingest_discovery.go` line 312)
   leaves the rest. It fails the processed-set check and re-bootstraps,
   which drops the old cursor. No test writes such a file. A silent
   re-bootstrap of a live channel is the failure.
10. An undownloadable hopper id. It stays in the file, is not in
    `.processed`, increments `pending`, and is skipped later by `add`
    because it is rejected (`ingest_discovery.go` lines 94–96 and
    126–128). The file grows a permanent ghost. Low damage, no test.
11. Inline `#` comments (finding 9). Low. A bad cut turns one id into
    junk and logs it; the video is simply not fetched.
12. Batch cap as a prefix of an interleaved list that includes the
    hopper. Orphans first, then rank across playlist, hopper, and
    channels (`ingest_discovery.go` lines 115–146). The dry-run
    interleave test has no cap. The batch test has no second source.
    A bug that sliced each source instead of the merged list would
    pass both. The merged prefix is the difference between draining
    the hopper and starving it behind a playlist that always has a
    rank-0 id.

Paths that do have a test which can fail, so they are not in this list:
trusted cursor stops the walk (`ingest.bats` lines 174–187); oldest
failure pins the cursor (`ingest.bats` lines 189–207); all-landed walk
moves to the newest (`ingest.bats` lines 209–223); truncation pins and
the next healthy walk recovers (`ingest.bats` lines 493–519); split
download and analyze ticks advance only on the download walk
(`ingest.bats` lines 525–548 and `schedule.bats` lines 20–59); analyze
does not rewrite `.channels/` (`ingest.bats` lines 554–569); orphaned
channels config is unhealthy (`ingest.bats` lines 574–591); processed
lines do not spend the 50-id budget (`defect_hunt_test.go` lines
215–258); a 51st id is not skipped when the first 50 later land
(`defect_hunt_test.go` lines 156–210); handle order follows
`handle+".discovered"` (`defect_hunt_test.go` lines 793–826).

## Gates

`make test-go` runs `go test ./... -count=1 -race` with `GOWORK=off`
(`Makefile` lines 6–7 and 27–30). `make test-scripts` builds `ytt` and
runs every bats file (`Makefile` lines 32–35). `lib.bash` lines 18–22
return 1 when that binary is missing. That fails the test. It does not
skip.

CI (`.github/workflows/ci.yml`) runs the same Go suite on Ubuntu and
macOS (lines 25–26) and bats on Ubuntu (line 63) and under macOS
`/bin/bash` 3.2 (lines 94–99). No build tag and no `t.Skip` on the
queue or cursor tests. `synopsis_live_test.go` skips unless `YTT_LIVE=1`.
That file is outside this scope. CI does not set `YTT_LIVE`.

`make bullseye` prints a dirty-tree warning and still exits 0
(`Makefile` lines 47–61). That gate cannot fail a dirty tree. It does
not decide queue or cursor correctness.

No queue or cursor test regenerates a golden file and compares the
program with itself. The scan-limit case in finding 8 is the one
threshold the test computes from the production constants.

## Coverage

Read in full, every file on the checklist above.

Skimmed for "does this touch the queue or the cursor", then left out:
`synopsis.go`, `index.go`, `transcript.go`, `main.go`, `ingest_stop.go`,
`scripts/playlist-ingest/tests/{ingest-one,build-index,concurrency,assertions,mocks}.bats`,
and the blurter and curl mocks. `ingest-one.bats` records
`.download-failed` for one worker. That ledger is an input to the
cursor. The worker tests were not the cursor. Finding 1 is the hole
their absence leaves.

Not reached: a live `yt-dlp` playlist, a live channel feed, and any
execution of the suite. Confirming command, not run:

```bash
export GOWORK=off
go test -count=1 -race -run 'TestChannelWalk|TestBootstrap|TestDryRunChannel|TestTruncatedWalk|TestCursor|TestLedger|TestDefect20261126Members|TestDefect20261126Torn|TestDownloadBackoff' .
bats scripts/playlist-ingest/tests/ingest.bats \
     scripts/playlist-ingest/tests/schedule.bats \
     scripts/playlist-ingest/tests/noise.bats
```

## Appendix

### `ingest_discovery.go`

Builds the download list. Orphans, then round-robin by rank across the
playlist, the hopper, and each channel feed sorted as
`handle+".discovered"`. Channel walks are in memory (`channelFeed`).
A trusted cursor stops the walk. A cursor missing from `.processed`,
or missing from a feed that ended, re-bootstraps onto the newest public
id and does not keep the history. A truncated walk (`rc != 0` or the
50-id cap) sets `complete=false` and `moveCursor` refuses it. The scan
after the cap reads at most 500 further rows to tell "busy channel"
from "cursor gone".

Tests that can fail: the boundary drain, the 51st id, processed lines
not spending the budget, vanished cursor's last feed, dry-run order,
yq failure, the bats cursor and hopper tests. Holes: findings 1, 2, 4,
5, 6, 8, 9, 11.

### `ingest_disk.go`

`advanceCursors` re-reads `.processed` and `.download-failed` and calls
`moveCursor` on this run's feeds. Empty feeds return before any file
access, which is why an analyze run cannot move a cursor it did not
walk. `readIngestSet` ignores lines that are not 11-character ids.
`writeIngestFile` renames a temp file into place.

Tests: ledger repair and the flock test (finding 10); cursor advance
through the discovery tests. Nothing calls `advanceCursors` on a listed
id that was rejected between the walk and the call (finding 1).

### `ingest_run.go`

`--download` discovers and does not analyze. `--analyze` does not
discover. Both call `advanceCursors` at the end (`ingest_run.go` lines
141–143); analyze's feed list is empty. Dry-run prints the queues and
returns before that call. A download-stage 429 returns from `preflight`
before discovery. `issue` appends and logs `UNHEALTHY`; `finish`
exits 1 when any issue was recorded, which is why a truncated walk
fails the bats status check.

Tests: dry-run pipeline tests, split ticks, schedule cadence, 429
quiet tick in `noise.bats`. Hole: finding 7, and the cursor bytes
across a 429 tick (untested path 8).

### `ingest_batch.go`

Download and analyze fan-out. The batch cap is earlier, in `discover`.
Permanent download failures are counted from `.download-failed` after
the fan-out. That write is what would let `advanceCursors` step over
them, and no test joins the two (finding 1). The watchdog wraps xargs,
not the listing walk (finding 11).

### `ingest_worker.go`

Download writes `transcript.json` and `meta.json` or, for a YouTube
dead-end, appends `.download-failed`. Analyze appends `.processed` only
after a synopsis exists. That append is the event a later download tick
trusts when it moves a cursor. The worker does not know about cursors.

Tests: `hunt_20261126_5_test.go` for the ledger; bats ingest for the
seal. The torn-line test ignores `download`'s status (`_ = w.download()`,
`hunt_20261126_5_test.go` line 51) and decides "no refetch" from the
absence of `--json`. A download that returns 0 without fetching still
passes, which is the success case. A download that corrupts the ledger
and does not exec `--json` also passes, because `lost` was computed
before `download`. Small, and inside finding 10's file. Not given its
own finding: the refetch half can fail, and the ledger half is asserted
before the call.

### `ingest_process.go`

`timeout --kill-after=10 <secs> <cmd>`. Finding 11.

### `ingest_control.go` and `ingest_control_test.go`

Cooldown file for HTTP 429. The test locks delay steps and "unrelated
errors do not defer". It does not run discovery. The pipeline effect is
`noise.bats` (appendix below). Nothing wrong in the unit test's own
assertions: concurrent failures share one initial delay, and the
expectations are literals (`6h`, then `12h`, `24h`), not values copied
out of the return under test. `downloadBackoffInitial` is used as the
expected first delay. That is the production constant (same shape as
finding 8, lower stakes: the later steps are literals `12 * time.Hour`
and `24 * time.Hour`).

### `defect_hunt_test.go`

Most of the Go cursor suite lives here, mixed with synopsis-seal and
index tests that this audit did not judge. Cursor tests that can fail
are listed in the gates section's "paths that do have a test". Findings
2, 3, 7, and 8 are in this file. `writeFakeTimeout` is finding 11.

`TestChannelWalkBoundariesAndResume` for `count == 351` (`defect_hunt_test.go`
lines 81–92) processes 16 ids by hand, deletes one id, reverses the
feed, and continues. The later ticks compare the walk with that
mutated remaining slice. The comparison can fail. It does not call the
batch cap. It is a simulation of an interrupted tick, not a second
product bug.

### `hunt_20261126_1_test.go`

Members-only and rejected rows must not hide a later public id, and the
scan bound must stop a bootstrap that never sees one. The non-stale
cases can fail. Finding 4 is the stale subtest. The `--playlist-end 20`
branch in the fake is dead relative to current discovery; noted under
finding 5.

### `hunt_20261126_5_test.go`

Torn last line, malformed tails, concurrent appends, lock wait.
`.processed` and `.download-failed` both. Concurrent append asserts
every id. Finding 10 is the lock test. The torn-line test's blind spot
is in the `ingest_worker.go` appendix.

### `scripts/playlist-ingest/ingest.sh`

Usage header is the operator contract for the hopper and the cursor.
The script `exec`s `ytt ingest`. Tests that spawn `ingest.sh` directly
are not in this suite; bats call the Go binary (`lib.bash` lines
114–116). The header is what findings 1 and 6 measure the tests
against. Behaviour claims in the header that the code contradicts
belong in the docs audit.

### `scripts/playlist-ingest/channels.example.yaml`

Says the cursor advances to the newest video seen, with no mention of
truncation or unfinished older ids. That overclaim is a docs finding,
not a test that cannot fail. No test reads this file.

### `scripts/playlist-ingest/tests/ingest.bats`

The integration net for orphans, stale and vanished cursors, deferred
advance, bootstrap, truncation, split ticks, the hopper, members-only,
and the batch cap. Most of those assertions read the cursor file or
`.processed` after a real `runIngestPipeline` against the mocks. They
can fail. Findings 4 (the honest half), 5, 6, and 9 are here. The file
also holds watchdog, network, staleness, and alert tests. Those were
read. They are not queue or cursor findings. The watchdog test can
fail: a 1-second run cap against a 3-second sleep expects the analyze
watchdog log (`ingest.bats` lines 249–258).

### `scripts/playlist-ingest/tests/schedule.bats`

Two tests. The cadence test reads `StartInterval` from the plists
(1200 and 600), runs download only when the analyze tick coincides, and
requires the cursor to move `PREV` → `NEW1` → `NEW2` on download ticks
only. The case table (`schedule.bats` lines 50–54) fails if analyze
moves the cursor or if download moves it a tick early. The vanished
cursor test requires the marker to stay absent until a later download
tick sees the newest id in `.processed`, and requires no `OLD` id in
the ledger. Both can fail. Nothing found that cannot.

### `scripts/playlist-ingest/tests/noise.bats`

429 stops the batch, the next download tick does not discover, and
analyze of an already-downloaded id still runs during cooldown. The
`playlist=` absence check can fail. Hopper and cursor bytes are not
compared (untested path 8). The rest of the file is broker preflight,
outside the queue.

### `scripts/playlist-ingest/tests/lib.bash`

Isolated root, mock PATH, pacing forced to 0, orphan age forced to 0.
Refuses to run without `./ytt`. `set_channel` and `set_cursor` write
the fixtures the bats assertions trust. Nothing found that makes an
assertion compare the program with itself.

### `scripts/playlist-ingest/tests/mocks/yt-dlp`

Dispatches on the URL. Channel feeds honour `MOCK_YT_DLP_CHANNEL_TRUNCATE`
by exiting 1, which is how the truncated-walk bats test gets `rc != 0`.
Members-only availability is real enough for `listingID`. Finding 5 is
`--playlist-reverse`. The mock does not check that `--lazy-playlist`
was passed. Discovery passes it (`ingest_discovery.go` line 323). A
dropped `--lazy-playlist` stays green and, on a real yt-dlp, would
buffer the whole channel before the walk can stop. Same class as
finding 5, smaller because the walk already stops at the cursor via
SIGTERM. Add `--lazy-playlist` to the argv assertion in finding 11's
fake, or to this mock by failing when the flag is absent on a channel
URL.

### `scripts/playlist-ingest/tests/mocks/ytt`

Child transcript and synopsis. `build-index`, `ingest-control`, and
`ingest-worker` exec the real binary. Synopsis honours
`MOCK_CLAUDE_FAIL`, which is how the deferred-cursor bats test keeps
`OLD--------` out of `.processed`. That failure is a real non-zero
exit, and the cursor assertion reads the marker. Honest. `MOCK_YTT_NO_TRANSCRIPT`
prints "no transcript available", which matches `undownloadableVideo`
(`ingest_worker.go` line 24). A wording drift in the regex would fail
the bats undownloadable test. Good.

### Launchd plists

Download every 1200s with `--download`. Analyze every 600s with
`--analyze` and `YOUTUBE_INGEST_REQUIRE_DAEMON=1`. The schedule bats
test reads those intervals and flags. It can fail if they change.
Neither plist sets `YOUTUBE_INGEST_QUEUE`. The hopper default is then
`~/.local/state/ytt/backfill.ids` (`ingest_discovery.go` line 84 and
`ingest_disk.go` lines 18–29). No test runs with the variable unset
and a file at that default path. Low: every hopper test sets the
variable, and a missing file is skipped (`isRegularFile`). A default
path that pointed at the content tree would be invisible.

### `Makefile` and `.github/workflows/ci.yml`

See Gates. Both run the queue and cursor tests. Neither filters them
out. `make bullseye`'s dirty-tree success is the one gate that cannot
fail, and it is not a queue check.
