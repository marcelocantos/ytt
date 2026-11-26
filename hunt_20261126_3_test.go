// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefect20261126ForeignTranscriptIsStoredAndSealed(t *testing.T) {
	dir := t.TempDir()
	fixture := filepath.Join(dir, "captions.json3")
	doc := `{"events":[{"tStartMs":0,"dDurationMs":1000,"segs":[{"utf8":"other video"}]}]}`
	if err := os.WriteFile(fixture, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	meta := `{"id":"OTHERVIDEO1","subtitles":{"en":[{"ext":"json3","name":"English"}]},"requested_subtitles":{"en":{"ext":"json3","name":"English"}}}`
	got, err := Fetch(context.Background(), &FetchArgs{
		VideoID:  "REQUESTED01",
		Langs:    []string{"en"},
		YtDlpBin: writeForeignYtDlp(t, fixture, meta),
	})
	if err == nil && (got.VideoID != "REQUESTED01" || len(got.Snippets) == 0 || strings.Contains(got.Snippets[0].Text, "other video")) {
		t.Errorf("Fetch accepted a foreign transcript: video_id=%s text=%q", videoIDOf(got), snippetText(got))
	}

	root := t.TempDir()
	bin := t.TempDir()
	writeFake(t, bin, "ytt", `#!/bin/sh
if [ "$1" = ingest-control ]; then exit 0; fi
printf '%s\n' '{"video_id":"OTHERVIDEO1","language":"English","language_code":"en","is_generated":false,"snippets":[{"text":"other video","start":1.0,"duration":1.0}]}'
`)
	writeFake(t, bin, "yt-dlp", `#!/bin/sh
printf '%s\n' '{"id":"OTHERVIDEO1","title":"Other title","channel":"Other channel","upload_date":"20261101","duration":12,"webpage_url":"https://www.youtube.com/watch?v=OTHERVIDEO1"}'
`)
	writeFakeTimeout(t, bin)
	t.Setenv("PATH", bin+":/opt/homebrew/bin:/usr/bin:/bin")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MIN", "0")
	t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MAX", "0")
	log, err := os.Create(filepath.Join(root, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	const id = "REQUESTED01"
	w := &ingestWorker{
		root: root, dir: filepath.Join(root, id), id: id,
		url: "https://www.youtube.com/watch?v=" + id, ytt: filepath.Join(bin, "ytt"),
		timeout: "timeout", logFile: log,
	}
	rc := w.download()
	transcript, _ := os.ReadFile(filepath.Join(w.dir, ".transcript", "transcript.json"))
	metaJSON, _ := os.ReadFile(filepath.Join(w.dir, "meta.json"))
	foreign := bytes.Contains(transcript, []byte("OTHERVIDEO1")) || bytes.Contains(metaJSON, []byte("OTHERVIDEO1"))
	if rc == 0 && foreign {
		body := "# Other title\n\nSource: https://www.youtube.com/watch?v=OTHERVIDEO1\n\n**TL;DR**: The other video.\n\n## Synopsis\n\nThe speaker explains the other video.\n\n## Key Takeaways\n\n- It was the other video.\n"
		if err := os.WriteFile(filepath.Join(w.dir, "other-video.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if analyzeRC := w.analyze(); analyzeRC == 0 {
			processed, err := readIngestSet(filepath.Join(root, ".processed"))
			if err != nil {
				t.Fatal(err)
			}
			if processed[id] {
				t.Fatalf("sealed %s; transcript %s; meta %s", id, transcript, metaJSON)
			}
		}
		t.Fatalf("stored foreign transcript under %s (exit %d): transcript %s meta %s", id, rc, transcript, metaJSON)
	}
}

func videoIDOf(t *Transcript) string {
	if t == nil {
		return ""
	}
	return t.VideoID
}

func snippetText(t *Transcript) string {
	if t == nil || len(t.Snippets) == 0 {
		return ""
	}
	return t.Snippets[0].Text
}

func writeForeignYtDlp(t *testing.T, fixture, meta string) string {
	t.Helper()
	dir := t.TempDir()
	fixturePath, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(dir, "meta.json")
	if err := os.WriteFile(metaPath, []byte(meta+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
set -eu
out=
prev=
for arg in "$@"; do
  if [ "$prev" = "-o" ]; then out=$arg; fi
  prev=$arg
done
cp '` + fixturePath + `' "$(dirname "$out")/OTHERVIDEO1.en.json3"
cat '` + metaPath + `'
`
	path := filepath.Join(dir, "yt-dlp")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDownloadIdentityChecksEachOutputAndCachedFiles(t *testing.T) {
	const id = "REQUESTED01"
	for _, field := range []string{"video_id", "id"} {
		for _, value := range []string{"OTHERVIDEO1", "", id} {
			t.Run(field+"/"+value, func(t *testing.T) {
				root, bin := t.TempDir(), t.TempDir()
				transcriptID, metaID := id, id
				if field == "video_id" {
					transcriptID = value
				} else {
					metaID = value
				}
				transcript := fmt.Sprintf(`{"video_id":%q,"snippets":[{"text":"text"}]}`, transcriptID)
				meta := fmt.Sprintf(`{"id":%q,"title":"Title"}`, metaID)
				writeFake(t, bin, "ytt", "#!/bin/sh\nif [ \"$1\" = ingest-control ]; then exit 0; fi\nprintf '%s\\n' "+shellQuote(transcript)+"\n")
				writeFake(t, bin, "yt-dlp", "#!/bin/sh\nprintf '%s\\n' "+shellQuote(meta)+"\n")
				writeFakeTimeout(t, bin)
				t.Setenv("PATH", bin+":/opt/homebrew/bin:/usr/bin:/bin")
				t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MIN", "0")
				t.Setenv("YOUTUBE_INGEST_FETCH_INTERVAL_MAX", "0")
				log, err := os.Create(filepath.Join(root, "log"))
				mustReview(t, err)
				defer log.Close()
				w := &ingestWorker{root: root, dir: filepath.Join(root, id), id: id, url: "https://youtu.be/" + id, ytt: filepath.Join(bin, "ytt"), timeout: "timeout", logFile: log}
				good := value == id
				if rc := w.download(); (rc == 0) != good {
					t.Fatalf("download exit=%d expected success=%v", rc, good)
				}
				if !good {
					if _, err := os.Stat(w.dir); !os.IsNotExist(err) {
						t.Fatalf("mismatch left files: %v", err)
					}
					rejected, err := readIngestSet(filepath.Join(root, ".download-failed"))
					mustReview(t, err)
					if rejected[id] {
						t.Fatal("identity mismatch permanently rejected requested video")
					}
				}
				// The same mismatch must not qualify as a completed cached download.
				mustReview(t, os.MkdirAll(filepath.Join(w.dir, ".transcript"), 0o755))
				mustReview(t, os.WriteFile(filepath.Join(w.dir, ".transcript", "transcript.json"), []byte(transcript), 0o644))
				mustReview(t, os.WriteFile(filepath.Join(w.dir, "meta.json"), []byte(meta), 0o644))
				if downloadComplete(w.dir) != good {
					t.Fatalf("cached download accepted mismatched %s=%q", field, value)
				}
			})
		}
	}
}

func TestFetchRejectsForeignSubtitleFilename(t *testing.T) {
	fixture := filepath.Join("testdata", "json3", "captions.json3")
	meta := `{"id":"REQUESTED01","requested_subtitles":{"en":{"ext":"json3"}}}`
	got, err := Fetch(context.Background(), &FetchArgs{VideoID: "REQUESTED01", Langs: []string{"en"}, YtDlpBin: writeForeignYtDlp(t, fixture, meta)})
	if err == nil || got != nil || !strings.Contains(err.Error(), "subtitle file") {
		t.Fatalf("foreign filename accepted: got=%+v err=%v", got, err)
	}
}

func TestCachedForeignDownloadCannotSealMatchingSynopsis(t *testing.T) {
	root := t.TempDir()
	const id = "REQUESTED01"
	dir := filepath.Join(root, id)
	mustReview(t, os.MkdirAll(filepath.Join(dir, ".transcript"), 0o755))
	mustReview(t, os.WriteFile(filepath.Join(dir, ".transcript", "transcript.json"), []byte(`{"video_id":"OTHERVIDEO1"}`), 0o644))
	mustReview(t, os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"id":"REQUESTED01"}`), 0o644))
	body := strings.ReplaceAll(synopsisBodyForTest("T", "Matching source, foreign input."), "dQw4w9WgXcQ", id)
	mustReview(t, os.WriteFile(filepath.Join(dir, "matching-source.md"), []byte(body), 0o644))
	log, err := os.Create(filepath.Join(root, "log"))
	mustReview(t, err)
	defer log.Close()
	w := &ingestWorker{root: root, dir: dir, id: id, logFile: log}
	if w.analyze() == 0 {
		t.Fatal("foreign cached transcript sealed")
	}
	processed, err := readIngestSet(filepath.Join(root, ".processed"))
	mustReview(t, err)
	if processed[id] {
		t.Fatal("foreign cached transcript marked processed")
	}
}
