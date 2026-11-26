# Defect hunt, 2026-11-26

Read-only hunt of local `master` at `2b71084` (`Verify synopsis policy and duplicate guards`). The worktree is `filler/defect-hunt-2026-11-26`. No product code, existing test, or `bullseye.yaml` was changed. Reproductions used temporary directories and fakes on `PATH`. Nothing here started a launchd job, opened `~/think/knowledge/youtube` or `~/.local/state/ytt`, or called YouTube, Claudia, or a model.

Each reproduction is a `package main` test. It compiles against helpers already in the tree: `writeFake`, `writeFakeTimeout`, `shellQuote`, `lastWalk`, and `mustRead` in `defect_hunt_test.go`, and `testPick` in `synopsis_test.go`. The assertions are the desired state. On `2b71084` every one fails.

```
GOWORK=off GOMAXPROCS=2 GOFLAGS=-p=2 go test -count=1 -timeout 120s -run 'TestDefect20261126' .
```

That run failed in 1.693s. The failure line for each defect is quoted under it. The throwaway file that held these tests was deleted before the commit; the listings below are what ran.

## Confirmed defects

### 1. A channel bootstrap never stops inside a 20-entry window of non-public uploads while a public video sits behind them

**Severity:** High. While the newest twenty listing rows are non-public, the newest public video is never queued, no cursor is written, and the tick stays healthy. The next tick repeats the same window. A later public upload that does fall inside the window becomes the bootstrap cursor, under the existing newest-only rule, and the public video that was sitting behind the window is then below that cursor.

**Where:** `ingest_discovery.go:325` adds `--playlist-end 20` on bootstrap. The callback at `ingest_discovery.go:357-360` stops at the first public id. The empty-bootstrap path at `ingest_discovery.go:436-445` logs `no public video in latest 20` and returns without incrementing `discoveryFailures`.

**Mechanism:** A first walk, and a walk whose cursor is not in `.processed`, asks yt-dlp for twenty flat-playlist entries and stops. `listingID` (`ingest_discovery.go:187-203`) records `subscriber_only`, `unlisted_subscriber_only`, `premium_only`, `needs_auth`, and `private` into `.download-failed` and returns no id, so those rows never set `latest`. The Go callback would keep reading; the flag stops yt-dlp first. The same stop happens when the twenty rows are already rejected: `listingID` returns an empty id and `latest` stays empty. That rejected-id variant was not given its own run. The proved case is twenty `subscriber_only` rows in front of `PUBLIC00001`.

This is separate from the intentional newest-only bootstrap. That rule skips older public videos once a public video has been chosen. Here no public video is chosen.

**Smallest fix:** Drop `--playlist-end` on bootstrap. The callback already returns at the first public id, and `streamIngestFeed` then stops yt-dlp. Cap lines read at `channelScanLimit`. If that cap is hit with no public id, call `issue` and leave the channel unmarked. Do not walk an endless non-public history, and do not write a cursor that skips a public video the walk never saw.

**Reproduction:**

```go
func TestDefect20261126MembersOnlyWindowHidesPublicVideo(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	feed := filepath.Join(root, "feed")
	var lines []string
	for n := 1; n <= 20; n++ {
		lines = append(lines, fmt.Sprintf("MEMBER%05d\tsubscriber_only", n))
	}
	lines = append(lines, "PUBLIC00001\tNA")
	if err := os.WriteFile(feed, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFake(t, bin, "yt-dlp", `#!/bin/sh
end=0
prev=
for arg in "$@"; do
  if [ "$prev" = "--playlist-end" ]; then end=$arg; fi
  prev=$arg
done
if [ "$end" = 20 ]; then
  awk 'NR<=20' `+shellQuote(feed)+`
else
  cat `+shellQuote(feed)+`
fi
`)
	writeFakeTimeout(t, bin)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	marker := filepath.Join(root, ".channels", "members")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	for tick := 1; tick <= 2; tick++ {
		rejected, err := readIngestSet(filepath.Join(root, ".download-failed"))
		if err != nil {
			t.Fatal(err)
		}
		r := &ingestRun{root: root, state: root, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{}}
		if err := r.discoverChannel(marker, "members", "https://example.test/@members/videos", map[string]bool{}, rejected); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(lastWalk(r).ids, []string{"PUBLIC00001"}) {
			t.Fatalf("tick %d queued %v, want [PUBLIC00001]; issues=%q", tick, lastWalk(r).ids, r.issues)
		}
	}
}
```

