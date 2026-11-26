// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/claudia"
)

func synopsisBodyForTest(title, tldr string) string {
	return "# " + title + "\n\nSource: https://youtu.be/dQw4w9WgXcQ\n\n**TL;DR**: " + tldr +
		"\n\n## Synopsis\n\nThe speaker explains the main claim.\n\n## Key Takeaways\n\n- Check the claim.\n"
}

func TestParseSynopsisReplySlugThenBody(t *testing.T) {
	slug, body, err := parseSynopsisReply("agent-memory.md\n\n" + synopsisBodyForTest("Title", "A claim."))
	if err != nil {
		t.Fatal(err)
	}
	if slug != "agent-memory.md" {
		t.Fatalf("slug = %q", slug)
	}
	if !strings.Contains(body, "**TL;DR**: A claim.") {
		t.Fatalf("body missing TL;DR: %q", body)
	}
}

func TestParseSynopsisReplyNormalisesSlugLine(t *testing.T) {
	for _, tc := range []struct{ first, want string }{
		{"maple-shop-assembly-table-build", "maple-shop-assembly-table-build.md"},
		{"a-day-in-the-life-shop-workflow.md", "a-day-in-the-life-shop.md"},
		{"`agent-memory`", "agent-memory.md"},
	} {
		slug, body, err := parseSynopsisReply(tc.first + "\n\n" + synopsisBodyForTest("Title", "A claim."))
		if err != nil {
			t.Errorf("%q: %v", tc.first, err)
			continue
		}
		if slug != tc.want {
			t.Errorf("%q: slug = %q, want %q", tc.first, slug, tc.want)
		}
		if !strings.HasPrefix(body, "# Title") {
			t.Errorf("%q: body = %q", tc.first, body)
		}
	}
}

func TestParseSynopsisReplySkipsLeadingNarration(t *testing.T) {
	slug, body, err := parseSynopsisReply("Now I have the full transcript. Writing the synopsis.\n\nai-labs-agent-liability\n\n" + synopsisBodyForTest("Title", "A claim."))
	if err != nil {
		t.Fatal(err)
	}
	if slug != "ai-labs-agent-liability.md" || !strings.HasPrefix(body, "# Title") {
		t.Fatalf("slug=%q body=%q", slug, body)
	}
}

func TestParseSynopsisReplyRejectsNarrationOnly(t *testing.T) {
	_, _, err := parseSynopsisReply("Checking the video directory for metadata.\nPlease paste the transcript.\n")
	if err == nil {
		t.Fatal("narration-only reply accepted")
	}
}

func TestParseSynopsisReplyHeadingFallback(t *testing.T) {
	slug, _, err := parseSynopsisReply(synopsisBodyForTest("Hot Water Freezes Faster", "Mpemba."))
	if err != nil {
		t.Fatal(err)
	}
	if slug != "hot-water-freezes-faster.md" {
		t.Fatalf("slug = %q", slug)
	}
}

func TestFormatSynopsisPickIncludesEffort(t *testing.T) {
	if got := formatSynopsisPick(testPick("grok", "grok-4.6")); got != "grok/grok-4.6" {
		t.Fatalf("no effort: %s", got)
	}
	got := formatSynopsisPick(claudia.ModelPick{
		Provider: claudia.ProviderGrok, Model: "grok-4.6", Effort: claudia.ModelEffortHigh,
	})
	if got != "grok/grok-4.6/high" {
		t.Fatalf("with effort: %s", got)
	}
}

func TestParseSynopsisReplyRejectsMissingTLDR(t *testing.T) {
	body := strings.ReplaceAll(synopsisBodyForTest("Title", "A claim."), "**TL;DR**: A claim.\n\n", "")
	_, _, err := parseSynopsisReply("test-topic.md\n\n" + body)
	if err == nil || !strings.Contains(err.Error(), "missing **TL;DR**: line") {
		t.Fatalf("want missing TL;DR error, got %v", err)
	}
}

func testPick(provider, model string) claudia.ModelPick {
	return claudia.ModelPick{Provider: claudia.Provider(provider), Model: model}
}

func TestGrokSynopsisStripsWriteAndShellTools(t *testing.T) {
	orig := startSynopsisSession
	t.Cleanup(func() { startSynopsisSession = orig })
	var got claudia.Config
	var started bool
	startSynopsisSession = func(_ context.Context, cfg claudia.Config) (*claudia.Agent, error) {
		started = true
		got = cfg
		return nil, claudia.ErrBrokerRequired
	}
	work := t.TempDir()
	_, err := runClaudiaProvider(context.Background(), "grok", "grok-4.6", "Summarize this transcript", work)
	if !started || !errors.Is(err, claudia.ErrBrokerRequired) {
		t.Fatalf("started=%v err=%v", started, err)
	}
	if got.Provider != claudia.ProviderGrok || got.Model != "grok-4.6" || got.WorkDir != work {
		t.Fatalf("seat = %+v", got)
	}
	// Claudia's sidecar read-only policy offers no Write and no Bash
	// (claudia omp.Sandbox). DisallowTools is the retired CLI field:
	// a sidecar seat refuses it instead of applying it.
	if got.SandboxMode != "read-only" || got.ApprovalPolicy != "never" {
		t.Fatalf("sandbox=%q approval=%q", got.SandboxMode, got.ApprovalPolicy)
	}
	if len(got.DisallowTools) != 0 || !got.MCPExclusive {
		t.Fatalf("DisallowTools=%v MCPExclusive=%v", got.DisallowTools, got.MCPExclusive)
	}
}

