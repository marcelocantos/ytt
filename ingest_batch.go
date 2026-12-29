// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const watchdogExpired = 124

func replaceEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			out = append(out, entry)
		}
	}
	return append(out, prefix+value)
}

func (r *ingestRun) fanout(stage string, workers int, ids []string) int {
	cmd := r.timed(r.watchdog, "xargs", "-n", "1", "-P", strconv.Itoa(workers),
		r.self, "ingest-worker", "--"+stage, "--")
	if stage == downloadStage {
		if r.recovery {
			// One probe is one fetch. The default of three attempts would spend
			// the rate-limit budget the cooldown exists to protect.
			cmd.Env = replaceEnv(cmd.Env, "YOUTUBE_INGEST_FETCH_RETRIES", "1")
		}
		if listed := r.orphanList(ids); listed != "" {
			cmd.Env = replaceEnv(cmd.Env, "YOUTUBE_INGEST_ORPHAN_IDS", listed)
		}
	}
	cmd.Stdin = strings.NewReader(strings.Join(ids, "\n") + "\n")
	cmd.Stdout, cmd.Stderr = r.stdout, r.stderr
	return ingestExitCode(cmd.Run())
}

func (r *ingestRun) downloadBatch(downloads []string) (downloaded, failed, rc int) {
	if r.stage == analyzeStage || len(downloads) == 0 {
		return 0, 0, 0
	}
	r.log("downloading %d videos", len(downloads))
	rc = r.fanout(downloadStage, r.concurrency, downloads)
	cooldown, cooldownRC := r.control("download-ready")
	switch cooldownRC {
	case 0:
	case ingestDeferred:
		r.deferred, rc = true, 0
		r.log("%s", cooldown)
	default:
		r.issue("download cooldown check failed: " + cooldown)
	}
	if rc == watchdogExpired {
		r.watchdogFired(downloadStage)
	}
	rejected, err := readIngestSet(filepath.Join(r.root, ".download-failed"))
	if err != nil {
		r.issue("could not read failed download ledger: " + err.Error())
	}
	permanent := 0
	var missed []string
	for _, id := range downloads {
		switch {
		case downloadComplete(filepath.Join(r.root, id)):
			downloaded++
		case rejected[id]:
			permanent++
		default:
			missed = append(missed, id)
		}
	}
	failed = len(missed)
	r.log("downloaded %d, %d undownloadable, %d failed this tick", downloaded, permanent, failed)
	if permanent > 0 {
		r.log("recorded %d undownloadable id(s); skipped on later ticks", permanent)
	}
	switch {
	case r.deferred:
		r.log("%d downloads deferred after YouTube throttling; retry after cooldown", failed)
	case failed > 0 && rc != watchdogExpired:
		if downloaded >= failed {
			r.log("%d isolated download miss(es) this tick (%s stay pending); %d succeeded — video trouble, not pipeline unhealthy",
				failed, strings.Join(missed, " "), downloaded)
			rc = 0
		} else {
			r.issue(fmt.Sprintf("%d of %d download(s) failed this tick and stay pending", failed, len(downloads)))
		}
	case failed == 0 && rc != watchdogExpired:
		rc = 0
	}
	return downloaded, failed, rc
}

func (r *ingestRun) analyzeBatch() (analyzed, rc int) {
	if r.stage == downloadStage || r.spendLimited {
		return 0, 0
	}
	// launchd only serializes each job with itself. A manual combined or
	// analyze run can overlap it, so hold one lock per content root across
	// the pending scan, provider calls, and outcome accounting. Keep the
	// inode after closing: removing it could admit a second lock holder.
	lock, err := os.OpenFile(filepath.Join(r.root, ".analyze.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		r.issue("could not open analysis lock: " + err.Error())
		return 0, 1
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			r.deferred = true
			r.log("analysis deferred (another analyze batch is running)")
			return 0, 0
		}
		r.issue("could not lock analysis batch: " + err.Error())
		return 0, 1
	}
	pending, err := r.pendingAnalysis()
	if err != nil {
		r.issue("could not scan for pending analysis: " + err.Error())
		return 0, 1
	}
	if len(pending) == 0 {
		return 0, 0
	}
	r.log("analyzing %d videos", len(pending))
	marker := filepath.Join(r.root, ".spend-limit")
	backendMarker := filepath.Join(r.root, ".synopsis-backend-unavailable")
	for _, path := range []string{marker, backendMarker} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			r.issue("could not reset synopsis outcome marker: " + err.Error())
			return 0, 1
		}
	}
	rc = r.fanout(analyzeStage, r.analyzeWorkers, pending)
	if isRegularFile(marker) {
		r.spendLimited = true
		if err := os.Remove(marker); err != nil {
			r.issue("could not remove synopsis capacity marker: " + err.Error())
		}
	}
	backendLost := isRegularFile(backendMarker)
	if backendLost {
		if err := os.Remove(backendMarker); err != nil {
			r.issue("could not remove synopsis backend marker: " + err.Error())
		}
		r.issue("synopsis backend unavailable; batch stopped, downloads kept for retry")
	}
	if rc == watchdogExpired && !r.spendLimited && !backendLost {
		r.watchdogFired(analyzeStage)
	}
	processed, err := readIngestSet(filepath.Join(r.root, ".processed"))
	if err != nil {
		r.issue("could not read analysis ledger: " + err.Error())
	}
	for _, id := range pending {
		if processed[id] {
			analyzed++
		}
	}
	left := len(pending) - analyzed
	switch {
	case backendLost:
		r.log("analyzed %d, %d pending after synopsis backend loss", analyzed, left)
		rc = 1
	case r.spendLimited:
		r.log("analyzed %d, %d deferred (synopsis providers at capacity)", analyzed, left)
		rc = 0
	case left > 0 && rc != watchdogExpired:
		r.log("analyzed %d, %d failed", analyzed, left)
		r.issue(fmt.Sprintf("%d of %d analyze(s) failed this tick and stay on disk", left, len(pending)))
	default:
		r.log("analyzed %d", analyzed)
	}
	return analyzed, rc
}

func (r *ingestRun) watchdogFired(stage string) {
	r.log("run watchdog: %s fan-out exceeded %ds — terminated; unfinished %s retry next tick", stage,
		r.watchdog, map[string]string{downloadStage: "fetches", analyzeStage: "synopses"}[stage])
	r.issue(fmt.Sprintf("%s watchdog fired: the fan-out exceeded %ds and was terminated", stage, r.watchdog))
}
