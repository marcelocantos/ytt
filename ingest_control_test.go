// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDownloadBackoffIsSharedAndResetsOnlyAfterRecovery(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			state, err := controlDownload(dir, "download-failure", strings.NewReader("HTTP Error 429: Too Many Requests"), now, nil)
			if err != nil {
				t.Error(err)
				return
			}
			if state.Delay != downloadBackoffInitial || !state.Until.Equal(now.Add(downloadBackoffInitial)) {
				t.Errorf("concurrent state: %+v", state)
			}
		})
	}
	wg.Wait()
	state, err := controlDownload(dir, "download-succeeded", nil, now.Add(time.Minute), nil)
	if err != nil || state.Delay != downloadBackoffInitial {
		t.Fatalf("in-flight success erased cooldown: %+v, %v", state, err)
	}
	for _, delay := range []time.Duration{12 * time.Hour, 24 * time.Hour, 24 * time.Hour} {
		now = state.Until.Add(time.Second)
		state, err = controlDownload(dir, "download-failure", strings.NewReader("HTTP Error 429"), now, nil)
		if err != nil || state.Delay != delay {
			t.Fatalf("next cooldown: %+v, %v, want %s", state, err, delay)
		}
	}
	now = state.Until.Add(time.Second)
	state, err = controlDownload(dir, "download-succeeded", nil, now, nil)
	if err != nil || !state.Until.IsZero() {
		t.Fatalf("success failed to reset cooldown: %+v, %v", state, err)
	}
	state, err = controlDownload(dir, "download-failure", strings.NewReader("connection reset by peer"), now, nil)
	if err != nil || !state.Until.IsZero() {
		t.Fatalf("unrelated failure deferred: %+v, %v", state, err)
	}
}

func TestSinceLessRenewalAdoptsOldLivenessStamp(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	stamp := now.Add(-8 * 24 * time.Hour)
	if err := os.WriteFile(filepath.Join(dir, "last-ingest"), []byte(strconv.FormatInt(stamp.Unix(), 10)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(downloadBackoff{Until: now.Add(-time.Minute), Delay: downloadBackoffMaximum})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "download-backoff.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	alerted := false
	state, err := controlDownload(dir, "download-failure", strings.NewReader("HTTP Error 429"), now, func(recovered bool) bool {
		if recovered {
			t.Error("reported recovery")
		}
		alerted = true
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if !alerted {
		t.Fatal("stall was not reported")
	}
	if !state.Since.Equal(stamp) {
		t.Fatalf("since = %s, want liveness stamp %s", state.Since, stamp)
	}
	if !state.Alerted {
		t.Fatal("alert was not recorded")
	}
}

func TestInFlightSuccessDoesNotAdoptOldLiveness(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	stamp := now.Add(-8 * 24 * time.Hour)
	if err := os.WriteFile(filepath.Join(dir, "last-ingest"), []byte(strconv.FormatInt(stamp.Unix(), 10)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(downloadBackoff{
		Until: now.Add(time.Hour), Delay: downloadBackoffMaximum, Probe: "QIDPROBE---",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "download-backoff.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := controlDownload(dir, "download-succeeded", nil, now, func(recovered bool) bool {
		t.Error("reported recovery")
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if !state.Since.Equal(now) {
		t.Fatalf("since = %s, want success time %s", state.Since, now)
	}
	if state.Probe != "QIDPROBE---" {
		t.Fatalf("probe = %q", state.Probe)
	}
	later := state.Until.Add(time.Second)
	state, err = controlDownload(dir, "download-failure", strings.NewReader("HTTP Error 429"), later, func(bool) bool {
		t.Error("stall reported")
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if !state.Since.Equal(now) {
		t.Fatalf("since = %s, want success time %s", state.Since, now)
	}
	if state.Alerted {
		t.Fatal("stall alerted after a recent download")
	}
}

func TestMalformedLivenessPreservesCooldown(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	if err := os.WriteFile(filepath.Join(dir, "last-ingest"), []byte("nope\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(downloadBackoff{Until: now.Add(-time.Minute), Delay: downloadBackoffMaximum})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "download-backoff.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := controlDownload(dir, "download-failure", strings.NewReader("HTTP Error 429"), now, func(bool) bool {
		t.Error("stall reported from a malformed stamp")
		return true
	})
	if err == nil {
		t.Fatal("expected liveness error")
	}
	if !state.Until.Equal(now.Add(downloadBackoffMaximum)) {
		t.Fatalf("until = %s, cooldown was not kept", state.Until)
	}
	if !state.Since.Equal(now) {
		t.Fatalf("since = %s, want %s", state.Since, now)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "download-backoff.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got downloadBackoff
	if err := json.Unmarshal(saved, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Until.Equal(state.Until) {
		t.Fatalf("persisted until = %s, want %s", got.Until, state.Until)
	}
}

func TestControlExitReservesDeferralForAPersistedCooldown(t *testing.T) {
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	state := downloadBackoff{Until: now.Add(time.Hour), Delay: downloadBackoffMaximum}
	if rc := controlExit("download-failure", now, state, errors.New("rename failed")); rc != 1 {
		t.Fatalf("unpersisted cooldown rc = %d, want 1", rc)
	}
	if rc := controlExit("download-failure", now, state, &livenessError{err: errors.New("liveness stamp is not a positive unix time")}); rc != ingestDeferred {
		t.Fatalf("persisted cooldown with a stamp warning rc = %d, want %d", rc, ingestDeferred)
	}
	if rc := controlExit("download-failure", now, state, nil); rc != ingestDeferred {
		t.Fatalf("persisted cooldown rc = %d, want %d", rc, ingestDeferred)
	}
}

func TestRateLimitRecordsProbeID(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	t.Setenv("YOUTUBE_INGEST_PROBE_ID", "QIDPROBE---")
	state, err := controlDownload(dir, "download-failure", strings.NewReader("HTTP Error 429"), now, nil)
	if err != nil || state.Probe != "QIDPROBE---" {
		t.Fatalf("%+v, %v", state, err)
	}
	t.Setenv("YOUTUBE_INGEST_PROBE_ID", "not-an-id")
	state, err = controlDownload(dir, "download-failure", strings.NewReader("HTTP Error 429"), now, nil)
	if err != nil || state.Probe != "QIDPROBE---" {
		t.Fatalf("probe changed while cooldown active: %+v, %v", state, err)
	}
}
