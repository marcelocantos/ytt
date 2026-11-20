// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

const ingestListingPrint = "%(id)s\t%(availability)s"
const channelWalkLimit = 50

// dryFeed is one channel's pending ids, held in memory so --dry-run can
// build the queue without writing cursor or .discovered files.
type dryFeed struct {
	handle string
	ids    []string
}

var ingestChannelID = regexp.MustCompile(`^UC[A-Za-z0-9_-]{22}$`)

func (r *ingestRun) discover() ([]string, error) {
	processed, err := readIngestSet(filepath.Join(r.root, ".processed"))
	if err != nil {
		return nil, err
	}
	rejected, err := readIngestSet(filepath.Join(r.root, ".download-failed"))
	if err != nil {
		return nil, err
	}
	orphans, err := r.sweepOrphans(processed, rejected)
	if err != nil {
		return nil, err
	}
	if len(orphans) > 0 {
		r.log("orphan dirs from failed prior runs (queued for retry): %s", strings.Join(orphans, " "))
	}
	playlist, err := r.discoverPlaylist(processed, rejected)
	if err != nil {
		return nil, err
	}
	queuePath := ingestEnv("YOUTUBE_INGEST_QUEUE", filepath.Join(r.state, "backfill.ids"))
	var queue []string
	if isRegularFile(queuePath) {
		lines, err := readIngestLines(queuePath)
		if err != nil {
			return nil, err
		}
		for _, line := range lines {
			id, _, _ := strings.Cut(line, "#")
			id = strings.TrimSpace(id)
			if id != "" && !processed[id] {
				queue = append(queue, id)
			}
		}
		r.log("queue=%s pending=%d", queuePath, len(queue))
	}
	channelDir := filepath.Join(r.root, ".channels")
	if err := r.discoverChannels(channelDir, processed, rejected); err != nil {
		return nil, err
	}

	sources := [][]string{playlist, queue}
	if r.dry {
		// Sort as ReadDir sorts "<handle>.discovered" in a real run: plain
		// handle order differs when one handle prefixes another ("ab-c.discovered"
		// sorts before "ab.discovered").
		feeds := append([]dryFeed(nil), r.dryFeeds...)
		sort.Slice(feeds, func(i, j int) bool { return feeds[i].handle+".discovered" < feeds[j].handle+".discovered" })
		for _, feed := range feeds {
			sources = append(sources, feed.ids)
		}
	} else {
		entries, err := os.ReadDir(channelDir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if name := entry.Name(); !strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".discovered") {
				ids, err := readIngestLines(filepath.Join(channelDir, name))
				if err != nil {
					return nil, err
				}
				sources = append(sources, ids)
			}
		}
	}

	// Queue recovery first, then mix each source's newest remaining ID at
	// every rank. Dedup after interleaving, so duplicates keep the first slot.
	var downloads []string
	seen := make(map[string]bool)
	add := func(id string) {
		if strings.TrimSpace(id) == "" || seen[id] {
			return
		}
		seen[id] = true
		if !ingestVideoID.MatchString(id) {
			r.log("dropping junk id from queue: %s", id)
		} else if !rejected[id] && !downloadComplete(filepath.Join(r.root, id)) {
			downloads = append(downloads, id)
		}
	}
	for _, id := range orphans {
		add(id)
	}
	var maxRank int
	for _, source := range sources {
		maxRank = max(maxRank, len(source))
	}
	for rank := range maxRank {
		for _, source := range sources {
			if rank < len(source) {
				add(source[rank])
			}
		}
	}
	if r.batch > 0 && len(downloads) > r.batch {
		r.log("download batch cap: taking %d of %d pending fetches", r.batch, len(downloads))
		downloads = downloads[:r.batch]
	}
	return downloads, nil
}

func (r *ingestRun) sweepOrphans(processed, rejected map[string]bool) ([]string, error) {
	minutes, err := ingestEnvInt("YOUTUBE_INGEST_ORPHAN_MIN", 60)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(r.root)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var orphans []string
	for _, entry := range entries {
		id := entry.Name()
		if strings.HasPrefix(id, ".") || processed[id] {
			continue
		}
		path := filepath.Join(r.root, id)
		st, err := os.Stat(path)
		if err != nil || !st.IsDir() || downloadComplete(path) {
			continue
		}
		if !rejected[id] {
			if minutes > 0 && int64(now.Sub(st.ModTime())/time.Minute) < int64(minutes) {
				continue
			}
			orphans = append(orphans, id)
		}
		if !r.dry {
			if err := os.RemoveAll(path); err != nil {
				return nil, err
			}
		}
	}
	return orphans, nil
}