func TestDisallowToolsRefusesGrokSessionBeforeTransport(t *testing.T) {
	t.Setenv("CLAUDIA_NO_BROKER", "1")
	t.Setenv("CLAUDIA_BROKER_SOCKET", filepath.Join(t.TempDir(), "absent.sock"))
	_, err := claudia.StartBrokerContext(context.Background(), claudia.Config{
		Provider:      claudia.ProviderGrok,
		Model:         "grok-4.6",
		WorkDir:       t.TempDir(),
		DisallowTools: []string{"Bash", "Write"},
	})
	if err == nil || !strings.Contains(err.Error(), "DisallowTools") {
		t.Fatalf("DisallowTools was not refused: %v", err)
	}
}

func TestSynopsisRequiresHostBroker(t *testing.T) {
	for _, tc := range []struct {
		name, noBroker string
	}{
		{name: "missing socket", noBroker: "0"},
		{name: "direct override", noBroker: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLAUDIA_NO_BROKER", tc.noBroker)
			t.Setenv("CLAUDIA_BROKER_SOCKET", filepath.Join(t.TempDir(), "absent.sock"))
			_, err := runClaudiaProvider(context.Background(), "grok", "grok-4.6", "Summarize this transcript", t.TempDir())
			if !errors.Is(err, claudia.ErrBrokerRequired) {
				t.Fatalf("runClaudiaProvider error = %v, want ErrBrokerRequired", err)
			}
		})
	}
}

// generalIntel is a hermetic purpose-quality series. Scores and research
// costs are arranged so grok-4.6/high is cheapest standard general, and
// sonnet/high is the next remaining pick after Grok is weekly-hot.
func generalIntel() *claudia.ModelIntelArgs {
	return &claudia.ModelIntelArgs{
		Latest: []claudia.ModelObservation{
			{Generation: "grok-4.6", Effort: claudia.ModelEffortHigh, Purpose: claudia.ModelPurposeAnalysis, Value: 80, CostUSD: 0.05},
			{Generation: "grok-4.5", Effort: claudia.ModelEffortHigh, Purpose: claudia.ModelPurposeAnalysis, Value: 62, CostUSD: 0.04},
			{Generation: "claude-sonnet-5", Effort: claudia.ModelEffortHigh, Purpose: claudia.ModelPurposeAnalysis, Value: 72, CostUSD: 0.10},
			{Generation: "claude-opus-5", Effort: claudia.ModelEffortHigh, Purpose: claudia.ModelPurposeAnalysis, Value: 90, CostUSD: 0.50},
			{Generation: "claude-haiku-4-5", Effort: claudia.ModelEffortUnspecified, Purpose: claudia.ModelPurposeAnalysis, Value: 35, CostUSD: 0.01},
			{Generation: "gpt-5-codex", Effort: claudia.ModelEffortHigh, Purpose: claudia.ModelPurposeAnalysis, Value: 68, CostUSD: 0.30},
			{Generation: "composer-2.5", Effort: claudia.ModelEffortUnspecified, Purpose: claudia.ModelPurposeAnalysis, Value: 58, CostUSD: 0.20},
			{Generation: "grok-4.6", Effort: claudia.ModelEffortHigh, Purpose: claudia.ModelPurposeGeneral, Value: 80, CostUSD: 0.05},
			{Generation: "claude-sonnet-5", Effort: claudia.ModelEffortHigh, Purpose: claudia.ModelPurposeGeneral, Value: 72, CostUSD: 0.10},
		},
	}
}

func withPurposeIntel(resolve func(context.Context, claudia.ModelPredicates) (claudia.ModelPick, error)) func(context.Context, claudia.ModelPredicates) (claudia.ModelPick, error) {
	return func(ctx context.Context, pred claudia.ModelPredicates) (claudia.ModelPick, error) {
		if pred.Intel == nil {
			pred.Intel = generalIntel()
		}
		return resolve(ctx, pred)
	}
}

