// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain keeps the hermetic suite off a claudia daemon installed on the
// machine: with one reachable, a synopsis Task in a test would run for real
// on the daemon.
func TestMain(m *testing.M) {
	if os.Getenv("CLAUDIA_NO_BROKER") == "" {
		_ = os.Setenv("CLAUDIA_NO_BROKER", "1")
	}
	os.Exit(m.Run())
}

func TestBundledPathFromLibexec(t *testing.T) {
	prefix := t.TempDir()
	exe := filepath.Join(prefix, "bin", "ytt")
	scripts := filepath.Join(prefix, "libexec", "scripts", "playlist-ingest")
	if err := os.MkdirAll(scripts, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ingest.sh", "ingest-one.sh", "synopsis-contract.md"} {
		want := filepath.Join(scripts, name)
		if err := os.WriteFile(want, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := bundledPathFrom(exe, "scripts", "playlist-ingest", name)
		if err != nil || got != want {
			t.Fatalf("bundled %s: got %q, %v, want %q", name, got, err, want)
		}
	}
}