func (r *ingestRun) listingID(line string, rejected map[string]bool) (string, error) {
	id, availability, _ := strings.Cut(line, "\t")
	availability, _, _ = strings.Cut(availability, "\t")
	switch availability {
	case "subscriber_only", "unlisted_subscriber_only", "premium_only", "needs_auth", "private":
		if ingestVideoID.MatchString(id) && !rejected[id] {
			if !r.dry {
				if err := appendIngestID(filepath.Join(r.root, ".download-failed"), id); err != nil {
					return "", err
				}
			}
			rejected[id] = true
			r.log("skipping %s %s at discovery", availability, id)
		}
		return "", nil
	}
	return id, nil
}

func (r *ingestRun) discoverPlaylist(processed, rejected map[string]bool) ([]string, error) {
	cmd := r.timed(fetchCallTimeout, "yt-dlp", "--flat-playlist", "--print", ingestListingPrint, "--playlist-reverse", r.playlist)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var pending []string
	count := 0
	if err != nil {
		r.discoveryFailures++
		r.issue(fmt.Sprintf("playlist enumeration FAILED (rc=%d); playlist skipped this run: %s",
			ingestExitCode(err), commandDiagnostic(&stderr, err.Error())))
	} else {
		fmt.Fprint(r.stderr, stderr.String())
		for _, line := range strings.Split(string(out), "\n") {
			id, err := r.listingID(line, rejected)
			if err != nil {
				return nil, err
			}
			if id != "" {
				count++
				if !processed[id] {
					pending = append(pending, id)
				}
			}
		}
	}
	r.log("playlist=%d pending=%d", count, len(pending))
	return pending, nil
}

func (r *ingestRun) discoverChannels(dir string, processed, rejected map[string]bool) error {
	if !isRegularFile(r.channels) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		var orphaned []string
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, ".") && !strings.HasSuffix(name, ".discovered") && !strings.HasSuffix(name, ".partial") {
				orphaned = append(orphaned, name)
			}
		}
		if len(orphaned) == 0 {
			r.log("no channels file at %s; skipping channel ingest (copy channels.example.yaml to enable)", r.channels)
		} else {
			r.discoveryFailures++
			r.issue(fmt.Sprintf("channels config MISSING at %s, yet %d channel(s) have ingest cursors (%s) — the config was orphaned, not disabled. No channel ingest happened this run; set $YOUTUBE_CHANNELS_FILE or restore %s.",
				r.channels, len(orphaned), strings.Join(orphaned, " "), filepath.Join(r.config, "channels.yaml")))
		}
		return nil
	}
	cmd := r.command("yq", "-r", ".channels[].handle", r.channels)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		// Empty stdout is also what a missing or broken yq produces. That is
		// a failed read, not an empty channel list: playlist videos would
		// still refresh the liveness stamp and the run would look healthy.
		r.discoveryFailures++
		r.issue(fmt.Sprintf("channels file %s: yq failed (rc=%d); no channel ingest this run: %s",
			r.channels, ingestExitCode(err), commandDiagnostic(&stderr, err.Error())))
		return nil
	}
	fmt.Fprint(r.stderr, stderr.String())
	for _, line := range strings.Split(string(data), "\n") {
		handle := strings.TrimPrefix(line, "@")
		if handle == "" {
			continue
		}
		if filepath.Base(handle) != handle || handle == "." || handle == ".." {
			r.discoveryFailures++
			r.issue(fmt.Sprintf("invalid channel handle %q", handle))
			continue
		}
		path := "@" + url.PathEscape(handle)
		if ingestChannelID.MatchString(handle) {
			path = "channel/" + handle
		}
		feed := "https://www.youtube.com/" + path + "/videos"
		if err := r.discoverChannel(filepath.Join(dir, handle), handle, feed, processed, rejected); err != nil {
			return err
		}
	}
	return nil
}

