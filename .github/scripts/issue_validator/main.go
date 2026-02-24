// Author: Sachindu Nethmin
// GitHub: https://github.com/Sachindu-Nethmin
// Created: 2026-02-24
// Last Modified: 2026-02-24

// issue_validator validates GitHub issue descriptions on open/edit events.
// When a description is incomplete it:
//  1. Posts an explanatory comment listing every failed rule.
//  2. Rewrites the issue body with a codebase-aware template.
//  3. Creates a git commit in the repo recording the audit event.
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
		Body      *string `json:"body"` // pointer: GitHub sends null when empty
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

// safeBody returns the issue body as a plain string, treating null as "".
func (e *githubEvent) safeBody() string {
	if e.Issue.Body == nil {
		return ""
	}
	return *e.Issue.Body
}

// labelNames returns a comma-separated list of issue label names.
func (e *githubEvent) labelNames() string {
	names := make([]string, 0, len(e.Issue.Labels))
	for _, l := range e.Issue.Labels {
		names = append(names, l.Name)
	}
	return strings.Join(names, ", ")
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
					"<!-- ", "[paste here]", "[describe here]",
					"[your description]",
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

// ─── GitHub API client (stdlib only) ─────────────────────────────────────────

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

// postComment adds a comment to an issue.
func (c *ghClient) postComment(ctx context.Context, issueNum int, comment string) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", c.owner, c.repo, issueNum)
	_, status, err := c.do(ctx, http.MethodPost, path, map[string]string{"body": comment})
	if err != nil {
		return err
	}
	if status != http.StatusCreated {
		return fmt.Errorf("post comment: unexpected status %d", status)
	}
	return nil
}

// updateIssueBody rewrites the issue body.
func (c *ghClient) updateIssueBody(ctx context.Context, issueNum int, newBody string) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", c.owner, c.repo, issueNum)
	_, status, err := c.do(ctx, http.MethodPatch, path, map[string]string{"body": newBody})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("update body: unexpected status %d", status)
	}
	return nil
}

// ─── Repo context (used to build the template) ────────────────────────────────

type repoContext struct {
	language    string // primary language from GitHub
	description string // repo description
	hasGoMod    bool
	hasNodePkg  bool
	hasPyReq    bool
	readmeSrc   string // raw README content (trimmed)
}

