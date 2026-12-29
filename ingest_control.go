// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	ingestDeferred         = 75
	downloadBackoffInitial = 6 * time.Hour
	downloadBackoffMaximum = 24 * time.Hour
	downloadStallThreshold = 48 * time.Hour
	// Long enough for the download job to notice an elapsed cooldown and
	// run its one probe. Longer than this, a missing probe is a stalled
	// pipeline again.
	downloadRecoveryGrace = 30 * time.Minute
	downloadStallKey      = "ytt-ingest-download-stall"
)

func ingestRoot() (string, error) {
	if root := os.Getenv("YOUTUBE_INGEST_ROOT"); root != "" {
		return root, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locating home directory: %w", err)
	}
	return filepath.Join(home, "think", "knowledge", "youtube"), nil
}

var youtubeRateLimit = regexp.MustCompile(`(?i)(HTTP (Error )?429\b|status( code)?[=: ]+429\b|too many requests)`)

type downloadBackoff struct {
	Until   time.Time     `json:"until"`
	Delay   time.Duration `json:"delay"`
	Since   time.Time     `json:"since,omitzero"`
	Alerted bool          `json:"alerted,omitempty"`
	// Probe is the video whose fetch earned this cooldown. The resume tick
	// retries it before listing anything.
	Probe string `json:"probe,omitempty"`
}

// ingest-control owns the scripts' shared cooldown. A 429 pauses the source,
// not one video; workers and subsequent ticks consult the persisted deadline.
func cmdIngestControl(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "ytt ingest-control: expected download-ready, download-failure, or download-succeeded")
		return 2
	}
	dir, err := ingestStateDir()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	now := time.Now()
	state, err := controlDownload(dir, args[0], stdin, now, func(recovered bool) bool {
		if err := reportDownloadStall(recovered); err != nil {
			fmt.Fprintf(stderr, "ytt ingest-control: reporting download stall: %v\n", err)
			return false
		}
		return true
	})
	if err != nil {
		fmt.Fprintf(stderr, "ytt ingest-control: %v\n", err)
	}
	rc := controlExit(args[0], now, state, err)
	if rc == ingestDeferred {
		fmt.Fprintf(stdout, "YouTube download deferred until %s after HTTP 429\n", state.Until.UTC().Format(time.RFC3339))
	}
	return rc
}

// livenessError is a cooldown that was persisted, with a warning about the
// stamp used to date it. Any other error means the deadline is not on disk.
type livenessError struct{ err error }

func (e *livenessError) Error() string { return e.err.Error() }
func (e *livenessError) Unwrap() error { return e.err }

func controlExit(action string, now time.Time, state downloadBackoff, err error) int {
	if err != nil {
		var warn *livenessError
		if !errors.As(err, &warn) {
			return 1
		}
	}
	if action != "download-succeeded" && now.Before(state.Until) {
		return ingestDeferred
	}
	if err != nil {
		return 1
	}
	return 0
}

