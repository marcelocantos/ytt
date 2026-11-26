// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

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

func TestLedgerRepairsTailsAndIgnoresMalformedIDs(t *testing.T) {
	const first, next = "DEADEND0001", "DEADEND0002"
	for _, ledger := range []string{".processed", ".download-failed"} {
		for _, tail := range []string{"", first, first + "\n", first + "\nTORN", first + next + "\n", "TORN"} {
			t.Run(ledger+"/"+tail, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), ledger)
				mustReview(t, os.WriteFile(path, []byte(tail), 0o644))
				before, err := readIngestSet(path)
				mustReview(t, err)
				wantFirst := tail == first || strings.HasPrefix(tail, first+"\n")
				if before[first] != wantFirst || before[first+next] {
					t.Fatalf("malformed ledger accepted: %v", before)
				}
				mustReview(t, appendIngestID(path, next))
				after, err := readIngestSet(path)
				mustReview(t, err)
				wantCount := 1
				if wantFirst {
					wantCount++
				}
				if !after[next] || after[first] != wantFirst || len(after) != wantCount {
					t.Fatalf("append corrupted ledger: %q %v", mustRead(path), after)
				}
				if err := appendIngestID(path, "bad\nINJECTED001"); err == nil {
					t.Fatal("invalid ledger id accepted")
				}
			})
		}
	}
}

func TestLedgerConcurrentAppendsPreserveEveryID(t *testing.T) {
	for _, ledger := range []string{".processed", ".download-failed"} {
		t.Run(ledger, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ledger)
			mustReview(t, os.WriteFile(path, []byte("TORN"), 0o644))
			const workers, perWorker = 2, 50
			errors := make(chan error, workers)
			for worker := 0; worker < workers; worker++ {
				go func() {
					for n := 0; n < perWorker; n++ {
						if err := appendIngestID(path, fmt.Sprintf("V%010d", worker*perWorker+n)); err != nil {
							errors <- err
							return
						}
					}
					errors <- nil
				}()
			}
			for n := 0; n < workers; n++ {
				mustReview(t, <-errors)
			}
			got, err := readIngestSet(path)
			mustReview(t, err)
			if len(got) != workers*perWorker {
				t.Fatalf("lost append: count=%d", len(got))
			}
			for n := 0; n < workers*perWorker; n++ {
				if !got[fmt.Sprintf("V%010d", n)] {
					t.Fatalf("lost id %d", n)
				}
			}
		})
	}
}

func TestLedgerReaderAndAppenderWaitForWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".processed")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	mustReview(t, err)
	defer file.Close()
	mustReview(t, syscall.Flock(int(file.Fd()), syscall.LOCK_EX))
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	_, err = file.WriteString("DEADEND")
	mustReview(t, err)
	type result struct {
		ids map[string]bool
		err error
	}
	read := make(chan result, 1)
	appendResult := make(chan error, 1)
	go func() { ids, err := readIngestSet(path); read <- result{ids, err} }()
	go func() { appendResult <- appendIngestID(path, "DEADEND0002") }()
	select {
	case got := <-read:
		t.Fatalf("read uncommitted ledger: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case err := <-appendResult:
		t.Fatalf("appended inside another writer: %v", err)
	default:
	}
	_, err = file.WriteString("0001\n")
	mustReview(t, err)
	mustReview(t, syscall.Flock(int(file.Fd()), syscall.LOCK_UN))
	got := <-read
	mustReview(t, got.err)
	if !got.ids["DEADEND0001"] {
		t.Fatalf("reader lost completed writer: %v", got.ids)
	}
	mustReview(t, <-appendResult)
	ids, err := readIngestSet(path)
	mustReview(t, err)
	if !ids["DEADEND0001"] || !ids["DEADEND0002"] || len(ids) != 2 {
		t.Fatalf("serialized appends lost ids: %v", ids)
	}
}