func TestGenerateSynopsisRunsTheResolvedPickOnce(t *testing.T) {
	restore := runSynopsisProvider
	t.Cleanup(func() { runSynopsisProvider = restore })
	var tried []string
	runSynopsisProvider = func(_ context.Context, provider, model, _, _ string) (string, error) {
		tried = append(tried, provider+"/"+model)
		return "test-topic.md\n\n" + synopsisBodyForTest("T", "ok."), nil
	}
	var stderr bytes.Buffer
	slug, _, used, err := generateSynopsis(context.Background(), testPick("grok", "grok-4.5"), "p", t.TempDir(), &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if used != "grok/grok-4.5" || slug != "test-topic.md" {
		t.Fatalf("used=%s slug=%s tried=%v", used, slug, tried)
	}
	if len(tried) != 1 {
		t.Fatalf("tried %v, want just the Resolve pick", tried)
	}
}

func TestGenerateSynopsisCapacityIsCapacityError(t *testing.T) {
	restore := runSynopsisProvider
	t.Cleanup(func() { runSynopsisProvider = restore })
	runSynopsisProvider = func(_ context.Context, provider, _, _, _ string) (string, error) {
		return "", &capacityError{Provider: provider, Msg: "monthly spend limit"}
	}
	var stderr bytes.Buffer
	_, _, _, err := generateSynopsis(context.Background(), testPick("claude", "claude-sonnet-5"), "p", t.TempDir(), &stderr)
	var cap *capacityError
	if !errors.As(err, &cap) {
		t.Fatalf("err = %v, want capacityError", err)
	}
}

func TestGenerateSynopsisDoesNotFallThrough(t *testing.T) {
	restore := runSynopsisProvider
	t.Cleanup(func() { runSynopsisProvider = restore })
	var tried []string
	runSynopsisProvider = func(_ context.Context, provider, _, _, _ string) (string, error) {
		tried = append(tried, provider)
		return "not a synopsis", nil
	}
	var stderr bytes.Buffer
	_, _, _, err := generateSynopsis(context.Background(), testPick("grok", "grok-4.5"), "p", t.TempDir(), &stderr)
	if err == nil {
		t.Fatal("expected unusable reply to fail the pick")
	}
	if len(tried) != 1 {
		t.Fatalf("tried %v; Claudia already picked, ytt must not walk a ladder", tried)
	}
	var cap *capacityError
	if errors.As(err, &cap) {
		t.Fatalf("unusable reply must not be capacityError: %v", err)
	}
}

func TestGenerateSynopsisTimeoutDigitsAreNotCapacity(t *testing.T) {
	restore := runSynopsisProvider
	t.Cleanup(func() { runSynopsisProvider = restore })
	runSynopsisProvider = func(context.Context, string, string, string, string) (string, error) {
		return "", errors.New("provider timed out after 4290ms")
	}
	_, _, _, err := generateSynopsis(context.Background(), testPick("grok", "grok-4"), "p", t.TempDir(), &bytes.Buffer{})
	if err == nil {
		t.Fatal("expected provider error")
	}
	var cap *capacityError
	if errors.As(err, &cap) {
		t.Fatalf("classified as capacity: %v", err)
	}
}

func TestCapacityTextMatchesStatusNotDigits(t *testing.T) {
	for _, msg := range []string{
		"HTTP Error 429: Too Many Requests",
		"status 429",
		"status code: 429",
		"provider refused the turn: usage limit reached",
		"429 rate limit exceeded",
		"rate limit exceeded",
		"too many requests",
		"monthly spend limit",
	} {
		if !isCapacityText(msg) {
			t.Errorf("%q should be capacity", msg)
		}
	}
	for _, msg := range []string{
		"provider timed out after 4290ms",
		"retry in 4290ms",
		"exit status 1",
		`could not read title "HTTP Error 429: Too Many Requests"`,
		"https://example.test/video/status=429",
		`could not open "monthly spend limit.md"`,
	} {
		if isCapacityText(msg) {
			t.Errorf("%q should not be capacity", msg)
		}
	}
}

type synopsisProviderFailure struct {
	cause claudia.ProviderCause
	text  string
}

func (e synopsisProviderFailure) Error() string         { return e.text }
func (e synopsisProviderFailure) ProviderCause() string { return string(e.cause) }

func TestCmdSynopsisUsesProviderCause(t *testing.T) {
	restoreRun, restoreResolve, restoreUsage := runSynopsisProvider, resolveSynopsis, loadSynopsisPlanUsage
	t.Cleanup(func() {
		runSynopsisProvider, resolveSynopsis, loadSynopsisPlanUsage = restoreRun, restoreResolve, restoreUsage
	})
	resolveSynopsis = func(context.Context, claudia.ModelPredicates) (claudia.ModelPick, error) {
		return testPick("grok", "grok-4.6"), nil
	}
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) { return nil, nil }
	dir := t.TempDir()
	contract := filepath.Join(dir, "contract.md")
	mustReview(t, os.WriteFile(contract, []byte("contract"), 0o644))
	t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"typed rate limit", synopsisProviderFailure{claudia.CauseRateLimit, "try again tomorrow"}, 255},
		{"typed spend wall", synopsisProviderFailure{claudia.CauseSpendWall, "credits consumed"}, 255},
		{"typed client error", synopsisProviderFailure{claudia.CauseClientBug, "HTTP Error 429: Too Many Requests"}, 1},
		{"title in provider error", errors.New(`could not read title "HTTP Error 429: Too Many Requests"`), 1},
		{"url in provider error", errors.New("could not open https://example.test/status=429/rate_limit"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runSynopsisProvider = func(context.Context, string, string, string, string) (string, error) {
				return "", fmt.Errorf("provider refused: %w", tc.err)
			}
			var out, stderr bytes.Buffer
			code := cmdSynopsis([]string{"--dir", dir, "--title", "HTTP Error 429", "--url", "https://example.test/status=429"}, &out, &stderr)
			if code != tc.code || !strings.Contains(stderr.String(), tc.err.Error()) {
				t.Fatalf("exit %d, want %d; stderr=%s", code, tc.code, stderr.String())
			}
		})
	}
}

