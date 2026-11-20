// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

const ingestTimeoutRequired = "install GNU coreutils (timeout or gtimeout) to run ingest"

func ingestEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func ingestEnvInt(key string, defaultValue int) (int, error) {
	value := ingestEnv(key, strconv.Itoa(defaultValue))
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}

func ingestTimeoutBin() (string, error) {
	if bin, err := exec.LookPath("timeout"); err == nil {
		return bin, nil
	}
	if bin, err := exec.LookPath("gtimeout"); err == nil {
		return bin, nil
	}
	return "", errors.New(ingestTimeoutRequired)
}

func ingestTimeout(bin string, secs int, args ...string) *exec.Cmd {
	return exec.Command(bin, append([]string{"--kill-after=10", strconv.Itoa(secs)}, args...)...)
}

func ingestExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exit.ExitCode()
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return 127
	}
	return 1
}
