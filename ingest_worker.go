// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var ingestVideoID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
var undownloadableVideo = regexp.MustCompile(`(?i)no transcript available|TranscriptsDisabled|NoTranscriptFound|VideoUnavailable|VideoUnplayable|members-only|This video is private|Private video`)

const fetchCallTimeout = 120
const analyzeCallTimeout = 1800
const workerStopQueue = 255

type ingestWorker struct {
	root, dir, id, url string
	ytt, timeout       string
	logFile            *os.File
	// ownsDir is set when this worker created the directory or removed an
	// old orphan before fetching. A fresh directory left in place is
	// someone else's download, and a failed fetch must not delete it.
	ownsDir bool
}

func runIngestWorker(args []string, stderr io.Writer) int {
	mode := "all"
	for len(args) > 0 && (args[0] == "--download" || args[0] == "--analyze") {
		mode = strings.TrimPrefix(args[0], "--")
		args = args[1:]
	}
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "ingest-one: video id required")
		return 2
	}
	id := args[0]
	if !ingestVideoID.MatchString(id) {
		if strings.HasPrefix(id, "-") {
			fmt.Fprintf(stderr, "ingest-one: unknown flag: %s\n", id)
		} else {
			fmt.Fprintf(stderr, "ingest-one: invalid video id: %s\n", id)
		}
		return 2
	}
	root, err := ingestRoot()
	if err == nil {
		err = os.MkdirAll(root, 0o755)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	logFile, err := os.OpenFile(ingestEnv("YOUTUBE_INGEST_LOG", filepath.Join(root, ".ingest.log")), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer logFile.Close()
	w := &ingestWorker{
		root: root, dir: filepath.Join(root, id), id: id, logFile: logFile,
		url: "https://www.youtube.com/watch?v=" + id,
	}
	ytt := ingestEnv("YOUTUBE_INGEST_YTT_BIN", "ytt")
	if w.ytt, err = exec.LookPath(ytt); err != nil {
		w.log("ytt executable not found: %s; aborting", ytt)
		return 1
	}
	if w.timeout, err = ingestTimeoutBin(); err != nil {
		w.log("%s", err)
		fmt.Fprintf(stderr, "ingest-one: %v\n", err)
		return 1
	}
	if mode != "analyze" {
		if rc := w.download(); rc != 0 || mode == "download" {
			return rc
		}
	}
	return w.analyze()
}

func downloadComplete(dir string) bool {
	id := filepath.Base(dir)
	for path, field := range map[string]string{
		filepath.Join(dir, ".transcript", "transcript.json"): "video_id",
		filepath.Join(dir, "meta.json"):                      "id",
	} {
		data, err := os.ReadFile(path)
		if err != nil || validateDownloadIdentity(data, field, id) != nil {
			return false
		}
	}
	return true
}

func appendIngestID(path, id string) (err error) {
	if !ingestVideoID.MatchString(id) {
		return fmt.Errorf("invalid ledger video id %q", id)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	prefix := ""
	if len(data) > 0 && data[len(data)-1] != '\n' {
		end := bytes.LastIndexByte(data, '\n') + 1
		if ingestVideoID.Match(data[end:]) {
			// The reader already accepts a complete final id without a
			// newline. Preserve it, but separate it from this append.
			prefix = "\n"
		} else if err := f.Truncate(int64(end)); err != nil {
			return err
		}
	}
	_, err = io.WriteString(f, prefix+id+"\n")
	return err
}

func (w *ingestWorker) log(format string, args ...any) {
	fmt.Fprintf(w.logFile, "[%s] [%s] %s\n", time.Now().UTC().Format(time.RFC3339), w.id, fmt.Sprintf(format, args...))
}

func (w *ingestWorker) control(action string, input io.Reader) int {
	cmd := exec.Command(w.ytt, "ingest-control", action)
	cmd.Env = replaceEnv(os.Environ(), "YOUTUBE_INGEST_PROBE_ID", w.id)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, w.logFile, w.logFile
	rc := ingestExitCode(cmd.Run())
	if rc == ingestDeferred {
		return workerStopQueue
	}
	return rc
}

func (w *ingestWorker) failDownload(reason, detail string) int {
	if undownloadableVideo.MatchString(reason) {
		w.log("%s; recording as undownloadable", detail)
		if err := appendIngestID(filepath.Join(w.root, ".download-failed"), w.id); err != nil {
			w.log("could not record failed download: %v", err)
		}
	} else {
		w.log("%s; not recording — retry next tick", detail)
	}
	// A download that finished while this worker waited belongs to the
	// worker that finished it, even if ownsDir was set on an earlier attempt.
	// A case-insensitive volume can also resolve this id to a different
	// video's directory; that directory is not ours to remove.
	foreign, err := foreignDownloadDir(w.root, w.id)
	if err != nil {
		w.log("could not read download directory: %v", err)
		return 1
	}
	if !w.ownsDir || foreign || downloadComplete(w.dir) {
		return 1
	}
	if err := os.RemoveAll(w.dir); err != nil {
		w.log("could not remove incomplete download: %v", err)
	}
	return 1
}

// lockIngestDownload serializes every process that creates or deletes this
// video's directory. The age check and a removal have to be one critical
// section, and the lock has to cover later retries and a sweep that wants
// to drop a rejected directory. Otherwise one process can delete a
// directory another process has just created or finished.
func lockIngestDownload(root, id string) (func(), error) {
	dir := filepath.Join(root, ".download-locks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, id), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func (w *ingestWorker) lockDownload() (func(), error) {
	return lockIngestDownload(w.root, w.id)
}

func directoryNames(parent string) (map[string]bool, error) {
	f, err := os.Open(parent)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]bool{}, nil
		}
		return nil, err
	}
	defer f.Close()
	entries, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		names[entry] = true
	}
	return names, nil
}

