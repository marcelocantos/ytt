// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFetchJSON3FixtureHumanAndASR runs the shipped Fetch path over one canned
// json3 document. A human track and an ASR track differ only in the yt-dlp
// metadata the fake binary prints. The cue text is assembled from segs, so
// dropping that field yields ErrNoTranscript or the wrong string.
func TestFetchJSON3FixtureHumanAndASR(t *testing.T) {
	fixture := filepath.Join("testdata", "json3", "captions.json3")
	if _, err := os.Stat(fixture); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	human, err := Fetch(ctx, &FetchArgs{
		VideoID:  "vidjson3",
		Langs:    []string{"en"},
		YtDlpBin: writeFakeYtDlp(t, fixture, humanJSON3Meta),
	})
	if err != nil {
		t.Fatal(err)
	}
	assertJSON3Cues(t, human)
	if human.IsGenerated {
		t.Fatal("human track marked generated")
	}
	if human.Language != "English" {
		t.Fatalf("language = %q", human.Language)
	}

	asr, err := Fetch(ctx, &FetchArgs{
		VideoID:  "vidjson3",
		Langs:    []string{"en"},
		YtDlpBin: writeFakeYtDlp(t, fixture, asrJSON3Meta),
	})
	if err != nil {
		t.Fatal(err)
	}
	assertJSON3Cues(t, asr)
	if !asr.IsGenerated {
		t.Fatal("ASR track not marked generated")
	}
	if asr.Language != "English (auto-generated)" {
		t.Fatalf("language = %q", asr.Language)
	}
}

func TestFetchJSON3KeepsCuesAroundAFractionalTimestamp(t *testing.T) {
	dir := t.TempDir()
	fixture := filepath.Join(dir, "captions.json3")
	doc := `{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"kept"}]},{"tStartMs":1500.5,"dDurationMs":1000,"segs":[{"utf8":"fraction"}]}]}`
	if err := os.WriteFile(fixture, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Fetch(context.Background(), &FetchArgs{
		VideoID:  "vidjson3flt",
		Langs:    []string{"en"},
		YtDlpBin: writeFakeYtDlp(t, fixture, humanJSON3Meta),
	})
	if err != nil || len(got.Snippets) == 0 || got.Snippets[0].Text != "kept" {
		t.Fatalf("dropped the integer cue: %v %+v", err, got)
	}
	if len(got.Snippets) != 2 || got.Snippets[1].Text != "fraction" {
		t.Fatalf("fractional cue = %+v", got.Snippets)
	}

	bad := `{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"kept"}]},{"tStartMs":"nope","dDurationMs":1000,"segs":[{"utf8":"dropped"}]}]}`
	if err := os.WriteFile(fixture, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = Fetch(context.Background(), &FetchArgs{
		VideoID:  "vidjson3flt",
		Langs:    []string{"en"},
		YtDlpBin: writeFakeYtDlp(t, fixture, humanJSON3Meta),
	})
	if err != nil || len(got.Snippets) != 1 || got.Snippets[0].Text != "kept" {
		t.Fatalf("bad event dropped the rest: %v %+v", err, got)
	}
}

func assertJSON3Cues(t *testing.T, got *Transcript) {
	t.Helper()
	if got.VideoID != "vidjson3" || got.LanguageCode != "en" {
		t.Fatalf("identity = %+v", got)
	}
	want := []Snippet{
		{Text: "Hello from segs", Start: 1.5, Duration: 2.5},
		{Text: "Overlapping cue", Start: 2.75, Duration: 0},
		{Text: "Next cue &amp;", Start: 4, Duration: 1},
	}
	if len(got.Snippets) != len(want) {
		t.Fatalf("snippets = %+v", got.Snippets)
	}
	for i := range want {
		if got.Snippets[i] != want[i] {
			t.Fatalf("snippet %d = %+v, want %+v", i, got.Snippets[i], want[i])
		}
	}
	for _, s := range got.Snippets {
		if s.Text == "skipped, no tStartMs" {
			t.Fatal("event without tStartMs was kept")
		}
	}
}

const humanJSON3Meta = `{"id":"vidjson3","subtitles":{"en":[{"ext":"json3","name":"English"}]},"automatic_captions":{"en":[{"ext":"json3","name":"English"}]},"requested_subtitles":{"en":{"ext":"json3","name":"English"}}}`

const asrJSON3Meta = `{"id":"vidjson3","subtitles":{},"automatic_captions":{"en":[{"ext":"json3","name":"English"}]},"requested_subtitles":{"en":{"ext":"json3","name":"English"}}}`

func writeFakeYtDlp(t *testing.T, fixture, meta string) string {
	t.Helper()
	dir := t.TempDir()
	fixturePath, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fixturePath, "'") {
		t.Fatalf("fixture path contains a single quote: %s", fixturePath)
	}
	metaPath := filepath.Join(dir, "meta.json")
	if strings.Contains(metaPath, "'") {
		t.Fatalf("meta path contains a single quote: %s", metaPath)
	}
	if err := os.WriteFile(metaPath, []byte(meta+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
set -eu
out=
prev=
for arg in "$@"; do
  if [ "$prev" = "-o" ]; then
    out=$arg
  fi
  prev=$arg
done
if [ -z "$out" ]; then
  echo "fake yt-dlp: missing -o" >&2
  exit 1
fi
cp '` + fixturePath + `' "$(dirname "$out")/vidjson3.en.json3"
cat '` + metaPath + `'
`
	scriptPath := filepath.Join(dir, "yt-dlp")
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return scriptPath
}
