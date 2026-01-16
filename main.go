package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"
)

type tag struct {
	Name string `json:"name"`
}

type hashMismatch struct {
	Specified string
	Got       string
}

type versionUpdate struct {
	LineIndex int
	OldValue  string
	NewValue  string
	Owner     string
	Repo      string
}

func main() {
	rootDir := flag.String("root", ".", "Root directory of the nix project")
	overlayPath := flag.String("overlay", "overlay/default.nix", "Path to overlay file")
	nixCmd := flag.String("nix-cmd", "nix run -- home-manager switch --flake $HOME/.dotfiles#$(hostname)", "Command to run for hash fixes")
	skipTags := flag.Bool("skip-tags", false, "Skip GitHub tag updates")
	exclude := flag.String("exclude", "", "Comma-separated regex list to skip by pname (e.g. '^kubectl-' or 'fluxcd')")
	interactive := flag.Bool("interactive", false, "Prompt before applying each version bump")
	changelogPath := flag.String("changelog", "", "Write release notes for bumps to this file (use '-' for stdout)")
	skipNix := flag.Bool("skip-nix", false, "Skip nix command hash fixes")
	maxIterations := flag.Int("max-iterations", 10, "Maximum nix retries to resolve hash mismatches")
	verbose := flag.Bool("v", false, "Verbose output")
	flag.Parse()

	if *rootDir != "." {
		if err := os.Chdir(*rootDir); err != nil {
			fmt.Fprintf(os.Stderr, "failed to change directory: %v\n", err)
			os.Exit(1)
		}
	}

	if !*skipTags {
		if err := bumpTags(*overlayPath, splitCSV(*exclude), *interactive, *changelogPath, *verbose); err != nil {
			fmt.Fprintf(os.Stderr, "tag update failed: %v\n", err)
			os.Exit(1)
		}
	}

	if !*skipNix {
		if err := fixHashes(*overlayPath, *nixCmd, *maxIterations, *verbose); err != nil {
			fmt.Fprintf(os.Stderr, "hash fix failed: %v\n", err)
			os.Exit(1)
		}
	}
}

