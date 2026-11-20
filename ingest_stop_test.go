// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestStoppingScheduledIngestTerminatesWorkers starts a process tree shaped
// like a scheduled ingest tick: an ingest root, a timeout process that has
// called setpgid, xargs, two workers, and each worker's provider and pacing
// sleep. Stopping the supervisor must leave none of them alive, and the next
// tick must not overlap them.
func TestStoppingScheduledIngestTerminatesWorkers(t *testing.T) {
	switch os.Getenv("YTT_TEST_PROC") {
	case "supervisor":
		os.Exit(supervisorRole())
	case "ingest":
		os.Exit(ingestRole())
	case "timeout":
		os.Exit(timeoutRole())
	case "xargs":
		os.Exit(xargsRole())
	case "worker":
		os.Exit(workerRole())
	case "provider", "pacing":
		os.Exit(sleepRole(os.Getenv("YTT_TEST_PROC")))
	case "":
	default:
		fmt.Fprintf(os.Stderr, "unknown YTT_TEST_PROC %q\n", os.Getenv("YTT_TEST_PROC"))
		os.Exit(2)
	}

	dir := t.TempDir()
	var recorded []liveProc
	t.Cleanup(func() {
		for _, p := range recorded {
			if sameProcess(p) {
				_ = syscall.Kill(p.pid, syscall.SIGKILL)
			}
		}
	})

	sup1 := startSupervisor(t, filepath.Join(dir, "run1"))
	tree1 := waitTree(t, filepath.Join(dir, "run1"))
	recorded = append(recorded, tree1...)
	assertTimeoutLeftGroup(t, tree1)
	stopSupervisor(t, sup1)
	assertDead(t, tree1)

	sup2 := startSupervisor(t, filepath.Join(dir, "run2"))
	tree2 := waitTree(t, filepath.Join(dir, "run2"))
	recorded = append(recorded, tree2...)
	for _, old := range tree1 {
		if sameProcess(old) {
			t.Fatalf("stopped run still has %s pid %d during the next tick", old.role, old.pid)
		}
		for _, neu := range tree2 {
			if old.pid == neu.pid && old.lstart == neu.lstart {
				t.Fatalf("pid %d (%s) from the stopped run is in the next tick", old.pid, old.role)
			}
		}
	}
	stopSupervisor(t, sup2)
	assertDead(t, tree2)
	t.Logf("no surviving PIDs after either stop (%d and %d processes, including SIGTERM-ignoring providers)", len(tree1), len(tree2))
}

type liveProc struct {
	role   string
	pid    int
	lstart string
}

type supervisedProc struct {
	cmd  *exec.Cmd
	once sync.Once
	err  error
}

func (s *supervisedProc) wait() error {
	s.once.Do(func() { s.err = s.cmd.Wait() })
	return s.err
}

func startSupervisor(t *testing.T, pidfile string) *supervisedProc {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStoppingScheduledIngestTerminatesWorkers$")
	cmd.Env = roleEnv("supervisor", pidfile)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sup := &supervisedProc{cmd: cmd}
	t.Cleanup(func() {
		if cmd.ProcessState != nil || cmd.Process == nil {
			return
		}
		terminateDescendants(cmd.Process.Pid)
		_ = sup.wait()
	})
	return sup
}

func stopSupervisor(t *testing.T, sup *supervisedProc) {
	t.Helper()
	if err := syscall.Kill(sup.cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = sup.wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("supervisor still running after SIGTERM")
	}
}

