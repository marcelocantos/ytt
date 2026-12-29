// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	downloadStage = "download"
	analyzeStage  = "analyze"
	allStages     = "all"
)

type ingestRun struct {
	root, state, channels, config string
	logPath, playlist, stage      string
	self, ytt, timeout            string
	logFile                       *os.File
	stdout, stderr                io.Writer
	dry, spendLimited, deferred   bool
	recovery                      bool
	probe                         string
	discoveryFailures             int
	issues                        []string
	feeds                         []channelFeed
	dirNames                      map[string]bool
	dirNamesRead                  bool
	concurrency, analyzeWorkers   int
	batch, watchdog, staleDays    int
}

func runIngestPipeline(args []string, stdout, stderr io.Writer) int {
	r := &ingestRun{stage: allStages, stdout: stdout, stderr: stderr}
	for len(args) > 0 {
		var stage string
		switch args[0] {
		case "--dry-run":
			r.dry = true
		case "--download":
			stage = downloadStage
		case "--analyze":
			stage = analyzeStage
		default:
			goto parsed
		}
		if stage != "" {
			if r.stage == allStages || r.stage == stage {
				r.stage = stage
			} else {
				r.stage = allStages
			}
		}
		args = args[1:]
	}
parsed:
	r.playlist = os.Getenv("YOUTUBE_INGEST_PLAYLIST")
	if len(args) > 0 && args[0] != "" {
		r.playlist = args[0]
	}
	if r.stage != analyzeStage {
		if r.playlist == "" {
			fmt.Fprintln(stderr, "error: playlist URL required (arg or $YOUTUBE_INGEST_PLAYLIST)")
			return 2
		}
		if !strings.HasPrefix(r.playlist, "https://") && !strings.HasPrefix(r.playlist, "http://") {
			fmt.Fprintf(stderr, "error: playlist must be an http(s) URL, got: %s\n", r.playlist)
			return 2
		}
	}
	if err := r.prepare(); err != nil {
		fmt.Fprintf(stderr, "ytt: ingest: %v\n", err)
		return 1
	}
	defer r.logFile.Close()
	done, err := r.preflight()
	if err != nil {
		return r.abort(err.Error())
	}
	if done {
		return 0
	}

	var downloads []string
	if r.stage != analyzeStage {
		state, readErr := readDownloadBackoff(r.state)
		if readErr != nil {
			r.issue("download cooldown check failed: " + readErr.Error())
			return r.finish("could not read download cooldown")
		}
		if state.resumeProbe(time.Now()) {
			// The request that earned this cooldown was a catalogue walk
			// followed by a batch. Repeating that walk is what keeps the
			// 429 in force. One video is the whole budget.
			r.recovery = true
			r.probe = state.Probe
			r.concurrency = 1
			r.batch = 1
			r.log("rate-limit recovery: one download probe")
		}
		downloads, err = r.discover()
		if err != nil {
			r.issue(fmt.Sprintf("download discovery failed: %v", err))
			return r.finish("discovery failed")
		}
	} else {
		r.log("analyze-only: skipping YouTube discovery (disk scan follows)")
	}
	stamp := filepath.Join(r.state, "last-ingest")
	pending, err := r.pendingAnalysis()
	if err != nil {
		r.issue(err.Error())
		return r.finish("could not scan for pending analysis")
	}
	if r.dry {
		r.log("dry run: channels file = %s", r.channels)
		r.log("dry run: %d video(s) would be downloaded, %d pending analysis", len(downloads), len(pending))
		// A missing stamp is not "ingested just now". Seeding it here would
		// start the staleness clock and hide a pipeline that has never run.
		if _, err := os.Stat(stamp); errors.Is(err, os.ErrNotExist) {
			r.log("dry run: no liveness stamp at %s", stamp)
		} else {
			// Analyze-only dry-run never reaches a download listing, so a
			// cooldown already on disk has not set r.deferred yet.
			r.noteRecoveryGrace()
			if !r.deferred {
				r.checkStaleness(stamp)
			}
		}
		if len(downloads) > 0 {
			fmt.Fprintln(stdout, "# download\n"+strings.Join(downloads, "\n"))
		}
		if len(pending) > 0 {
			fmt.Fprintln(stdout, "# analyze\n"+strings.Join(pending, "\n"))
		}
		return r.finish(fmt.Sprintf("dry run, %d to download, %d to analyze", len(downloads), len(pending)))
	}
	if err := seedIngestStamp(stamp, time.Now()); err != nil {
		return r.abort("could not seed ingest liveness stamp: " + err.Error())
	}
	if len(downloads) == 0 && (r.stage == downloadStage || len(pending) == 0) {
		// An empty analysis queue is expected while downloads are paused.
		// Leave the stamp untouched so expiry restores the liveness check.
		if r.stage == analyzeStage && !r.deferred {
			cooldown, rc := r.control("download-ready")
			switch rc {
			case 0:
			case ingestDeferred:
				r.deferred = true
				r.log("idle analysis: %s", cooldown)
			default:
				r.issue("download cooldown check failed: " + cooldown)
			}
		}
		r.noteRecoveryGrace()
		if !r.deferred {
			r.checkStaleness(stamp)
		}
		if r.discoveryFailures > 0 {
			r.log("nothing to do — but %d discovery source(s) FAILED; results incomplete", r.discoveryFailures)
		} else {
			r.log("nothing to do")
		}
		return r.finish("nothing to do")
	}

	downloaded, failed, runRC := r.downloadBatch(downloads)
	analyzed, analyzeRC := r.analyzeBatch()
	if analyzeRC != 0 {
		runRC = analyzeRC
	}
	if err := r.advanceCursors(); err != nil {
		r.issue("could not advance channel cursors: " + err.Error())
	}
	if r.discoveryFailures > 0 {
		r.log("warning: %d discovery source(s) FAILED this run; anything they held surfaces next run", r.discoveryFailures)
	}
	r.log("done: downloaded=%d analyzed=%d download_failed=%d", downloaded, analyzed, failed)
	if analyzed > 0 {
		if err := writeIngestFile(stamp, []byte(strconv.FormatInt(time.Now().Unix(), 10)+"\n")); err != nil {
			r.issue("could not refresh ingest liveness stamp: " + err.Error())
		}
		cmd := r.command(r.ytt, "build-index")
		cmd.Stdout, cmd.Stderr = r.logFile, r.logFile
		if err := cmd.Run(); err != nil {
			r.issue(fmt.Sprintf("knowledge-base index refresh FAILED — %d new synopsis file(s) exist but the index is stale", analyzed))
		} else {
			r.log("index refreshed")
		}
	} else if r.stage != downloadStage && !r.spendLimited {
		r.noteRecoveryGrace()
		if !r.deferred {
			r.checkStaleness(stamp)
		}
	}
	if runRC != 0 && len(r.issues) == 0 {
		r.issue(fmt.Sprintf("fan-out exited non-zero (rc=%d) with no per-video failure recorded", runRC))
	}
	return r.finish(fmt.Sprintf("downloaded %d, analyzed %d", downloaded, analyzed))
}