func bumpTags(path string, exclude []string, interactive bool, changelogPath string, verbose bool) error {
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := splitLines(string(content))

	versionLines := findVersionLines(lines)
	if len(versionLines) == 0 {
		return errors.New("no version lines found")
	}
	pnameLines := findPnameLines(lines)
	blockIDs := buildBlockIDs(lines)
	excludeMatchers, err := compileExcludeMatchers(exclude)
	if err != nil {
		return err
	}

	candidates, err := findGitHubCandidates(lines)
	if err != nil {
		return err
	}

	changelogEntries := make([]changelogEntry, 0)
	updates := make([]versionUpdate, 0)
	seenLine := make(map[int]bool)
	cache := make(map[string]string)
	for _, c := range candidates {
		vline, ok := nearestVersionLine(versionLines, c.LineIndex, 120)
		if !ok {
			if verbose {
				fmt.Printf("skip %s/%s: no nearby version line\n", c.Owner, c.Repo)
			}
			continue
		}
		if seenLine[vline.LineIndex] {
			continue
		}
		var pnameValue string
		if pname, ok := nearestPnameLineInBlock(pnameLines, blockIDs, vline.LineIndex, 200); ok {
			pnameValue = pname.Value
			if matchesAny(excludeMatchers, pname.Value) {
				if verbose {
					fmt.Printf("skip %s/%s: excluded pname %s\n", c.Owner, c.Repo, pname.Value)
				}
				continue
			}
		} else {
			repoID := c.Owner + "/" + c.Repo
			if matchesAny(excludeMatchers, c.Repo) || matchesAny(excludeMatchers, repoID) {
				if verbose {
					fmt.Printf("skip %s/%s: excluded by repo\n", c.Owner, c.Repo)
				}
				continue
			}
		}

		if pnameValue != "" {
			c.Owner = resolvePname(c.Owner, pnameValue)
			c.Repo = resolvePname(c.Repo, pnameValue)
		}
		if strings.EqualFold(vline.Value, "main") {
			continue
		}
		if c.RequiresRevCheck && !c.RevUsesVersion {
			if verbose {
				fmt.Printf("skip %s/%s: rev does not use version\n", c.Owner, c.Repo)
			}
			continue
		}

		latest, ok := cache[c.Owner+"/"+c.Repo]
		if !ok {
			latest, err = fetchLatestTag(c.Owner, c.Repo)
			if err != nil {
				if verbose {
					fmt.Printf("skip %s/%s: %v\n", c.Owner, c.Repo, err)
				}
				continue
			}
			cache[c.Owner+"/"+c.Repo] = latest
		}

		currentNorm := normalizeVersion(vline.Value)
		latestNorm := normalizeVersion(latest)
		if currentNorm == "" || latestNorm == "" {
			if verbose {
				fmt.Printf("skip %s/%s: non-semver current=%q latest=%q\n", c.Owner, c.Repo, vline.Value, latest)
			}
			continue
		}
		if !isVersionNewer(latestNorm, currentNorm) {
			continue
		}

		entry := changelogEntry{
			Owner:   c.Owner,
			Repo:    c.Repo,
			Current: vline.Value,
			Latest:  latest,
		}
		if changelogPath != "" || interactive {
			if release, err := fetchReleaseNotes(c.Owner, c.Repo, latest); err == nil {
				entry.Release = release
			} else if verbose {
				fmt.Printf("changelog not found for %s/%s tag %s: %v\n", c.Owner, c.Repo, latest, err)
			}
		}

		newValue := formatVersion(vline.Value, latest)
		if newValue == vline.Value {
			continue
		}
		if interactive {
			fmt.Print(formatChangelogEntry(entry))
			prompt := fmt.Sprintf("bump %s/%s: %s -> %s? [y/N] ", c.Owner, c.Repo, vline.Value, newValue)
			if !confirmPrompt(prompt) {
				entry.Applied = false
				changelogEntries = append(changelogEntries, entry)
				if verbose {
					fmt.Printf("skip %s/%s: declined\n", c.Owner, c.Repo)
				}
				continue
			}
		}
		entry.Applied = true
		changelogEntries = append(changelogEntries, entry)
		updates = append(updates, versionUpdate{
			LineIndex: vline.LineIndex,
			OldValue:  vline.Value,
			NewValue:  newValue,
			Owner:     c.Owner,
			Repo:      c.Repo,
		})
		seenLine[vline.LineIndex] = true
	}

	if len(updates) == 0 {
		if verbose {
			fmt.Println("no version updates")
		}
		if changelogPath != "" && len(changelogEntries) > 0 {
			if err := writeChangelog(changelogPath, changelogEntries); err != nil {
				return err
			}
		}
		return nil
	}

	for _, up := range updates {
		lines[up.LineIndex] = replaceVersionValue(lines[up.LineIndex], up.OldValue, up.NewValue)
		fmt.Printf("bump %s/%s: %s -> %s\n", up.Owner, up.Repo, up.OldValue, up.NewValue)
	}

	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		return err
	}
	if changelogPath != "" && len(changelogEntries) > 0 {
		if err := writeChangelog(changelogPath, changelogEntries); err != nil {
			return err
		}
	}
	return nil
}

type versionLine struct {
	LineIndex int
	Value     string
}

type pnameLine struct {
	LineIndex int
	Value     string
}

type changelogEntry struct {
	Owner   string
	Repo    string
	Current string
	Latest  string
	Release string
	Applied bool
}

type candidate struct {
	LineIndex       int
	Owner           string
	Repo            string
	RequiresRevCheck bool
	RevUsesVersion  bool
}

func findVersionLines(lines []string) []versionLine {
	var out []versionLine
	re := regexp.MustCompile(`^\s*(?:let\s+)?version\s*=\s*"([^"]+)"`)
	for i, line := range lines {
		m := re.FindStringSubmatch(line)
		if len(m) == 2 {
			out = append(out, versionLine{LineIndex: i, Value: m[1]})
		}
	}
	return out
}