// exactDirectoryEntry reports whether parent has an entry spelled name.
// Lookup alone is not enough: a case-insensitive volume resolves a
// different spelling to the same directory.
func exactDirectoryEntry(parent, name string) (bool, error) {
	names, err := directoryNames(parent)
	if err != nil {
		return false, err
	}
	return names[name], nil
}

// foreignName reports that a lookup of id finds a directory whose on-disk
// name is different. Removing or writing that directory would destroy a
// different video.
func foreignName(root, id string, names map[string]bool) (bool, error) {
	if names[id] {
		return false, nil
	}
	_, err := os.Lstat(filepath.Join(root, id))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// foreignDownloadDir reports that a lookup of id finds a directory whose
// on-disk name is different. Removing or writing that directory would
// destroy a different video.
func foreignDownloadDir(root, id string) (bool, error) {
	names, err := directoryNames(root)
	if err != nil {
		return false, err
	}
	return foreignName(root, id, names)
}

// removeRejectedIncomplete deletes a rejected directory only while holding
// its download lock, and only after checking again that the download is
// still incomplete. The check and the removal have to be one section: the
// worker can finish between them.
func removeRejectedIncomplete(root, id string) error {
	unlock, err := lockIngestDownload(root, id)
	if err != nil {
		return err
	}
	defer unlock()
	exact, err := exactDirectoryEntry(root, id)
	if err != nil {
		return err
	}
	path := filepath.Join(root, id)
	if !exact || downloadComplete(path) {
		return nil
	}
	return os.RemoveAll(path)
}

// reclaimOrphan removes an old incomplete directory that is still waiting
// to be retried. The caller holds the per-video lock. A fresh directory,
// a processed id, and a finished download are left alone. Nothing is read
// from the environment, so the backlog cannot be limited by it.
func (w *ingestWorker) reclaimOrphan() (bool, error) {
	processed, err := readIngestSet(filepath.Join(w.root, ".processed"))
	if err != nil {
		return false, err
	}
	if processed[w.id] {
		return false, nil
	}
	foreign, err := foreignDownloadDir(w.root, w.id)
	if err != nil {
		return false, err
	}
	if foreign {
		return false, nil
	}
	st, err := os.Stat(w.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !st.IsDir() || downloadComplete(w.dir) {
		return false, nil
	}
	minutes, err := ingestEnvInt("YOUTUBE_INGEST_ORPHAN_MIN", 60)
	if err != nil {
		return false, err
	}
	if !orphanAgeElapsed(st.ModTime(), time.Now(), minutes) {
		return false, nil
	}
	if err := os.RemoveAll(w.dir); err != nil {
		return false, err
	}
	return true, nil
}

func (w *ingestWorker) download() int {
	unlock, err := w.lockDownload()
	if err != nil {
		w.log("could not lock download: %v", err)
		return 1
	}
	defer unlock()
	foreign, err := foreignDownloadDir(w.root, w.id)
	if err != nil {
		w.log("could not read download directory: %v", err)
		return 1
	}
	if foreign {
		w.log("leaving directory whose spelling differs from %s", w.id)
		return 1
	}
	if downloadComplete(w.dir) {
		w.log("already downloaded")
		return 0
	}
	rejected, err := readIngestSet(filepath.Join(w.root, ".download-failed"))
	if err != nil {
		w.log("could not read failed download ledger: %v", err)
		return 1
	}
	if rejected[w.id] {
		w.log("already recorded undownloadable; skipping")
		return 0
	}
	existed := false
	if _, err := os.Stat(w.dir); err == nil {
		existed = true
	} else if !errors.Is(err, os.ErrNotExist) {
		w.log("could not stat download directory: %v", err)
		return 1
	}
	removed, err := w.reclaimOrphan()
	if err != nil {
		w.log("could not remove incomplete download: %v", err)
		return 1
	}
	w.ownsDir = !existed || removed
	retries, err := ingestEnvInt("YOUTUBE_INGEST_FETCH_RETRIES", 3)
	if err != nil {
		w.log("%v", err)
		return 1
	}
	transcript := filepath.Join(w.dir, ".transcript")
	if err := os.MkdirAll(transcript, 0o755); err != nil {
		w.log("could not create transcript directory: %v", err)
		return 1
	}
	w.log("download start")
	var raw []byte
	for attempt := 1; ; attempt++ {
		if rc := w.control("download-ready", nil); rc != 0 {
			return rc
		}
		if err := w.paceDownload(); err != nil {
			w.log("could not pace download: %v", err)
			return 1
		}
		if rc := w.control("download-ready", nil); rc != 0 {
			return rc
		}
		var stderr bytes.Buffer
		cmd := ingestTimeout(w.timeout, fetchCallTimeout, w.ytt, "--json", w.url)
		cmd.Stderr = &stderr
		raw, err = cmd.Output()
		if err == nil {
			break
		}
		_, _ = w.logFile.Write(stderr.Bytes())
		reason := stderr.String()
		if rc := w.control("download-failure", &stderr); rc != 0 {
			return rc
		}
		if undownloadableVideo.MatchString(reason) {
			return w.failDownload(reason, fmt.Sprintf("ytt failed (rc=%d): YouTube dead-end", ingestExitCode(err)))
		}
		if attempt >= retries {
			return w.failDownload(reason, fmt.Sprintf("ytt failed (rc=%d) after %d attempt(s)", ingestExitCode(err), attempt))
		}
		w.log("transcript fetch failed (rc=%d); will retry (%d/%d) after the next pacing slot", ingestExitCode(err), attempt, retries)
	}
	jq := exec.Command("jq", ".")
	jq.Stdin = bytes.NewReader(raw)
	formatted, err := jq.Output()
	if err != nil {
		return w.failDownload("transcript json malformed", "transcript json malformed")
	}
	if err := validateDownloadIdentity(formatted, "video_id", w.id); err != nil {
		return w.failDownload("", err.Error())
	}
	var stderr bytes.Buffer
	cmd := ingestTimeout(w.timeout, fetchCallTimeout, "yt-dlp", "--skip-download", "--print-json", w.url)
	cmd.Stderr = &stderr
	rawMeta, fetchErr := cmd.Output()
	jq = exec.Command("jq", "{id, title, uploader, channel, channel_id, upload_date, duration, view_count, description, webpage_url, tags}")
	jq.Stdin = bytes.NewReader(rawMeta)
	meta, parseErr := jq.Output()
	if fetchErr != nil || parseErr != nil {
		_, _ = w.logFile.Write(stderr.Bytes())
		reason := stderr.String()
		if rc := w.control("download-failure", &stderr); rc != 0 {
			return rc
		}
		return w.failDownload(reason, "meta fetch failed")
	}
	if err := validateDownloadIdentity(meta, "id", w.id); err != nil {
		return w.failDownload("", err.Error())
	}
	if err := writeIngestFile(filepath.Join(transcript, "transcript.json"), formatted); err != nil {
		return w.failDownload("", fmt.Sprintf("could not write transcript: %v", err))
	}
	if err := writeIngestFile(filepath.Join(w.dir, "meta.json"), meta); err != nil {
		return w.failDownload("", fmt.Sprintf("could not write metadata: %v", err))
	}
	w.log("downloaded (%s)", w.title())
	if w.control("download-succeeded", nil) != 0 {
		w.log("could not clear download cooldown")
	}
	return 0
}

func validateDownloadIdentity(data []byte, field, expected string) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		return fmt.Errorf("invalid download JSON: %w", err)
	}
	var id string
	if err := json.Unmarshal(object[field], &id); err != nil || id != expected {
		return fmt.Errorf("download %s %q does not match requested video %q", field, id, expected)
	}
	return nil
}

