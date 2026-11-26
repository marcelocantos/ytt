// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/marcelocantos/claudia"
)

const synopsisProviderTimeout = 10 * time.Minute

// slugRe recognises a slug line in a reply. It is deliberately looser than the
// contract (2–6 words ending in .md): models routinely drop the .md or run a
// word long, and rejecting those replies left videos failing every tick.
// parseSynopsisReply normalises a match to the contract via slugify.
var slugRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*(\.md)?$`)

// providerRun is the seam tests replace. Production talks to Claudia.
type providerRun func(ctx context.Context, provider, model, prompt, workDir string) (string, error)

var runSynopsisProvider providerRun = runClaudiaProvider

// startSynopsisSession is the seat a synopsis opens. Tests replace it
// to see the tool policy without a broker.
var startSynopsisSession = claudia.StartBrokerContext

var errSynopsisBackend = errors.New("synopsis backend unavailable")

const synopsisBackendExit = 254

type capacityError struct {
	Provider string
	Msg      string
}

func (e *capacityError) Error() string {
	return e.Provider + ": capacity: " + e.Msg
}

func cmdSynopsis(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("synopsis", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "", "video directory containing meta.json and .transcript/")
	title := fs.String("title", "", "video title")
	url := fs.String("url", "", "YouTube URL")
	providersFlag := fs.String("providers", "", "optional Claudia provider preference or allowlist (not a fallback ladder)")
	check := fs.Bool("check", false, "check background model admission without starting a session")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !*check && (*dir == "" || *title == "" || *url == "") {
		fmt.Fprintln(stderr, "ytt: synopsis requires --dir, --title, and --url")
		return 2
	}

	if *check {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		pick, err := resolveSynopsisPick(ctx, *providersFlag)
		if err != nil {
			fmt.Fprintf(stderr, "ytt: synopsis preflight: %v\n", err)
			var cap *capacityError
			if errors.As(err, &cap) {
				return 255
			}
			return 1
		}
		fmt.Fprintln(stdout, formatSynopsisPick(pick))
		return 0
	}
	if _, existingSlug, err := findSynopsis(*dir, false); err != nil {
		fmt.Fprintf(stderr, "ytt: synopsis: %v\n", err)
		return 1
	} else if existingSlug != "" {
		fmt.Fprintf(stderr, "ytt: synopsis: %s already holds %s\n", *dir, existingSlug)
		return 1
	}
	contract, err := loadSynopsisContract()
	if err != nil {
		fmt.Fprintf(stderr, "ytt: synopsis: %v\n", err)
		return 1
	}
	prompt := buildSynopsisPrompt(*dir, *title, *url, contract)
	pick, err := resolveSynopsisPick(context.Background(), *providersFlag)
	if err != nil {
		fmt.Fprintf(stderr, "ytt: synopsis: %v\n", err)
		var cap *capacityError
		if errors.As(err, &cap) {
			return 255
		}
		return synopsisBackendExit
	}
	fmt.Fprintf(stderr, "ytt: synopsis: resolve %s\n", formatSynopsisPick(pick))

	slug, body, used, err := generateSynopsis(context.Background(), pick, prompt, *dir, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "ytt: synopsis: %v\n", err)
		var cap *capacityError
		if errors.As(err, &cap) {
			return 255
		}
		if errors.Is(err, errSynopsisBackend) {
			return synopsisBackendExit
		}
		return 1
	}

	path := filepath.Join(*dir, slug)
	if err := validateSynopsisSource(body, synopsisURLVideoID(*url)); err != nil {
		fmt.Fprintf(stderr, "ytt: synopsis: %v\n", err)
		return 1
	}
	if err := writeIngestFile(path, []byte(body)); err != nil {
		fmt.Fprintf(stderr, "ytt: synopsis: writing %s: %v\n", path, err)
		return 1
	}
	fmt.Fprintf(stderr, "synopsis via %s → %s\n", used, slug)
	fmt.Fprintln(stdout, slug)
	return 0
}

// resolveSynopsis is the 🎯T61.5 seam. Claudia Resolve picks one
// (generation, effort) pair from purpose-quality predicates (Session +
// plan + analysis purpose + standard floor + token availability).
// Missing analysis series yields to general inside Claudia. ytt does
// not name a vendor and does not walk a host ladder.
// --providers / YOUTUBE_INGEST_SYNOPSIS_PROVIDERS is a preference (one
// name) or allowlist (several names), not fall-through.
var resolveSynopsis = defaultResolveSynopsis

func defaultResolveSynopsis(ctx context.Context, pred claudia.ModelPredicates) (claudia.ModelPick, error) {
	return claudia.Resolve(ctx, pred)
}

var loadSynopsisPlanUsage = defaultLoadSynopsisPlanUsage

func defaultLoadSynopsisPlanUsage(ctx context.Context) ([]claudia.PlanUsage, error) {
	if !claudia.BrokerAvailable() {
		return nil, claudia.ErrBrokerRequired
	}
	return claudia.LoadPlanUsage(ctx, &claudia.PlanUsageCacheArgs{})
}

func resolveSynopsisPick(ctx context.Context, flagVal string) (claudia.ModelPick, error) {
	names := parseProviderNames(flagVal)
	var prefer claudia.Provider
	var exclude []claudia.Provider
	if len(names) == 1 {
		prefer = names[0]
	} else if len(names) > 1 {
		prefer = names[0]
		exclude = providersNotIn(names)
	}
	usage, err := loadSynopsisPlanUsage(ctx)
	if err != nil {
		// A listening daemon that we cannot speak to is a hard miss.
		// Swallowing it used to pick without plan slack, then fail on
		// Task.Run — or worse, fall through to a direct spawn.
		return claudia.ModelPick{}, err
	}
	if usage == nil {
		usage = []claudia.PlanUsage{}
	}
	pred := claudia.ModelPredicates{
		Mode:             claudia.CapabilitySession,
		Purpose:          claudia.ModelPurposeAnalysis,
		Quality:          claudia.ModelQualityStandard,
		PreferPlan:       true,
		Background:       true,
		PreferProvider:   prefer,
		ExcludeProviders: exclude,
		Usage:            usage,
	}
	pick, err := resolveSynopsis(ctx, pred)
	if err != nil && !synopsisHasPurposeIntel(pred.Intel, claudia.ModelPurposeAnalysis) {
		// Claudia Resolve also yields analysis→general when the series
		// is missing. Keep the host retry so an older pin still does.
		pred.Purpose = claudia.ModelPurposeGeneral
		pick, err = resolveSynopsis(ctx, pred)
	}
	if err != nil && !synopsisHasPurposeIntel(pred.Intel, claudia.ModelPurposeAnalysis) && !synopsisHasPurposeIntel(pred.Intel, claudia.ModelPurposeGeneral) {
		// Purpose-quality needs a series. Until AA ingest has written
		// one, empty Purpose keeps the catalog-shelf path so analyze
		// does not abort every tick.
		pred.Purpose = ""
		pick, err = resolveSynopsis(ctx, pred)
	}
	if err != nil {
		if providerAtCapacity(err) || strings.Contains(err.Error(), "no catalog model matches") {
			return claudia.ModelPick{}, &capacityError{Provider: "all", Msg: err.Error()}
		}
		return claudia.ModelPick{}, err
	}
	return pick, nil
}

func synopsisHasPurposeIntel(args *claudia.ModelIntelArgs, purpose claudia.ModelPurpose) bool {
	latest, err := claudia.LatestModelIntel(args)
	if err != nil {
		return false
	}
	for _, o := range latest {
		if o.Purpose == purpose {
			return true
		}
	}
	return false
}

func parseProviderNames(flagVal string) []claudia.Provider {
	raw := flagVal
	if raw == "" {
		raw = os.Getenv("YOUTUBE_INGEST_SYNOPSIS_PROVIDERS")
	}
	var out []claudia.Provider
	seen := map[claudia.Provider]bool{}
	for _, p := range strings.Split(raw, ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		prov := claudia.Provider(p)
		if seen[prov] {
			continue
		}
		seen[prov] = true
		out = append(out, prov)
	}
	return out
}

func providersNotIn(allow []claudia.Provider) []claudia.Provider {
	ok := map[claudia.Provider]bool{}
	for _, p := range allow {
		ok[p] = true
	}
	seen := map[claudia.Provider]bool{}
	var out []claudia.Provider
	for _, row := range claudia.ModelCatalog() {
		if ok[row.Provider] || seen[row.Provider] {
			continue
		}
		seen[row.Provider] = true
		out = append(out, row.Provider)
	}
	return out
}

func generateSynopsis(ctx context.Context, pick claudia.ModelPick, prompt, workDir string, stderr io.Writer) (slug, body, used string, err error) {
	p := string(pick.Provider)
	pctx, cancel := context.WithTimeout(ctx, synopsisProviderTimeout)
	defer cancel()
	text, runErr := runSynopsisProvider(pctx, p, pick.Model, prompt, workDir)
	if runErr != nil {
		fmt.Fprintf(stderr, "ytt: synopsis: %s failed: %v\n", p, runErr)
		var cap *capacityError
		if errors.As(runErr, &cap) {
			return "", "", "", cap
		}
		if providerAtCapacity(runErr) {
			return "", "", "", &capacityError{Provider: p, Msg: runErr.Error()}
		}
		return "", "", "", runErr
	}
	slug, body, parseErr := parseSynopsisReply(text)
	if parseErr != nil {
		fmt.Fprintf(stderr, "ytt: synopsis: %s reply unusable: %v\n", p, parseErr)
		return "", "", "", parseErr
	}
	used = formatSynopsisPick(pick)
	return slug, body, used, nil
}

func formatSynopsisPick(pick claudia.ModelPick) string {
	p := string(pick.Provider)
	if pick.Model == "" {
		return p
	}
	used := p + "/" + pick.Model
	if pick.Effort != "" {
		used += "/" + string(pick.Effort)
	}
	return used
}

func providerAtCapacity(err error) bool {
	var failure interface{ ProviderCause() string }
	if !errors.As(err, &failure) {
		return false
	}
	return isCapacityCause(failure.ProviderCause())
}

func isCapacityCause(cause string) bool {
	return cause == string(claudia.CauseRateLimit) || cause == string(claudia.CauseSpendWall)
}

// Some provider error events carry prose without a structured cause.
// Recognize their leading status or refusal, without scanning quoted input.
var synopsisCapacityMessage = regexp.MustCompile(
	`(?i)^(?:(?:api error:\s*(?:http )?|http (?:error )?|status(?: code)?[=: ]+)429(?:$|[ :])` +
		`|429 (?:rate[ _]limit|too many requests)\b` +
		`|(?:you(?:'|’)ve hit (?:your )?)?(?:(?:monthly )?spend(?:ing)? limit|usage limit|rate[ _]limit|quota exceeded|too many requests|resource exhausted)\b)`,
)

func isCapacityText(s string) bool {
	s, _ = strings.CutPrefix(strings.TrimSpace(s), "provider refused the turn: ")
	return synopsisCapacityMessage.MatchString(s)
}

func parseSynopsisReply(raw string) (slug, body string, err error) {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n")), "\n")
	// Anchor on the title and source together. Leading progress often
	// contains short lines that are indistinguishable from bare slugs.
	for i, line := range lines {
		title, heading := strings.CutPrefix(strings.TrimSpace(line), "# ")
		if !heading || title == "" {
			continue
		}
		j := i + 1
		for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
			j++
		}
		if j == len(lines) || !strings.HasPrefix(strings.TrimSpace(lines[j]), "Source: ") {
			continue
		}
		name := title
		prefix := i - 1
		for prefix >= 0 && strings.TrimSpace(lines[prefix]) == "" {
			prefix--
		}
		if prefix >= 0 {
			candidate := strings.Trim(strings.TrimSpace(lines[prefix]), "`")
			if strings.HasSuffix(candidate, ".md") || (strings.Contains(candidate, "-") && slugRe.MatchString(candidate)) {
				if !slugRe.MatchString(candidate) {
					return "", "", fmt.Errorf("bad slug %q", candidate)
				}
				name = strings.TrimSuffix(candidate, ".md")
				prefix--
			}
		}
		slug = slugify(name)
		if !strings.Contains(slug, "-") || strings.HasPrefix(slug, "transcript") {
			return "", "", fmt.Errorf("bad slug %q", slug)
		}
		end := len(lines)
		for prefix >= 0 && strings.TrimSpace(lines[prefix]) == "" {
			prefix--
		}
		if prefix >= 0 && strings.HasPrefix(strings.TrimSpace(lines[prefix]), "```") &&
			strings.TrimSpace(lines[end-1]) == "```" {
			end--
		}
		bodyLines := lines[i:end]
		if err := validateSynopsisBody(bodyLines); err != nil {
			return "", "", err
		}
		return slug + ".md", strings.TrimSpace(strings.Join(bodyLines, "\n")) + "\n", nil
	}
	return "", "", errors.New("reply missing synopsis title and source")
}

func synopsisFileAccepted(path string, videoID string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if videoID != "" {
		if err := validateSynopsisSource(text, videoID); err != nil {
			return false, err
		}
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	return validateSynopsisBody(lines) == nil, nil
}

// synopsisURLVideoID accepts only unambiguous YouTube video URLs. A v query
// on an unrelated host or path is not evidence of the video's identity.
func synopsisURLVideoID(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		return ""
	}
	var id string
	switch strings.ToLower(u.Hostname()) {
	case "youtu.be", "www.youtu.be":
		id = strings.TrimPrefix(u.Path, "/")
	case "youtube.com", "www.youtube.com", "m.youtube.com", "music.youtube.com":
		if u.Path == "/watch" {
			if values := u.Query()["v"]; len(values) == 1 {
				id = values[0]
			}
		} else if strings.HasPrefix(u.Path, "/shorts/") {
			id = strings.TrimPrefix(u.Path, "/shorts/")
		} else if strings.HasPrefix(u.Path, "/embed/") {
			id = strings.TrimPrefix(u.Path, "/embed/")
		}
	}
	if !ingestVideoID.MatchString(id) {
		return ""
	}
	return id
}

func validateSynopsisSource(body, videoID string) error {
	inFence := false
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
		} else if source, ok := strings.CutPrefix(line, "Source: "); ok && !inFence {
			if videoID == "" || synopsisURLVideoID(source) != videoID {
				return fmt.Errorf("synopsis Source URL does not identify requested video %q", videoID)
			}
		}
	}
	return nil
}