func waitTree(t *testing.T, pidfile string) []liveProc {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var last []liveProc
	for time.Now().Before(deadline) {
		procs, err := readPIDFile(pidfile)
		if err == nil && treeComplete(procs) && allAlive(procs) {
			return procs
		}
		last = procs
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process tree did not come up, last snapshot: %+v", last)
	return nil
}

func treeComplete(procs []liveProc) bool {
	want := map[string]int{"ingest": 1, "timeout": 1, "xargs": 1, "worker": 2, "provider": 2, "pacing": 2}
	got := map[string]int{}
	for _, p := range procs {
		got[p.role]++
	}
	for role, n := range want {
		if got[role] != n {
			return false
		}
	}
	return true
}

func allAlive(procs []liveProc) bool {
	for _, p := range procs {
		if !sameProcess(p) {
			return false
		}
	}
	return true
}

func assertDead(t *testing.T, procs []liveProc) {
	t.Helper()
	var left []string
	for _, p := range procs {
		if sameProcess(p) {
			left = append(left, fmt.Sprintf("%s:%d", p.role, p.pid))
		}
	}
	if len(left) > 0 {
		t.Fatalf("processes still alive after stop: %s", strings.Join(left, " "))
	}
}

func sameProcess(p liveProc) bool {
	out, err := exec.Command("ps", "-p", strconv.Itoa(p.pid), "-o", "lstart=").Output()
	if err != nil {
		return false
	}
	if strings.TrimSpace(string(out)) != p.lstart {
		return false
	}
	stat, err := exec.Command("ps", "-p", strconv.Itoa(p.pid), "-o", "stat=").Output()
	if err != nil {
		return false
	}
	s := strings.TrimSpace(string(stat))
	return s != "" && s[0] != 'Z'
}

func assertTimeoutLeftGroup(t *testing.T, procs []liveProc) {
	t.Helper()
	var ingest, timeout int
	for _, p := range procs {
		switch p.role {
		case "ingest":
			ingest = p.pid
		case "timeout":
			timeout = p.pid
		}
	}
	ig, err1 := syscall.Getpgid(ingest)
	tg, err2 := syscall.Getpgid(timeout)
	if err1 != nil || err2 != nil {
		t.Fatalf("pgid: ingest %v timeout %v", err1, err2)
	}
	if ig == tg {
		t.Fatalf("timeout pgid %d equals ingest pgid; the fixture did not leave the group", ig)
	}
}

func readPIDFile(path string) ([]liveProc, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var procs []liveProc
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		role, rest, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		pidText, lstart, ok := strings.Cut(rest, " ")
		if !ok {
			continue
		}
		pid, err := strconv.Atoi(pidText)
		if err != nil {
			continue
		}
		procs = append(procs, liveProc{role: role, pid: pid, lstart: lstart})
	}
	return procs, nil
}

func roleEnv(role, pidfile string) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "YTT_TEST_PROC=") || strings.HasPrefix(e, "YTT_TEST_PIDFILE=") {
			continue
		}
		env = append(env, e)
	}
	if pidfile == "" {
		pidfile = os.Getenv("YTT_TEST_PIDFILE")
	}
	return append(env, "YTT_TEST_PROC="+role, "YTT_TEST_PIDFILE="+pidfile)
}

func roleCmd(role string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestStoppingScheduledIngestTerminatesWorkers$")
	cmd.Env = roleEnv(role, "")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd
}

func recordRole(role string) error {
	path := os.Getenv("YTT_TEST_PIDFILE")
	if path == "" {
		return fmt.Errorf("YTT_TEST_PIDFILE is empty")
	}
	pid := os.Getpid()
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "lstart=").Output()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_, err = fmt.Fprintf(f, "%s %d %s\n", role, pid, strings.TrimSpace(string(out)))
	return err
}

func supervisorRole() int {
	cmd := roleCmd("ingest")
	err := runSupervised(cmd)
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if st, ok := ee.Sys().(syscall.WaitStatus); ok {
			if st.Signaled() {
				return 128 + int(st.Signal())
			}
			return st.ExitStatus()
		}
	}
	fmt.Fprintf(os.Stderr, "supervisor: %v\n", err)
	return 1
}

func ingestRole() int {
	if err := recordRole("ingest"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cmd := roleCmd("timeout")
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_ = cmd.Wait()
	return 0
}

func timeoutRole() int {
	if err := syscall.Setpgid(0, 0); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := recordRole("timeout"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cmd := roleCmd("xargs")
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_ = cmd.Wait()
	return 0
}

func xargsRole() int {
	if err := recordRole("xargs"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var cmds []*exec.Cmd
	for i := 0; i < 2; i++ {
		cmd := roleCmd("worker")
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		cmds = append(cmds, cmd)
	}
	for _, cmd := range cmds {
		_ = cmd.Wait()
	}
	return 0
}

func workerRole() int {
	if err := recordRole("worker"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	provider := roleCmd("provider")
	pacing := roleCmd("pacing")
	if err := provider.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := pacing.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_ = provider.Wait()
	_ = pacing.Wait()
	return 0
}

func sleepRole(role string) int {
	if role == "provider" {
		// Install before publishing the PID. A passing test must exercise
		// escalation even if shutdown starts immediately after readiness.
		signal.Ignore(syscall.SIGTERM)
	}
	if err := recordRole(role); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	time.Sleep(time.Hour)
	return 0
}
