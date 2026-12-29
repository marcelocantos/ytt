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
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

const ingestListingPrint = "%(id)s\t%(availability)s"
const channelWalkLimit = 50

// channelScanLimit bounds how far a walk that has already queued
// channelWalkLimit ids keeps reading to find its cursor. Meeting the cursor
// means the channel really has that many new uploads; not meeting it means
// the cursor video left the feed.
const channelScanLimit = 500

// channelFeed is one channel's walk, held in memory by the run that walked
// it. Only a run that walks a channel writes its cursor: the analyze stage
// never touches .channels/, so a download tick and a concurrent analyze tick
// share no channel state, and a download tick's cursor does not depend on
// another process finding a file it left behind.
type channelFeed struct {
	handle, marker string
	cursor         string   // the trusted cursor the walk stopped at ("" if none)
	ids            []string // unprocessed ids to fetch, newest first
	listed         []string // every public id the walk saw above the cursor, newest first
	complete       bool     // listed reaches the cursor: the walk was not truncated
}

// channelCursor returns the newest processed id below which every listed id
// is processed or rejected, or "" while the oldest listed id is still open.
// Advancing only over that prefix is what keeps unfinished work above the
// cursor.
func channelCursor(listed []string, processed, rejected map[string]bool) string {
	cursor := ""
	for i := len(listed) - 1; i >= 0; i-- {
		if id := listed[i]; processed[id] {
			cursor = id
		} else if !rejected[id] {
			break
		}
	}
	return cursor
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
	var playlist []string
	// Eligibility is the same predicate the download loop applies later.
	// Counting a rejected or junk queue row as "local" would skip the
	// playlist forever and then download nothing. A case-colliding id
	// fails the same way, and must not take the one recovery slot.
	if err := r.loadDirNames(); err != nil {
		return nil, err
	}
	probe := r.recovery && r.downloadable(r.probe, processed, rejected)
	local := false
	if !probe {
		for _, ids := range [][]string{orphans, queue} {
			for _, id := range ids {
				if r.downloadable(id, processed, rejected) {
					local = true
					break
				}
			}
			if local {
				break
			}
		}
	}
	switch {
	case probe:
		r.log("rate-limit recovery: probing %s, the video that was throttled", r.probe)
	case r.recovery && local:
		r.log("rate-limit recovery: probing a local id, skipping the YouTube catalogue")
	default:
		if r.recovery {
			r.log("rate-limit recovery: no local id; one playlist listing")
		}
		playlist, err = r.discoverPlaylist(processed, rejected)
		if stopped, err := r.listingStopped(err); stopped || err != nil {
			return nil, err
		}
		channelDir := filepath.Join(r.root, ".channels")
		if !r.recovery {
			if stopped, err := r.listingStopped(r.discoverChannels(channelDir, processed, rejected, false)); stopped || err != nil {
				return nil, err
			}
		} else if !r.hasDownloadable(playlist, processed, rejected) {
			r.log("rate-limit recovery: playlist has nothing to probe; listing channels until one video")
			if stopped, err := r.listingStopped(r.discoverChannels(channelDir, processed, rejected, true)); stopped || err != nil {
				return nil, err
			}
		}
	}
	if probe {
		return []string{r.probe}, nil
	}

	sources := [][]string{playlist, queue}
	// Keep the order earlier versions read "<handle>.discovered" files from
	// disk in: plain handle order differs when one handle prefixes another
	// ("ab-c.discovered" sorts before "ab.discovered").
	feeds := slices.Clone(r.feeds)
	sort.SliceStable(feeds, func(i, j int) bool { return feeds[i].handle+".discovered" < feeds[j].handle+".discovered" })
	for _, feed := range feeds {
		sources = append(sources, feed.ids)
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
			return
		}
		if rejected[id] || downloadComplete(filepath.Join(r.root, id)) {
			return
		}
		// Drop this before the batch cap. Otherwise the one recovery probe
		// is spent on an id the worker refuses, and the cooldown never clears.
		foreign, err := r.foreignCandidate(id)
		if err != nil {
			r.log("could not tell whether %s names another video's directory: %v", id, err)
			return
		}
		if foreign {
			r.log("skipping %s; directory spelling belongs to another video", id)
			return
		}
		downloads = append(downloads, id)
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
		if !ingestVideoID.MatchString(id) {
			continue
		}
		if !rejected[id] {
			if !orphanAgeElapsed(st.ModTime(), now, minutes) {
				continue
			}
			orphans = append(orphans, id)
			continue
		}
		if !r.dry {
			if err := removeRejectedIncomplete(r.root, id); err != nil {
				return nil, err
			}
		}
	}
	return orphans, nil
}