// fetchRepoContext reads the root file listing and README to understand the project.
func (c *ghClient) fetchRepoContext(ctx context.Context) repoContext {
	rc := repoContext{}

	// Root directory listing.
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

	// Fetch README content (base64-encoded by GitHub).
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

// ─── Commit creation (Git Data API) ──────────────────────────────────────────

// createAuditCommit writes audit/issues/issue-{N}.md and pushes a commit.
func (c *ghClient) createAuditCommit(ctx context.Context, branch string, evt *githubEvent, res validationResult) error {
	// 1. Current branch HEAD SHA.
	refRaw, status, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", c.owner, c.repo, branch), nil)
	if err != nil {
		return fmt.Errorf("get ref: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("get ref: status %d", status)
	}
	var refResp struct {
		Object struct{ SHA string `json:"sha"` } `json:"object"`
	}
	if err := json.Unmarshal(refRaw, &refResp); err != nil {
		return fmt.Errorf("parse ref: %w", err)
	}
	headSHA := refResp.Object.SHA

	// 2. Get tree SHA from the HEAD commit.
	commitRaw, status, err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/%s/git/commits/%s", c.owner, c.repo, headSHA), nil)
	if err != nil {
		return fmt.Errorf("get commit: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("get commit: status %d", status)
	}
	var commitResp struct {
		Tree struct{ SHA string `json:"sha"` } `json:"tree"`
	}
	if err := json.Unmarshal(commitRaw, &commitResp); err != nil {
		return fmt.Errorf("parse commit: %w", err)
	}
	treeSHA := commitResp.Tree.SHA

	// 3. Create a blob with the audit file content.
	auditContent := buildAuditFile(evt, res)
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

	// 4. Create a new tree referencing the blob.
	auditPath := fmt.Sprintf("audit/issues/issue-%d.md", evt.Issue.Number)
	newTreeRaw, status, err := c.do(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/%s/git/trees", c.owner, c.repo),
		map[string]any{
			"base_tree": treeSHA,
			"tree": []map[string]string{
				{
					"path": auditPath,
					"mode": "100644",
					"type": "blob",
					"sha":  blobResp.SHA,
				},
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

	// 5. Create the commit.
	msg := fmt.Sprintf(
		"audit: issue #%d \"%s\" opened without proper description",
		evt.Issue.Number,
		evt.Issue.Title,
	)
	newCommitRaw, status, err := c.do(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/%s/git/commits", c.owner, c.repo),
		map[string]any{
			"message": msg,
			"tree":    newTreeResp.SHA,
			"parents": []string{headSHA},
		},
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

	// 6. Fast-forward the branch ref.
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

// ─── Text builders ────────────────────────────────────────────────────────────

// buildAuditFile returns the markdown content stored in audit/issues/issue-N.md.
func buildAuditFile(evt *githubEvent, res validationResult) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# Audit — Issue #%d\n\n", evt.Issue.Number))
	sb.WriteString(fmt.Sprintf("| Field   | Value |\n|---------|-------|\n"))
	sb.WriteString(fmt.Sprintf("| Title   | %s |\n", evt.Issue.Title))
	sb.WriteString(fmt.Sprintf("| Author  | @%s |\n", evt.Issue.User.Login))
	sb.WriteString(fmt.Sprintf("| Created | %s |\n", evt.Issue.CreatedAt))
	sb.WriteString(fmt.Sprintf("| URL     | %s |\n\n", evt.Issue.HTMLURL))
	sb.WriteString("## Failed validation rules\n\n")
	for _, m := range res.missing {
		sb.WriteString("- " + m + "\n")
	}
	sb.WriteString("\n---\n")
	sb.WriteString("*Auto-generated by the issue validation workflow.*\n")
	return sb.String()
}

// buildTemplate generates the issue body template, filling in known context.
func buildTemplate(evt *githubEvent, rc repoContext) string {
	// Determine environment hints from the codebase.
	envRows := ""
	switch {
	case rc.hasGoMod:
		envRows = "| OS | |\n| Go version (`go version`) | |\n| Module version | |"
	case rc.hasNodePkg:
		envRows = "| OS | |\n| Node version (`node -v`) | |\n| npm/yarn version | |\n| Package version | |"
	case rc.hasPyReq:
		envRows = "| OS | |\n| Python version (`python --version`) | |\n| Package version | |"
	default:
		envRows = "| OS | |\n| Version | |"
	}

	labels := evt.labelNames()
	labelNote := ""
	if labels != "" {
		labelNote = fmt.Sprintf("\n> Labels: `%s`\n", labels)
	}

	// Salvage any real text the author wrote.
	salvaged := stripHTMLComments(evt.safeBody())
	originalSection := "_No description provided by the author._"
	if strings.TrimSpace(salvaged) != "" {
		originalSection = strings.TrimSpace(salvaged)
	}

	return fmt.Sprintf(`## Summary
%s
> **Note:** This description was auto-reformatted because it did not meet the
> repository's issue guidelines. Your original text is in the **Original Submission**
> section below. Please edit each section with the real information.

---

## Description

<!-- A clear and concise description of the issue. What is happening? -->


## Steps to Reproduce

<!-- Exact steps another person must follow to see the problem. -->

1.
2.
3.

## Expected Behaviour

<!-- What should happen? -->


## Actual Behaviour

<!-- What actually happens? Include error messages, logs, or screenshots. -->


## Environment

| Field | Value |
|-------|-------|
%s

## Additional Context

<!-- Any other information that might be helpful. -->


---

<details>
<summary>Original Submission (by @%s)</summary>

%s

</details>
`, labelNote, envRows, evt.Issue.User.Login, originalSection)
}

// buildComment returns the bot comment explaining the validation failures.
func buildComment(evt *githubEvent, res validationResult) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("## Issue Description Incomplete — #%d\n\n", evt.Issue.Number))
	sb.WriteString(fmt.Sprintf(
		"Hi @%s! Your issue **\"%s\"** was flagged because the description does not meet this repository's minimum requirements.\n\n",
		evt.Issue.User.Login, evt.Issue.Title,
	))
	sb.WriteString("### What needs to be fixed\n\n")
	for _, m := range res.missing {
		sb.WriteString("- " + m + "\n")
	}
	sb.WriteString(`
### What happened automatically

- The issue body was **rewritten** with a standard template (your original text is preserved in a collapsed section at the bottom).
- An **audit commit** was pushed to the repository recording this event.

Please edit the issue and fill in every section.
Issues that remain incomplete for more than **7 days** may be closed without action.

---
*Posted automatically by the issue validation workflow.*
`)
	return sb.String()
}

// stripHTMLComments removes `<!-- ... -->` blocks from s.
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

	// Parse the full GitHub event payload from the file Actions provides.
	raw, err := os.ReadFile(eventPath)
	if err != nil {
		log.Fatalf("read event file %q: %v", eventPath, err)
	}
	var evt githubEvent
	if err := json.Unmarshal(raw, &evt); err != nil {
		log.Fatalf("parse event JSON: %v", err)
	}

	// Fallback: derive owner/repo from GITHUB_REPOSITORY if the event payload
	// omits the repository block (shouldn't happen, but be defensive).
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
		// Last-ditch fallback from env.
		issueNum, err = strconv.Atoi(os.Getenv("ISSUE_NUMBER"))
		if err != nil || issueNum == 0 {
			log.Fatalf("could not determine issue number from event payload")
		}
	}

	log.Printf("Validating issue #%d: %q (author: @%s)",
		issueNum, evt.Issue.Title, evt.Issue.User.Login)

	body := evt.safeBody()
	result := validate(body, defaultRules())

	if result.valid {
		log.Printf("Issue #%d passed all validation rules. No action needed.", issueNum)
		return
	}

	log.Printf("Issue #%d failed %d rule(s).", issueNum, len(result.missing))

	client := newGHClient(token, owner, repo)

	// Fetch codebase context to generate a relevant template.
	rc := client.fetchRepoContext(ctx)
	rc.language = evt.Repository.Language
	rc.description = evt.Repository.Description

	// 1. Post an explanatory comment.
	comment := buildComment(&evt, result)
	if err := client.postComment(ctx, issueNum, comment); err != nil {
		log.Fatalf("post comment: %v", err)
	}
	log.Printf("Posted validation comment on issue #%d.", issueNum)

	// 2. Rewrite the issue body with a codebase-aware template.
	newBody := buildTemplate(&evt, rc)
	if err := client.updateIssueBody(ctx, issueNum, newBody); err != nil {
		log.Fatalf("update issue body: %v", err)
	}
	log.Printf("Rewrote issue #%d body with codebase-aware template.", issueNum)

	// 3. Push an audit commit recording the event.
	if err := client.createAuditCommit(ctx, evt.Repository.DefaultBranch, &evt, result); err != nil {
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
