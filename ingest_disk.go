// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func ingestStateDir() (string, error) {
	if dir := os.Getenv("YOUTUBE_INGEST_STATE_DIR"); dir != "" {
		return dir, nil
	}
	if base := os.Getenv("XDG_STATE_HOME"); base != "" {
		return filepath.Join(base, "ytt"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "ytt"), nil
}

func readIngestLines(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || len(data) == 0 {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"), nil
}

func readIngestSet(path string) (map[string]bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		return nil, err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(data), "\n")
	set := make(map[string]bool, len(lines))
	for _, line := range lines {
		if ingestVideoID.MatchString(line) {
			set[line] = true
		}
	}
	return set, nil
}

func writeIngestFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ytt-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := tmp.Chmod(0o644); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// advanceCursors moves each cursor this run walked over the contiguous
// oldest-first prefix that has landed since the walk. Only the run that
// walked a channel calls this, with its own in-memory walk.
func (r *ingestRun) advanceCursors() error {
	if len(r.feeds) == 0 {
		return nil
	}
	processed, err := readIngestSet(filepath.Join(r.root, ".processed"))
	if err != nil {
		return err
	}
	rejected, err := readIngestSet(filepath.Join(r.root, ".download-failed"))
	if err != nil {
		return err
	}
	for i := range r.feeds {
		walk := &r.feeds[i]
		prior := walk.cursor
		if err := r.moveCursor(walk, processed, rejected); err != nil {
			return err
		}
		if !walk.complete {
			r.log("channel @%s: cursor unchanged (feed walk truncated; full re-walk next run)", walk.handle)
		} else if walk.cursor == prior {
			r.log("channel @%s: cursor unchanged (no discovered ingests landed)", walk.handle)
		}
	}
	return nil
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func seedIngestStamp(stamp string, now time.Time) error {
	f, err := os.OpenFile(stamp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(f, now.Unix())
	return errors.Join(err, f.Close())
}

func staleIngestIssue(stamp, channels string, days int, now time.Time) string {
	if days <= 0 || !isRegularFile(channels) {
		return ""
	}
	data, err := os.ReadFile(stamp)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			data = []byte("0")
		} else {
			return fmt.Sprintf("liveness stamp %s cannot be read (%v); the pipeline cannot show it ingested recently", stamp, err)
		}
	}
	last, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || last < 0 {
		return fmt.Sprintf("liveness stamp %s is not a non-negative integer; the pipeline cannot show it ingested recently", stamp)
	}
	const secondsPerDay = int64(24 * time.Hour / time.Second)
	age := (now.Unix() - last) / secondsPerDay
	if age < int64(days) {
		return ""
	}
	return fmt.Sprintf("nothing ingested for %d days (threshold %d) despite tracked channels — the pipeline is reporting success while producing nothing", age, days)
}