func TestSynopsisTurnUsesClaudiaErrorEvent(t *testing.T) {
	t.Setenv("CLAUDIA_PLAN_CACHE", t.TempDir())
	for _, tc := range []struct {
		name, reason, message string
		capacity              bool
	}{
		{"rate limit", string(claudia.CauseRateLimit), "try again later", true},
		{"legacy HTTP status", "", "HTTP Error 429: Too Many Requests", true},
		{"client error with status text", string(claudia.CauseClientBug), "HTTP Error 429: Too Many Requests", false},
		{"title in error", "", `could not read title "HTTP Error 429: Too Many Requests"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			var agent claudia.Agent
			published := make(chan struct{})
			_, err := runSynopsisTurn(ctx, &agent, "grok", func() error {
				go func() {
					defer close(published)
					// Wait for both the classifier and Claudia's response
					// waiter to subscribe before delivering the broker event.
					for agent.EventSubscriberCount() < 2 && ctx.Err() == nil {
						runtime.Gosched()
					}
					if ctx.Err() == nil {
						agent.PublishEvent(claudia.Event{Type: "assistant", IsError: true, Reason: tc.reason, Text: tc.message})
					}
				}()
				return nil
			})
			<-published
			var capacity *capacityError
			if err == nil || !strings.Contains(err.Error(), tc.message) || errors.As(err, &capacity) != tc.capacity {
				t.Fatalf("turn error = %v, want capacity = %v with original message", err, tc.capacity)
			}
		})
	}
}

func TestGenerateSynopsisNonCapacityFailureIsNotCapacityError(t *testing.T) {
	restore := runSynopsisProvider
	t.Cleanup(func() { runSynopsisProvider = restore })
	runSynopsisProvider = func(_ context.Context, _, _, _, _ string) (string, error) {
		return "", errors.New("empty result")
	}
	var stderr bytes.Buffer
	_, _, _, err := generateSynopsis(context.Background(), testPick("claude", "claude-sonnet-5"), "p", t.TempDir(), &stderr)
	if err == nil {
		t.Fatal("expected error")
	}
	var cap *capacityError
	if errors.As(err, &cap) {
		t.Fatalf("non-capacity failure must not be capacityError: %v", err)
	}
}

func TestCmdSynopsisRefusesASecondSynopsis(t *testing.T) {
	contract, err := filepath.Abs("scripts/playlist-ingest/synopsis-contract.md")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
	origLoad := loadSynopsisPlanUsage
	t.Cleanup(func() { loadSynopsisPlanUsage = origLoad })
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) {
		t.Fatal("synopsis resolved a provider for a directory that already has one")
		return nil, nil
	}
	restore := runSynopsisProvider
	t.Cleanup(func() { runSynopsisProvider = restore })
	runSynopsisProvider = func(context.Context, string, string, string, string) (string, error) {
		t.Fatal("synopsis called the provider beside an existing file")
		return "", nil
	}
	dir := t.TempDir()
	kept := filepath.Join(dir, "kept-reading.md")
	if err := os.WriteFile(kept, []byte(synopsisBodyForTest("T", "The reading to keep.")), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := cmdSynopsis([]string{
		"--dir", dir, "--title", "T", "--url", "https://youtu.be/dQw4w9WgXcQ",
	}, &out, &errb)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if code != 1 || out.Len() != 0 || len(entries) != 1 || !strings.Contains(errb.String(), "kept-reading.md") {
		t.Fatalf("exit=%d stdout=%q files=%v stderr=%s", code, &out, entries, &errb)
	}
	got, err := os.ReadFile(kept)
	if err != nil || !strings.Contains(string(got), "The reading to keep.") {
		t.Fatalf("existing synopsis changed: %q %v", got, err)
	}
}

func TestCmdSynopsisWritesFile(t *testing.T) {
	origLoad := loadSynopsisPlanUsage
	t.Cleanup(func() { loadSynopsisPlanUsage = origLoad })
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) { return nil, nil }
	restore := runSynopsisProvider
	t.Cleanup(func() { runSynopsisProvider = restore })
	runSynopsisProvider = func(_ context.Context, _, _, _, _ string) (string, error) {
		return "from-test.md\n\n" + synopsisBodyForTest("Title", "written by test."), nil
	}
	dir := t.TempDir()
	contract := filepath.Join(dir, "contract.md")
	if err := os.WriteFile(contract, []byte("contract"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
	origRes := resolveSynopsis
	t.Cleanup(func() { resolveSynopsis = origRes })
	resolveSynopsis = func(_ context.Context, _ claudia.ModelPredicates) (claudia.ModelPick, error) {
		return testPick("grok", "grok-4.5"), nil
	}

	target := filepath.Join(dir, "from-test.md")
	previous := filepath.Join(dir, "previous")
	mustReview(t, os.WriteFile(previous, []byte("previous contents\n"), 0o644))
	mustReview(t, os.Link(previous, target))

	var out, errb bytes.Buffer
	code := cmdSynopsis([]string{
		"--dir", dir,
		"--title", "A Video",
		"--url", "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"--providers", "grok",
	}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d stderr=%s", code, errb.String())
	}
	got, err := os.ReadFile(filepath.Join(dir, "from-test.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "**TL;DR**: written by test.") {
		t.Fatalf("wrote %q", got)
	}
	if got := mustRead(previous); got != "previous contents" {
		t.Fatalf("synopsis overwrote the old inode: %q", got)
	}
	if strings.TrimSpace(out.String()) != "from-test.md" {
		t.Fatalf("stdout = %q", out.String())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".ytt-") {
			t.Fatalf("synopsis write left %s", e.Name())
		}
	}
}

func TestExistingSynopsisRequiresTitleHeading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "topic.md")
	mustReview(t, os.WriteFile(path, []byte(strings.TrimPrefix(synopsisBodyForTest("Title", "A summary."), "# ")), 0o644))
	if got, err := synopsisFileAccepted(path, "dQw4w9WgXcQ"); err != nil || got {
		t.Fatalf("accepted synopsis without a title heading: %v, %v", got, err)
	}
}

func TestCmdSynopsisCapacityExit255(t *testing.T) {
	origLoad := loadSynopsisPlanUsage
	t.Cleanup(func() { loadSynopsisPlanUsage = origLoad })
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) { return nil, nil }
	restore := runSynopsisProvider
	t.Cleanup(func() { runSynopsisProvider = restore })
	runSynopsisProvider = func(_ context.Context, provider, _, _, _ string) (string, error) {
		return "", &capacityError{Provider: provider, Msg: "usage limit"}
	}
	dir := t.TempDir()
	contract := filepath.Join(dir, "contract.md")
	if err := os.WriteFile(contract, []byte("contract"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
	origRes := resolveSynopsis
	t.Cleanup(func() { resolveSynopsis = origRes })
	resolveSynopsis = func(_ context.Context, _ claudia.ModelPredicates) (claudia.ModelPick, error) {
		return testPick("claude", "claude-sonnet-5"), nil
	}
	var out, errb bytes.Buffer
	code := cmdSynopsis([]string{
		"--dir", dir, "--title", "T", "--url", "https://youtu.be/dQw4w9WgXcQ",
	}, &out, &errb)
	if code != 255 {
		t.Fatalf("exit %d, want 255 stderr=%s", code, errb.String())
	}
}

func TestCmdSynopsisUnusableReplyExit1(t *testing.T) {
	origLoad := loadSynopsisPlanUsage
	t.Cleanup(func() { loadSynopsisPlanUsage = origLoad })
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) { return nil, nil }
	restore := runSynopsisProvider
	t.Cleanup(func() { runSynopsisProvider = restore })
	runSynopsisProvider = func(_ context.Context, _, _, _, _ string) (string, error) {
		return "I'll read the transcript first.\n\nnot a slug", nil
	}
	dir := t.TempDir()
	contract := filepath.Join(dir, "contract.md")
	if err := os.WriteFile(contract, []byte("contract"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
	origRes := resolveSynopsis
	t.Cleanup(func() { resolveSynopsis = origRes })
	resolveSynopsis = func(_ context.Context, _ claudia.ModelPredicates) (claudia.ModelPick, error) {
		return testPick("grok", "grok-4.5"), nil
	}
	var out, errb bytes.Buffer
	code := cmdSynopsis([]string{
		"--dir", dir, "--title", "T", "--url", "https://youtu.be/dQw4w9WgXcQ",
	}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit %d, want 1 (per-video fail, not 255 queue abort) stderr=%s", code, errb.String())
	}
}

func TestCmdSynopsisReplyReplay(t *testing.T) {
	reply, err := os.ReadFile("testdata/synopsis/progress-reply.txt")
	if err != nil {
		t.Fatal(err)
	}
	const slug = "ai-labs-agent-liability.md"
	_, body, _ := strings.Cut(string(reply), slug+"\n\n")
	for _, tc := range []struct {
		name, reply, want string
	}{
		{"progress", string(reply), body},
		{"malformed", slug + "\n\n# Agent liability\n\n**TL;DR**: No source or sections.\n", ""},
		{"ambiguous", string(reply) + "\nother-topic.md\n\n" + body, ""},
		{"empty takeaway list", strings.ReplaceAll(string(reply), "- Track which decisions an operator delegates to an agent.\n", ""), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origLoad, origRes, origRun := loadSynopsisPlanUsage, resolveSynopsis, runSynopsisProvider
			t.Cleanup(func() { loadSynopsisPlanUsage, resolveSynopsis, runSynopsisProvider = origLoad, origRes, origRun })
			loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) { return nil, nil }
			resolveSynopsis = func(context.Context, claudia.ModelPredicates) (claudia.ModelPick, error) {
				return testPick("grok", "grok-4.5"), nil
			}
			calls := 0
			runSynopsisProvider = func(context.Context, string, string, string, string) (string, error) {
				calls++
				return tc.reply, nil
			}
			dir := t.TempDir()
			contract, err := filepath.Abs("scripts/playlist-ingest/synopsis-contract.md")
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
			var out, errb bytes.Buffer
			code := run([]string{"synopsis", "--dir", dir, "--title", "Agent liability", "--url", "https://www.youtube.com/watch?v=dQw4w9WgXcQ"}, &out, &errb)
			files, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Fatalf("provider called %d times", calls)
			}
			if tc.want == "" {
				if code != 1 || out.Len() != 0 || len(files) != 0 {
					t.Fatalf("exit=%d stdout=%q files=%v; want a rejected reply with no write", code, &out, files)
				}
				return
			}
			if code != 0 || out.String() != slug+"\n" || len(files) != 1 {
				t.Fatalf("exit=%d stdout=%q files=%v stderr=%s", code, &out, files, &errb)
			}
			got, err := os.ReadFile(filepath.Join(dir, slug))
			if err != nil || string(got) != tc.want {
				t.Fatalf("synopsis = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestSynopsisPreflightChecksAdmissionWithoutRunningProvider(t *testing.T) {
	origLoad, origResolve, origRun := loadSynopsisPlanUsage, resolveSynopsis, runSynopsisProvider
	t.Cleanup(func() { loadSynopsisPlanUsage, resolveSynopsis, runSynopsisProvider = origLoad, origResolve, origRun })
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) { return nil, nil }
	resolveSynopsis = func(_ context.Context, pred claudia.ModelPredicates) (claudia.ModelPick, error) {
		if pred.Mode != claudia.CapabilitySession || !pred.Background {
			t.Fatalf("wrong admission predicates: %+v", pred)
		}
		return testPick("codex", "gpt-6-sol"), nil
	}
	runSynopsisProvider = func(context.Context, string, string, string, string) (string, error) {
		t.Fatal("preflight started a provider")
		return "", nil
	}
	var stdout, stderr bytes.Buffer
	if code := cmdSynopsis([]string{"--check"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d: %s", code, &stderr)
	}
	if !strings.Contains(stdout.String(), "codex/gpt-6-sol") {
		t.Fatalf("missing resolved pick: %s", &stdout)
	}
}

func TestCmdSynopsisResolveExhaustedExit255(t *testing.T) {
	origLoad := loadSynopsisPlanUsage
	t.Cleanup(func() { loadSynopsisPlanUsage = origLoad })
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) { return nil, nil }
	dir := t.TempDir()
	contract := filepath.Join(dir, "contract.md")
	if err := os.WriteFile(contract, []byte("contract"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
	origRes := resolveSynopsis
	t.Cleanup(func() { resolveSynopsis = origRes })
	resolveSynopsis = func(_ context.Context, _ claudia.ModelPredicates) (claudia.ModelPick, error) {
		return claudia.ModelPick{}, errors.New("resolve: no catalog model matches predicates")
	}
	var out, errb bytes.Buffer
	code := cmdSynopsis([]string{
		"--dir", dir, "--title", "T", "--url", "https://youtu.be/dQw4w9WgXcQ",
	}, &out, &errb)
	if code != 255 {
		t.Fatalf("exit %d, want 255 stderr=%s", code, errb.String())
	}
}

func TestResolveSynopsisPickDefaultAsksForStandardQuality(t *testing.T) {
	t.Setenv("YOUTUBE_INGEST_SYNOPSIS_PROVIDERS", "")
	origRes := resolveSynopsis
	origLoad := loadSynopsisPlanUsage
	t.Cleanup(func() {
		resolveSynopsis = origRes
		loadSynopsisPlanUsage = origLoad
	})
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) {
		return []claudia.PlanUsage{}, nil
	}
	var seen claudia.ModelPredicates
	resolveSynopsis = func(_ context.Context, pred claudia.ModelPredicates) (claudia.ModelPick, error) {
		seen = pred
		return withPurposeIntel(defaultResolveSynopsis)(context.Background(), pred)
	}
	got, err := resolveSynopsisPick(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if seen.PreferProvider != "" {
		t.Fatalf("default must not name a vendor, PreferProvider=%s", seen.PreferProvider)
	}
	if seen.Purpose != claudia.ModelPurposeAnalysis {
		t.Fatalf("Purpose = %s, want analysis", seen.Purpose)
	}
	if seen.Quality != claudia.ModelQualityStandard {
		t.Fatalf("Quality = %s, want standard", seen.Quality)
	}
	if !seen.Background {
		t.Fatal("synopsis must resolve as background work")
	}
	if got.Quality != claudia.ModelQualityStandard {
		t.Fatalf("pick must be standard intelligence, got %s/%s (%s)", got.Provider, got.Model, got.Quality)
	}
	if got.Purpose != claudia.ModelPurposeAnalysis || got.Effort == "" {
		t.Fatalf("pick must carry purpose-quality outputs, got %+v", got)
	}
}

func TestResolveSynopsisPickSkipsHotGrok(t *testing.T) {
	t.Setenv("YOUTUBE_INGEST_SYNOPSIS_PROVIDERS", "")
	origRes := resolveSynopsis
	origLoad := loadSynopsisPlanUsage
	t.Cleanup(func() {
		resolveSynopsis = origRes
		loadSynopsisPlanUsage = origLoad
	})
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	week := now.Add(3*24*time.Hour + 12*time.Hour)
	pct := func(v float64) *float64 { return &v }
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) {
		return []claudia.PlanUsage{
			{
				Provider: claudia.ProviderGrok,
				Status:   claudia.PlanUsageAvailable,
				Windows: []claudia.PlanWindow{{
					Name:             claudia.PlanWindowWeekly,
					RemainingPercent: pct(20),
					UsedPercent:      pct(80),
					ResetsAt:         &week,
					LimitWindow:      7 * 24 * time.Hour,
				}},
			},
			{Provider: claudia.ProviderClaude, Status: claudia.PlanUsageUnavailable, Reason: "unpublished"},
			{Provider: claudia.ProviderCodex, Status: claudia.PlanUsageUnavailable, Reason: "unpublished"},
		}, nil
	}
	resolveSynopsis = func(ctx context.Context, pred claudia.ModelPredicates) (claudia.ModelPick, error) {
		pred.Now = now
		return withPurposeIntel(defaultResolveSynopsis)(ctx, pred)
	}
	got, err := resolveSynopsisPick(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Provider == claudia.ProviderGrok {
		t.Fatalf("hot Grok must not be picked, got %s/%s", got.Provider, got.Model)
	}
	if got.Provider != claudia.ProviderClaude {
		t.Fatalf("want claude after hot grok, got %s/%s", got.Provider, got.Model)
	}
}

func TestCmdSynopsisNeverCreatesTaskOnOverspentProvider(t *testing.T) {
	t.Setenv("YOUTUBE_INGEST_SYNOPSIS_PROVIDERS", "")
	for _, tc := range []struct {
		name string
		used float64
		rem  float64
	}{
		{name: "orange", used: 70, rem: 30},
		{name: "red", used: 80, rem: 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restoreRun := runSynopsisProvider
			restoreResolve := resolveSynopsis
			restoreUsage := loadSynopsisPlanUsage
			t.Cleanup(func() {
				runSynopsisProvider = restoreRun
				resolveSynopsis = restoreResolve
				loadSynopsisPlanUsage = restoreUsage
			})
			runSynopsisProvider = func(context.Context, string, string, string, string) (string, error) {
				t.Fatal("agent creation must not run on an overspent provider")
				return "", nil
			}
			resolveSynopsis = withPurposeIntel(defaultResolveSynopsis)
			loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) {
				return []claudia.PlanUsage{
					testSynopsisPlanUsage(claudia.ProviderGrok, tc.used, tc.rem),
					testSynopsisPlanUsage(claudia.ProviderClaude, tc.used, tc.rem),
					testSynopsisPlanUsage(claudia.ProviderCodex, tc.used, tc.rem),
					testSynopsisPlanUsage(claudia.ProviderCursor, tc.used, tc.rem),
				}, nil
			}

			dir := t.TempDir()
			contract := filepath.Join(dir, "contract.md")
			if err := os.WriteFile(contract, []byte("contract"), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
			var out, errb bytes.Buffer
			code := cmdSynopsis([]string{"--dir", dir, "--title", "T", "--url", "https://youtu.be/dQw4w9WgXcQ"}, &out, &errb)
			if code != 255 {
				t.Fatalf("exit %d, want 255; stderr=%s", code, errb.String())
			}
			if !strings.Contains(errb.String(), "capacity") {
				t.Fatalf("stderr = %q, want capacity error", errb.String())
			}
		})
	}
}

func TestCmdSynopsisCreatesTaskOnGreenProvider(t *testing.T) {
	restoreRun := runSynopsisProvider
	restoreResolve := resolveSynopsis
	restoreUsage := loadSynopsisPlanUsage
	t.Cleanup(func() {
		runSynopsisProvider = restoreRun
		resolveSynopsis = restoreResolve
		loadSynopsisPlanUsage = restoreUsage
	})
	called := false
	runSynopsisProvider = func(context.Context, string, string, string, string) (string, error) {
		called = true
		return "green-provider.md\n\n" + synopsisBodyForTest("Title", "created."), nil
	}
	resolveSynopsis = func(_ context.Context, pred claudia.ModelPredicates) (claudia.ModelPick, error) {
		if !pred.Background || len(pred.ExcludeProviders) != 0 {
			t.Fatalf("green background provider must remain eligible: %+v", pred)
		}
		return testPick("grok", "grok-4.6"), nil
	}
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) {
		return []claudia.PlanUsage{testSynopsisPlanUsage(claudia.ProviderGrok, 50, 50)}, nil
	}

	dir := t.TempDir()
	contract := filepath.Join(dir, "contract.md")
	if err := os.WriteFile(contract, []byte("contract"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YOUTUBE_SYNOPSIS_CONTRACT", contract)
	var out, errb bytes.Buffer
	code := cmdSynopsis([]string{"--dir", dir, "--title", "T", "--url", "https://youtu.be/dQw4w9WgXcQ"}, &out, &errb)
	if code != 0 || !called {
		t.Fatalf("exit=%d called=%v stderr=%s", code, called, errb.String())
	}
}

func testSynopsisPlanUsage(provider claudia.Provider, used, rem float64) claudia.PlanUsage {
	now := time.Now()
	reset := now.Add(7 * 24 * time.Hour / 2)
	return claudia.PlanUsage{
		Provider: provider,
		Status:   claudia.PlanUsageAvailable,
		Windows: []claudia.PlanWindow{{
			Name:             claudia.PlanWindowWeekly,
			UsedPercent:      &used,
			RemainingPercent: &rem,
			ResetsAt:         &reset,
			LimitWindow:      7 * 24 * time.Hour,
		}},
	}
}

func TestResolveSynopsisPickDefaultDoesNotExcludeCursor(t *testing.T) {
	t.Setenv("YOUTUBE_INGEST_SYNOPSIS_PROVIDERS", "")
	origRes := resolveSynopsis
	origLoad := loadSynopsisPlanUsage
	t.Cleanup(func() {
		resolveSynopsis = origRes
		loadSynopsisPlanUsage = origLoad
	})
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) {
		return []claudia.PlanUsage{}, nil
	}
	var seen claudia.ModelPredicates
	resolveSynopsis = func(_ context.Context, pred claudia.ModelPredicates) (claudia.ModelPick, error) {
		seen = pred
		return testPick("grok", "grok-4.5"), nil
	}
	if _, err := resolveSynopsisPick(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if len(seen.ExcludeProviders) != 0 {
		t.Fatalf("default pick must not hard-exclude providers, got %v", seen.ExcludeProviders)
	}
	if seen.PreferProvider != "" || seen.Quality != claudia.ModelQualityStandard || seen.Purpose != claudia.ModelPurposeAnalysis {
		t.Fatalf("default predicates: prefer=%q quality=%s purpose=%s", seen.PreferProvider, seen.Quality, seen.Purpose)
	}
}

func TestResolveSynopsisPickFallsBackWithoutIntelSeries(t *testing.T) {
	t.Setenv("YOUTUBE_INGEST_SYNOPSIS_PROVIDERS", "")
	t.Setenv("CLAUDIA_MODEL_INTEL", t.TempDir())
	origRes := resolveSynopsis
	origLoad := loadSynopsisPlanUsage
	t.Cleanup(func() {
		resolveSynopsis = origRes
		loadSynopsisPlanUsage = origLoad
	})
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) {
		return []claudia.PlanUsage{}, nil
	}
	var purposes []claudia.ModelPurpose
	resolveSynopsis = func(_ context.Context, pred claudia.ModelPredicates) (claudia.ModelPick, error) {
		purposes = append(purposes, pred.Purpose)
		if pred.Purpose != "" {
			return claudia.ModelPick{}, errors.New("resolve: no catalog model matches predicates")
		}
		return testPick("claude", "claude-sonnet-5"), nil
	}
	got, err := resolveSynopsisPick(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(purposes) != 3 || purposes[0] != claudia.ModelPurposeAnalysis || purposes[1] != claudia.ModelPurposeGeneral || purposes[2] != "" {
		t.Fatalf("want analysis, general, then catalog, got %v", purposes)
	}
	if got.Provider != claudia.ProviderClaude {
		t.Fatalf("catalog fallback pick %s", got.Provider)
	}
}

func TestResolveSynopsisPickPropagatesPlanUsageError(t *testing.T) {
	t.Setenv("YOUTUBE_INGEST_SYNOPSIS_PROVIDERS", "")
	origRes := resolveSynopsis
	origLoad := loadSynopsisPlanUsage
	t.Cleanup(func() {
		resolveSynopsis = origRes
		loadSynopsisPlanUsage = origLoad
	})
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) {
		return nil, errors.New("claudia: broker protocol: unknown_field")
	}
	resolveSynopsis = func(context.Context, claudia.ModelPredicates) (claudia.ModelPick, error) {
		t.Fatal("Resolve must not run after a plan-usage error")
		return claudia.ModelPick{}, nil
	}
	_, err := resolveSynopsisPick(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "unknown_field") {
		t.Fatalf("want broker error, got %v", err)
	}
}

func TestResolveSynopsisPickAllowlistIsNotALadder(t *testing.T) {
	t.Setenv("YOUTUBE_INGEST_SYNOPSIS_PROVIDERS", "")
	origRes := resolveSynopsis
	origLoad := loadSynopsisPlanUsage
	t.Cleanup(func() {
		resolveSynopsis = origRes
		loadSynopsisPlanUsage = origLoad
	})
	loadSynopsisPlanUsage = func(context.Context) ([]claudia.PlanUsage, error) {
		return []claudia.PlanUsage{}, nil
	}
	var seen claudia.ModelPredicates
	resolveSynopsis = func(_ context.Context, pred claudia.ModelPredicates) (claudia.ModelPick, error) {
		seen = pred
		return testPick("claude", "claude-sonnet-5"), nil
	}
	got, err := resolveSynopsisPick(context.Background(), "claude,codex")
	if err != nil {
		t.Fatal(err)
	}
	if got.Provider != claudia.ProviderClaude {
		t.Fatalf("got %s", got.Provider)
	}
	if seen.PreferProvider != claudia.ProviderClaude {
		t.Fatalf("PreferProvider = %s", seen.PreferProvider)
	}
	excluded := map[claudia.Provider]bool{}
	for _, p := range seen.ExcludeProviders {
		excluded[p] = true
	}
	if !excluded[claudia.ProviderGrok] || !excluded[claudia.ProviderCursor] {
		t.Fatalf("allowlist must exclude grok and cursor, got %v", seen.ExcludeProviders)
	}
	if excluded[claudia.ProviderClaude] || excluded[claudia.ProviderCodex] {
		t.Fatalf("allowlist leaked into ExcludeProviders: %v", seen.ExcludeProviders)
	}
}