func (r *ingestRun) prepare() error {
	var err error
	if r.root, err = ingestRoot(); err != nil {
		return err
	}
	if r.state, err = ingestStateDir(); err != nil {
		return err
	}
	if r.self, err = os.Executable(); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	r.config = filepath.Join(ingestEnv("XDG_CONFIG_HOME", filepath.Join(home, ".config")), "ytt")
	r.channels = os.Getenv("YOUTUBE_CHANNELS_FILE")
	if r.channels == "" {
		if path := filepath.Join(r.config, "channels.yaml"); isRegularFile(path) {
			r.channels = path
		} else if path, err := bundledPathFrom(r.self, "scripts", "playlist-ingest", "channels.yaml"); err == nil {
			r.channels = path
		} else {
			r.channels = filepath.Join(filepath.Dir(r.self), "scripts", "playlist-ingest", "channels.yaml")
		}
	}
	r.logPath = ingestEnv("YOUTUBE_INGEST_LOG", filepath.Join(r.root, ".ingest.log"))
	for _, dir := range []string{filepath.Join(r.root, ".channels"), r.state} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if !r.dry {
		for _, name := range []string{".processed", ".download-failed"} {
			f, err := os.OpenFile(filepath.Join(r.root, name), os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		}
	}
	r.logFile, err = os.OpenFile(r.logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	return err
}

func (r *ingestRun) env() []string {
	return append(os.Environ(), "YOUTUBE_INGEST_ROOT="+r.root, "YOUTUBE_INGEST_YTT_BIN="+r.ytt)
}

func (r *ingestRun) command(bin string, args ...string) *exec.Cmd {
	cmd := exec.Command(bin, args...)
	cmd.Env = r.env()
	return cmd
}

func (r *ingestRun) timed(secs int, args ...string) *exec.Cmd {
	cmd := ingestTimeout(r.timeout, secs, args...)
	cmd.Env = r.env()
	return cmd
}

func (r *ingestRun) preflight() (bool, error) {
	ytt := ingestEnv("YOUTUBE_INGEST_YTT_BIN", "ytt")
	var err error
	if r.ytt, err = exec.LookPath(ytt); err != nil {
		return false, fmt.Errorf("ytt executable not found: %s; aborting", ytt)
	}
	if r.stage != downloadStage {
		if os.Getenv("YOUTUBE_INGEST_REQUIRE_DAEMON") == "1" {
			broker := ingestEnv("CLAUDIA_BIN", "claudia")
			if err := r.command(broker, "broker", "status").Run(); err != nil {
				return false, fmt.Errorf("claudia broker is not listening (%s broker status); analyze will not spawn providers beside the host broker", broker)
			}
		}
		for _, sub := range []string{"build-index", "synopsis"} {
			found := false
			for range 2 {
				help, _ := r.command(r.ytt, "--help").CombinedOutput()
				if strings.Contains(string(help), sub) {
					found = true
					break
				}
				time.Sleep(time.Second)
			}
			if !found {
				return false, fmt.Errorf("ytt at %s does not implement %s (the ingest scripts require it); aborting", r.ytt, sub)
			}
		}
	}
	if r.timeout, err = ingestTimeoutBin(); err != nil {
		return false, err
	}
	if r.stage != analyzeStage && !r.dry {
		cooldown, rc := r.control("download-ready")
		switch rc {
		case 0:
		case ingestDeferred:
			r.log("%s", cooldown)
			if r.stage == downloadStage {
				return true, nil
			}
			r.deferred, r.stage = true, analyzeStage
		default:
			return false, fmt.Errorf("download cooldown check failed: %s", cooldown)
		}
	}
	if r.stage != downloadStage && !r.dry {
		out, err := r.command(r.ytt, "synopsis", "--check").CombinedOutput()
		admission := strings.TrimRight(string(out), "\n")
		switch ingestExitCode(err) {
		case 0:
		case workerStopQueue:
			r.log("analysis deferred (synopsis providers at capacity): %s", admission)
			if r.stage == analyzeStage {
				return true, nil
			}
			r.spendLimited = true
		default:
			return false, fmt.Errorf("synopsis preflight failed; backlog not dispatched: %s", admission)
		}
	}
	for _, setting := range []struct {
		key      string
		value    *int
		fallback int
	}{
		{"YOUTUBE_INGEST_CONCURRENCY", &r.concurrency, 4},
		{"YOUTUBE_INGEST_DOWNLOAD_BATCH", &r.batch, 16},
		{"YOUTUBE_INGEST_RUN_TIMEOUT", &r.watchdog, 21600},
		{"YOUTUBE_INGEST_STALE_DAYS", &r.staleDays, 7},
	} {
		if *setting.value, err = ingestEnvInt(setting.key, setting.fallback); err != nil {
			return false, err
		}
	}
	if r.analyzeWorkers, err = ingestEnvInt("YOUTUBE_INGEST_ANALYZE_CONCURRENCY", r.concurrency); err != nil {
		return false, err
	}
	r.log("playlist=%s root=%s concurrency=%d", r.playlist, r.root, r.concurrency)
	return false, r.waitForNetwork()
}

func (r *ingestRun) waitForNetwork() error {
	wait, err := ingestEnvInt("YOUTUBE_INGEST_NETWORK_WAIT", 14400)
	if err != nil {
		return err
	}
	poll, err := ingestEnvInt("YOUTUBE_INGEST_NETWORK_POLL", 60)
	if err != nil {
		return err
	}
	poll = max(1, poll)
	if _, err := exec.LookPath("curl"); err != nil {
		return fmt.Errorf("curl not found on PATH — cannot probe network reachability; aborting")
	}
	for waited := 0; ; waited += poll {
		if err := r.command("curl", "-fsI", "--max-time", "10", "-o", "/dev/null", "https://www.youtube.com/robots.txt").Run(); err == nil {
			if waited > 0 {
				r.log("network up after %ds; proceeding", waited)
			}
			return nil
		}
		if waited >= wait {
			return fmt.Errorf("network still unreachable after %ds of waiting; giving up (next scheduled run retries)", waited)
		}
		if waited == 0 {
			r.log("network unreachable; waiting up to %ds for connectivity", wait)
		}
		time.Sleep(time.Duration(poll) * time.Second)
	}
}

func (r *ingestRun) control(action string) (string, int) {
	return r.controlInput(action, nil)
}

func (r *ingestRun) controlInput(action string, input io.Reader) (string, int) {
	cmd := r.command(r.ytt, "ingest-control", action)
	cmd.Stdin = input
	out, err := cmd.CombinedOutput()
	return strings.TrimRight(string(out), "\n"), ingestExitCode(err)
}

// noteRecoveryGrace keeps freshness quiet while a cooldown is still in
// force and for the short interval after it elapses. A batch that analyzes
// nothing is not idle, so this is not only the idle path's check.
func (r *ingestRun) noteRecoveryGrace() {
	if r.deferred {
		return
	}
	state, err := readDownloadBackoff(r.state)
	if err != nil {
		r.issue("download cooldown check failed: " + err.Error())
		return
	}
	now := time.Now()
	switch {
	case now.Before(state.Until):
		r.deferred = true
		r.log("idle analysis: YouTube download deferred until %s", state.Until.UTC().Format(time.RFC3339))
	case state.inRecoveryGrace(now, downloadRecoveryGrace):
		r.deferred = true
		r.log("idle analysis: YouTube cooldown elapsed %s ago; freshness waits for the recovery probe",
			now.Sub(state.Until).Truncate(time.Second))
	}
}

func (r *ingestRun) log(format string, args ...any) {
	line := fmt.Sprintf("[%s] %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
	fmt.Fprint(r.stderr, line)
	fmt.Fprint(r.logFile, line)
}

func (r *ingestRun) issue(issue string) {
	r.issues = append(r.issues, issue)
	r.log("UNHEALTHY: %s", issue)
}

func (r *ingestRun) checkStaleness(stamp string) {
	if issue := staleIngestIssue(stamp, r.channels, r.staleDays, time.Now()); issue != "" {
		r.issue(issue)
	}
}

func (r *ingestRun) notify(severity, subject string, body []string) {
	if r.dry {
		r.log("dry run: would report [%s] %s", severity, subject)
		return
	}
	bin := ingestEnv("YOUTUBE_INGEST_BLURTER_BIN", "blurter")
	if _, err := exec.LookPath(bin); err != nil {
		r.log("blurter not found on PATH (%s); alert not reported", bin)
		return
	}
	cmd := r.command(bin, "send", "--app", "ytt", "--severity", severity, "--subject", subject,
		"--body", "-", "--key", "ytt-ingest-"+r.stage+"-problem", "--link", r.logPath, "--quiet")
	cmd.Stdin = strings.NewReader(strings.Join(body, "\n") + "\n")
	cmd.Stdout, cmd.Stderr = r.logFile, r.logFile
	if err := cmd.Run(); err != nil {
		r.log("reporting to blurter failed (see %s); continuing", r.logPath)
	}
}

func (r *ingestRun) abort(issue string) int {
	r.issue(issue)
	r.notify("problem", "ytt ingest aborted before discovery", r.issues)
	return 1
}

func (r *ingestRun) finish(summary string) int {
	if len(r.issues) > 0 {
		r.notify("problem", fmt.Sprintf("ytt ingest unhealthy (%d issue(s)): %s", len(r.issues), summary), r.issues)
		return 1
	}
	if !r.spendLimited && !r.deferred {
		r.notify("ok", "ytt ingest healthy: "+summary, []string{summary})
	}
	return 0
}
