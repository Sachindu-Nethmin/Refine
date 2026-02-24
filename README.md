# Refine

A GitHub Actions workflow and stdlib-only Go program that automatically validates issue descriptions when issues are opened or edited. If the description is incomplete, the bot posts an explanatory comment and rewrites the issue body with a clean template — preserving the author's original content.

## How it works

```
Issue opened / edited
        │
        ▼
  Run Go validator
        │
   ┌────┴────┐
   │ Valid?  │
   └────┬────┘
        │ No
        ▼
  Post comment          ←  lists every failed rule in plain English
        +
  Rewrite issue body    ←  injects standard template; original text
                            kept in a collapsed <details> block
```

## Validation rules

| Rule | Description |
|------|-------------|
| `non-empty` | Body must not be blank |
| `minimum-length` | At least 80 characters of real content |
| `no-unfilled-placeholders` | No leftover `<!-- ... -->` or `[describe here]` patterns |
| `has-description-section` | Must contain a Description / Summary section |
| `has-reproduction-or-context` | Must include steps, environment, expected/actual behaviour, logs, etc. |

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

No dependencies outside the Go standard library. No secrets to configure beyond the default `GITHUB_TOKEN` that Actions provides automatically.

### Required permissions

The workflow requests the minimum permissions needed:

```yaml
permissions:
  issues: write
  contents: read
```

## Adding custom rules

Open `.github/scripts/issue_validator/main.go` and append to the slice returned by `defaultRules()`:

```go
{
    Name: "must-mention-version",
    Check: func(body string) bool {
        return strings.Contains(strings.ToLower(body), "version")
    },
    Message: "Please include the version you are using.",
},
```

## Project structure

```
.github/
├── workflows/
│   └── issue-validation.yml      # Workflow trigger (opened + edited events)
└── scripts/issue_validator/
    ├── main.go                   # Validator logic + GitHub API client
    └── go.mod                    # Module definition (no external deps)
```

## Author

**Sachindu Nethmin** — [@Sachindu-Nethmin](https://github.com/Sachindu-Nethmin)
