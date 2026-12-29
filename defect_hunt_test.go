// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestChannelWalkBoundariesAndResume(t *testing.T) {
	for _, count := range []int{0, 1, 49, 50, 51, 351} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			root := t.TempDir()
			channelDir := filepath.Join(root, ".channels")
			mustReview(t, os.Mkdir(channelDir, 0o755))
			marker := filepath.Join(channelDir, "boundary")
			ledger := filepath.Join(root, ".processed")
			rejections := filepath.Join(root, ".download-failed")
			const cursor = "CURSOR00001"
			mustReview(t, os.WriteFile(marker, []byte(cursor+"\n"), 0o644))
			mustReview(t, os.WriteFile(ledger, []byte(cursor+"\n"), 0o644))
			log, err := os.Create(filepath.Join(root, "log"))
			mustReview(t, err)
			defer log.Close()
			bin := t.TempDir()
			feed := filepath.Join(bin, "feed")
			writeFake(t, bin, "yt-dlp", "#!/bin/sh\ncat "+shellQuote(feed)+"\n")
			writeFakeTimeout(t, bin)
			t.Setenv("PATH", bin+":/usr/bin:/bin")

			var ids []string
			for n := range count {
				ids = append(ids, fmt.Sprintf("V%010d", n))
			}
			remaining := slices.Clone(ids)
			var skipped []string
			for n := range 50 {
				id := fmt.Sprintf("R%010d", n)
				mustReview(t, appendIngestID(rejections, id))
				skipped = append(skipped, id+"\tNA")
			}
			for tick := 0; ; tick++ {
				if tick > 1+count/50 {
					t.Fatal("feed did not drain")
				}
				lines := slices.Clone(skipped)
				for _, id := range ids {
					lines = append(lines, id+"\tNA")
					if id == ids[0] {
						lines = append(lines, id+"\tNA", "junk", "MEMBER00001\tsubscriber_only")
					}
				}
				// The cursor stays listed: a cursor that leaves the feed
				// re-bootstraps the channel (TestChannelWalkVanishedCursor).
				lines = append(lines, cursor+"\tNA", "HISTORY0001\tNA")
				mustReview(t, os.WriteFile(feed, []byte(strings.Join(lines, "\n")), 0o644))
				processed, err := readIngestSet(ledger)
				mustReview(t, err)
				rejected, err := readIngestSet(rejections)
				mustReview(t, err)
				r := &ingestRun{root: root, state: root, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{}}
				prior := mustRead(marker)
				mustReview(t, r.discoverChannel(marker, "boundary", "https://example.test/feed", processed, rejected))
				walk := lastWalk(r)
				got := walk.ids
				want := remaining[:min(len(remaining), 50)]
				if !slices.Equal(got, want) {
					t.Fatalf("tick %d: got %v, want %v", tick, got, want)
				}
				if truncated := len(r.feeds) > 0 && !walk.complete; truncated != (len(remaining) > 50) {
					t.Fatalf("tick %d: truncated = %v, remaining %d", tick, truncated, len(remaining))
				}
				if count == 351 && tick == 0 {
					// The process stops after part of the batch lands, before
					// its end-of-tick cursor advance.
					for _, id := range want[:16] {
						mustReview(t, appendIngestID(ledger, id))
					}
					removed := remaining[20]
					ids = slices.DeleteFunc(ids, func(id string) bool { return id == removed })
					remaining = slices.Clone(ids[16:])
					slices.Reverse(ids)
					slices.Reverse(remaining)
					continue
				}
				for _, id := range got {
					mustReview(t, appendIngestID(ledger, id))
				}
				mustReview(t, r.advanceCursors())
				if len(remaining) <= 50 {
					// Every listed id is processed now, so the cursor reaches
					// the newest upload, including ids earlier ticks finished.
					if len(ids) != 0 {
						prior = ids[0]
					}
					if final := mustRead(marker); final != prior {
						t.Fatalf("cursor = %q, want %q", final, prior)
					}
					break
				}
				if final := mustRead(marker); final != prior {
					t.Fatalf("partial walk advanced the cursor to %q", final)
				}
				remaining = remaining[len(got):]
			}
		})
	}
}

func TestChannelWalkClearsRemovedInterruptedDiscoveries(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "channel")
	mustReview(t, os.WriteFile(marker, []byte("CURSOR00001\n"), 0o644))
	mustReview(t, os.WriteFile(marker+".discovered", []byte("REMOVED0001\n"), 0o644))
	mustReview(t, os.WriteFile(marker+".discovered.partial", nil, 0o644))
	bin := t.TempDir()
	writeFake(t, bin, "yt-dlp", "#!/bin/sh\nprintf 'CURSOR00001\\tNA\\n'\n")
	writeFakeTimeout(t, bin)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	log, err := os.Create(filepath.Join(root, "log"))
	mustReview(t, err)
	defer log.Close()
	r := &ingestRun{root: root, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{}}
	mustReview(t, r.discoverChannel(marker, "channel", "https://example.test/feed", map[string]bool{"CURSOR00001": true}, nil))
	for _, suffix := range []string{".discovered", ".discovered.partial"} {
		if _, err := os.Stat(marker + suffix); !os.IsNotExist(err) {
			t.Fatalf("interrupted walk left stale %s: %v", suffix, err)
		}
	}
}

// lastWalk is the channel walk discoverChannel just recorded, or the zero
// walk when it queued nothing.
func lastWalk(r *ingestRun) channelFeed {
	if len(r.feeds) == 0 {
		return channelFeed{}
	}
	return r.feeds[len(r.feeds)-1]
}