func validateSynopsisBody(lines []string) error {
	var content []string
	inFence := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
		} else if !inFence && trimmed != "" {
			content = append(content, trimmed)
		}
	}
	if inFence || len(content) < 4 {
		return errors.New("incomplete synopsis body")
	}
	if !strings.HasPrefix(content[0], "# ") {
		return errors.New("reply missing a title heading")
	}
	source, _ := strings.CutPrefix(content[1], "Source: ")
	u, err := url.Parse(source)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return errors.New("reply missing a source URL")
	}
	tldr, ok := strings.CutPrefix(content[2], "**TL;DR**: ")
	if !ok || strings.TrimSpace(tldr) == "" {
		return errors.New("reply missing **TL;DR**: line")
	}
	summary := 3
	if strings.HasPrefix(content[summary], "**Caveat**: ") {
		summary++
	}
	if summary >= len(content) || content[summary] != "## Synopsis" {
		return errors.New("reply missing ## Synopsis section")
	}
	takeaways := -1
	for i, line := range content[summary+1:] {
		switch {
		case strings.HasPrefix(line, "# ") || line == "## Synopsis":
			return errors.New("reply contains multiple synopses")
		case line == "## Key Takeaways":
			if takeaways != -1 {
				return errors.New("reply contains multiple takeaway sections")
			}
			takeaways = summary + 1 + i
		}
	}
	if takeaways <= summary+1 || takeaways == len(content)-1 {
		return errors.New("reply missing synopsis text or key takeaways")
	}
	first := content[takeaways+1]
	if !strings.HasPrefix(first, "- ") && !strings.HasPrefix(first, "* ") && !strings.HasPrefix(first, "+ ") {
		return errors.New("reply missing a key takeaway bullet")
	}
	return nil
}