Failed: `tick 1 queued [], want [PUBLIC00001]; issues=[]`.

### 2. A synopsis is never written or sealed when its Source URL is not the video being analysed

**Severity:** High. The requested id is appended to `.processed`, and the directory holds a contract-valid synopsis of a different video. The index will publish that synopsis under the requested id, and the real video is marked done.

**Where:** `validateSynopsisBody` (`synopsis.go:399-402`) accepts any `http` or `https` URL with a host. `cmdSynopsis` (`synopsis.go:108-128`) writes the parsed body. `analyze` (`ingest_worker.go:255-264` and `ingest_worker.go:290-301`) appends the requested id once `findSynopsis` accepts a file. `findSynopsis` (`index.go:245-293`) checks the contract, not the Source id.

**Mechanism:** The provider reply is anchored on a title plus a `Source:` line. Nothing compares that URL to `--url`. A body whose Source is `watch?v=OTHERVIDEO1` is written as `other-video.md` in the `REQUESTED01` directory. `analyze` then treats any accepted synopsis as proof that `REQUESTED01` is done. The test stubs `loadSynopsisPlanUsage`, `resolveSynopsis`, and `runSynopsisProvider`, so the provider call is local. The planted-file branch is the seal site on its own: if `cmdSynopsis` refuses the body, `analyze` still seals a file that is already there.

**Smallest fix:** After the body parses, require the Source URL to name the requested video id. Accept `watch?v=`, `youtu.be/`, `/shorts/`, and `/embed/` forms of that same id. Apply the same check in `findSynopsis` when `allowLegacy` is false, so a foreign file is not sealed and is not indexed as this video.

**Reproduction:**

```go
func TestDefect20261126SynopsisSourceIsNotTheRequestedVideo(t *testing.T) {
	origLoad := loadSynopsisPlanUsage
	origResolve := resolveSynopsis
	origRun := runSynopsisProvider
	t.Cleanup(func() {
		loadSynopsisPlanUsage = origLoad
		resolveSynopsis = origResolve
		runSynopsisProvider = origRun
	})
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) { return nil, nil }
	resolveSynopsis = func(context.Context, claudia.ModelPredicates) (claudia.ModelPick, error) {
		return testPick("grok", "grok-4"), nil
	}
	runSynopsisProvider = func(context.Context, string, string, string, string) (string, error) {
		return "other-video.md\n\n# Other title\n\nSource: https://www.youtube.com/watch?v=OTHERVIDEO1\n\n**TL;DR**: The other video.\n\n## Synopsis\n\nThe speaker explains the other video.\n\n## Key Takeaways\n\n- It was the other video.\n", nil
	}
	root := t.TempDir()
	const id = "REQUESTED01"
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(filepath.Join(dir, ".transcript"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".transcript", "transcript.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	contract := filepath.Join(root, "contract.md")
	if err := os.WriteFile(contract, []byte("contract\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
	var out, errb bytes.Buffer
	code := cmdSynopsis([]string{
		"--dir", dir, "--title", "Requested title",
		"--url", "https://www.youtube.com/watch?v=" + id, "--providers", "grok",
	}, &out, &errb)
	written, readErr := os.ReadFile(filepath.Join(dir, "other-video.md"))
	wroteForeign := code == 0 && readErr == nil && bytes.Contains(written, []byte("OTHERVIDEO1"))
	if !wroteForeign {
		body := "# Other title\n\nSource: https://www.youtube.com/watch?v=OTHERVIDEO1\n\n**TL;DR**: The other video.\n\n## Synopsis\n\nThe speaker explains the other video.\n\n## Key Takeaways\n\n- It was the other video.\n"
		if err := os.WriteFile(filepath.Join(dir, "other-video.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	w := &ingestWorker{
		root: root, dir: dir, id: id,
		url: "https://www.youtube.com/watch?v=" + id, logFile: log,
	}
	rc := w.analyze()
	processed, err := readIngestSet(filepath.Join(root, ".processed"))
	if err != nil {
		t.Fatal(err)
	}
	if wroteForeign || processed[id] {
		t.Fatalf("wroteForeign=%v analyze=%d sealed=%v stderr=%s stdout=%s", wroteForeign, rc, processed[id], errb.String(), out.String())
	}
}
```

