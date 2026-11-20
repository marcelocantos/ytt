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
	"strings"
	"syscall"
	"time"
)

const (
	ingestDeferred         = 75
	downloadBackoffInitial = 6 * time.Hour
	downloadBackoffMaximum = 24 * time.Hour
	downloadStallThreshold = 48 * time.Hour
	downloadStallKey       = "ytt-ingest-download-stall"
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
		return 1
	}
	if args[0] != "download-succeeded" && now.Before(state.Until) {
		fmt.Fprintf(stdout, "YouTube download deferred until %s after HTTP 429\n", state.Until.UTC().Format(time.RFC3339))
		return ingestDeferred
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
	if action == "download-succeeded" {
		if !state.Alerted || (report != nil && report(true)) {
			state.Alerted = false
			state.Since = time.Time{}
			// An in-flight success ends the stall but leaves an active
			// cooldown in force, so other workers do not resume early.
			if !active {
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					return state, err
				}
				return downloadBackoff{}, nil
			}
		}
	} else {
		if limited && !active {
			state.Delay = min(max(state.Delay*2, downloadBackoffInitial), downloadBackoffMaximum)
			state.Until = now.Add(state.Delay)
			if state.Since.IsZero() {
				state.Since = now
			}
		}
		if now.Before(state.Until) && state.Delay > downloadBackoffInitial &&
			!state.Since.IsZero() && now.Sub(state.Since) >= downloadStallThreshold &&
			!state.Alerted && report != nil {
			state.Alerted = report(false)
		}
	}
	if state == previous {
		return state, nil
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
	return state, nil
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
