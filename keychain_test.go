// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// keychainShellOuts are the security(1) subcommands the 2026-10-17 audit
// found inside claudia. ytt reads no secret. A future macOS secret goes
// through Security.framework SecItem under a darwin build tag, never
// /usr/bin/security.
var keychainShellOuts = []string{"find-generic-password", "add-generic-password"}

func TestBuiltBinaryHasNoKeychainShellOut(t *testing.T) {
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, needle := range keychainShellOuts {
			if bytes.Contains(body, []byte(needle)) {
				t.Errorf("%s contains %s", path, needle)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if t.Failed() {
		return
	}

	bin := filepath.Join(t.TempDir(), "ytt")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = root
	env := make([]string, 0, len(os.Environ())+2)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "GOWORK=") || strings.HasPrefix(e, "GOFLAGS=") {
			continue
		}
		env = append(env, e)
	}
	cmd.Env = append(env, "GOWORK=off", "GOFLAGS=-mod=readonly -p=2")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	out, err := exec.Command("strings", bin).Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range keychainShellOuts {
		if bytes.Contains(out, []byte(needle)) {
			t.Errorf("ytt binary contains %s", needle)
		}
	}
}