func mustReview(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestChannelWalkLimitDoesNotSkipUnseenVideos(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	feed := filepath.Join(t.TempDir(), "feed")
	var ids []string
	for i := 1; i <= 55; i++ {
		ids = append(ids, fmt.Sprintf("V%010d", i)) // newest first
	}
	cursor := "C0000000001"
	if err := os.WriteFile(feed, []byte(strings.Join(append(ids, cursor), "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFake(t, bin, "yt-dlp", "#!/bin/sh\nwhile IFS= read -r id; do printf '%s\\tNA\\n' \"$id\"; done < "+shellQuote(feed)+"\n")
	writeFakeTimeout(t, bin)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	r := &ingestRun{root: root, state: root, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{}}
	if err := os.MkdirAll(filepath.Join(root, ".channels"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, ".channels", "limitchan")
	if err := os.WriteFile(marker, []byte(cursor+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".processed"), []byte(cursor+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.discoverChannel(marker, "limitchan", "https://www.youtube.com/@limitchan/videos", map[string]bool{cursor: true}, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	var ledger strings.Builder
	ledger.WriteString(cursor + "\n")
	processed := map[string]bool{cursor: true}
	for _, id := range ids[:50] {
		ledger.WriteString(id + "\n")
		processed[id] = true
	}
	if err := os.WriteFile(filepath.Join(root, ".processed"), []byte(ledger.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.advanceCursors(); err != nil {
		t.Fatal(err)
	}
	var second bytes.Buffer
	r = &ingestRun{root: root, state: root, timeout: "timeout", logFile: log, stderr: &second}
	if err := r.discoverChannel(marker, "limitchan", "https://www.youtube.com/@limitchan/videos", processed, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	if got := lastWalk(r).ids; !slices.Contains(got, ids[50]) {
		t.Fatalf("lost %s; cursor=%s queued=%q\n%s", ids[50], mustRead(marker), got, second.String())
	}
}

// Already-processed lines sit above the cursor on a catch-up walk. They must
// not spend the 50-id budget, or the first unseen upload past them is never queued.
func TestChannelWalkLimitIgnoresProcessedLines(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	feed := filepath.Join(t.TempDir(), "feed")
	var processedIDs []string
	for i := 1; i <= 50; i++ {
		processedIDs = append(processedIDs, fmt.Sprintf("P%010d", i))
	}
	unseen := "U0000000001"
	cursor := "C0000000001"
	lines := append(append(processedIDs, unseen), cursor)
	if err := os.WriteFile(feed, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFake(t, bin, "yt-dlp", "#!/bin/sh\nwhile IFS= read -r id; do printf '%s\\tNA\\n' \"$id\"; done < "+shellQuote(feed)+"\n")
	writeFakeTimeout(t, bin)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	r := &ingestRun{root: root, state: root, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{}}
	if err := os.MkdirAll(filepath.Join(root, ".channels"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, ".channels", "seenchan")
	if err := os.WriteFile(marker, []byte(cursor+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	processed := map[string]bool{cursor: true}
	for _, id := range processedIDs {
		processed[id] = true
	}
	if err := r.discoverChannel(marker, "seenchan", "https://www.youtube.com/@seenchan/videos", processed, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	walk := lastWalk(r)
	if !slices.Contains(walk.ids, unseen) {
		t.Fatalf("processed lines consumed the walk; queued=%q", walk.ids)
	}
	if !walk.complete {
		t.Fatal("walk reached the cursor but pinned it")
	}
}

func TestStrayMarkdownDoesNotCloseAnalysis(t *testing.T) {
	root := t.TempDir()
	id := "STRAY000001"
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(filepath.Join(dir, ".transcript"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".transcript", "transcript.json"), []byte(fmt.Sprintf(`{"video_id":%q}`, id)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(fmt.Sprintf(`{"title":"T","id":%q}`, id)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	writeFakeTimeout(t, bin)
	writeFake(t, bin, "ytt", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+shellQuote(calls)+"\nexit 99\n")
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	w := &ingestWorker{root: root, dir: dir, id: id, ytt: filepath.Join(bin, "ytt"), timeout: "timeout", logFile: log}
	code := w.analyze()
	ledger, _ := os.ReadFile(filepath.Join(root, ".processed"))
	called, _ := os.ReadFile(calls)
	if code == 0 || strings.Contains(string(ledger), id) || len(called) == 0 {
		t.Fatalf("closed from notes.md: exit %d ledger %q called %q", code, ledger, called)
	}
}

func TestAcceptedSynopsisClosesWithoutRerun(t *testing.T) {
	root := t.TempDir()
	id := "VALID000001"
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(filepath.Join(dir, ".transcript"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".transcript", "transcript.json"), []byte(fmt.Sprintf(`{"video_id":%q}`, id)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(fmt.Sprintf(`{"title":"T","id":%q}`, id)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "topic.md"), []byte(strings.ReplaceAll(synopsisBodyForTest("T", "Fine."), "dQw4w9WgXcQ", filepath.Base(dir))), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	writeFake(t, bin, "ytt", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+shellQuote(calls)+"\nexit 99\n")
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	w := &ingestWorker{root: root, dir: dir, id: id, ytt: filepath.Join(bin, "ytt"), timeout: "timeout", logFile: log}
	if w.analyze() != 0 {
		t.Fatal("valid synopsis was not accepted")
	}
	ledger, err := os.ReadFile(filepath.Join(root, ".processed"))
	if err != nil || !strings.Contains(string(ledger), id) {
		t.Fatalf("ledger = %q (%v)", ledger, err)
	}
	called, _ := os.ReadFile(calls)
	if len(called) != 0 {
		t.Fatalf("synopsis rerun: %s", called)
	}
}

func TestDuplicateSynopsisDoesNotRerunOrCloseAnalysis(t *testing.T) {
	root := t.TempDir()
	id := "YY04jVCKeB4"
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(filepath.Join(dir, ".transcript"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".transcript", "transcript.json"), []byte(fmt.Sprintf(`{"video_id":%q}`, id)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(fmt.Sprintf(`{"title":"T","id":%q}`, id)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "first-reading.md"), []byte(strings.ReplaceAll(synopsisBodyForTest("T", "One."), "dQw4w9WgXcQ", filepath.Base(dir))), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "second-reading.md"), []byte(strings.ReplaceAll(synopsisBodyForTest("T", "Two."), "dQw4w9WgXcQ", filepath.Base(dir))), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	writeFake(t, bin, "ytt", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+shellQuote(calls)+"\nexit 99\n")
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	w := &ingestWorker{root: root, dir: dir, id: id, ytt: filepath.Join(bin, "ytt"), timeout: "timeout", logFile: log}
	if w.analyze() == 0 {
		t.Fatal("two synopses were treated as analyzed")
	}
	ledger, _ := os.ReadFile(filepath.Join(root, ".processed"))
	called, _ := os.ReadFile(calls)
	if strings.Contains(string(ledger), id) || len(called) != 0 {
		t.Fatalf("ledger %q called %q", ledger, called)
	}
	logged, err := os.ReadFile(log.Name())
	if err != nil || !strings.Contains(string(logged), "2 synopsis files") {
		t.Fatalf("log %q (%v)", logged, err)
	}
}

func TestNewlineMarkdownDoesNotCloseAnalysis(t *testing.T) {
	root := t.TempDir()
	id := "BLANK000001"
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(filepath.Join(dir, ".transcript"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".transcript", "transcript.json"), []byte(fmt.Sprintf(`{"video_id":%q}`, id)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(fmt.Sprintf(`{"title":"T","id":%q}`, id)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	writeFakeTimeout(t, bin)
	writeFake(t, bin, "ytt", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+shellQuote(calls)+"\nexit 99\n")
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	w := &ingestWorker{root: root, dir: dir, id: id, ytt: filepath.Join(bin, "ytt"), timeout: "timeout", logFile: log}
	if code := w.analyze(); code == 0 {
		t.Fatalf("a single newline sealed analysis, exit %d", code)
	}
	ledger, _ := os.ReadFile(filepath.Join(root, ".processed"))
	if strings.Contains(string(ledger), id) {
		t.Fatalf("ledger = %q", ledger)
	}
}

func TestIndexPrefersContractSynopsisOverStrayMarkdown(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "PREFER00001")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"title":"T","channel":"c","upload_date":"20261120","duration":10}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "topic.md"), []byte(strings.ReplaceAll(synopsisBodyForTest("T", "The real summary."), "dQw4w9WgXcQ", filepath.Base(dir))), 0o644); err != nil {
		t.Fatal(err)
	}
	rows, err := collectRows(root)
	if err != nil || len(rows) != 1 {
		t.Fatal(err, len(rows))
	}
	if !strings.Contains(rows[0].row, "topic.md") || strings.Contains(rows[0].row, "notes.md") {
		t.Fatalf("stray file won: %s", rows[0].row)
	}
}

func TestDryRunWritesNoSkipLedgerOrLivenessStamp(t *testing.T) {
	root := t.TempDir()
	state := t.TempDir()
	bin := t.TempDir()
	writeFakeTimeout(t, bin)
	writeFake(t, bin, "yq", "#!/bin/sh\nexit 0\n")
	mocks, err := filepath.Abs("scripts/playlist-ingest/tests/mocks")
	if err != nil {
		t.Fatal(err)
	}
	channels := filepath.Join(t.TempDir(), "channels.yaml")
	if err := os.WriteFile(channels, []byte("channels: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+mocks+":/usr/bin:/bin")
	t.Setenv("YOUTUBE_INGEST_ROOT", root)
	t.Setenv("YOUTUBE_INGEST_STATE_DIR", state)
	t.Setenv("YOUTUBE_INGEST_YTT_BIN", filepath.Join(mocks, "ytt"))
	t.Setenv("YOUTUBE_INGEST_BLURTER_BIN", filepath.Join(mocks, "blurter"))
	t.Setenv("BLURTER_LOG", filepath.Join(t.TempDir(), "blurter"))
	t.Setenv("YOUTUBE_CHANNELS_FILE", channels)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("MOCK_YT_DLP_PLAYLIST_IDS", "MEMBER00001 PUBLIC00001")
	t.Setenv("MOCK_YT_DLP_MEMBERS_ONLY", "MEMBER00001")
	t.Setenv("YOUTUBE_INGEST_NETWORK_WAIT", "0")
	t.Setenv("YOUTUBE_INGEST_ORPHAN_MIN", "0")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MIN", "0")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MAX", "0")

	var stdout, stderr bytes.Buffer
	code := runIngestPipeline([]string{"--dry-run", "--download", "https://example.test/playlist?list=TEST"}, &stdout, &stderr)
	_, ledgerErr := os.Stat(filepath.Join(root, ".download-failed"))
	_, stampErr := os.Stat(filepath.Join(state, "last-ingest"))
	if !os.IsNotExist(ledgerErr) || !os.IsNotExist(stampErr) {
		t.Fatalf("dry-run touched state: ledger=%v stamp=%v\n%s", ledgerErr, stampErr, stderr.String())
	}
	if !strings.Contains(stdout.String(), "PUBLIC00001") || strings.Contains(stdout.String(), "MEMBER00001") {
		t.Fatalf("dry-run queue stdout=%s\n%s", stdout.String(), stderr.String())
	}
	if code != 0 || !strings.Contains(stderr.String(), "dry run: would report [ok]") {
		t.Fatalf("dry-run exit %d\n%s", code, stderr.String())
	}
}

func TestDryRunChannelWalkWritesNoCursor(t *testing.T) {
	for _, count := range []int{1, 51} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			root := t.TempDir()
			state := t.TempDir()
			bin := t.TempDir()
			channelDir := filepath.Join(root, ".channels")
			marker := filepath.Join(channelDir, "drychan")
			channels := filepath.Join(root, "channels.yaml")
			mustReview(t, os.WriteFile(channels, []byte("channels:\n  - handle: '@drychan'\n"), 0o644))
			var feed strings.Builder
			for n := range count {
				fmt.Fprintf(&feed, "V%010d\tNA\n", n)
			}
			if count > 1 {
				const cursor = "CURSOR00001\n"
				mustReview(t, os.Mkdir(channelDir, 0o755))
				mustReview(t, os.WriteFile(marker, []byte(cursor), 0o644))
				mustReview(t, os.WriteFile(filepath.Join(root, ".processed"), []byte(cursor), 0o644))
				fmt.Fprint(&feed, "CURSOR00001\tNA\n")
			}
			feedFile := filepath.Join(bin, "feed")
			mustReview(t, os.WriteFile(feedFile, []byte(feed.String()), 0o644))
			writeFake(t, bin, "yt-dlp", "#!/bin/sh\nfor arg do\n  case \"$arg\" in */videos) exec cat "+shellQuote(feedFile)+";; esac\ndone\n")
			writeFake(t, bin, "yq", "#!/bin/sh\necho @drychan\n")
			writeFake(t, bin, "curl", "#!/bin/sh\nexit 0\n")
			writeFakeTimeout(t, bin)
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("YOUTUBE_INGEST_ROOT", root)
			t.Setenv("YOUTUBE_INGEST_STATE_DIR", state)
			t.Setenv("YOUTUBE_CHANNELS_FILE", channels)
			t.Setenv("YOUTUBE_INGEST_YTT_BIN", "true")
			t.Setenv("YOUTUBE_INGEST_DOWNLOAD_BATCH", "16")
			t.Setenv("YOUTUBE_INGEST_NETWORK_WAIT", "0")

			var stdout, stderr bytes.Buffer
			code := runIngestPipeline([]string{"--dry-run", "--download", "https://example.test/playlist?list=TEST"}, &stdout, &stderr)
			for _, suffix := range []string{".discovered", ".discovered.partial"} {
				if _, err := os.Stat(marker + suffix); !os.IsNotExist(err) {
					t.Fatalf("dry-run wrote %s: %v", suffix, err)
				}
			}
			if count == 1 {
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("dry-run wrote the cursor: %v", err)
				}
			} else if cursor := mustRead(marker); cursor != "CURSOR00001" {
				t.Fatalf("dry-run changed the cursor: %q", cursor)
			}
			wantCode := 0
			if count > 50 {
				wantCode = 1
			}
			if code != wantCode || !strings.HasPrefix(stdout.String(), "# download\nV0000000000\n") {
				t.Fatalf("exit = %d, queue = %q\n%s", code, &stdout, &stderr)
			}
		})
	}
}

func TestCorruptLivenessStampIsUnhealthy(t *testing.T) {
	dir := t.TempDir()
	stamp := filepath.Join(dir, "last-ingest")
	channels := filepath.Join(dir, "channels.yaml")
	if err := os.WriteFile(channels, []byte("channels: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if got := staleIngestIssue(stamp, channels, 7, now); !strings.Contains(got, "nothing ingested") {
		t.Fatalf("missing stamp: %q", got)
	}
	mustReview(t, os.Mkdir(stamp, 0o755))
	if got := staleIngestIssue(stamp, channels, 7, now); !strings.Contains(got, "cannot be read") {
		t.Fatalf("unreadable stamp: %q", got)
	}
	mustReview(t, os.Remove(stamp))
	for _, body := range []string{"not-a-timestamp\n", "\n", "-1\n"} {
		if err := os.WriteFile(stamp, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := staleIngestIssue(stamp, channels, 7, now); got == "" {
			t.Fatalf("stamp %q produced no finding", body)
		}
	}
	if err := os.WriteFile(stamp, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := staleIngestIssue(stamp, channels, 7, now); got == "" {
		t.Fatal("epoch stamp should still be stale")
	}
	fresh := now.Unix()
	if err := os.WriteFile(stamp, []byte(fmt.Sprintf("%d\n", fresh)), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := staleIngestIssue(stamp, channels, 7, now); got != "" {
		t.Fatalf("fresh stamp looked unhealthy: %s", got)
	}
}

func TestIndexTitleCannotBreakTheRowOrLink(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "TITLE000001")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	meta := `{"title":"[click](https://evil.example)\nsecond line","channel":"c\tname","upload_date":"20261120","duration":10,"webpage_url":"https://www.youtube.com/watch?v=TITLE000001"}`
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	body := "# T\n**TL;DR**: Fine.\tStill fine.\n**Caveat**: One\tpoint.\n\n## Synopsis\nBody.\n"
	if err := os.WriteFile(filepath.Join(dir, "topic.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	rows, err := collectRows(root)
	if err != nil || len(rows) != 1 {
		t.Fatal(err, len(rows))
	}
	if strings.Contains(rows[0].row, "\n") || strings.Contains(rows[0].row, "\t") {
		t.Fatalf("raw title in row: %q", rows[0].row)
	}
	if !strings.Contains(rows[0].row, `\[click\](https://evil.example)`) || !strings.Contains(rows[0].row, "](TITLE000001/topic.md)") {
		t.Fatalf("link target changed: %q", rows[0].row)
	}
	for _, text := range []string{"c name", "Fine. Still fine.", "One point."} {
		if !strings.Contains(rows[0].row, text) {
			t.Fatalf("missing %q from %q", text, rows[0].row)
		}
	}
}

func TestUnreadableVideoDirFailsIndex(t *testing.T) {
	root := t.TempDir()
	hidden := filepath.Join(root, "HIDE0000001")
	shown := filepath.Join(root, "SHOW0000001")
	for _, dir := range []string{hidden, shown} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "# T\n**TL;DR**: Fine.\n\n## Synopsis\nBody.\n"
		if err := os.WriteFile(filepath.Join(dir, "topic.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(hidden, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0o755) })
	if os.Geteuid() == 0 {
		// Root can read a mode-zero directory. Exercise the Stat failure
		// instead of letting the test pass on a readable fixture.
		mustReview(t, os.Symlink("missing.md", filepath.Join(hidden, "unreadable.md")))
	}
	assertIndexReadFailure(t, root, "HIDE0000001")
}

func TestUnreadableSynopsisFailsIndexEvenWithLaterValidSynopsis(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "VIDEO000001")
	mustReview(t, os.Mkdir(dir, 0o755))
	mustReview(t, os.WriteFile(filepath.Join(dir, "topic.md"), []byte(strings.ReplaceAll(synopsisBodyForTest("T", "Fine."), "dQw4w9WgXcQ", filepath.Base(dir))), 0o644))
	notes := filepath.Join(dir, "notes.md")
	if os.Geteuid() == 0 {
		mustReview(t, os.Symlink(dir, notes))
	} else {
		mustReview(t, os.WriteFile(notes, []byte("draft\n"), 0))
	}
	assertIndexReadFailure(t, root, "notes.md")
}

func assertIndexReadFailure(t *testing.T, root, file string) {
	t.Helper()
	t.Setenv("YOUTUBE_INGEST_ROOT", root)
	page := filepath.Join(root, "youtube-knowledge-base.md")
	const prior = "published page\n"
	mustReview(t, os.WriteFile(page, []byte(prior), 0o644))
	var stdout, stderr bytes.Buffer
	code := cmdBuildIndex(nil, &stdout, &stderr)
	content, err := os.ReadFile(page)
	mustReview(t, err)
	if code != 1 || !strings.Contains(stderr.String(), file) || string(content) != prior {
		t.Fatalf("exit %d, page preserved = %v, stderr = %q", code, string(content) == prior, stderr.String())
	}
}

func TestExtractTLDRSurvivesALongLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.md")
	var b strings.Builder
	b.WriteString("# T\n")
	b.WriteString(strings.Repeat("a", 4*1024*1024+1))
	b.WriteString("\n**TL;DR**: The real summary.\n\n## Synopsis\nBody.\n")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	got, _, err := extractTLDR(path)
	if err != nil || got != "The real summary." {
		t.Fatalf("got %q", got)
	}
}

func TestYqFailureIsADiscoveryFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		yq   string
	}{
		{name: "exit 1", yq: "#!/bin/sh\necho 'yq: channels.yaml is not valid YAML' >&2\nexit 1\n"},
		{name: "missing", yq: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := t.TempDir()
			writeFakeTimeout(t, bin)
			writeFake(t, bin, "yt-dlp", "#!/bin/sh\nprintf 'PLAY0000001\\tNA\\n'\n")
			if tc.yq != "" {
				writeFake(t, bin, "yq", tc.yq)
			}
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			channels := filepath.Join(root, "channels.yaml")
			if err := os.WriteFile(channels, []byte("channels:\n  - handle: \"@keptchan\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			log, err := os.Create(filepath.Join(root, "log"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			var stderr bytes.Buffer
			r := &ingestRun{root: root, state: root, channels: channels, timeout: "timeout", logFile: log, stderr: &stderr,
				playlist: "https://example.test/playlist?list=TEST"}
			if err := os.MkdirAll(filepath.Join(root, ".channels"), 0o755); err != nil {
				t.Fatal(err)
			}
			downloads, err := r.discover()
			if err != nil {
				t.Fatal(err)
			}
			if r.discoveryFailures == 0 || len(r.issues) == 0 {
				t.Fatalf("ignored yq: downloads=%v failures=%d\n%s", downloads, r.discoveryFailures, stderr.String())
			}
			if tc.yq != "" {
				const message = "yq: channels.yaml is not valid YAML"
				logged, err := os.ReadFile(log.Name())
				mustReview(t, err)
				if !strings.Contains(stderr.String(), message) || !strings.Contains(string(logged), message) ||
					!strings.Contains(strings.Join(r.issues, "\n"), message) {
					t.Fatalf("yq message missing from log or issue: %v\n%s", r.issues, logged)
				}
			}
		})
	}
}

func TestYqEmptyChannelListIsNotAFailure(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	writeFakeTimeout(t, bin)
	writeFake(t, bin, "yt-dlp", "#!/bin/sh\nprintf 'PLAY0000001\\tNA\\n'\n")
	writeFake(t, bin, "yq", "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	channels := filepath.Join(root, "channels.yaml")
	if err := os.WriteFile(channels, []byte("channels: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	r := &ingestRun{root: root, state: root, channels: channels, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{},
		playlist: "https://example.test/playlist?list=TEST"}
	if err := os.MkdirAll(filepath.Join(root, ".channels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.discover(); err != nil {
		t.Fatal(err)
	}
	if r.discoveryFailures != 0 || len(r.issues) != 0 {
		t.Fatalf("empty channel list looked like a yq failure: %v", r.issues)
	}
}

func mustRead(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	return strings.TrimSpace(string(b))
}

func TestReclaimUsesAgeNotAnEnvListAndKeepsAFinishedDownload(t *testing.T) {
	root := t.TempDir()
	t.Setenv("YOUTUBE_INGEST_ORPHAN_MIN", "60")
	// A hostile or huge list must not authorize deletion, and it must not
	// be required either. The directory's own age is the predicate.
	t.Setenv("YOUTUBE_INGEST_ORPHAN_IDS", "junk,FRESHID----,"+strings.Repeat("X", 200000))
	old := time.Now().Add(-2 * time.Hour)
	for _, name := range []string{"junk,FRESHID----", "OLDORPHAN--", "PROCESSED--"} {
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	fresh := filepath.Join(root, "FRESHID----")
	if err := os.Mkdir(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".processed"), []byte("PROCESSED--\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &ingestRun{root: root}
	got, err := r.sweepOrphans(map[string]bool{"PROCESSED--": true}, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "OLDORPHAN--" {
		t.Fatalf("sweep ids = %q", got)
	}

	logFile, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	freshWorker := &ingestWorker{root: root, dir: fresh, id: "FRESHID----", logFile: logFile}
	if removed, err := freshWorker.reclaimOrphan(); err != nil || removed {
		t.Fatalf("fresh directory reclaimed: removed=%v err=%v", removed, err)
	}
	processed := &ingestWorker{root: root, dir: filepath.Join(root, "PROCESSED--"), id: "PROCESSED--", logFile: logFile}
	if removed, err := processed.reclaimOrphan(); err != nil || removed {
		t.Fatalf("processed directory reclaimed: removed=%v err=%v", removed, err)
	}
	oldWorker := &ingestWorker{root: root, dir: filepath.Join(root, "OLDORPHAN--"), id: "OLDORPHAN--", logFile: logFile}
	if removed, err := oldWorker.reclaimOrphan(); err != nil || !removed {
		t.Fatalf("old orphan kept despite its age: removed=%v err=%v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(root, "OLDORPHAN--")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old orphan still present: %v", err)
	}

	if err := os.WriteFile(filepath.Join(fresh, "marker"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rc := freshWorker.failDownload("mock failure", "mock failure"); rc != 1 {
		t.Fatalf("failDownload rc = %d", rc)
	}
	if _, err := os.Stat(filepath.Join(fresh, "marker")); err != nil {
		t.Fatalf("failed fetch deleted a fresh directory: %v", err)
	}

	done := filepath.Join(root, "DONEID-----")
	if err := os.MkdirAll(filepath.Join(done, ".transcript"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(done, ".transcript", "transcript.json"), []byte(`{"video_id":"DONEID-----"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(done, "meta.json"), []byte(`{"title":"T","id":"DONEID-----"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	owner := &ingestWorker{root: root, dir: done, id: "DONEID-----", logFile: logFile, ownsDir: true}
	if rc := owner.failDownload("mock failure", "mock failure"); rc != 1 {
		t.Fatalf("failDownload rc = %d", rc)
	}
	if !downloadComplete(done) {
		t.Fatal("failed fetch deleted a download that had already finished")
	}
}

func TestDownloadLockSerializesOneVideo(t *testing.T) {
	root := t.TempDir()
	logFile, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	w := &ingestWorker{root: root, id: "LOCKID-----", dir: filepath.Join(root, "LOCKID-----"), logFile: logFile}
	unlock, err := w.lockDownload()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(root, ".download-locks", "LOCKID-----"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("second lock = %v, want EWOULDBLOCK", err)
	}
	unlock()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("lock after unlock: %v", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
}

func writeCompleteDownload(t *testing.T, dir, id string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".transcript"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".transcript", "transcript.json"), []byte(fmt.Sprintf("{\"video_id\":%q}", id)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(fmt.Sprintf("{\"title\":\"T\",\"id\":%q}", id)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSweepRechecksRejectedDownloadUnderLock(t *testing.T) {
	root := t.TempDir()
	id := "REJECTED---"
	dir := filepath.Join(root, id)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	w := &ingestWorker{root: root, id: id, dir: dir, logFile: logFile}
	unlock, err := w.lockDownload()
	if err != nil {
		t.Fatal(err)
	}
	r := &ingestRun{root: root}
	done := make(chan error, 1)
	go func() {
		_, sweepErr := r.sweepOrphans(map[string]bool{}, map[string]bool{id: true})
		done <- sweepErr
	}()
	select {
	case sweepErr := <-done:
		t.Fatalf("sweep removed a rejected download while its worker held the lock: %v", sweepErr)
	case <-time.After(200 * time.Millisecond):
	}
	writeCompleteDownload(t, dir, id)
	unlock()
	select {
	case sweepErr := <-done:
		if sweepErr != nil {
			t.Fatal(sweepErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sweep did not finish after the download lock was released")
	}
	if !downloadComplete(dir) {
		t.Fatal("sweep removed a download that finished while it waited")
	}
}

func TestSweepRemovesIncompleteRejectedDownload(t *testing.T) {
	root := t.TempDir()
	id := "REJECTED---"
	dir := filepath.Join(root, id)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r := &ingestRun{root: root}
	if _, err := r.sweepOrphans(map[string]bool{}, map[string]bool{id: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete rejected directory still present: %v", err)
	}
}

func TestReclaimDoesNotFollowADifferentCase(t *testing.T) {
	root := t.TempDir()
	stored := "AbCdEfGhIjK"
	queued := "abcdefghijk"
	dir := filepath.Join(root, stored)
	writeCompleteDownload(t, dir, stored)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	w := &ingestWorker{root: root, dir: filepath.Join(root, queued), id: queued, logFile: logFile, ownsDir: true}
	removed, err := w.reclaimOrphan()
	if err != nil || removed {
		t.Fatalf("case variant reclaimed: removed=%v err=%v", removed, err)
	}
	if rc := w.failDownload("mock failure", "mock failure"); rc != 1 {
		t.Fatalf("failDownload rc = %d", rc)
	}
	if !downloadComplete(dir) {
		t.Fatal("a different case deleted the completed download")
	}
	if _, err := os.Stat(filepath.Join(root, queued)); err == nil && queued != stored {
		info, statErr := os.Lstat(filepath.Join(root, queued))
		storedInfo, storedErr := os.Lstat(dir)
		if statErr == nil && storedErr == nil && os.SameFile(info, storedInfo) {
			if rc := w.download(); rc == 0 {
				t.Fatal("download treated another video's directory as its own")
			}
			if !downloadComplete(dir) {
				t.Fatal("download rewrote a completed video reached through a different case")
			}
			if log := mustRead(logFile.Name()); strings.Contains(log, "download start") {
				t.Fatal("download started in a directory whose spelling differs")
			}
		}
	}
}

func TestRecoverySkipsCaseCollisionBeforeBatchCap(t *testing.T) {
	root := t.TempDir()
	state := t.TempDir()
	stored := "AbCdEfGhIjK"
	queued := "abcdefghijk"
	other := "REALID-----"
	writeCompleteDownload(t, filepath.Join(root, stored), stored)
	queue := filepath.Join(state, "backfill.ids")
	if err := os.WriteFile(queue, []byte(queued+"\n"+other+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YOUTUBE_INGEST_QUEUE", queue)
	bin := t.TempDir()
	writeFakeTimeout(t, bin)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	logFile, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	var stderr bytes.Buffer
	r := &ingestRun{
		root: root, state: state, recovery: true, batch: 1,
		logFile: logFile, stderr: &stderr,
		playlist: "https://example.test/playlist?list=TEST",
	}
	foreign, err := foreignDownloadDir(root, queued)
	if err != nil {
		t.Fatal(err)
	}
	if foreign && r.downloadable(queued, map[string]bool{}, map[string]bool{}) {
		t.Fatal("case-colliding id is still a recovery candidate")
	}
	got, err := r.discover()
	if err != nil {
		t.Fatal(err)
	}
	if r.discoveryFailures != 0 {
		t.Fatalf("recovery listed the catalogue: %s", stderr.String())
	}
	want := queued
	if foreign {
		want = other
	}
	if strings.Join(got, ",") != want {
		t.Fatalf("recovery batch = %q, want %s (foreign=%v)", got, want, foreign)
	}
	r.batch = 0
	all, err := r.discover()
	if err != nil {
		t.Fatal(err)
	}
	if foreign {
		if strings.Join(all, ",") != other {
			t.Fatalf("uncapped recovery still queued the case collision: %q", all)
		}
	} else if strings.Join(all, ",") != queued+","+other {
		t.Fatalf("case-sensitive queue = %q", all)
	}
}

func TestFanoutDoesNotExportOrphanIDs(t *testing.T) {
	if old, ok := os.LookupEnv("YOUTUBE_INGEST_ORPHAN_IDS"); ok {
		t.Cleanup(func() { _ = os.Setenv("YOUTUBE_INGEST_ORPHAN_IDS", old) })
	}
	if err := os.Unsetenv("YOUTUBE_INGEST_ORPHAN_IDS"); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	bin := t.TempDir()
	seen := filepath.Join(bin, "orphan-env")
	writeFakeTimeout(t, bin)
	writeFake(t, bin, "xargs", "#!/bin/sh\nif [ -n \"${YOUTUBE_INGEST_ORPHAN_IDS+x}\" ]; then echo set; else echo unset; fi > "+shellQuote(seen)+"\ncat >/dev/null\nexit 0\n")
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	logFile, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	r := &ingestRun{
		root: root, ytt: "ytt", timeout: filepath.Join(bin, "timeout"),
		logFile: logFile, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
		recovery: true, concurrency: 1, watchdog: 30,
	}
	if rc := r.fanout(downloadStage, 1, []string{"OLDORPHAN--"}); rc != 0 {
		t.Fatalf("fanout rc = %d", rc)
	}
	if got := mustRead(seen); got != "unset" {
		t.Fatalf("YOUTUBE_INGEST_ORPHAN_IDS in fan-out environment: %q", got)
	}
}

func TestChannelRateLimitDoesNotHideLedgerFailure(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".download-failed"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeTimeout(t, bin)
	writeFake(t, bin, "yt-dlp", "#!/bin/sh\necho 'ERROR: HTTP Error 429: Too Many Requests' >&2\nprintf 'MEMONLY----\\tsubscriber_only\\n'\nexit 0\n")
	seen := filepath.Join(bin, "control-stdin")
	writeFake(t, bin, "ytt", "#!/bin/sh\ncat > "+shellQuote(seen)+"\necho 'YouTube download deferred until later'\nexit 75\n")
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	logFile, err := os.Create(filepath.Join(root, ".ingest.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	var stderr bytes.Buffer
	r := &ingestRun{
		root:    root,
		ytt:     filepath.Join(bin, "ytt"),
		timeout: filepath.Join(bin, "timeout"),
		logFile: logFile,
		stderr:  &stderr,
	}
	err = r.discoverChannel(filepath.Join(root, ".channels", "h"), "h", "https://www.youtube.com/@h/videos", map[string]bool{}, map[string]bool{})
	if err == nil || errors.Is(err, errListingRateLimit) || !strings.Contains(err.Error(), ".download-failed") {
		t.Fatalf("ledger failure hidden: %v\n%s", err, stderr.String())
	}
	if _, statErr := os.Stat(seen); statErr != nil {
		t.Fatalf("cooldown was not recorded: %v", statErr)
	}
}

func writeFake(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeFakeTimeout(t *testing.T, dir string) {
	t.Helper()
	writeFake(t, dir, "timeout", "#!/bin/sh\nshift 2\nexec \"$@\"\n")
}

func shellQuote(path string) string {
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}

// --dry-run holds channel feeds in memory; the queue it prints must follow
// the order a real run reads "<handle>.discovered" files from disk, which
// differs from plain handle order when one handle prefixes another ("ab"
// against "ab-c": '-' sorts before '.').
func TestDryRunChannelOrderMatchesDiscoveredFileOrder(t *testing.T) {
	root := t.TempDir()
	state := t.TempDir()
	bin := t.TempDir()
	channelDir := filepath.Join(root, ".channels")
	mustReview(t, os.Mkdir(channelDir, 0o755))
	channels := filepath.Join(root, "channels.yaml")
	mustReview(t, os.WriteFile(channels, []byte("channels:\n  - handle: '@ab'\n  - handle: '@ab-c'\n"), 0o644))
	mustReview(t, os.WriteFile(filepath.Join(channelDir, "ab"), []byte("CURSORAAAAA\n"), 0o644))
	mustReview(t, os.WriteFile(filepath.Join(channelDir, "ab-c"), []byte("CURSORBBBBB\n"), 0o644))
	mustReview(t, os.WriteFile(filepath.Join(root, ".processed"), []byte("CURSORAAAAA\nCURSORBBBBB\n"), 0o644))
	feedA := filepath.Join(bin, "feed-a")
	feedB := filepath.Join(bin, "feed-b")
	mustReview(t, os.WriteFile(feedA, []byte("NEWAAAAAAAA\tNA\nCURSORAAAAA\tNA\n"), 0o644))
	mustReview(t, os.WriteFile(feedB, []byte("NEWBBBBBBBB\tNA\nCURSORBBBBB\tNA\n"), 0o644))
	writeFake(t, bin, "yt-dlp", "#!/bin/sh\nfor arg do\n  case \"$arg\" in */@ab-c/videos) exec cat "+shellQuote(feedB)+";; */@ab/videos) exec cat "+shellQuote(feedA)+";; esac\ndone\n")
	writeFake(t, bin, "yq", "#!/bin/sh\necho @ab\necho @ab-c\n")
	writeFake(t, bin, "curl", "#!/bin/sh\nexit 0\n")
	writeFakeTimeout(t, bin)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("YOUTUBE_INGEST_ROOT", root)
	t.Setenv("YOUTUBE_INGEST_STATE_DIR", state)
	t.Setenv("YOUTUBE_CHANNELS_FILE", channels)
	t.Setenv("YOUTUBE_INGEST_YTT_BIN", "true")
	t.Setenv("YOUTUBE_INGEST_DOWNLOAD_BATCH", "16")
	t.Setenv("YOUTUBE_INGEST_NETWORK_WAIT", "0")

	var stdout, stderr bytes.Buffer
	code := runIngestPipeline([]string{"--dry-run", "--download", "https://example.test/playlist?list=TEST"}, &stdout, &stderr)
	if want := "# download\nNEWBBBBBBBB\nNEWAAAAAAAA\n"; code != 0 || !strings.HasPrefix(stdout.String(), want) {
		t.Fatalf("exit = %d, queue = %q, want prefix %q\n%s", code, &stdout, want, &stderr)
	}
}

// A truncated walk must never let the cursor pass ids it did not list, even
// with an analyze tick ending beside it and state left by an older binary
// (D7 in the 2026-11-22 queue/cursor analysis: the analyze job's advance
// deleted the download walk's fresh .partial marker between two syscalls).
func TestTruncatedWalkBesideAnalyzeTickKeepsCursor(t *testing.T) {
	const (
		cursor = "CURSOR00001"
		newest = "NEWEST00004"
		next   = "NEXT0000003"
		beyond = "BEYOND00001" // past the walk limit: never listed
	)
	var fillers []string
	for n := range channelWalkLimit {
		fillers = append(fillers, fmt.Sprintf("FILL%07d", n))
	}
	bin := t.TempDir()
	writeFakeTimeout(t, bin)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	for attempt := range 50 {
		root := t.TempDir()
		dir := filepath.Join(root, ".channels")
		mustReview(t, os.Mkdir(dir, 0o755))
		marker := filepath.Join(dir, "race")
		feed := filepath.Join(root, "feed")
		lines := []string{newest + "\tNA", next + "\tNA"}
		for _, id := range fillers {
			lines = append(lines, id+"\tNA")
		}
		lines = append(lines, beyond+"\tNA", cursor+"\tNA")
		mustReview(t, os.WriteFile(feed, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
		writeFake(t, bin, "yt-dlp", "#!/bin/sh\ncat "+shellQuote(feed)+"\n")
		mustReview(t, os.WriteFile(marker, []byte(cursor+"\n"), 0o644))
		mustReview(t, os.WriteFile(marker+".discovered", []byte(newest+"\n"), 0o644))
		mustReview(t, os.WriteFile(marker+".discovered.partial", nil, 0o644))
		live := append([]string{cursor, newest, next}, fillers[:channelWalkLimit-1]...)
		mustReview(t, os.WriteFile(filepath.Join(root, ".processed"), []byte(strings.Join(live, "\n")+"\n"), 0o644))
		snapshot := map[string]bool{cursor: true, newest: true}
		log, err := os.Create(filepath.Join(root, "log"))
		mustReview(t, err)
		download := &ingestRun{root: root, state: root, stage: downloadStage, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{}}
		analyze := &ingestRun{root: root, state: root, stage: analyzeStage, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{}}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := download.discoverChannel(marker, "race", "https://example.test/feed", snapshot, map[string]bool{}); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := analyze.advanceCursors(); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		mustReview(t, download.advanceCursors())
		log.Close()
		if got := mustRead(marker); got != cursor {
			t.Fatalf("attempt %d: cursor moved to %s past unlisted %s", attempt, got, beyond)
		}
	}
}

// A cursor video that leaves the feed must not turn the walk into a backfill
// of the channel's history, however long it is: the channel re-bootstraps
// from its newest upload (D2 in the 2026-11-22 queue/cursor analysis).
func TestChannelWalkVanishedCursor(t *testing.T) {
	for _, history := range []int{3, channelWalkLimit + 11, channelWalkLimit + channelScanLimit + 10} {
		t.Run(fmt.Sprint(history), func(t *testing.T) {
			root := t.TempDir()
			bin := t.TempDir()
			feed := filepath.Join(root, "feed")
			lines := []string{"NEWEST00001\tNA"}
			for n := range history {
				lines = append(lines, fmt.Sprintf("OLD%08d\tNA", n))
			}
			mustReview(t, os.WriteFile(feed, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
			writeFake(t, bin, "yt-dlp", "#!/bin/sh\ncat "+shellQuote(feed)+"\n")
			writeFakeTimeout(t, bin)
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			marker := filepath.Join(root, "gone")
			mustReview(t, os.WriteFile(marker, []byte("CURSOR00001\n"), 0o644))
			log, err := os.Create(filepath.Join(root, "log"))
			mustReview(t, err)
			defer log.Close()
			r := &ingestRun{root: root, state: root, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{}}
			mustReview(t, r.discoverChannel(marker, "gone", "https://example.test/feed", map[string]bool{"CURSOR00001": true}, map[string]bool{}))
			if walk := lastWalk(r); !slices.Equal(walk.ids, []string{"NEWEST00001"}) {
				t.Fatalf("queued %d ids %v, want only the newest", len(walk.ids), walk.ids[:min(3, len(walk.ids))])
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("vanished cursor kept: %v", err)
			}
			// Only the scan-limit case is ambiguous enough to report.
			if wantIssue := history > channelWalkLimit+channelScanLimit; (len(r.issues) > 0) != wantIssue {
				t.Fatalf("issues = %q, want issue %v", r.issues, wantIssue)
			}
			mustReview(t, appendIngestID(filepath.Join(root, ".processed"), "NEWEST00001"))
			mustReview(t, r.advanceCursors())
			if got := mustRead(marker); got != "NEWEST00001" {
				t.Fatalf("cursor = %q after the newest landed", got)
			}
			// Re-bootstrap is a transition, including the ambiguous scan-limit
			// case: the next tick must not repeat the issue or queue history.
			next := &ingestRun{root: root, state: root, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{}}
			mustReview(t, next.discoverChannel(marker, "gone", "https://example.test/feed",
				map[string]bool{"CURSOR00001": true, "NEWEST00001": true}, map[string]bool{}))
			if len(next.issues) != 0 || len(lastWalk(next).ids) != 0 || mustRead(marker) != "NEWEST00001" {
				t.Fatalf("repeated re-bootstrap: issues=%q queued=%q cursor=%q", next.issues, lastWalk(next).ids, mustRead(marker))
			}
		})
	}
}
