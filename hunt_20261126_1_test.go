// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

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
	for tick := 1; tick <= 3; tick++ {
		rejected, err := readIngestSet(filepath.Join(root, ".download-failed"))
		if err != nil {
			t.Fatal(err)
		}
		if tick == 3 {
			mustReview(t, os.WriteFile(marker, []byte("STALE000001\n"), 0o644))
		}
		if tick > 1 {
			for n := 1; n <= 20; n++ {
				lines[n-1] = fmt.Sprintf("MEMBER%05d\tNA", n)
			}
			mustReview(t, os.WriteFile(feed, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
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

// The fixed window was twenty rows. A later public id must still be queued
// when those rows are rejected or non-public, including a stale cursor.
func TestBootstrapQueuesPastTwentyRejectedOrNonPublicRows(t *testing.T) {
	for _, kind := range []string{"rejected", "members"} {
		for _, stale := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stale=%v", kind, stale), func(t *testing.T) {
				root, bin := t.TempDir(), t.TempDir()
				var lines []string
				rejected := map[string]bool{}
				for n := 1; n <= 30; n++ {
					id, availability := fmt.Sprintf("PREFIX%05d", n), "NA"
					if kind == "rejected" {
						rejected[id] = true
					} else {
						availability = "subscriber_only"
					}
					lines = append(lines, id+"\t"+availability)
				}
				lines = append(lines, "PUBLIC00001\tNA")
				feed := filepath.Join(root, "feed")
				mustReview(t, os.WriteFile(feed, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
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
				marker := filepath.Join(root, "marker")
				if stale {
					mustReview(t, os.WriteFile(marker, []byte("STALE000001\n"), 0o644))
				}
				log, err := os.Create(filepath.Join(root, "log"))
				mustReview(t, err)
				defer log.Close()
				r := &ingestRun{root: root, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{}}
				mustReview(t, r.discoverChannel(marker, "past20", "https://example.test/feed", map[string]bool{}, rejected))
				if !slices.Equal(lastWalk(r).ids, []string{"PUBLIC00001"}) {
					t.Fatalf("queued %v, want [PUBLIC00001]; issues=%q", lastWalk(r).ids, r.issues)
				}
			})
		}
	}
}

func TestBootstrapScansRejectedAndJunkRowsWithinBound(t *testing.T) {
	for _, prefix := range []string{"rejected", "junk", "members"} {
		for _, stale := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stale=%v", prefix, stale), func(t *testing.T) {
				root, bin := t.TempDir(), t.TempDir()
				var feed strings.Builder
				rejected := map[string]bool{}
				for n := 0; n < channelScanLimit+1; n++ {
					id, availability := fmt.Sprintf("PREFIX%05d", n), "NA"
					if prefix == "rejected" {
						rejected[id] = true
					}
					if prefix == "junk" {
						id = "junk"
					}
					if prefix == "members" {
						availability = "subscriber_only"
					}
					fmt.Fprintf(&feed, "%s\t%s\n", id, availability)
				}
				feed.WriteString("PUBLIC00001\tNA\n")
				input := filepath.Join(root, "feed")
				mustReview(t, os.WriteFile(input, []byte(feed.String()), 0o644))
				writeFake(t, bin, "yt-dlp", "#!/bin/sh\ncat "+shellQuote(input)+"\n")
				writeFakeTimeout(t, bin)
				t.Setenv("PATH", bin+":/usr/bin:/bin")
				marker := filepath.Join(root, "marker")
				if stale {
					mustReview(t, os.WriteFile(marker, []byte("STALE000001\n"), 0o644))
				}
				log, err := os.Create(filepath.Join(root, "log"))
				mustReview(t, err)
				defer log.Close()
				r := &ingestRun{root: root, timeout: "timeout", logFile: log, stderr: &bytes.Buffer{}}
				mustReview(t, r.discoverChannel(marker, "bound", "https://example.test/feed", map[string]bool{}, rejected))
				if r.discoveryFailures != 1 || len(r.issues) != 1 || len(r.feeds) != 0 {
					t.Fatalf("bootstrap silently stopped or exceeded bound: failures=%d issues=%v feeds=%v", r.discoveryFailures, r.issues, r.feeds)
				}
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("bootstrap left a cursor: %v", err)
				}
			})
		}
	}
}