Failed: `wroteForeign=true analyze=0 sealed=true`, with stderr `ytt: synopsis: resolve grok/grok-4` and `synopsis via grok/grok-4 → other-video.md`.

### 3. A download is never stored when the transcript or metadata id is not the requested video

**Severity:** High. The directory named `REQUESTED01` receives another video's transcript and metadata, a contract synopsis of that other video is accepted, and `REQUESTED01` is appended to `.processed`. The requested video is then treated as done.

**Where:** `Fetch` (`transcript.go:157-170`) keeps the first JSON object whose `id` is non-empty and returns `meta.ID` at `transcript.go:237-238`. `findSubtitleFile` (`transcript.go:249-264`) maps a language from the last dot before `.json3` and does not require the filename to start with the requested id. `download` (`ingest_worker.go:178-223`) pretty-prints `ytt --json` and yt-dlp `--print-json` and writes both files without comparing `video_id` or `id` to `w.id`.

**Mechanism:** A fake yt-dlp asked for `REQUESTED01` wrote captions to `OTHERVIDEO1.en.json3` and printed metadata for `OTHERVIDEO1`. `Fetch` returned that id and the text `other video` with a nil error. The worker path did the same with fakes: `ytt --json` emitted `video_id` `OTHERVIDEO1`, yt-dlp emitted `id` `OTHERVIDEO1`, and `download` exited 0. A planted contract synopsis of `OTHERVIDEO1` then made `analyze` seal `REQUESTED01`. Real `jq` on `PATH` formatted the JSON; no network was used. One defect, two sites.

**Smallest fix:** In `Fetch`, return an error unless `meta.ID` equals `args.VideoID` and the subtitle filename starts with that id. In `download`, reject the files unless the transcript `video_id` and the metadata `id` both equal `w.id`, and do not append `.download-failed` for that mismatch.

**Reproduction:**

```go
func TestDefect20261126ForeignTranscriptIsStoredAndSealed(t *testing.T) {
	dir := t.TempDir()
	fixture := filepath.Join(dir, "captions.json3")
	doc := `{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"other video"}]}]}`
	if err := os.WriteFile(fixture, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	meta := `{"id":"OTHERVIDEO1","subtitles":{"en":[{"ext":"json3","name":"English"}]},"requested_subtitles":{"en":{"ext":"json3","name":"English"}}}`
	got, err := Fetch(context.Background(), &FetchArgs{
		VideoID:  "REQUESTED01",
		Langs:    []string{"en"},
		YtDlpBin: writeForeignYtDlp(t, fixture, meta),
	})
	if err == nil && (got.VideoID != "REQUESTED01" || len(got.Snippets) == 0 || strings.Contains(got.Snippets[0].Text, "other video")) {
		t.Errorf("Fetch accepted a foreign transcript: video_id=%s text=%q", videoIDOf(got), snippetText(got))
	}

	root := t.TempDir()
	bin := t.TempDir()
	writeFake(t, bin, "ytt", `#!/bin/sh
if [ "$1" = ingest-control ]; then exit 0; fi
printf '%s\n' '{"video_id":"OTHERVIDEO1","language":"English","language_code":"en","is_generated":false,"snippets":[{"text":"other video","start":1.0,"duration":1.0}]}'
`)
	writeFake(t, bin, "yt-dlp", `#!/bin/sh