func controlDownload(dir, action string, input io.Reader, now time.Time, report func(recovered bool) bool) (downloadBackoff, error) {
	limited := false
	switch action {
	case "download-ready", "download-succeeded":
	case "download-failure":
		data, err := io.ReadAll(io.LimitReader(input, 1<<20))
		if err != nil {
			return downloadBackoff{}, err
		}
		limited = youtubeRateLimit.Match(data)
	default:
		return downloadBackoff{}, fmt.Errorf("unknown action %q", action)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return downloadBackoff{}, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "download-backoff.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return downloadBackoff{}, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return downloadBackoff{}, err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	path := filepath.Join(dir, "download-backoff.json")
	var state downloadBackoff
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &state); err != nil {
			return state, fmt.Errorf("reading cooldown: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return state, err
	}
	previous := state
	active := now.Before(state.Until)
	var livenessErr error
	if action == "download-succeeded" {
		if !state.Alerted || (report != nil && report(true)) {
			state.Alerted = false
			// An in-flight success ends the stall but leaves an active
			// cooldown in force, so other workers do not resume early.
			// Since stays at this success: clearing it would look like a
			// legacy record, and the next 429 would adopt last-ingest.
			if !active {
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					return state, err
				}
				return downloadBackoff{}, nil
			}
			state.Since = now
		}
	} else {
		if limited && !active {
			adopted := previous.Delay > 0 && previous.Since.IsZero()
			state.Delay = min(max(state.Delay*2, downloadBackoffInitial), downloadBackoffMaximum)
			state.Until = now.Add(state.Delay)
			if state.Since.IsZero() {
				state.Since = now
				// A binary that did not store Since rewrote this file on
				// every cooldown. A renewal of that record is already a
				// stall; date it from the last successful ingest.
				if adopted {
					stamp, err := readLivenessUnix(filepath.Join(dir, "last-ingest"))
					if err != nil {
						livenessErr = err
					} else if stamp > 0 {
						started := time.Unix(stamp, 0)
						if now.Sub(started) >= downloadStallThreshold {
							state.Since = started
						}
					}
				}
			}
			if id := strings.TrimSpace(os.Getenv("YOUTUBE_INGEST_PROBE_ID")); ingestVideoID.MatchString(id) {
				state.Probe = id
			}
		}
		if now.Before(state.Until) && state.Delay > downloadBackoffInitial &&
			!state.Since.IsZero() && now.Sub(state.Since) >= downloadStallThreshold &&
			!state.Alerted && report != nil {
			state.Alerted = report(false)
		}
	}
	if state == previous {
		return state, livenessErr
	}
	data, err = json.Marshal(state)
	if err != nil {
		return state, err
	}
	tmp, err := os.CreateTemp(dir, ".download-backoff-*")
	if err != nil {
		return state, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return state, err
	}
	if err := tmp.Close(); err != nil {
		return state, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return state, err
	}
	if livenessErr != nil {
		return state, &livenessError{err: livenessErr}
	}
	return state, nil
}

func readDownloadBackoff(dir string) (downloadBackoff, error) {
	data, err := os.ReadFile(filepath.Join(dir, "download-backoff.json"))
	if errors.Is(err, os.ErrNotExist) {
		return downloadBackoff{}, nil
	}
	if err != nil {
		return downloadBackoff{}, err
	}
	var state downloadBackoff
	if err := json.Unmarshal(data, &state); err != nil {
		return downloadBackoff{}, fmt.Errorf("reading cooldown: %w", err)
	}
	return state, nil
}

// resumeProbe is a cooldown that has elapsed without a successful download.
// The file stays until that success, so Delay remains set after Until.
func (s downloadBackoff) resumeProbe(now time.Time) bool {
	return s.Delay > 0 && !now.Before(s.Until)
}

// inRecoveryGrace is the short interval after Until in which the download
// job has not yet recorded the next probe. Freshness must not call that
// gap a healthy pipeline that produced nothing.
func (s downloadBackoff) inRecoveryGrace(now time.Time, grace time.Duration) bool {
	if s.Delay <= 0 || grace <= 0 || !now.After(s.Until) {
		return false
	}
	return now.Sub(s.Until) < grace
}

func readLivenessUnix(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading liveness stamp: %w", err)
	}
	text := strings.TrimSpace(string(data))
	stamp, err := strconv.ParseInt(text, 10, 64)
	if err != nil || stamp <= 0 {
		return 0, fmt.Errorf("liveness stamp is not a positive unix time")
	}
	return stamp, nil
}

func reportDownloadStall(recovered bool) error {
	bin := os.Getenv("YOUTUBE_INGEST_BLURTER_BIN")
	if bin == "" {
		bin = "blurter"
	}
	log := os.Getenv("YOUTUBE_INGEST_LOG")
	if log == "" {
		root, err := ingestRoot()
		if err != nil {
			return err
		}
		log = filepath.Join(root, ".ingest.log")
	}
	severity, subject := "problem", "ytt downloads stalled"
	body := fmt.Sprintf("Repeated YouTube HTTP 429 cooldowns have prevented a download for at least %s.", downloadStallThreshold)
	if recovered {
		severity, subject = "ok", "ytt downloads resumed"
		body = "The first download after the YouTube HTTP 429 stall succeeded."
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "send", "--app", "ytt", "--severity", severity,
		"--subject", subject, "--body", "-", "--key", downloadStallKey, "--link", log, "--quiet")
	cmd.Stdin = strings.NewReader(body + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