func (w *ingestWorker) title() string {
	cmd := exec.Command("jq", "-r", `.title // "(unknown)"`, filepath.Join(w.dir, "meta.json"))
	out, err := cmd.Output()
	if err != nil {
		return "(unknown)"
	}
	return strings.TrimRight(string(out), "\n")
}

func (w *ingestWorker) analyze() int {
	ledger := filepath.Join(w.root, ".processed")
	processed, err := readIngestSet(ledger)
	if err != nil {
		w.log("could not read analysis ledger: %v", err)
		return 1
	}
	if processed[w.id] {
		w.log("already analyzed")
		return 0
	}
	if !downloadComplete(w.dir) {
		w.log("analyze skipped: download incomplete")
		return 1
	}
	if _, existing, err := findSynopsis(w.dir, false); err != nil {
		w.log("could not read synopsis: %v", err)
		return 1
	} else if existing != "" {
		if err := appendIngestID(ledger, w.id); err != nil {
			w.log("could not record analysis: %v", err)
			return 1
		}
		w.log("analyzed (existing synopsis %s)", existing)
		return 0
	}
	title := w.title()
	w.log("analyze start")
	cmd := ingestTimeout(w.timeout, analyzeCallTimeout, w.ytt, "synopsis", "--dir", w.dir, "--title", title, "--url", w.url)
	cmd.Stdout, cmd.Stderr = w.logFile, w.logFile
	switch ingestExitCode(cmd.Run()) {
	case workerStopQueue:
		if err := os.WriteFile(filepath.Join(w.root, ".spend-limit"), nil, 0o644); err != nil {
			w.log("could not mark synopsis capacity: %v", err)
			return 1
		}
		w.log("synopsis model at capacity; aborting analyze so the rest defers (exit 255 stops xargs)")
		return workerStopQueue
	case synopsisBackendExit:
		if err := os.WriteFile(filepath.Join(w.root, ".synopsis-backend-unavailable"), nil, 0o644); err != nil {
			w.log("could not mark synopsis backend loss: %v", err)
			return 1
		}
		w.log("synopsis backend unavailable; stopping the batch, downloads kept for retry")
		return workerStopQueue
	case 0:
	default:
		w.log("synopsis failed; download kept for retry")
		return 1
	}
	if _, existing, err := findSynopsis(w.dir, false); err != nil {
		w.log("could not read synopsis: %v", err)
		return 1
	} else if existing == "" {
		w.log("synopsis file missing or empty; download kept for retry")
		return 1
	}
	if err := appendIngestID(ledger, w.id); err != nil {
		w.log("could not record analysis: %v", err)
		return 1
	}
	w.log("analyzed (%s)", title)
	return 0
}

