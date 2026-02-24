// Author: Sachindu Nethmin
// GitHub: https://github.com/Sachindu-Nethmin
// Created: 2026-02-24
// Last Modified: 2026-02-24

// issue_validator validates GitHub issue descriptions on open/edit events.
// When a description is incomplete it:
//  1. Analyses the issue title to classify the issue type and extract keywords.
//  2. Scans the repository tree to find files relevant to those keywords.
//  3. Extracts exported symbols from the matched files.
//  4. Generates a pre-filled, codebase-aware description and rewrites the issue.
//  5. Posts an explanatory comment.
//  6. Pushes an audit commit recording the event.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ─── GitHub event payload ─────────────────────────────────────────────────────

type githubEvent struct {
	Action string `json:"action"`
	Issue  struct {
		Number    int     `json:"number"`
		Title     string  `json:"title"`
		Body      *string `json:"body"`
		HTMLURL   string  `json:"html_url"`
		CreatedAt string  `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	} `json:"issue"`
	Repository struct {
		Name          string `json:"name"`
		FullName      string `json:"full_name"`
		Description   string `json:"description"`
		Language      string `json:"language"`
		DefaultBranch string `json:"default_branch"`
	} `json:"repository"`
}

func (e *githubEvent) safeBody() string {
	if e.Issue.Body == nil {
		return ""
	}
	return *e.Issue.Body
}

func (e *githubEvent) labelNames() string {
	names := make([]string, 0, len(e.Issue.Labels))
	for _, l := range e.Issue.Labels {
		names = append(names, l.Name)
	}
	return strings.Join(names, ", ")
}

// ─── Issue classification ─────────────────────────────────────────────────────

type issueClass int

const (
	classBug issueClass = iota
	classFeature
	classDocs
	classPerf
	classTest
	classGeneral
)

func (ic issueClass) String() string {
	return [...]string{"bug", "feature request", "documentation", "performance", "test", "general"}[ic]
}

func (ic issueClass) emoji() string {
	return [...]string{"🐛", "✨", "📝", "⚡", "🧪", "📋"}[ic]
}

var (
	bugKeywords     = []string{"bug", "fix", "error", "fail", "crash", "panic", "broken", "exception", "regression", "wrong", "incorrect", "unexpected", "not working", "issue"}
	featureKeywords = []string{"feature", "add", "implement", "support", "request", "enhance", "new", "allow", "enable", "proposal", "suggest", "improve", "want", "need"}
	docsKeywords    = []string{"doc", "docs", "documentation", "readme", "guide", "example", "tutorial", "comment", "typo", "spelling", "grammar"}
	perfKeywords    = []string{"perf", "performance", "slow", "fast", "optimize", "optimization", "memory", "leak", "cpu", "latency", "throughput", "speed", "bottleneck"}
	testKeywords    = []string{"test", "tests", "testing", "spec", "coverage", "unit", "integration", "e2e", "flaky", "mock"}
)

// classifyTitle returns the issueClass best matching the title.
func classifyTitle(title string) issueClass {
	lower := strings.ToLower(title)
	scores := map[issueClass]int{}
	for _, kw := range bugKeywords {
		if strings.Contains(lower, kw) {
			scores[classBug]++
		}
	}
	for _, kw := range featureKeywords {
		if strings.Contains(lower, kw) {
			scores[classFeature]++
		}
	}
	for _, kw := range docsKeywords {
		if strings.Contains(lower, kw) {
			scores[classDocs]++
		}
	}
	for _, kw := range perfKeywords {
		if strings.Contains(lower, kw) {
			scores[classPerf]++
		}
	}
	for _, kw := range testKeywords {
		if strings.Contains(lower, kw) {
			scores[classTest]++
		}
	}

	best, bestScore := classGeneral, 0
	for cls, score := range scores {
		if score > bestScore {
			best, bestScore = cls, score
		}
	}
	return best
}

// stopWords contains common English words not useful for file matching.
var stopWords = map[string]bool{
	"a": true, "an": true, "the": true, "is": true, "are": true, "was": true,
	"were": true, "be": true, "been": true, "being": true, "have": true, "has": true,
	"had": true, "do": true, "does": true, "did": true, "will": true, "would": true,
	"shall": true, "should": true, "may": true, "might": true, "can": true, "could": true,
	"to": true, "of": true, "in": true, "on": true, "at": true, "by": true, "for": true,
	"with": true, "from": true, "into": true, "about": true, "as": true, "and": true,
	"or": true, "but": true, "not": true, "it": true, "this": true, "that": true,
	"when": true, "where": true, "which": true, "who": true, "i": true, "we": true,
	"you": true, "he": true, "she": true, "they": true, "me": true, "us": true,
	"him": true, "her": true, "them": true, "after": true, "via": true, "get": true,
}

// extractKeywords pulls meaningful lowercase tokens from the title.
func extractKeywords(title string) []string {
	// Replace common separators with spaces.
	replacer := strings.NewReplacer("-", " ", "_", " ", "/", " ", ":", " ", ".", " ")
	cleaned := replacer.Replace(strings.ToLower(title))

	seen := map[string]bool{}
	var out []string
	for _, word := range strings.Fields(cleaned) {
		// Strip punctuation.
		word = strings.Trim(word, ".,!?;\"'`()")
		if len(word) < 3 || stopWords[word] {
			continue
		}
		if !seen[word] {
			seen[word] = true
			out = append(out, word)
		}
	}
	return out
}