func (r *ingestRun) discoverChannel(marker, handle, feed string, processed, rejected map[string]bool) error {
	discovered := marker + ".discovered"
	partial := discovered + ".partial"
	boot := !isRegularFile(marker)
	var cursor string
	if !boot {
		data, err := os.ReadFile(marker)
		if err != nil {
			return err
		}
		cursor = strings.TrimRight(string(data), "\n")
		if !processed[cursor] {
			r.log("channel @%s: cursor %s not in .processed; treating as stale and walking past", handle, cursor)
			cursor = ""
		}
	}

	var pending []string
	var latest string
	channelArgs := []string{"yt-dlp", "--flat-playlist", "--lazy-playlist"}
	if boot {
		channelArgs = []string{"yt-dlp", "--flat-playlist", "--playlist-end", "20"}
	}
	cmd := r.timed(fetchCallTimeout, append(channelArgs, "--print", ingestListingPrint, feed)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	// Stopping at the walk limit is a truncated feed: streamIngestFeed
	// returns 0 for an intentional stop (the cursor), so the limit has to
	// be remembered separately or the cursor advances past ids never stored.
	limited := false
	seen := make(map[string]bool)
	rc, err := streamIngestFeed(cmd, func(line string) (bool, error) {
		if id, _, _ := strings.Cut(line, "\t"); cursor != "" && id == cursor {
			return true, nil
		}
		id, err := r.listingID(line, rejected)
		if err != nil || id == "" {
			return false, err
		}
		if !ingestVideoID.MatchString(id) {
			r.log("dropping junk id from queue: %s", id)
			return false, nil
		}
		if rejected[id] {
			return false, nil
		}
		if boot {
			latest = id
			return true, nil
		}
		if processed[id] || seen[id] {
			return false, nil
		}
		if len(pending) >= channelWalkLimit {
			limited = true
			return true, nil
		}
		pending = append(pending, id)
		seen[id] = true
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("channel @%s: %w", handle, err)
	}
	if rc == 0 {
		fmt.Fprint(r.stderr, stderr.String())
	}
	if !r.dry && (rc == 0 && len(pending) == 0 && latest == "" || boot && processed[latest]) {
		// A fresh walk replaces the previous discovery, including when
		// the entries recorded before an interruption are now gone.
		for _, path := range []string{discovered, partial} {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if boot && latest != "" {
		if processed[latest] {
			if !r.dry {
				if err := writeIngestFile(marker, []byte(latest+"\n")); err != nil {
					return err
				}
			}
			r.log("channel @%s: bootstrapped, cursor=%s (already processed)", handle, latest)
		} else {
			if r.dry {
				r.dryFeeds = append(r.dryFeeds, dryFeed{handle: handle, ids: []string{latest}})
			} else if err := writeIngestFile(discovered, []byte(latest+"\n")); err != nil {
				return err
			}
			r.log("channel @%s: bootstrapping with %s (cursor deferred)", handle, latest)
		}
		return nil
	}
	if len(pending) == 0 {
		if rc != 0 && !(boot && rc == 141) {
			r.discoveryFailures++
			r.issue(fmt.Sprintf("channel @%s: feed fetch FAILED (rc=%d); skipping this run: %s",
				handle, rc, commandDiagnostic(&stderr, "no diagnostic output")))
		} else if boot {
			r.log("channel @%s: no public video in latest 20", handle)
		} else {
			r.log("channel @%s: nothing new", handle)
		}
		return nil
	}
	truncated := rc != 0 || limited
	if truncated {
		r.discoveryFailures++
		if limited {
			r.issue(fmt.Sprintf("channel @%s: pending=%d but feed walk stopped at %d new videos — cursor pinned; full re-walk next run", handle, len(pending), channelWalkLimit))
		} else {
			r.issue(fmt.Sprintf("channel @%s: pending=%d but feed walk TRUNCATED mid-stream (rc=%d) — cursor pinned; full re-walk next run: %s",
				handle, len(pending), rc, commandDiagnostic(&stderr, "no diagnostic output")))
		}
	} else {
		r.log("channel @%s: pending=%d (cursor advance deferred to post-fan-out)", handle, len(pending))
	}
	if r.dry {
		r.dryFeeds = append(r.dryFeeds, dryFeed{handle: handle, ids: append([]string(nil), pending...)})
		return nil
	}
	if truncated {
		// Write the marker first. A crash between the writes must never
		// let a later tick advance over discoveries from a truncated feed.
		if err := writeIngestFile(partial, nil); err != nil {
			return err
		}
	}
	if err := writeIngestFile(discovered, []byte(strings.Join(pending, "\n")+"\n")); err != nil {
		return err
	}
	if !truncated {
		if err := os.Remove(partial); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func commandDiagnostic(stderr *bytes.Buffer, fallback string) string {
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return msg
	}
	return fallback
}

func (r *ingestRun) pendingAnalysis() ([]string, error) {
	processed, err := readIngestSet(filepath.Join(r.root, ".processed"))
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(r.root)
	if err != nil {
		return nil, err
	}
	var pending []string
	for _, entry := range entries {
		id := entry.Name()
		if ingestVideoID.MatchString(id) && !processed[id] && downloadComplete(filepath.Join(r.root, id)) {
			pending = append(pending, id)
		}
	}
	return pending, nil
}

// Stop a feed as soon as its cursor or walk limit is reached. Waiting on the
// timeout process ensures even an intentionally cut-short fetch is reaped.
func streamIngestFeed(cmd *exec.Cmd, visit func(string) (bool, error)) (int, error) {
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 1, err
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return ingestExitCode(err), err
	}
	reader := bufio.NewReader(out)
	for {
		line, readErr := reader.ReadString('\n')
		if line != "" {
			stop, err := visit(strings.TrimSuffix(line, "\n"))
			if stop || err != nil {
				_ = cmd.Process.Signal(syscall.SIGTERM)
				_ = out.Close()
				_ = cmd.Wait()
				return 0, err
			}
		}
		if readErr != nil {
			rc := ingestExitCode(cmd.Wait())
			if !errors.Is(readErr, io.EOF) {
				return rc, readErr
			}
			return rc, nil
		}
	}
}