// orphanAgeElapsed reports whether an incomplete directory is old enough
// to retry. A non-positive threshold retries every directory.
func orphanAgeElapsed(mod, now time.Time, minutes int) bool {
	if minutes <= 0 {
		return true
	}
	return int64(now.Sub(mod)/time.Minute) >= int64(minutes)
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
	fallback := ""
	if err != nil {
		fallback = err.Error()
	}
	diag := commandDiagnostic(&stderr, fallback)
	if stop := r.stopIfRateLimited(diag); stop != nil {
		return nil, stop
	}
	if err != nil {
		r.discoveryFailures++
		r.issue(fmt.Sprintf("playlist enumeration FAILED (rc=%d); playlist skipped this run: %s",
			ingestExitCode(err), diag))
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

var errListingRateLimit = errors.New("listing rate limited")

func (r *ingestRun) listingStopped(err error) (bool, error) {
	if errors.Is(err, errListingRateLimit) {
		return true, nil
	}
	return false, err
}

func (r *ingestRun) stopIfRateLimited(diagnostic string) error {
	match := youtubeRateLimit.FindString(diagnostic)
	if match == "" {
		return nil
	}
	// Dry-run must not write the shared cooldown or send a stall notice.
	// The controller reads only the first mebibyte, so it is given the
	// match itself. Exit 0 means that match was not persisted.
	if r.dry {
		r.deferred = true
		r.log("dry run: would defer downloads after a listing rate limit (%s)", match)
		return errListingRateLimit
	}
	out, rc := r.controlInput("download-failure", strings.NewReader(match))
	if rc != ingestDeferred {
		return fmt.Errorf("could not persist download cooldown: %s", out)
	}
	r.deferred = true
	if out != "" {
		r.log("%s", out)
	}
	return errListingRateLimit
}

func (r *ingestRun) loadDirNames() error {
	if r.dirNamesRead {
		return nil
	}
	names, err := directoryNames(r.root)
	if err != nil {
		return err
	}
	r.dirNames = names
	r.dirNamesRead = true
	return nil
}

func (r *ingestRun) foreignCandidate(id string) (bool, error) {
	if err := r.loadDirNames(); err != nil {
		return false, err
	}
	return foreignName(r.root, id, r.dirNames)
}

func (r *ingestRun) downloadable(id string, processed, rejected map[string]bool) bool {
	if !ingestVideoID.MatchString(id) || processed[id] || rejected[id] || downloadComplete(filepath.Join(r.root, id)) {
		return false
	}
	foreign, err := r.foreignCandidate(id)
	if err != nil {
		r.log("could not tell whether %s names another video's directory: %v", id, err)
		return false
	}
	return !foreign
}

func (r *ingestRun) hasDownloadable(ids []string, processed, rejected map[string]bool) bool {
	for _, id := range ids {
		if r.downloadable(id, processed, rejected) {
			return true
		}
	}
	return false
}

func (r *ingestRun) discoverChannels(dir string, processed, rejected map[string]bool, stopAtFirst bool) error {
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
		before := len(r.feeds)
		if err := r.discoverChannel(filepath.Join(dir, handle), handle, feed, processed, rejected); err != nil {
			return err
		}
		if stopAtFirst && len(r.feeds) > before && r.hasDownloadable(r.feeds[before].ids, processed, rejected) {
			return nil
		}
	}
	return nil
}

func (r *ingestRun) discoverChannel(marker, handle, feed string, processed, rejected map[string]bool) error {
	if !r.dry {
		// Earlier versions kept each walk in these files until the end of
		// the tick, where either scheduled job could consume them. The walk
		// is held in memory now; drop what an older binary left.
		for _, path := range []string{marker + ".discovered", marker + ".discovered.partial"} {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	boot := !isRegularFile(marker)
	var cursor string
	if !boot {
		data, err := os.ReadFile(marker)
		if err != nil {
			return err
		}
		cursor = strings.TrimRight(string(data), "\n")
		if !processed[cursor] {
			// Walking past an untrusted cursor would queue the channel's
			// whole back catalogue.
			r.log("channel @%s: cursor %s not in .processed; treating as stale and re-bootstrapping from the newest upload", handle, cursor)
			cursor, boot = "", true
		}
	}

	var pending, listed []string
	var latest string
	channelArgs := []string{"yt-dlp", "--flat-playlist", "--lazy-playlist"}
	cmd := r.timed(fetchCallTimeout, append(channelArgs, "--print", ingestListingPrint, feed)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	// Stopping at the walk limit is a truncated feed: streamIngestFeed
	// returns 0 for an intentional stop (the cursor), so the limit has to
	// be remembered separately or the cursor advances past ids never seen.
	limited, metCursor, scanned := false, false, 0
	seen := make(map[string]bool)
	rc, err := streamIngestFeed(cmd, func(line string) (bool, error) {
		if id, _, _ := strings.Cut(line, "\t"); cursor != "" && id == cursor {
			metCursor = true
			return true, nil
		}
		if limited {
			// Past the walk limit: queue nothing more, only look for the
			// cursor so a vanished one is told apart from a busy channel.
			scanned++
			return scanned >= channelScanLimit, nil
		}
		if boot {
			// Bound all listing rows, including non-public and rejected ids.
			// The first public id ends bootstrap without a fixed prefix window.
			scanned++
			limited = scanned >= channelScanLimit
		}
		id, err := r.listingID(line, rejected)
		if err != nil || id == "" {
			return limited, err
		}
		if !ingestVideoID.MatchString(id) {
			r.log("dropping junk id from queue: %s", id)
			return limited, nil
		}
		if rejected[id] || seen[id] {
			return limited, nil
		}
		if boot {
			latest = id
			return true, nil
		}
		if !processed[id] {
			if len(pending) >= channelWalkLimit {
				limited = true
				return false, nil
			}
			pending = append(pending, id)
		}
		listed = append(listed, id)
		seen[id] = true
		return false, nil
	})
	// An intentional early stop returns 0, and a 429 can exit 0. The
	// diagnostic decides, not the status. A local failure, such as the
	// rejection ledger not being written, stays visible: a 429 must not
	// turn it into a quiet deferral.
	stop := r.stopIfRateLimited(commandDiagnostic(&stderr, ""))
	if err != nil {
		if stop != nil && !errors.Is(stop, errListingRateLimit) {
			return fmt.Errorf("channel @%s: %v; %w", handle, stop, err)
		}
		return fmt.Errorf("channel @%s: %w", handle, err)
	}
	if stop != nil {
		return stop
	}
	if rc == 0 {
		fmt.Fprint(r.stderr, stderr.String())
	}
	if cursor != "" && !metCursor && rc == 0 {
		// The feed ended, or ran on for channelScanLimit ids past a full
		// walk, without the cursor: its video was deleted, privated or
		// members-locked. Start over from the newest upload, as a first
		// walk does, instead of ingesting the channel's history.
		newest := ""
		if len(listed) > 0 {
			newest = listed[0]
		}
		if scanned >= channelScanLimit {
			r.issue(fmt.Sprintf("channel @%s: cursor %s not met within %d videos past the %d-video walk limit; re-bootstrapping from the newest upload %s — uploads between are not ingested", handle, cursor, channelScanLimit, channelWalkLimit, newest))
		} else {
			r.log("channel @%s: cursor %s is no longer in the feed; re-bootstrapping from the newest upload %s", handle, cursor, newest)
		}
		boot, latest = true, newest
		if latest == "" {
			if !r.dry {
				if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			r.log("channel @%s: no public video to re-bootstrap from", handle)
			return nil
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
			// A cursor left from before (stale or vanished) must not be
			// walked to again; the first tick that sees latest processed
			// writes the new one.
			if !r.dry {
				if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			r.feeds = append(r.feeds, channelFeed{handle: handle, marker: marker, ids: []string{latest}, listed: []string{latest}, complete: true})
			r.log("channel @%s: bootstrapping with %s (cursor deferred)", handle, latest)
		}
		return nil
	}
	truncated := rc != 0 || limited
	walk := channelFeed{handle: handle, marker: marker, cursor: cursor, ids: pending, listed: listed, complete: !truncated}
	if !truncated {
		// The walk saw every id down to the cursor, so the cursor can move
		// now over what earlier ticks finished. This is the only advance a
		// download-only tick gets: its own fetches are analyzed by the other
		// job, after this run has ended.
		if err := r.moveCursor(&walk, processed, rejected); err != nil {
			return err
		}
	}
	if len(pending) == 0 {
		if rc != 0 && !(boot && rc == 141) {
			r.discoveryFailures++
			r.issue(fmt.Sprintf("channel @%s: feed fetch FAILED (rc=%d); skipping this run: %s",
				handle, rc, commandDiagnostic(&stderr, "no diagnostic output")))
		} else if boot {
			if limited {
				r.discoveryFailures++
				r.issue(fmt.Sprintf("channel @%s: no public video within %d listing rows; bootstrap incomplete", handle, channelScanLimit))
				if !r.dry {
					if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
				}
			} else {
				r.log("channel @%s: no public video in feed", handle)
			}
		} else {
			r.log("channel @%s: nothing new", handle)
		}
		return nil
	}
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
	r.feeds = append(r.feeds, walk)
	return nil
}

// moveCursor writes the channel cursor forward to the end of the finished
// prefix of a complete walk. It never moves a truncated walk's cursor.
func (r *ingestRun) moveCursor(walk *channelFeed, processed, rejected map[string]bool) error {
	if !walk.complete {
		return nil
	}
	next := channelCursor(walk.listed, processed, rejected)
	if next == "" || next == walk.cursor {
		return nil
	}
	if r.dry {
		r.log("dry run: channel @%s: cursor would move to %s", walk.handle, next)
		return nil
	}
	if err := writeIngestFile(walk.marker, []byte(next+"\n")); err != nil {
		return err
	}
	r.log("channel @%s: cursor → %s", walk.handle, next)
	walk.cursor = next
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
