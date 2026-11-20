// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	// ingestStopGrace is how long a stopped run waits for descendants to
	// exit after SIGTERM before escalating to SIGKILL.
	ingestStopGrace = time.Second
	ingestStopKill  = time.Second
)

// runSupervised starts cmd and waits for it. SIGINT and SIGTERM kill cmd and
// every descendant, including processes that have left cmd's process group.
//
// launchd stops the job by signalling ytt. GNU timeout (and gtimeout) then
// calls setpgid, so the download fan-out is no longer in ytt's group. Killing
// the group leaves timeout, xargs, and the workers reparented to pid 1.
// Descendants are collected by parent pid before any signal, and that set is
// signalled again after the root has died.
func runSupervised(cmd *exec.Cmd) error {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)

	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		return err
	case <-sigs:
		terminateDescendants(cmd.Process.Pid)
		return <-done
	}
}

// terminateDescendants signals root and every process spawned under it.
// pid 1 and this process are never signalled.
func terminateDescendants(root int) {
	if root <= 1 || root == os.Getpid() {
		return
	}
	seen := map[int]struct{}{root: {}}
	signalSeen := func(sig syscall.Signal) {
		if processAlive(root) {
			for _, pid := range descendantPIDs(root) {
				if pid > 1 && pid != os.Getpid() {
					seen[pid] = struct{}{}
				}
			}
		}
		for pid := range seen {
			_ = syscall.Kill(pid, sig)
		}
	}
	signalSeen(syscall.SIGTERM)
	deadline := time.Now().Add(ingestStopGrace)
	for time.Now().Before(deadline) && anyAlive(seen) {
		signalSeen(syscall.SIGTERM)
		time.Sleep(20 * time.Millisecond)
	}
	deadline = time.Now().Add(ingestStopKill)
	for time.Now().Before(deadline) && anyAlive(seen) {
		signalSeen(syscall.SIGKILL)
		time.Sleep(20 * time.Millisecond)
	}
}

func anyAlive(pids map[int]struct{}) bool {
	for pid := range pids {
		if processAlive(pid) {
			return true
		}
	}
	return false
}

func processAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	out, err := exec.Command("ps", "-p", fmt.Sprint(pid), "-o", "stat=").Output()
	if err != nil {
		return false
	}
	stat := strings.TrimSpace(string(out))
	return stat != "" && stat[0] != 'Z'
}

func descendantPIDs(root int) []int {
	out, err := exec.Command("ps", "-ax", "-o", "pid=,ppid=").Output()
	if err != nil {
		return nil
	}
	children := map[int][]int{}
	for _, line := range strings.Split(string(out), "\n") {
		var pid, ppid int
		if _, err := fmt.Sscan(line, &pid, &ppid); err != nil {
			continue
		}
		children[ppid] = append(children[ppid], pid)
	}
	var desc []int
	var walk func(int)
	walk = func(pid int) {
		for _, child := range children[pid] {
			walk(child)
			desc = append(desc, child)
		}
	}
	walk(root)
	return desc
}
