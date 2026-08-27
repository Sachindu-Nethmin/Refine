# Refine

A GitHub Actions workflow and stdlib-only Go program that automatically validates issue descriptions when issues are opened or edited. When the description is missing or incomplete, the bot classifies the issue type from the title, scans the codebase for relevant files and symbols, generates a pre-filled description, posts an explanatory comment, and pushes an audit commit to the repository.

## How it works

```
Issue opened / edited
        │
        ▼
  Classify title          ←  bug / feature / docs / perf / test / general
        │
        ▼
  Extract keywords        ←  strip stop words from title
        │
        ▼
  Scan repo tree          ←  score every code file against keywords
        │
        ▼
  Extract symbols         ←  exported funcs & types from matched files
        │
        ▼
  Run validation rules
        │
   ┌────┴────┐
   │ Valid?  │
   └────┬────┘
        │ No
        ▼
  Post comment            ←  lists failed rules + classification result
        +
  Rewrite issue body      ←  pre-filled, type-specific template with
        +                     relevant files & symbols; original text
  Push audit commit           kept in a collapsed <details> block
                          ←  audit/issues/issue-N.md committed to main
```

## Validation rules

| Rule | Description |
|------|-------------|
| `non-empty` | Body must not be blank |
| `minimum-length` | At least 80 characters of real content |
| `no-unfilled-placeholders` | No leftover `<!-- ... -->` or `[describe here]` patterns |
| `has-description-section` | Must contain a Description / Summary section |
| `has-reproduction-or-context` | Must include steps, environment, expected/actual behaviour, logs, etc. |

## Title classification

The title is scored against keyword lists to determine the issue type. The type controls which template sections are generated.

| Type | emoji | Trigger keywords |
|------|-------|-----------------|
| Bug | 🐛 | fix, error, crash, panic, broken, fail, regression, wrong… |
| Feature | ✨ | add, implement, support, request, enhance, proposal, improve… |
| Documentation | 📝 | doc, readme, guide, tutorial, typo, spelling, grammar… |
| Performance | ⚡ | slow, optimize, memory, leak, latency, cpu, throughput… |
| Test | 🧪 | test, coverage, unit, integration, flaky, spec, e2e… |
| General | 📋 | _(default when no keywords match)_ |

## Codebase scan

After classifying the title, meaningful keywords are extracted (stop words removed) and matched against every file path in the repository tree. The top 5 scoring files are selected and their content is fetched to extract exported symbols.

| Language | Symbols extracted |
|----------|------------------|
| Go | `func ExportedName(` and `type ExportedName struct/interface` |
| TypeScript / JavaScript | `export function`, `export class`, `export const`, `export interface` |
| Python | `def`, `async def`, `class` |

The matched files and symbols appear in the rewritten issue body under **Potentially Relevant Code**, giving maintainers immediate context and giving the author a prompt to confirm or correct the affected area.

## Audit commits

Every invalid issue triggers a commit to the default branch:

```
audit: issue #7 "Fix panic in AuthMiddleware" opened without proper description
```

The commit adds `audit/issues/issue-N.md` containing the issue metadata, failed rules, and the list of files identified by the codebase scan.

## Generated description example

For a title like **"Fix panic in AuthMiddleware handler"** the rewritten body looks like:

```markdown
> 🐛 Auto-generated description — based on title analysis and codebase scan.
> Please review and fill in each section accurately.

## Description

This appears to be a **bug** related to **panic in AuthMiddleware handler**.

_Describe what is happening and why it is incorrect._

## Steps to Reproduce

1.
2.
3.

## Expected Behaviour / Actual Behaviour / Environment …

## Potentially Relevant Code

- `middleware/auth.go`
- `handler/router.go`

**Exported symbols found in those files:**

- `middleware/auth.go` — `func AuthMiddleware(next http.Handler) http.Handler`
- `middleware/auth.go` — `type Claims`
- `handler/router.go`  — `func NewRouter(cfg Config) *http.ServeMux`

<details>
<summary>Original Submission (by @author)</summary>
…
</details>
```

## Usage

### Add to your repository

Copy the `.github/` folder into your repository root:

```
.github/
├── workflows/
│   └── issue-validation.yml
└── scripts/issue_validator/
    ├── main.go
    └── go.mod
```

No dependencies outside the Go standard library. No secrets to configure — the default `GITHUB_TOKEN` provided by Actions has all required permissions.

### Required permissions

```yaml
permissions:
  issues: write    # post comments, edit issue body
  contents: write  # push audit commits
```

## Adding custom validation rules

Open `.github/scripts/issue_validator/main.go` and append to the slice returned by `defaultRules()`:

```go
{
    name: "must-mention-version",
    check: func(b string) bool {
        return strings.Contains(strings.ToLower(b), "version")
    },
    message: "Please include the version you are using.",
},
```

## Project structure

```
.github/
├── workflows/
│   └── issue-validation.yml        # Trigger: issues opened + edited
└── scripts/issue_validator/
    ├── main.go                     # Classifier, scanner, validator, API client
    └── go.mod                      # No external dependencies
audit/
└── issues/
    └── issue-N.md                  # Auto-created per invalid issue
```

## Author

**Sachindu Nethmin** — [@Sachindu-Nethmin](https://github.com/Sachindu-Nethmin)

## Tests

The validator's pure logic — title classification, keyword extraction, path filtering,
file scoring and the per-language symbol extractors — is covered by unit tests:

```bash
cd .github/scripts/issue_validator
go test ./...
```

They run on every push and pull request via `.github/workflows/test.yml`.

## Review turnaround

Pull requests to this repository are reviewed **within one day**. That is a commitment by
the maintainer, not a measurement of past PRs.

## License

[MIT](LICENSE) © Sachindu Nethmin