printf '%s\n' '{"id":"OTHERVIDEO1","title":"Other title","channel":"Other channel","upload_date":"20261101","duration":12,"webpage_url":"https://www.youtube.com/watch?v=OTHERVIDEO1"}'
`)
	writeFakeTimeout(t, bin)
	t.Setenv("PATH", bin+":/opt/homebrew/bin:/usr/bin:/bin")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MIN", "0")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MAX", "0")
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	const id = "REQUESTED01"
	w := &ingestWorker{
		root: root, dir: filepath.Join(root, id), id: id,
		url: "https://www.youtube.com/watch?v=" + id, ytt: filepath.Join(bin, "ytt"),
		timeout: "timeout", logFile: log,
	}
	rc := w.download()
	transcript, _ := os.ReadFile(filepath.Join(w.dir, ".transcript", "transcript.json"))
	metaJSON, _ := os.ReadFile(filepath.Join(w.dir, "meta.json"))
	foreign := bytes.Contains(transcript, []byte("OTHERVIDEO1")) || bytes.Contains(metaJSON, []byte("OTHERVIDEO1"))
	if rc == 0 && foreign {
		body := "# Other title\n\nSource: https://www.youtube.com/watch?v=OTHERVIDEO1\n\n**TL;DR**: The other video.\n\n## Synopsis\n\nThe speaker explains the other video.\n\n## Key Takeaways\n\n- It was the other video.\n"
		if err := os.WriteFile(filepath.Join(w.dir, "other-video.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if analyzeRC := w.analyze(); analyzeRC == 0 {
			processed, err := readIngestSet(filepath.Join(root, ".processed"))
			if err != nil {
				t.Fatal(err)
			}
			if processed[id] {
				t.Fatalf("sealed %s; transcript %s; meta %s", id, transcript, metaJSON)
			}
		}
		t.Fatalf("stored foreign transcript under %s (exit %d): transcript %s meta %s", id, rc, transcript, metaJSON)
	}
}

func videoIDOf(t *Transcript) string {
	if t == nil {
		return ""
	}
	return t.VideoID
}

func snippetText(t *Transcript) string {
	if t == nil || len(t.Snippets) == 0 {
		return ""
	}
	return t.Snippets[0].Text
}

func writeForeignYtDlp(t *testing.T, fixture, meta string) string {
	t.Helper()
	dir := t.TempDir()
	fixturePath, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(dir, "meta.json")
	if err := os.WriteFile(metaPath, []byte(meta+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
set -eu
out=
prev=
for arg in "$@"; do
  if [ "$prev" = "-o" ]; then out=$arg; fi
  prev=$arg
done
cp '` + fixturePath + `' "$(dirname "$out")/OTHERVIDEO1.en.json3"
cat '` + metaPath + `'
`
	path := filepath.Join(dir, "yt-dlp")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}