func slugify(title string) string {
	var b strings.Builder
	words := 0
	inWord := false
	for _, r := range strings.ToLower(title) {
		switch {
		case r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			if !inWord {
				if words >= 6 {
					return b.String()
				}
				if words > 0 {
					b.WriteByte('-')
				}
				words++
				inWord = true
			}
			b.WriteRune(r)
		default:
			inWord = false
		}
	}
	if b.Len() == 0 {
		return "synopsis"
	}
	return b.String()
}

func buildSynopsisPrompt(dir, title, url, contract string) string {
	transcript := filepath.Join(dir, ".transcript", "transcript.json")
	return fmt.Sprintf(`Read the transcript at %s (YouTube video: %q, %s). The file is ytt's public JSON transcript: a JSON object with video_id, language, language_code, is_generated, and a snippets array of {text, start, duration}. Join snippet text in order for the prose; you may cite [mm:ss] timestamps (from snippet.start) in Key Takeaways when a moment is worth pinning to.

Produce a detailed synopsis and key takeaways for this video, following the output format defined below. Fill "<video title>" with %q and "<youtube URL>" with %s.

Do not write any files. Do not run shell commands. Reply with exactly:
1. A single line: the filename slug (kebab-case.md) per the contract.
2. A blank line.
3. The full markdown file contents.

Nothing else.

-----8<----- output format contract -----8<-----
%s
`, transcript, title, url, title, url, contract)
}