// ─── Code context (tree scan + symbol extraction) ─────────────────────────────

type codeContext struct {
	relevantFiles []string // paths of matched files (up to 5)
	symbols       []string // exported symbols extracted from those files
	stack         string   // "go" | "node" | "python" | "unknown"
}

// codeExtensions we care about for symbol extraction.
var codeExtensions = map[string]bool{
	".go": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true,
	".py": true, ".java": true, ".cs": true, ".rb": true, ".rs": true,
}

// ignorePathPrefixes are tree paths we never want to scan.
var ignorePathPrefixes = []string{"vendor/", "node_modules/", ".git/", "dist/", "build/"}

func shouldSkipPath(path string) bool {
	for _, prefix := range ignorePathPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// scoreFile returns how many keywords appear in the file path segments.
func scoreFile(path string, keywords []string) int {
	lower := strings.ToLower(path)
	score := 0
	for _, kw := range keywords {
		if strings.Contains(lower, kw) {
			score++
		}
	}
	return score
}

// getBranchTreeSHA resolves branch → commit → tree SHA.
func (c *ghClient) getBranchTreeSHA(ctx context.Context, branch string) (headSHA, treeSHA string, err error) {
	refRaw, status, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", c.owner, c.repo, branch), nil)
	if err != nil || status != http.StatusOK {
		return "", "", fmt.Errorf("get ref: status %d: %w", status, err)
	}
	var refResp struct {
		Object struct{ SHA string `json:"sha"` } `json:"object"`
	}
	if err := json.Unmarshal(refRaw, &refResp); err != nil {
		return "", "", fmt.Errorf("parse ref: %w", err)
	}
	headSHA = refResp.Object.SHA

	commitRaw, status, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/git/commits/%s", c.owner, c.repo, headSHA), nil)
	if err != nil || status != http.StatusOK {
		return "", "", fmt.Errorf("get commit: status %d: %w", status, err)
	}
	var commitResp struct {
		Tree struct{ SHA string `json:"sha"` } `json:"tree"`
	}
	if err := json.Unmarshal(commitRaw, &commitResp); err != nil {
		return "", "", fmt.Errorf("parse commit: %w", err)
	}
	treeSHA = commitResp.Tree.SHA
	return headSHA, treeSHA, nil
}

// fetchCodeContext scans the repo tree for files relevant to the keywords,
// fetches up to 5 of them, and extracts exported symbols.
func (c *ghClient) fetchCodeContext(ctx context.Context, treeSHA string, keywords []string, rc *repoContext) codeContext {
	cc := codeContext{stack: rc.stack()}

	if len(keywords) == 0 {
		return cc
	}

	// Fetch flat list of all file paths (recursive tree).
	treeRaw, status, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/git/trees/%s?recursive=1", c.owner, c.repo, treeSHA), nil)
	if err != nil || status != http.StatusOK {
		return cc
	}

	var treeResp struct {
		Tree []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			Size int    `json:"size"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal(treeRaw, &treeResp); err != nil {
		return cc
	}

	// Score every blob file against the keywords.
	type scored struct {
		path  string
		score int
	}
	var candidates []scored
	for _, entry := range treeResp.Tree {
		if entry.Type != "blob" || shouldSkipPath(entry.Path) {
			continue
		}
		// Only examine code files.
		ext := fileExt(entry.Path)
		if !codeExtensions[ext] {
			continue
		}
		// Skip very large files (>100 KB) to avoid blowing the API timeout.
		if entry.Size > 100_000 {
			continue
		}
		if s := scoreFile(entry.Path, keywords); s > 0 {
			candidates = append(candidates, scored{entry.Path, s})
		}
	}

	// Sort by descending score, then alphabetically for determinism.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].path < candidates[j].path
	})

	// Take top 5.
	limit := 5
	if len(candidates) < limit {
		limit = len(candidates)
	}
	for _, c2 := range candidates[:limit] {
		cc.relevantFiles = append(cc.relevantFiles, c2.path)
	}

	// Fetch content of each relevant file and extract symbols.
	for _, path := range cc.relevantFiles {
		content := c.fetchFileContent(ctx, path)
		if content == "" {
			continue
		}
		ext := fileExt(path)
		syms := extractSymbols(content, ext)
		for _, s := range syms {
			cc.symbols = append(cc.symbols, fmt.Sprintf("`%s` — `%s`", path, s))
		}
	}

	// Cap symbols to avoid bloating the issue body.
	if len(cc.symbols) > 12 {
		cc.symbols = cc.symbols[:12]
	}
	return cc
}

// fetchFileContent downloads and decodes a single file from the repo.
func (c *ghClient) fetchFileContent(ctx context.Context, path string) string {
	raw, status, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/contents/%s", c.owner, c.repo, path), nil)
	if err != nil || status != http.StatusOK {
		return ""
	}
	var resp struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return ""
	}
	if resp.Encoding != "base64" {
		return resp.Content
	}
	decoded, err := base64.StdEncoding.DecodeString(
		strings.ReplaceAll(resp.Content, "\n", ""),
	)
	if err != nil {
		return ""
	}
	return string(decoded)
}

// extractSymbols does line-by-line extraction of public/exported declarations.
// It is intentionally simple: no AST, just pattern matching on common forms.
func extractSymbols(content, ext string) []string {
	var syms []string
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		var sym string
		switch ext {
		case ".go":
			sym = extractGoSymbol(trimmed)
		case ".ts", ".tsx":
			sym = extractTSSymbol(trimmed)
		case ".js", ".jsx":
			sym = extractJSSymbol(trimmed)
		case ".py":
			sym = extractPySymbol(trimmed)
		default:
			sym = extractGenericSymbol(trimmed)
		}
		if sym != "" {
			syms = append(syms, sym)
		}
	}
	return syms
}

func extractGoSymbol(line string) string {
	// Exported func: func FuncName(
	if strings.HasPrefix(line, "func ") && len(line) > 5 && isUpper(rune(line[5])) {
		// Trim the body brace if present.
		if idx := strings.Index(line, " {"); idx != -1 {
			line = line[:idx]
		}
		return line
	}
	// Exported type: type TypeName struct/interface
	if strings.HasPrefix(line, "type ") && len(line) > 5 && isUpper(rune(line[5])) {
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			return fields[0] + " " + fields[1] + " " + fields[2]
		}
	}
	return ""
}

func extractTSSymbol(line string) string {
	prefixes := []string{"export function ", "export async function ", "export class ", "export interface ", "export type ", "export const ", "export default function "}
	for _, p := range prefixes {
		if strings.HasPrefix(line, p) {
			// Clip at '(' or '{' or '=' to keep just the declaration head.
			for _, stop := range []string{"(", "{", "=", "<"} {
				if idx := strings.Index(line, stop); idx != -1 {
					line = strings.TrimSpace(line[:idx])
					break
				}
			}
			return line
		}
	}
	return ""
}

func extractJSSymbol(line string) string {
	prefixes := []string{"export function ", "export async function ", "export class ", "export const ", "export default function ", "module.exports"}
	for _, p := range prefixes {
		if strings.HasPrefix(line, p) {
			if idx := strings.IndexAny(line, "({="); idx != -1 {
				line = strings.TrimSpace(line[:idx])
			}
			return line
		}
	}
	return ""
}

func extractPySymbol(line string) string {
	if strings.HasPrefix(line, "def ") || strings.HasPrefix(line, "async def ") || strings.HasPrefix(line, "class ") {
		if idx := strings.IndexAny(line, "(:"); idx != -1 {
			return strings.TrimSpace(line[:idx])
		}
		return line
	}
	return ""
}

func extractGenericSymbol(line string) string {
	prefixes := []string{"func ", "def ", "class ", "function ", "sub ", "procedure "}
	for _, p := range prefixes {
		if strings.HasPrefix(strings.ToLower(line), p) {
			if idx := strings.IndexAny(line, "({(:"); idx != -1 {
				return strings.TrimSpace(line[:idx])
			}
			return line
		}
	}
	return ""
}

func isUpper(r rune) bool { return r >= 'A' && r <= 'Z' }

func fileExt(path string) string {
	idx := strings.LastIndex(path, ".")
	if idx == -1 {
		return ""
	}
	return path[idx:]
}

// ─── Repo context ─────────────────────────────────────────────────────────────

type repoContext struct {
	language    string
	description string
	hasGoMod    bool
	hasNodePkg  bool
	hasPyReq    bool
	readmeSrc   string
}

func (rc *repoContext) stack() string {
	switch {
	case rc.hasGoMod:
		return "go"
	case rc.hasNodePkg:
		return "node"
	case rc.hasPyReq:
		return "python"
	default:
		return "unknown"
	}
}

func (rc *repoContext) envTable() string {
	switch rc.stack() {
	case "go":
		return "| OS | |\n| Go version (`go version`) | |\n| Module version | |"
	case "node":
		return "| OS | |\n| Node version (`node -v`) | |\n| npm/yarn version | |\n| Package version | |"
	case "python":
		return "| OS | |\n| Python version (`python --version`) | |\n| Package version | |"
	default:
		return "| OS | |\n| Version | |"
	}
}

func (c *ghClient) fetchRepoContext(ctx context.Context) repoContext {
	rc := repoContext{}

	raw, status, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/contents/", c.owner, c.repo), nil)
	if err != nil || status != http.StatusOK {
		return rc
	}

	var entries []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return rc
	}

	var readmeName string
	for _, e := range entries {
		switch strings.ToLower(e.Name) {
		case "go.mod":
			rc.hasGoMod = true
		case "package.json":
			rc.hasNodePkg = true
		case "requirements.txt", "setup.py", "pyproject.toml":
			rc.hasPyReq = true
		}
		if strings.HasPrefix(strings.ToLower(e.Name), "readme") {
			readmeName = e.Name
		}
	}

	if readmeName == "" {
		return rc
	}

	raw, status, err = c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/contents/%s", c.owner, c.repo, readmeName), nil)
	if err != nil || status != http.StatusOK {
		return rc
	}

	var fileResp struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.Unmarshal(raw, &fileResp); err != nil {
		return rc
	}
	if fileResp.Encoding == "base64" {
		decoded, err := base64.StdEncoding.DecodeString(
			strings.ReplaceAll(fileResp.Content, "\n", ""),
		)
		if err == nil {
			rc.readmeSrc = string(decoded)
		}
	}
	return rc
}

// ─── GitHub API client ────────────────────────────────────────────────────────

type ghClient struct {
	token string
	owner string
	repo  string
	http  *http.Client
}

func newGHClient(token, owner, repo string) *ghClient {
	return &ghClient{
		token: token,
		owner: owner,
		repo:  repo,
		http:  &http.Client{Timeout: 20 * time.Second},
	}
}

func (c *ghClient) do(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal: %w", err)
		}
		r = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, r)
	if err != nil {
		return nil, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("execute: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read body: %w", err)
	}
	return raw, resp.StatusCode, nil
}

func (c *ghClient) postComment(ctx context.Context, issueNum int, comment string) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", c.owner, c.repo, issueNum)
	_, status, err := c.do(ctx, http.MethodPost, path, map[string]string{"body": comment})
	if err != nil {
		return err
	}
	if status != http.StatusCreated {
		return fmt.Errorf("post comment: status %d", status)
	}
	return nil
}

func (c *ghClient) updateIssueBody(ctx context.Context, issueNum int, newBody string) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", c.owner, c.repo, issueNum)
	_, status, err := c.do(ctx, http.MethodPatch, path, map[string]string{"body": newBody})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("update body: status %d", status)
	}
	return nil
}

// ─── Audit commit (Git Data API) ─────────────────────────────────────────────

func (c *ghClient) createAuditCommit(ctx context.Context, branch string, evt *githubEvent, res validationResult, cc codeContext) error {
	headSHA, treeSHA, err := c.getBranchTreeSHA(ctx, branch)
	if err != nil {
		return err
	}

	auditContent := buildAuditFile(evt, res, cc)
	blobRaw, status, err := c.do(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/%s/git/blobs", c.owner, c.repo),
		map[string]string{"content": auditContent, "encoding": "utf-8"},
	)
	if err != nil {
		return fmt.Errorf("create blob: %w", err)
	}
	if status != http.StatusCreated {
		return fmt.Errorf("create blob: status %d", status)
	}
	var blobResp struct{ SHA string `json:"sha"` }
	if err := json.Unmarshal(blobRaw, &blobResp); err != nil {
		return fmt.Errorf("parse blob: %w", err)
	}

	auditPath := fmt.Sprintf("audit/issues/issue-%d.md", evt.Issue.Number)
	newTreeRaw, status, err := c.do(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/%s/git/trees", c.owner, c.repo),
		map[string]any{
			"base_tree": treeSHA,
			"tree": []map[string]string{
				{"path": auditPath, "mode": "100644", "type": "blob", "sha": blobResp.SHA},
			},
		},
	)
	if err != nil {
		return fmt.Errorf("create tree: %w", err)
	}
	if status != http.StatusCreated {
		return fmt.Errorf("create tree: status %d", status)
	}
	var newTreeResp struct{ SHA string `json:"sha"` }
	if err := json.Unmarshal(newTreeRaw, &newTreeResp); err != nil {
		return fmt.Errorf("parse tree: %w", err)
	}

	msg := fmt.Sprintf("audit: issue #%d \"%s\" opened without proper description", evt.Issue.Number, evt.Issue.Title)
	newCommitRaw, status, err := c.do(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/%s/git/commits", c.owner, c.repo),
		map[string]any{"message": msg, "tree": newTreeResp.SHA, "parents": []string{headSHA}},
	)
	if err != nil {
		return fmt.Errorf("create commit: %w", err)
	}
	if status != http.StatusCreated {
		return fmt.Errorf("create commit: status %d", status)
	}
	var newCommitResp struct{ SHA string `json:"sha"` }
	if err := json.Unmarshal(newCommitRaw, &newCommitResp); err != nil {
		return fmt.Errorf("parse new commit: %w", err)
	}

	_, status, err = c.do(ctx, http.MethodPatch,
		fmt.Sprintf("/repos/%s/%s/git/refs/heads/%s", c.owner, c.repo, branch),
		map[string]any{"sha": newCommitResp.SHA, "force": false},
	)
	if err != nil {
		return fmt.Errorf("update ref: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("update ref: status %d", status)
	}

	log.Printf("Audit commit pushed: %s (%s)", msg, newCommitResp.SHA[:7])
	return nil
}

// ─── Validation ───────────────────────────────────────────────────────────────

type validationRule struct {
	name    string
	check   func(body string) bool
	message string
}

type validationResult struct {
	valid   bool
	missing []string
}

func defaultRules() []validationRule {
	return []validationRule{
		{
			name:    "non-empty",
			check:   func(b string) bool { return strings.TrimSpace(b) != "" },
			message: "The description is completely empty.",
		},
		{
			name:    "minimum-length",
			check:   func(b string) bool { return len(strings.TrimSpace(b)) >= 80 },
			message: "Too short (minimum 80 characters). Provide enough context for maintainers.",
		},
		{
			name: "no-unfilled-placeholders",
			check: func(b string) bool {
				markers := []string{
					"<!-- ", "[paste here]", "[describe here]", "[your description]",
					"a clear and concise description of what the bug is.",
					"a clear and concise description of what you expected",
					"add any other context about the problem here.",
				}
				lower := strings.ToLower(b)
				for _, m := range markers {
					if strings.Contains(lower, m) {
						return false
					}
				}
				return true
			},
			message: "Unfilled template placeholders detected. Replace every `<!-- ... -->` with real content.",
		},
		{
			name: "has-description-section",
			check: func(b string) bool {
				lower := strings.ToLower(b)
				for _, kw := range []string{"describe", "description", "summary", "overview", "what"} {
					if strings.Contains(lower, kw) {
						return true
					}
				}
				return false
			},
			message: "No **Description** / **Summary** section found.",
		},
		{
			name: "has-reproduction-or-context",
			check: func(b string) bool {
				lower := strings.ToLower(b)
				for _, kw := range []string{
					"steps to reproduce", "reproduce", "how to", "context",
					"environment", "version", "expected", "actual",
					"screenshot", "log", "error",
				} {
					if strings.Contains(lower, kw) {
						return true
					}
				}
				return false
			},
			message: "No reproduction steps or context. Add **Steps to Reproduce**, **Environment**, or **Expected vs Actual** behaviour.",
		},
	}
}

func validate(body string, rules []validationRule) validationResult {
	res := validationResult{valid: true}
	for _, r := range rules {
		if !r.check(body) {
			res.valid = false
			res.missing = append(res.missing, r.message)
		}
	}
	return res
}

// ─── Smart description builder ────────────────────────────────────────────────

// buildSmartDescription generates a pre-filled issue body from the title,
// the classified issue type, the codebase context, and the original (salvaged) text.
func buildSmartDescription(evt *githubEvent, cls issueClass, rc repoContext, cc codeContext) string {
	title := evt.Issue.Title
	author := evt.Issue.User.Login
	labels := evt.labelNames()
	original := strings.TrimSpace(stripHTMLComments(evt.safeBody()))

	var sb strings.Builder

	// ── header note ──
	labelLine := ""
	if labels != "" {
		labelLine = fmt.Sprintf("> **Labels:** `%s`\n>\n", labels)
	}
	sb.WriteString(fmt.Sprintf(`> %s **Auto-generated description** — based on title analysis and codebase scan.
> %sPlease review and fill in each section accurately.

---

`, cls.emoji(), labelLine))

	// ── class-specific sections ──
	topic := inferTopic(title)

	switch cls {
	case classBug:
		sb.WriteString(fmt.Sprintf("## Description\n\nThis appears to be a **bug** related to **%s**.\n\n", topic))
		sb.WriteString("_Describe what is happening and why it is incorrect._\n\n")
		sb.WriteString("## Steps to Reproduce\n\n")
		sb.WriteString("1. \n2. \n3. \n\n")
		sb.WriteString("## Expected Behaviour\n\n_What should happen?_\n\n")
		sb.WriteString("## Actual Behaviour\n\n_What actually happens? Paste error messages, stack traces, or screenshots here._\n\n")

	case classFeature:
		sb.WriteString(fmt.Sprintf("## Summary\n\nThis is a **feature request** to **%s**.\n\n", topic))
		sb.WriteString("_Explain the use case and why this would be valuable._\n\n")
		sb.WriteString("## Problem / Motivation\n\n_What problem does this solve? Who benefits?_\n\n")
		sb.WriteString("## Proposed Solution\n\n_Describe your ideal implementation or API._\n\n")
		sb.WriteString("## Alternatives Considered\n\n_Other approaches you thought about._\n\n")

	case classDocs:
		sb.WriteString(fmt.Sprintf("## Summary\n\nThis is a **documentation issue** regarding **%s**.\n\n", topic))
		sb.WriteString("## What is wrong / missing\n\n_Link to the page or section, describe the problem._\n\n")
		sb.WriteString("## Suggested Fix\n\n_What should the documentation say instead?_\n\n")

	case classPerf:
		sb.WriteString(fmt.Sprintf("## Summary\n\nThis is a **performance issue** related to **%s**.\n\n", topic))
		sb.WriteString("## Observed Behaviour\n\n_What is slow / memory-heavy? Include metrics or profiling output._\n\n")
		sb.WriteString("## Expected Behaviour\n\n_What performance level is acceptable?_\n\n")
		sb.WriteString("## Profiling / Reproduction\n\n_Steps to reproduce the slowdown or memory growth._\n\n1. \n2. \n3. \n\n")

	case classTest:
		sb.WriteString(fmt.Sprintf("## Summary\n\nThis issue relates to **test coverage or reliability** for **%s**.\n\n", topic))
		sb.WriteString("## What needs testing\n\n_Describe the scenario or code path that lacks tests._\n\n")
		sb.WriteString("## Acceptance Criteria\n\n_What does a passing test look like?_\n\n")

	default:
		sb.WriteString(fmt.Sprintf("## Description\n\nThis issue is about **%s**.\n\n", topic))
		sb.WriteString("_Please provide a clear explanation of what you need or what is happening._\n\n")
		sb.WriteString("## Additional Context\n\n_Any other relevant information._\n\n")
	}

	// ── environment (stack-aware) ──
	sb.WriteString("## Environment\n\n")
	sb.WriteString("| Field | Value |\n|-------|-------|\n")
	sb.WriteString(rc.envTable())
	sb.WriteByte('\n')

	// ── relevant code identified from codebase scan ──
	if len(cc.relevantFiles) > 0 {
		sb.WriteString("\n## Potentially Relevant Code\n\n")
		sb.WriteString("_The following files were identified by scanning the codebase against keywords in the issue title. Confirm or correct these before submitting._\n\n")
		for _, f := range cc.relevantFiles {
			sb.WriteString(fmt.Sprintf("- `%s`\n", f))
		}
		if len(cc.symbols) > 0 {
			sb.WriteString("\n**Exported symbols found in those files:**\n\n")
			for _, sym := range cc.symbols {
				sb.WriteString("- " + sym + "\n")
			}
		}
		sb.WriteByte('\n')
	}

	// ── original submission ──
	originalContent := "_No description was provided by the author._"
	if original != "" {
		originalContent = original
	}
	sb.WriteString(fmt.Sprintf(`---

<details>
<summary>Original Submission (by @%s)</summary>

%s

</details>
`, author, originalContent))

	return sb.String()
}

// inferTopic tries to produce a short human-readable topic from the title,
// stripping common verb prefixes (fix, add, implement…) and stop words.
func inferTopic(title string) string {
	lower := strings.ToLower(title)
	// Strip leading verb phrases that don't add meaning.
	verbPrefixes := []string{
		"fix ", "fixing ", "fixed ", "add ", "adding ", "added ",
		"implement ", "implementing ", "update ", "updating ",
		"improve ", "improving ", "handle ", "handling ",
		"support ", "remove ", "removing ", "refactor ", "refactoring ",
		"bug: ", "feat: ", "chore: ", "docs: ", "test: ",
	}
	for _, p := range verbPrefixes {
		if strings.HasPrefix(lower, p) {
			lower = lower[len(p):]
			title = title[len(p):]
		}
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return "the reported issue"
	}
	// Lowercase the first letter for inline use.
	runes := []rune(title)
	runes[0] = rune(strings.ToLower(string(runes[0]))[0])
	return string(runes)
}

// ─── Comment & audit builders ─────────────────────────────────────────────────

func buildComment(evt *githubEvent, res validationResult, cls issueClass) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("## %s Issue Description Incomplete — #%d\n\n", cls.emoji(), evt.Issue.Number))
	sb.WriteString(fmt.Sprintf(
		"Hi @%s! Your issue **\"%s\"** was flagged because the description does not meet this repository's minimum requirements.\n\n",
		evt.Issue.User.Login, evt.Issue.Title,
	))
	sb.WriteString("### What needs to be fixed\n\n")
	for _, m := range res.missing {
		sb.WriteString("- " + m + "\n")
	}
	sb.WriteString(fmt.Sprintf(`
### What happened automatically

- The issue was classified as a **%s**.
- The codebase was scanned for files relevant to your title.
- The issue body was **rewritten** with a pre-filled template referencing those findings.
- An **audit commit** was pushed to record this event.

Please edit the issue and fill in every section accurately.
Issues remaining incomplete for more than **7 days** may be closed without action.

---
*Posted automatically by the issue validation workflow.*
`, cls))
	return sb.String()
}

func buildAuditFile(evt *githubEvent, res validationResult, cc codeContext) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# Audit — Issue #%d\n\n", evt.Issue.Number))
	sb.WriteString("| Field   | Value |\n|---------|-------|\n")
	sb.WriteString(fmt.Sprintf("| Title   | %s |\n", evt.Issue.Title))
	sb.WriteString(fmt.Sprintf("| Author  | @%s |\n", evt.Issue.User.Login))
	sb.WriteString(fmt.Sprintf("| Created | %s |\n", evt.Issue.CreatedAt))
	sb.WriteString(fmt.Sprintf("| URL     | %s |\n\n", evt.Issue.HTMLURL))

	sb.WriteString("## Failed Validation Rules\n\n")
	for _, m := range res.missing {
		sb.WriteString("- " + m + "\n")
	}

	if len(cc.relevantFiles) > 0 {
		sb.WriteString("\n## Files Identified by Codebase Scan\n\n")
		for _, f := range cc.relevantFiles {
			sb.WriteString("- `" + f + "`\n")
		}
	}

	sb.WriteString("\n---\n*Auto-generated by the issue validation workflow.*\n")
	return sb.String()
}

func stripHTMLComments(s string) string {
	var out strings.Builder
	for {
		start := strings.Index(s, "<!--")
		if start == -1 {
			out.WriteString(s)
			break
		}
		out.WriteString(s[:start])
		end := strings.Index(s[start:], "-->")
		if end == -1 {
			break
		}
		s = s[start+end+3:]
	}
	return out.String()
}

// ─── Entrypoint ───────────────────────────────────────────────────────────────

func main() {
	log.SetFlags(0)
	log.SetPrefix("[issue-validator] ")

	ctx := context.Background()

	token := mustEnv("GITHUB_TOKEN")
	eventPath := mustEnv("GITHUB_EVENT_PATH")

	raw, err := os.ReadFile(eventPath)
	if err != nil {
		log.Fatalf("read event file: %v", err)
	}
	var evt githubEvent
	if err := json.Unmarshal(raw, &evt); err != nil {
		log.Fatalf("parse event JSON: %v", err)
	}

	if evt.Repository.FullName == "" {
		evt.Repository.FullName = mustEnv("GITHUB_REPOSITORY")
	}
	if evt.Repository.DefaultBranch == "" {
		evt.Repository.DefaultBranch = "main"
	}

	parts := strings.SplitN(evt.Repository.FullName, "/", 2)
	if len(parts) != 2 {
		log.Fatalf("unexpected repository full_name: %q", evt.Repository.FullName)
	}
	owner, repo := parts[0], parts[1]

	issueNum := evt.Issue.Number
	if issueNum == 0 {
		issueNum, err = strconv.Atoi(os.Getenv("ISSUE_NUMBER"))
		if err != nil || issueNum == 0 {
			log.Fatalf("could not determine issue number")
		}
	}

	log.Printf("Validating issue #%d: %q (author: @%s)", issueNum, evt.Issue.Title, evt.Issue.User.Login)

	result := validate(evt.safeBody(), defaultRules())
	if result.valid {
		log.Printf("Issue #%d passed all validation rules. No action needed.", issueNum)
		return
	}
	log.Printf("Issue #%d failed %d rule(s).", issueNum, len(result.missing))

	client := newGHClient(token, owner, repo)

	// Classify the title and extract search keywords.
	cls := classifyTitle(evt.Issue.Title)
	keywords := extractKeywords(evt.Issue.Title)
	log.Printf("Issue classified as: %s | keywords: %v", cls, keywords)

	// Fetch basic repo context (stack detection, README).
	rc := client.fetchRepoContext(ctx)
	rc.language = evt.Repository.Language
	rc.description = evt.Repository.Description

	// Scan the repo tree for files relevant to the title keywords.
	var cc codeContext
	_, treeSHA, treeErr := client.getBranchTreeSHA(ctx, evt.Repository.DefaultBranch)
	if treeErr != nil {
		log.Printf("Warning: could not resolve tree SHA: %v — skipping codebase scan", treeErr)
	} else {
		cc = client.fetchCodeContext(ctx, treeSHA, keywords, &rc)
		log.Printf("Codebase scan: %d relevant file(s), %d symbol(s) found", len(cc.relevantFiles), len(cc.symbols))
	}

	// 1. Post explanatory comment.
	if err := client.postComment(ctx, issueNum, buildComment(&evt, result, cls)); err != nil {
		log.Fatalf("post comment: %v", err)
	}
	log.Printf("Comment posted on issue #%d.", issueNum)

	// 2. Rewrite issue body with smart, pre-filled description.
	newBody := buildSmartDescription(&evt, cls, rc, cc)
	if err := client.updateIssueBody(ctx, issueNum, newBody); err != nil {
		log.Fatalf("update issue body: %v", err)
	}
	log.Printf("Issue #%d body rewritten with smart description.", issueNum)

	// 3. Push audit commit.
	if err := client.createAuditCommit(ctx, evt.Repository.DefaultBranch, &evt, result, cc); err != nil {
		log.Fatalf("create audit commit: %v", err)
	}
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatalf("required env var %q is not set", key)
	}
	return v
}
