// Author: Sachindu Nethmin
// GitHub: https://github.com/Sachindu-Nethmin
// Created: 2026-02-24
// Last Modified: 2026-02-24

// issue_validator is a GitHub Actions compatible CLI that inspects a newly
// opened (or edited) issue, checks whether the description is properly filled,
// and — when it is not — posts an explanatory comment and rewrites the issue
// body with a clean template populated from whatever data is available.
package main

import (
	"bytes"
	"context"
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

// ─── Domain types ────────────────────────────────────────────────────────────

// ValidationRule describes a single check applied to an issue body.
type ValidationRule struct {
	Name    string
	Check   func(body string) bool
	Message string // Human-readable explanation of what is missing.
}

// ValidationResult holds the aggregate outcome of all rules.
type ValidationResult struct {
	Valid   bool
	Missing []string // Names of failed rules.
}

// ─── GitHub API client (stdlib only) ─────────────────────────────────────────

type ghClient struct {
	token  string
	owner  string
	repo   string
	http   *http.Client
}

func newGHClient(token, owner, repo string) *ghClient {
	return &ghClient{
		token: token,
		owner: owner,
		repo:  repo,
		http:  &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *ghClient) do(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal request: %w", err)
		}
		r = bytes.NewReader(b)
	}

	url := "https://api.github.com" + path
	req, err := http.NewRequestWithContext(ctx, method, url, r)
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
		return nil, 0, fmt.Errorf("execute request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read response: %w", err)
	}
	return raw, resp.StatusCode, nil
}

// postComment adds a comment to the given issue number.
func (c *ghClient) postComment(ctx context.Context, issueNum int, comment string) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", c.owner, c.repo, issueNum)
	payload := map[string]string{"body": comment}
	_, status, err := c.do(ctx, http.MethodPost, path, payload)
	if err != nil {
		return err
	}
	if status != http.StatusCreated {
		return fmt.Errorf("unexpected status %d while posting comment", status)
	}
	return nil
}

// updateIssueBody rewrites the body of the given issue.
func (c *ghClient) updateIssueBody(ctx context.Context, issueNum int, newBody string) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", c.owner, c.repo, issueNum)
	payload := map[string]string{"body": newBody}
	_, status, err := c.do(ctx, http.MethodPatch, path, payload)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("unexpected status %d while updating issue body", status)
	}
	return nil
}

// ─── Validation rules ─────────────────────────────────────────────────────────

// defaultRules returns the set of checks every issue must pass.
// Add or remove rules here to tune what counts as "properly filled".
func defaultRules() []ValidationRule {
	return []ValidationRule{
		{
			Name: "non-empty",
			Check: func(body string) bool {
				return strings.TrimSpace(body) != ""
			},
			Message: "The description is completely empty.",
		},
		{
			Name: "minimum-length",
			Check: func(body string) bool {
				return len(strings.TrimSpace(body)) >= 80
			},
			Message: "The description is too short (minimum 80 characters). Please provide enough context.",
		},
		{
			Name: "no-unfilled-placeholders",
			Check: func(body string) bool {
				// Common template placeholder patterns that indicate the user
				// did not actually fill in the issue template.
				placeholders := []string{
					"<!-- ", "[ ] ", "[paste here]",
					"[describe here]", "[your description]",
					"A clear and concise description of what the bug is.",
					"A clear and concise description of what you expected to happen.",
					"Add any other context about the problem here.",
				}
				lower := strings.ToLower(body)
				for _, p := range placeholders {
					if strings.Contains(lower, strings.ToLower(p)) {
						return false
					}
				}
				return true
			},
			Message: "The description still contains unfilled template placeholders. Please replace them with real content.",
		},
		{
			Name: "has-description-section",
			Check: func(body string) bool {
				lower := strings.ToLower(body)
				// Accepts common section header variants.
				keywords := []string{"describe", "description", "summary", "overview", "what"}
				for _, kw := range keywords {
					if strings.Contains(lower, kw) {
						return true
					}
				}
				return false
			},
			Message: "No description section found. Include a **Description** or **Summary** section explaining the issue.",
		},
		{
			Name: "has-reproduction-or-context",
			Check: func(body string) bool {
				lower := strings.ToLower(body)
				keywords := []string{
					"steps to reproduce", "reproduce", "how to", "context",
					"environment", "version", "expected", "actual",
					"screenshot", "log", "error",
				}
				for _, kw := range keywords {
					if strings.Contains(lower, kw) {
						return true
					}
				}
				return false
			},
			Message: "No reproduction steps or context found. Add **Steps to Reproduce**, **Environment**, or **Expected vs Actual** behaviour.",
		},
	}
}

// validate runs all rules against the body and returns the result.
func validate(body string, rules []ValidationRule) ValidationResult {
	result := ValidationResult{Valid: true}
	for _, rule := range rules {
		if !rule.Check(body) {
			result.Valid = false
			result.Missing = append(result.Missing, rule.Message)
		}
	}
	return result
}