func findPnameLines(lines []string) []pnameLine {
	var out []pnameLine
	re := regexp.MustCompile(`^\s*pname\s*=\s*"([^"]+)"`)
	for i, line := range lines {
		m := re.FindStringSubmatch(line)
		if len(m) == 2 {
			out = append(out, pnameLine{LineIndex: i, Value: m[1]})
		}
	}
	return out
}

func nearestVersionLine(lines []versionLine, start, maxDistance int) (versionLine, bool) {
	best := versionLine{}
	found := false
	bestDistance := maxDistance + 1
	for _, line := range lines {
		if line.LineIndex > start {
			continue
		}
		distance := start - line.LineIndex
		if distance <= maxDistance && distance < bestDistance {
			best = line
			bestDistance = distance
			found = true
		}
	}
	return best, found
}

func nearestPnameLine(lines []pnameLine, start, maxDistance int) (pnameLine, bool) {
	best := pnameLine{}
	found := false
	bestDistance := maxDistance + 1
	for _, line := range lines {
		if line.LineIndex > start {
			continue
		}
		distance := start - line.LineIndex
		if distance <= maxDistance && distance < bestDistance {
			best = line
			bestDistance = distance
			found = true
		}
	}
	return best, found
}

func nearestPnameLineInBlock(lines []pnameLine, blockIDs []int, start, maxDistance int) (pnameLine, bool) {
	if start < 0 || start >= len(blockIDs) {
		return pnameLine{}, false
	}
	blockID := blockIDs[start]
	best := pnameLine{}
	found := false
	bestDistance := maxDistance + 1
	for _, line := range lines {
		if line.LineIndex > start {
			continue
		}
		if line.LineIndex < 0 || line.LineIndex >= len(blockIDs) {
			continue
		}
		if blockIDs[line.LineIndex] != blockID {
			continue
		}
		distance := start - line.LineIndex
		if distance <= maxDistance && distance < bestDistance {
			best = line
			bestDistance = distance
			found = true
		}
	}
	return best, found
}

func findGitHubCandidates(lines []string) ([]candidate, error) {
	content := strings.Join(lines, "\n")
	blocks := findFetchFromGitHubBlocks(content)
	var out []candidate
	for _, b := range blocks {
		owner := matchAttr(b.text, "owner")
		repo := matchAttr(b.text, "repo")
		if owner == "" || repo == "" {
			continue
		}
		rev := matchAttr(b.text, "rev")
		revUsesVersion := rev == "version" || strings.Contains(rev, "${version}")
		lineIndex := strings.Count(content[:b.start], "\n")
		out = append(out, candidate{
			LineIndex:       lineIndex,
			Owner:           owner,
			Repo:            repo,
			RequiresRevCheck: true,
			RevUsesVersion:  revUsesVersion,
		})
	}

	urlRe := regexp.MustCompile(`url\s*=\s*"https://github.com/([^/]+)/([^/]+)/releases/download/\$\{version\}/[^"]+"`)
	scanner := bufio.NewScanner(strings.NewReader(content))
	lineIndex := 0
	for scanner.Scan() {
		line := scanner.Text()
		m := urlRe.FindStringSubmatch(line)
		if len(m) == 3 {
			out = append(out, candidate{
				LineIndex:       lineIndex,
				Owner:           m[1],
				Repo:            m[2],
				RequiresRevCheck: false,
				RevUsesVersion:  true,
			})
		}
		lineIndex++
	}
	return out, scanner.Err()
}

type block struct {
	start int
	end   int
	text  string
}

func findFetchFromGitHubBlocks(content string) []block {
	var out []block
	needle := "fetchFromGitHub"
	idx := 0
	for {
		pos := strings.Index(content[idx:], needle)
		if pos == -1 {
			break
		}
		pos += idx
		brace := strings.Index(content[pos:], "{")
		if brace == -1 {
			break
		}
		brace += pos
		end := findMatchingBrace(content, brace)
		if end == -1 {
			break
		}
		out = append(out, block{start: brace, end: end, text: content[brace : end+1]})
		idx = end + 1
	}
	return out
}

