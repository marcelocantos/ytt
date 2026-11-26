// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestDefect20261126PaceLockAdmitsASecondHolder(t *testing.T) {
	root := t.TempDir()
	stamp := filepath.Join(root, ".fetch.stamp")
	if err := syscall.Mkfifo(stamp, 0o600); err != nil {
		t.Fatal(err)
	}
	unblock := make(chan struct{})
	var openOnce sync.Once
	release := func() {
		openOnce.Do(func() {
			f, err := os.OpenFile(stamp, os.O_WRONLY, 0)
			if err == nil {
				_, _ = f.WriteString("0\n")
				_ = f.Close()
			}
			close(unblock)
		})
	}
	t.Cleanup(release)
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MIN", "0")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MAX", "0")
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	holder := &ingestWorker{root: root, id: "HOLDER00001", logFile: log}
	held := make(chan error, 1)
	go func() { held <- holder.paceDownload() }()

	lock := filepath.Join(root, ".fetch.flock")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := os.Stat(lock); err == nil && st.Mode().IsRegular() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(lock); err != nil {
		release()
		t.Fatalf("holder never took the lock: %v", err)
	}
	old := time.Now().Add(-3 * time.Minute)
	if err := os.Chtimes(lock, old, old); err != nil {
		release()
		t.Fatal(err)
	}
	first, err := os.Stat(lock)
	if err != nil {
		release()
		t.Fatal(err)
	}
	thief := &ingestWorker{root: root, id: "THIEF000001", logFile: log}
	stole := make(chan error, 1)
	go func() { stole <- thief.paceDownload() }()

	stolen := false
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st, err := os.Stat(lock)
		if err != nil || !os.SameFile(first, st) {
			stolen = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-stole:
		t.Fatalf("second worker entered before release: %v", err)
	default:
	}
	release()
	select {
	case err := <-held:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("holder did not return")
	}
	select {
	case err := <-stole:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second worker did not return")
	}
	if stolen {
		t.Fatal("second worker replaced .fetch.lock while the holder was still inside paceDownload")
	}
}

func TestPacingLockRecoversAfterProcessExit(t *testing.T) {
	if root := os.Getenv("YTT_TEST_PACING_HOLDER"); root != "" {
		lock, err := os.OpenFile(filepath.Join(root, ".fetch.flock"), os.O_CREATE|os.O_RDWR, 0o644)
		mustReview(t, err)
		defer lock.Close()
		mustReview(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_EX))
		fmt.Println("held")
		_, err = io.Copy(io.Discard, os.Stdin)
		mustReview(t, err)
		return
	}
	root := t.TempDir()
	// An abandoned directory from the old lock must not prevent new work.
	mustReview(t, os.Mkdir(filepath.Join(root, ".fetch.lock"), 0o755))
	cmd := exec.Command(os.Args[0], "-test.run=^TestPacingLockRecoversAfterProcessExit$")
	cmd.Env = append(os.Environ(), "YTT_TEST_PACING_HOLDER="+root)
	stdin, err := cmd.StdinPipe()
	mustReview(t, err)
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	mustReview(t, err)
	mustReview(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	mustReview(t, err)
	if line != "held\n" {
		t.Fatalf("holder not ready: %q", line)
	}
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MIN", "0")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MAX", "0")
	w := &ingestWorker{root: root}
	result := make(chan error, 1)
	go func() { result <- w.paceDownload() }()
	select {
	case err := <-result:
		t.Fatalf("entered live holder's lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	mustReview(t, cmd.Process.Kill())
	_ = cmd.Wait()
	select {
	case err := <-result:
		mustReview(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("lock was not released after holder exit")
	}
}

func TestPacingSleepsOutsideReservationLock(t *testing.T) {
	root := t.TempDir()
	future := time.Now().Unix() + 5
	mustReview(t, os.WriteFile(filepath.Join(root, ".fetch.stamp"), []byte(fmt.Sprintf("%d\n", future)), 0o644))
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MIN", "0")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MAX", "0")
	log, err := os.Create(filepath.Join(root, "log"))
	mustReview(t, err)
	defer log.Close()
	w := &ingestWorker{root: root, logFile: log}
	result := make(chan error, 1)
	go func() { result <- w.paceDownload() }()
	lockPath := filepath.Join(root, ".fetch.flock")
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, _ := os.ReadFile(log.Name())
		if strings.Contains(string(data), "pacing: holding") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not enter pacing sleep")
		}
		time.Sleep(10 * time.Millisecond)
	}
	lock, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	mustReview(t, err)
	defer lock.Close()
	mustReview(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	mustReview(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_UN))
	select {
	case err := <-result:
		t.Fatalf("worker did not sleep: %v", err)
	default:
	}
	select {
	case err := <-result:
		mustReview(t, err)
	case <-time.After(7 * time.Second):
		t.Fatal("pacing sleep did not finish")
	}
}