// ─── Template generation ──────────────────────────────────────────────────────

// buildFilledTemplate constructs a proper issue template, re-using whatever
// content could be salvaged from the original body.
func buildFilledTemplate(title, originalBody, author string) string {
	// Try to salvage any free-text the user did write.
	salvaged := strings.TrimSpace(originalBody)
	// Strip common markdown comment blocks (<!-- ... -->) which are unfilled.
	var cleaned strings.Builder
	for _, line := range strings.Split(salvaged, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "<!--") || strings.HasPrefix(trimmed, "-->") {
			continue
		}
		cleaned.WriteString(line)
		cleaned.WriteByte('\n')
	}
	salvaged = strings.TrimSpace(cleaned.String())

	existingContent := "_No description provided by the author._"
	if salvaged != "" {
		existingContent = salvaged
	}

	return fmt.Sprintf(`## Summary

> **Note:** This description was auto-reformatted because the original submission did not meet the repository's issue guidelines. The author's original content is preserved in the **Original Submission** section below.

_Please edit this issue and fill in each section properly._

---

## Description

<!-- Provide a clear and concise description of the issue. -->


## Steps to Reproduce

<!-- List the exact steps someone else would need to follow to observe the problem. -->

1.
2.
3.

## Expected Behaviour

<!-- What should happen? -->


## Actual Behaviour

<!-- What actually happens? Include error messages, stack traces, or screenshots. -->


## Environment

| Field       | Value |
|-------------|-------|
| OS          |       |
| Go version  |       |
| Module version |    |

## Additional Context

<!-- Any other information that might be useful. -->


---

<details>
<summary>Original Submission (by @%s)</summary>

%s

</details>
`, author, existingContent)
}

// ─── Comment text ─────────────────────────────────────────────────────────────

func buildComment(title string, result ValidationResult) string {
	var sb strings.Builder

	sb.WriteString("## Issue Description Incomplete\n\n")
	sb.WriteString("Hi there! Your issue **\"")
	sb.WriteString(title)
	sb.WriteString("\"** was flagged because the description does not meet this repository's minimum requirements.\n\n")
	sb.WriteString("### What needs to be fixed\n\n")
	for _, msg := range result.Missing {
		sb.WriteString("- ")
		sb.WriteString(msg)
		sb.WriteByte('\n')
	}
	sb.WriteString(`
### What happens next

The issue body has been **automatically reformatted** with a standard template.
Your original content is preserved in the collapsed *Original Submission* section at the bottom.

Please edit the issue and fill in **each section** of the template with real information.
Issues that remain incomplete for more than **7 days** may be closed without action.

Thank you for contributing!

---
*This comment was posted automatically by the issue validation workflow.*
`)
	return sb.String()
}

// ─── Entrypoint ───────────────────────────────────────────────────────────────

func main() {
	log.SetFlags(0)
	log.SetPrefix("[issue-validator] ")

	ctx := context.Background()

	token := mustEnv("GITHUB_TOKEN")
	rawRepo := mustEnv("GITHUB_REPOSITORY") // "owner/repo"
	issueNumStr := mustEnv("ISSUE_NUMBER")
	issueTitle := os.Getenv("ISSUE_TITLE")
	issueBody := os.Getenv("ISSUE_BODY")
	issueAuthor := os.Getenv("ISSUE_AUTHOR")

	parts := strings.SplitN(rawRepo, "/", 2)
	if len(parts) != 2 {
		log.Fatalf("GITHUB_REPOSITORY must be in 'owner/repo' format, got: %s", rawRepo)
	}
	owner, repo := parts[0], parts[1]

	issueNum, err := strconv.Atoi(issueNumStr)
	if err != nil {
		log.Fatalf("invalid ISSUE_NUMBER %q: %v", issueNumStr, err)
	}

	log.Printf("Validating issue #%d: %q", issueNum, issueTitle)

	result := validate(issueBody, defaultRules())
	if result.Valid {
		log.Printf("Issue #%d passed all validation rules. No action needed.", issueNum)
		return
	}

	log.Printf("Issue #%d failed %d rule(s): %v", issueNum, len(result.Missing), result.Missing)

	client := newGHClient(token, owner, repo)

	// 1. Post explanatory comment.
	comment := buildComment(issueTitle, result)
	if err := client.postComment(ctx, issueNum, comment); err != nil {
		log.Fatalf("post comment: %v", err)
	}
	log.Printf("Posted validation comment on issue #%d", issueNum)

	// 2. Rewrite the issue body with a filled template.
	newBody := buildFilledTemplate(issueTitle, issueBody, issueAuthor)
	if err := client.updateIssueBody(ctx, issueNum, newBody); err != nil {
		log.Fatalf("update issue body: %v", err)
	}
	log.Printf("Rewrote issue #%d body with standard template", issueNum)
}

// mustEnv returns the value of an env var or exits with a clear error.
func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatalf("required environment variable %q is not set", key)
	}
	return v
}