func (w *ingestWorker) paceDownload() error {
	minimum, err := ingestEnvInt("YOUTUBE_INGEST_FETCH_INTERVAL_MIN", 180)
	if err != nil {
		return err
	}
	maximum, err := ingestEnvInt("YOUTUBE_INGEST_FETCH_INTERVAL_MAX", 420)
	if err != nil {
		return err
	}
	if minimum < 0 || maximum < minimum || maximum > int((1<<63-1)/time.Second) {
		return fmt.Errorf("invalid pacing bounds: %d–%d seconds", minimum, maximum)
	}
	target, err := func() (int64, error) {
		// A kernel lock cannot be stolen from a slow live holder and is
		// released on process exit. Keep its inode and sleep outside it.
		// Use a separate name from the former mkdir lock so a leftover
		// directory from an interrupted older run does not block recovery.
		gate, err := os.OpenFile(filepath.Join(w.root, ".fetch.flock"), os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return 0, err
		}
		defer gate.Close()
		if err := syscall.Flock(int(gate.Fd()), syscall.LOCK_EX); err != nil {
			return 0, err
		}
		defer syscall.Flock(int(gate.Fd()), syscall.LOCK_UN)
		now := time.Now().Unix()
		stamp := filepath.Join(w.root, ".fetch.stamp")
		lines, err := readIngestLines(stamp)
		if err != nil {
			return 0, err
		}
		var last int64
		if len(lines) > 0 {
			last, err = strconv.ParseInt(lines[0], 10, 64)
			if err != nil {
				return 0, err
			}
		}
		t := max(now, last+int64(minimum+rand.IntN(maximum-minimum+1)))
		return t, writeIngestFile(stamp, []byte(strconv.FormatInt(t, 10)+"\n"))
	}()
	if err != nil {
		return err
	}
	if delay := target - time.Now().Unix(); delay > 0 {
		w.log("pacing: holding %ds for next YouTube request slot", delay)
		time.Sleep(time.Duration(delay) * time.Second)
	}
	return nil
}