```

Failed at both sites. `Fetch` returned `video_id=OTHERVIDEO1` and text `other video`. `download` then stored that transcript and metadata under `REQUESTED01`, and `analyze` sealed `REQUESTED01`.

### 4. Two download workers never hold the pacing lock at the same time

**Severity:** Medium. The critical section is normally a stamp read and a rename. The overlap needs that section to still be running when the lock directory is at least two minutes old: a blocked read, a stopped process, or a wedged filesystem. That is the case the two-minute steal exists to recover. When it fires, the waiter creates a second lock, and the holder's `defer os.Remove` deletes that second lock on the way out, so a third worker can enter too. Both holders can fetch. This is the download `.fetch.lock` directory, not the analyze flock fixed earlier.

**Where:** `paceDownload` (`ingest_worker.go:317-332`). `os.Mkdir` takes the lock. If the directory exists and its mtime is at least two minutes old, the waiter calls `os.Remove`. The holder's `defer os.Remove(gate)` removes whatever path is there when the holder returns. The sleep until the reserved slot is outside the lock.

**Mechanism:** The holder blocked in `os.ReadFile` on a FIFO planted at `.fetch.stamp`. The test set the lock directory's mtime three minutes back. The second `paceDownload` removed the directory and created a new one (`os.SameFile` was false) before the holder returned. Pacing intervals were 0, so the overlap is the lock itself. A dead lock, with no holder inside, is a fair steal: the test is the live holder.

**Smallest fix:** Steal by renaming the old directory aside, and remove only the inode this attempt created. A `flock` on a lock file, as the backoff lock already uses, is the smaller alternative. Keep the pacing sleep outside the lock.

**Reproduction:**

```go
func TestDefect20261126PaceLockAdmitsASecondHolder(t *testing.T) {
	root := t.TempDir()
	stamp := filepath.Join(root, ".fetch.stamp")
	if err := syscall.Mkfifo(stamp, 0o600); err != nil {
		t.Fatal(err)
	}
	unblock := make(chan struct{})
	var openOnce sync.Once
	release := func() {
		openOnce.Do(func() {
			f, err := os.OpenFile(stamp, os.O_WRONLY, 0)
			if err == nil {
				_, _ = f.WriteString("0\n")
				_ = f.Close()
			}
			close(unblock)
		})
	}
	t.Cleanup(release)
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MIN", "0")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MAX", "0")
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	holder := &ingestWorker{root: root, id: "HOLDER00001", logFile: log}
	held := make(chan error, 1)
	go func() { held <- holder.paceDownload() }()

	lock := filepath.Join(root, ".fetch.lock")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := os.Stat(lock); err == nil && st.IsDir() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(lock); err != nil {
		release()
		t.Fatalf("holder never took the lock: %v", err)
	}
	old := time.Now().Add(-3 * time.Minute)
	if err := os.Chtimes(lock, old, old); err != nil {
		release()
		t.Fatal(err)
	}
	first, err := os.Stat(lock)
	if err != nil {
		release()
		t.Fatal(err)
	}
	thief := &ingestWorker{root: root, id: "THIEF000001", logFile: log}
	stole := make(chan error, 1)
	go func() { stole <- thief.paceDownload() }()

	stolen := false
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st, err := os.Stat(lock)
		if err != nil || !os.SameFile(first, st) {
			stolen = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	release()
	select {
	case err := <-held:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("holder did not return")
	}
	select {
	case err := <-stole:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second worker did not return")
	}
	if stolen {
		t.Fatal("second worker replaced .fetch.lock while the holder was still inside paceDownload")
	}
}
```

Failed in 0.52s: `second worker replaced .fetch.lock while the holder was still inside paceDownload`.

### 5. A ledger line without a trailing newline never joins the next id, and an id already recorded undownloadable is never fetched again

**Severity:** Low. One torn append fuses two ids into a token that matches neither, so the next download of the first id fetches it again. After that fetch fails as a dead-end, `failDownload` appends a clean line for the first id. The second id stays absent until some later append writes it on its own line. A torn `.processed` line does not pay for a second synopsis: the synopsis file is written before the append, and `analyze` returns when `findSynopsis` accepts it. `Fprintln` of one id is about twelve bytes and tears on a short write, a crash, or a full disk.

**Where:** `readIngestLines` (`ingest_disk.go:30-38`) splits on newlines and trims only one trailing newline, so a final record with no newline is a complete record. `appendIngestID` (`ingest_worker.go:102-109`) appends with `Fprintln` and no lock. `download` (`ingest_worker.go:145-153`) skips an id only when that exact line is in the set.

**Mechanism:** `.download-failed` held `DEADEND0001` with no newline. Appending `DEADEND0002` produced the single key `DEADEND0001DEADEND0002`. `download` of `DEADEND0001` therefore called `ytt --json`. The fake exited with `VideoUnavailable`, and the ledger became `DEADEND0001DEADEND0002\nDEADEND0001`. The set observed before that refetch contained only the fused key.

**Smallest fix:** Lock the ledger. If the file is non-empty and does not end in a newline, truncate back to the last newline before appending, which discards the partial record. Also ignore a line that is not an eleven-character id. Dropping a no-newline tail in the reader alone is not enough: the next append makes the fused line look complete.

**Reproduction:**

```go
func TestDefect20261126TornLedgerLineDropsBothIDs(t *testing.T) {
	root := t.TempDir()
	ledger := filepath.Join(root, ".download-failed")
	if err := os.WriteFile(ledger, []byte("DEADEND0001"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := appendIngestID(ledger, "DEADEND0002"); err != nil {
		t.Fatal(err)
	}
	got, err := readIngestSet(ledger)
	if err != nil {
		t.Fatal(err)
	}
	lost := !got["DEADEND0001"] || !got["DEADEND0002"]

	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	writeFake(t, bin, "ytt", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+shellQuote(calls)+"\nif [ \"$1\" = ingest-control ]; then exit 0; fi\necho 'VideoUnavailable' >&2\nexit 1\n")
	writeFake(t, bin, "yt-dlp", "#!/bin/sh\nexit 1\n")
	writeFakeTimeout(t, bin)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MIN", "0")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MAX", "0")
	t.Setenv("YOUTUBE_INGEST_FETCH_RETRIES", "1")
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	w := &ingestWorker{
		root: root, dir: filepath.Join(root, "DEADEND0001"), id: "DEADEND0001",
		url: "https://www.youtube.com/watch?v=DEADEND0001", ytt: filepath.Join(bin, "ytt"),
		timeout: "timeout", logFile: log,
	}
	_ = w.download()
	callsData, _ := os.ReadFile(calls)
	if lost || bytes.Contains(callsData, []byte("--json")) {
		t.Fatalf("ledger %q set=%v refetched=%q", mustRead(ledger), got, callsData)
	}
}
```

Failed: ledger `DEADEND0001DEADEND0002\nDEADEND0001`, set before the refetch `map[DEADEND0001DEADEND0002:true]`, and the call log contains `--json https://www.youtube.com/watch?v=DEADEND0001`.

## Unconfirmed suspicions

1. **The knowledge-base index can be replaced by a short write.** `cmdBuildIndex` writes `youtube-knowledge-base.md` with `os.WriteFile` (`index.go:97`), which truncates in place. A crash after the truncate and before the last byte leaves a short file until the next successful build. Read the call. Did not inject a crash or a partial write.

2. **`terminateDescendants` can signal a recycled pid.** It records pids and keeps signalling them across the grace window and the kill window (`ingest_stop.go:53-81`). `processAlive` (`ingest_stop.go:92-102`) treats any non-empty `ps` stat other than a zombie as alive, so a pid reused by an unrelated process looks like the child. No deterministic way to force that reuse without racing the live process table. Not executed.

3. **A stale in-memory walk can move a cursor backward, only as far as its own start.** `moveCursor` (`ingest_discovery.go:465-482`) writes `channelCursor` of the ids that walk listed. That cannot go behind the cursor the walk started from. It can overwrite a newer cursor that another download job wrote after this walk snapshotted the channel. The next complete walk moves forward again, and ids already in `.processed` are not re-queued. Code-read only. Not executed.

4. **`ExtractVideoID` returns the first `v=` value.** At `transcript.go:335-341`, `youtu.be/REAL?v=OTHER` yields `OTHER`. The scheduled worker builds `https://www.youtube.com/watch?v=` plus an id that already matched `^[A-Za-z0-9_-]{11}$`. Code-read only. Not executed, and not on the scheduled path.

5. **A synopsis turn can wait out the provider deadline when the error event never arrives.** `runSynopsisTurn` (`synopsis.go:561-577`) returns immediately for cancel, deadline, `ErrAgentGone`, and `ErrTurnAbandoned`. Any other `WaitForResponse` error waits on `failures` or `ctx.Done()`. The turn context is `synopsisProviderTimeout` (10 minutes, `synopsis.go:23`). If that error is not an error event, one analyze worker sits until the deadline. Not executed; it needs a fake Claudia agent.

6. **A feed line cut before its tab is treated as public.** `streamIngestFeed` (`ingest_discovery.go:524-532`) visits a partial last line before it checks the read error. `listingID` (`ingest_discovery.go:188-203`) treats a missing tab as empty availability, which is the public case. A line cut after a valid id and before `\tsubscriber_only` would be queued. Read both functions. Did not drive a truncated feed.

## Coverage

Read in full: `ingest_discovery.go`, `ingest_run.go`, `ingest_disk.go`, `ingest_batch.go`, `ingest_control.go`, `ingest_worker.go`, `synopsis.go`, `index.go`, `transcript.go`, `ingest_stop.go`, `ingest_process.go`, and `main.go`. Also `scripts/playlist-ingest/ingest.sh`, `scripts/playlist-ingest/ingest-one.sh`, and the launchd templates (placeholders only; they were not loaded).

Not read line by line: most of `*_test.go` beyond the helpers and the channel-walk, synopsis, and index tests cited above; the bats under `scripts/playlist-ingest/tests/` (names sampled, not every assertion); `synopsis_live_test.go`, `keychain_test.go`, and `launchd_test.go`; `README.md` and `STABILITY.md` beyond greps.

Seen and not reported again:

- The 2026-11-22 queue-cursor findings D1–D7. D3 remains 🎯T57 and D4 remains 🎯T55, both waiting on an owner decision. D5's worker exit 255 is now recorded as `.synopsis-backend-unavailable`, and `analyzeBatch` prefers that marker over the watchdog exit; that path was not re-checked as still broken.
- The 2026-11-25 frontier 🎯T20.6, 🎯T20.10, 🎯T31, 🎯T38, and 🎯T30, recorded in `docs/audits/independent-review-2026-11-25.md`.
- The 2026-11-20 hunt findings 1–4, fixed in `ba54e20`. Finding 5 is still open and is not a new defect: `discoverPlaylist` still passes `--playlist-reverse` (`ingest_discovery.go:207`), and the bats mock ignores the flag.
- The vanished-cursor re-bootstrap that keeps only the newest public upload, including the skip of uploads in between. `TestChannelWalkVanishedCursor` locks that in.
- Members-only rows recorded in `.download-failed`, rejected ids taking a round-robin rank, `YOUTUBE_INGEST_DOWNLOAD_BATCH=0` meaning no cap, the seven-day index window, and an exhausted synopsis budget deferring the staleness alert. Those match the current code and comments.