func findMatchingBrace(content string, start int) int {
	depth := 0
	for i := start; i < len(content); i++ {
		switch content[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func matchAttr(block string, key string) string {
	re := regexp.MustCompile(fmt.Sprintf(`%s\s*=\s*("([^"]+)"|[a-zA-Z0-9_$.{}-]+)`, regexp.QuoteMeta(key)))
	m := re.FindStringSubmatch(block)
	if len(m) < 2 {
		return ""
	}
	if strings.HasPrefix(m[1], "\"") && len(m) >= 3 {
		return m[2]
	}
	return m[1]
}

func matchQuotedAttr(block string, key string) (string, bool) {
	re := regexp.MustCompile(fmt.Sprintf(`%s\s*=\s*"([^"]+)"`, regexp.QuoteMeta(key)))
	m := re.FindStringSubmatch(block)
	if len(m) < 2 {
		return "", false
	}
	return m[1], true
}

func fetchLatestTag(owner, repo string) (string, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/tags?per_page=100", owner, repo)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "nix-overlay-bump")
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("github tags %s/%s: %s", owner, repo, strings.TrimSpace(string(body)))
	}

	var tags []tag
	if err := json.NewDecoder(resp.Body).Decode(&tags); err != nil {
		return "", err
	}
	if len(tags) == 0 {
		return "", errors.New("no tags")
	}

	best := ""
	for _, t := range tags {
		if normalizeVersion(t.Name) == "" {
			continue
		}
		if best == "" || isVersionNewer(normalizeVersion(t.Name), normalizeVersion(best)) {
			best = t.Name
		}
	}
	if best == "" {
		return "", errors.New("no semver tags")
	}
	return best, nil
}

func fetchReleaseNotes(owner, repo, tagName string) (string, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/tags/%s", owner, repo, tagName)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "nix-overlay-bump")
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("github release %s/%s: %s", owner, repo, strings.TrimSpace(string(body)))
	}

	var payload struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", err
	}
	return strings.TrimSpace(payload.Body), nil
}

func normalizeVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	parts := strings.Split(v, ".")
	if len(parts) < 3 {
		return ""
	}
	for _, p := range parts[:3] {
		if p == "" || strings.IndexFunc(p, func(r rune) bool { return r < '0' || r > '9' }) != -1 {
			return ""
		}
	}
	return strings.Join(parts[:3], ".")
}

func isVersionNewer(a, b string) bool {
	ap := parseVersion(a)
	bp := parseVersion(b)
	for i := 0; i < 3; i++ {
		if ap[i] > bp[i] {
			return true
		}
		if ap[i] < bp[i] {
			return false
		}
	}
	return false
}

func parseVersion(v string) [3]int {
	parts := strings.Split(v, ".")
	var out [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		fmt.Sscanf(parts[i], "%d", &out[i])
	}
	return out
}

func formatVersion(current, latestTag string) string {
	if strings.HasPrefix(current, "v") {
		if strings.HasPrefix(latestTag, "v") {
			return latestTag
		}
		return "v" + latestTag
	}
	return strings.TrimPrefix(latestTag, "v")
}

func replaceVersionValue(line, oldValue, newValue string) string {
	re := regexp.MustCompile(`(\s*(?:let\s+)?version\s*=\s*")([^"]+)(".*)`)
	m := re.FindStringSubmatch(line)
	if len(m) != 4 {
		return line
	}
	if m[2] != oldValue {
		return line
	}
	return m[1] + newValue + m[3]
}

func fixHashes(path, command string, maxIterations int, verbose bool) error {
	for i := 0; i < maxIterations; i++ {
		if verbose {
			fmt.Printf("running nix command (attempt %d)\n", i+1)
		}
		output, err := runCommand(command)
		mismatches := parseHashMismatches(output)
		if len(mismatches) == 0 {
			if err != nil || strings.Contains(output, "error:") {
				if err != nil {
					return fmt.Errorf("nix command failed without hash mismatch: %w\n%s", err, output)
				}
				return fmt.Errorf("nix command failed without hash mismatch:\n%s", output)
			}
			return nil
		}

		content, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		updated, report := replaceHashes(string(content), mismatches)
		if !report.changed {
			return fmt.Errorf("hash mismatch found but no hash updated in %s", path)
		}
		if verbose || report.multipleOccurrences {
			fmt.Println(report.message)
		}
		if writeErr := os.WriteFile(path, []byte(updated), 0o644); writeErr != nil {
			return writeErr
		}
	}
	return fmt.Errorf("exceeded max iterations (%d)", maxIterations)
}

