// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"github.com/marcelocantos/claudia"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefect20261126SynopsisSourceIsNotTheRequestedVideo(t *testing.T) {
	origLoad := loadSynopsisPlanUsage
	origResolve := resolveSynopsis
	origRun := runSynopsisProvider
	t.Cleanup(func() {
		loadSynopsisPlanUsage = origLoad
		resolveSynopsis = origResolve
		runSynopsisProvider = origRun
	})
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) { return nil, nil }
	resolveSynopsis = func(context.Context, claudia.ModelPredicates) (claudia.ModelPick, error) {
		return testPick("grok", "grok-4"), nil
	}
	runSynopsisProvider = func(context.Context, string, string, string, string) (string, error) {
		return "other-video.md\n\n# Other title\n\nSource: https://www.youtube.com/watch?v=OTHERVIDEO1\n\n**TL;DR**: The other video.\n\n## Synopsis\n\nThe speaker explains the other video.\n\n## Key Takeaways\n\n- It was the other video.\n", nil
	}
	root := t.TempDir()
	const id = "REQUESTED01"
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(filepath.Join(dir, ".transcript"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".transcript", "transcript.json"), []byte(fmt.Sprintf(`{"video_id":%q,"id":%q}`, id, id)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(fmt.Sprintf(`{"video_id":%q,"id":%q}`, id, id)), 0o644); err != nil {
		t.Fatal(err)
	}
	contract := filepath.Join(root, "contract.md")
	if err := os.WriteFile(contract, []byte("contract\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
	var out, errb bytes.Buffer
	code := cmdSynopsis([]string{
		"--dir", dir, "--title", "Requested title",
		"--url", "https://www.youtube.com/watch?v=" + id, "--providers", "grok",
	}, &out, &errb)
	written, readErr := os.ReadFile(filepath.Join(dir, "other-video.md"))
	wroteForeign := code == 0 && readErr == nil && bytes.Contains(written, []byte("OTHERVIDEO1"))
	if !wroteForeign {
		body := "# Other title\n\nSource: https://www.youtube.com/watch?v=OTHERVIDEO1\n\n**TL;DR**: The other video.\n\n## Synopsis\n\nThe speaker explains the other video.\n\n## Key Takeaways\n\n- It was the other video.\n"
		if err := os.WriteFile(filepath.Join(dir, "other-video.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	w := &ingestWorker{
		root: root, dir: dir, id: id,
		url: "https://www.youtube.com/watch?v=" + id, logFile: log,
	}
	rc := w.analyze()
	processed, err := readIngestSet(filepath.Join(root, ".processed"))
	if err != nil {
		t.Fatal(err)
	}
	if wroteForeign || processed[id] {
		t.Fatalf("wroteForeign=%v analyze=%d sealed=%v stderr=%s stdout=%s", wroteForeign, rc, processed[id], errb.String(), out.String())
	}
}

func TestSynopsisIdentityAtGenerationSealAndIndex(t *testing.T) {
	const id = "REQUESTED01"
	for n, source := range []string{
		"https://www.youtube.com/watch?v=" + id,
		"https://youtu.be/" + id + "?t=10",
		"https://www.youtube.com/shorts/" + id,
		"https://www.youtube.com/embed/" + id,
		"https://www.youtube.com/watch?v=OTHERVIDEO1",
		"https://example.test/watch?v=" + id,
		"https://youtube.com.evil.test/watch?v=" + id,
		"https://www.youtube.com/watch?v=" + id + "&v=OTHERVIDEO1",
		"https://www.youtube.com/playlist?v=" + id,
	} {
		t.Run(source, func(t *testing.T) {
			root, bin := t.TempDir(), t.TempDir()
			dir := filepath.Join(root, id)
			mustReview(t, os.MkdirAll(filepath.Join(dir, ".transcript"), 0o755))
			mustReview(t, os.WriteFile(filepath.Join(dir, ".transcript", "transcript.json"), []byte(fmt.Sprintf(`{"video_id":%q,"id":%q}`, id, id)), 0o644))
			mustReview(t, os.WriteFile(filepath.Join(dir, "meta.json"), []byte(fmt.Sprintf(`{"video_id":%q,"id":%q}`, id, id)), 0o644))
			body := strings.ReplaceAll(synopsisBodyForTest("T", "Identity test."), "https://youtu.be/dQw4w9WgXcQ", source)
			origLoad, origResolve, origRun := loadSynopsisPlanUsage, resolveSynopsis, runSynopsisProvider
			t.Cleanup(func() { loadSynopsisPlanUsage, resolveSynopsis, runSynopsisProvider = origLoad, origResolve, origRun })
			loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) { return nil, nil }
			resolveSynopsis = func(context.Context, claudia.ModelPredicates) (claudia.ModelPick, error) {
				return testPick("grok", "grok-4"), nil
			}
			runSynopsisProvider = func(context.Context, string, string, string, string) (string, error) {
				return "identity-test.md\n\n" + body, nil
			}
			contract := filepath.Join(root, "contract")
			mustReview(t, os.WriteFile(contract, []byte("contract"), 0o644))
			t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
			var out, errb bytes.Buffer
			code := cmdSynopsis([]string{"--dir", dir, "--title", "T", "--url", "https://youtu.be/" + id}, &out, &errb)
			good := n < 4
			if (code == 0) != good {
				t.Fatalf("generation exit=%d: %s", code, &errb)
			}
			// Plant the reply regardless of command acceptance, exercising old files.
			mustReview(t, os.WriteFile(filepath.Join(dir, "identity-test.md"), []byte(body), 0o644))
			log, err := os.Create(filepath.Join(root, "log"))
			mustReview(t, err)
			defer log.Close()
			writeFake(t, bin, "ytt", "#!/bin/sh\nexit 99\n")
			w := &ingestWorker{root: root, dir: dir, id: id, ytt: filepath.Join(bin, "ytt"), timeout: "missing-timeout", logFile: log}
			rc := w.analyze()
			processed, err := readIngestSet(filepath.Join(root, ".processed"))
			mustReview(t, err)
			if (rc == 0) != good || processed[id] != good {
				t.Fatalf("seal exit=%d ledger=%v", rc, processed)
			}
			rows, err := collectRows(root)
			if good && (err != nil || len(rows) != 1) {
				t.Fatalf("matching synopsis not indexed: rows=%v err=%v", rows, err)
			}
			if !good && (err == nil || len(rows) != 0) {
				t.Fatalf("foreign synopsis indexed: rows=%v err=%v", rows, err)
			}
		})
	}
}