func loadSynopsisContract() (string, error) {
	if p := os.Getenv("YOUTUBE_SYNOPSIS_CONTRACT"); p != "" {
		data, err := os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("reading contract %s: %w", p, err)
		}
		return string(data), nil
	}
	path, err := bundledPath("scripts", "playlist-ingest", "synopsis-contract.md")
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading contract %s: %w", path, err)
	}
	return string(data), nil
}

func bundledPath(rel ...string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locating the ytt binary: %w", err)
	}
	return bundledPathFrom(exe, rel...)
}

func bundledPathFrom(exe string, rel ...string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	candidates := []string{
		filepath.Join(append([]string{dir}, rel...)...),
		filepath.Join(append([]string{dir, "..", "libexec"}, rel...)...),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("bundled file not found near %s: %s", dir, filepath.Join(rel...))
}

func runClaudiaProvider(ctx context.Context, provider, model, prompt, workDir string) (string, error) {
	p, err := claudiaProvider(provider)
	if err != nil {
		return "", err
	}
	// Only the host starts the session. Its read-only tools confine
	// untrusted transcript instructions; YTT writes the returned synopsis.
	agent, err := startSynopsisSession(ctx, claudia.Config{
		Provider: p, Model: model, WorkDir: workDir,
		SandboxMode: "read-only", ApprovalPolicy: "never", MCPExclusive: true,
	})
	if err != nil {
		return "", fmt.Errorf("%w: %w", errSynopsisBackend, err)
	}
	defer agent.Stop()
	return runSynopsisTurn(ctx, agent, provider, func() error { return agent.Send(prompt) })
}

func runSynopsisTurn(ctx context.Context, agent *claudia.Agent, provider string, send func() error) (string, error) {
	// WaitForResponse on Claudia v0.76 returns an error event's text alone.
	// Subscribe before Send so an immediate failure still carries its cause.
	failures := make(chan claudia.Event, 1)
	sub := agent.SubscribeEvents(func(ev claudia.Event) {
		if ev.IsError {
			select {
			case failures <- ev:
			default:
			}
		}
	})
	defer agent.UnsubscribeEvents(sub)
	if err := send(); err != nil {
		return "", fmt.Errorf("%w: %w", errSynopsisBackend, err)
	}
	result, err := agent.WaitForResponse(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, claudia.ErrAgentGone) || errors.Is(err, claudia.ErrTurnAbandoned) {
			return "", err
		}
		// Subscribers run in unspecified order. The waiter may receive the
		// error before our subscriber has delivered that same event.
		select {
		case ev := <-failures:
			legacyStatus := ev.Reason == "" && ev.ProgressType != claudia.ProgressStuck && isCapacityText(ev.Text)
			if isCapacityCause(ev.Reason) || legacyStatus {
				return "", &capacityError{Provider: provider, Msg: err.Error()}
			}
		case <-ctx.Done():
		}
		return "", err
	}
	if strings.TrimSpace(result) == "" {
		return "", errors.New("empty result")
	}
	return result, nil
}

func claudiaProvider(name string) (claudia.Provider, error) {
	switch name {
	case "grok", "xai-oauth", "claude", "anthropic", "codex", "openai-codex":
		return claudia.Provider(name), nil
	case "cursor":
		return claudia.ProviderCursor, nil
	default:
		return "", fmt.Errorf("unknown provider %q", name)
	}
}