func runCommand(command string) (string, error) {
	cmd := exec.Command("/bin/sh", "-c", command)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func parseHashMismatches(output string) []hashMismatch {
	re := regexp.MustCompile(`specified:\s*([^\s]+)\s*\n\s*got:\s*([^\s]+)`)
	matches := re.FindAllStringSubmatch(output, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var out []hashMismatch
	for _, m := range matches {
		if len(m) < 3 {
			continue
		}
		key := m[1] + "->" + m[2]
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, hashMismatch{Specified: m[1], Got: m[2]})
	}
	return out
}

type replaceReport struct {
	changed             bool
	multipleOccurrences bool
	message             string
}

func replaceHashes(content string, mismatches []hashMismatch) (string, replaceReport) {
	report := replaceReport{}
	for _, mm := range mismatches {
		count := strings.Count(content, mm.Specified)
		if count == 0 {
			continue
		}
		if count > 1 {
			report.multipleOccurrences = true
		}
		content = strings.Replace(content, mm.Specified, mm.Got, 1)
		report.changed = true
	}

	if report.changed {
		var details []string
		for _, mm := range mismatches {
			details = append(details, fmt.Sprintf("%s -> %s", mm.Specified, mm.Got))
		}
		sort.Strings(details)
		report.message = "updated hashes:\n" + strings.Join(details, "\n")
	}
	return content, report
}

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if strings.HasSuffix(s, "\n") {
		s = strings.TrimSuffix(s, "\n")
	}
	return strings.Split(s, "\n")
}

func splitCSV(value string) []string {
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	var out []string
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}

func compileExcludeMatchers(patterns []string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, pattern := range patterns {
		if pattern == "" {
			continue
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid exclude regex %q: %w", pattern, err)
		}
		out = append(out, re)
	}
	return out, nil
}

func matchesAny(matchers []*regexp.Regexp, value string) bool {
	if len(matchers) == 0 {
		return false
	}
	for _, re := range matchers {
		if re.MatchString(value) {
			return true
		}
	}
	return false
}

func buildBlockIDs(lines []string) []int {
	blockIDs := make([]int, len(lines))
	var stack []int
	nextID := 1
	currentID := 0
	for i, line := range lines {
		blockIDs[i] = currentID
		for _, r := range line {
			switch r {
			case '{':
				stack = append(stack, currentID)
				currentID = nextID
				nextID++
			case '}':
				if len(stack) > 0 {
					currentID = stack[len(stack)-1]
					stack = stack[:len(stack)-1]
				} else {
					currentID = 0
				}
			}
		}
	}
	return blockIDs
}

func confirmPrompt(prompt string) bool {
	reader := bufio.NewReader(os.Stdin)
	fmt.Print(prompt)
	answer, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return false
	}
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
}

func writeChangelog(path string, entries []changelogEntry) error {
	var b strings.Builder
	for _, entry := range entries {
		b.WriteString(formatChangelogEntry(entry))
		status := "skipped"
		if entry.Applied {
			status = "applied"
		}
		b.WriteString("status: " + status + "\n\n")
	}

	output := b.String()
	if path == "-" {
		_, err := fmt.Fprint(os.Stdout, output)
		return err
	}
	return os.WriteFile(path, []byte(output), 0o644)
}

func formatChangelogEntry(entry changelogEntry) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("%s/%s: %s -> %s\n", entry.Owner, entry.Repo, entry.Current, entry.Latest))
	if entry.Release != "" {
		b.WriteString(entry.Release)
		if !strings.HasSuffix(entry.Release, "\n") {
			b.WriteString("\n")
		}
	} else {
		b.WriteString("(no release notes)\n")
	}
	b.WriteString("\n")
	return b.String()
}

func resolvePname(text, pnameValue string) string {
	text = strings.ReplaceAll(text, "${pname}", pnameValue)
	if text == "pname" {
		return pnameValue
	}
	return text
}
