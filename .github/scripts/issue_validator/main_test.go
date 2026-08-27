package main

import (
	"reflect"
	"testing"
)

func TestClassifyTitle(t *testing.T) {
	cases := []struct {
		title string
		want  issueClass
	}{
		{"Crash on startup when config is missing", classBug},
		{"App panics with a nil pointer exception", classBug},
		{"Documentation typo in the README install guide", classDocs},
		{"Optimize the slow query, latency is a bottleneck", classPerf},
		{"Flaky integration test needs a mock", classTest},
		{"Rename the widget", classGeneral},
	}
	for _, c := range cases {
		if got := classifyTitle(c.title); got != c.want {
			t.Errorf("classifyTitle(%q) = %v, want %v", c.title, got, c.want)
		}
	}
}

func TestClassifyTitleIsCaseInsensitive(t *testing.T) {
	if classifyTitle("CRASH ON STARTUP") != classifyTitle("crash on startup") {
		t.Error("classification changed with the case of the title")
	}
}

// Every class must have a name and an emoji: String() and emoji() index fixed arrays,
// so a class added without extending both panics at runtime rather than failing here.
func TestEveryClassHasLabelAndEmoji(t *testing.T) {
	for _, ic := range []issueClass{classBug, classFeature, classDocs, classPerf, classTest, classGeneral} {
		if ic.String() == "" {
			t.Errorf("class %d has no name", ic)
		}
		if ic.emoji() == "" {
			t.Errorf("class %d has no emoji", ic)
		}
	}
}

func TestExtractKeywords(t *testing.T) {
	got := extractKeywords("Fix the login/session handler after a timeout")
	want := []string{"fix", "login", "session", "handler", "timeout"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("extractKeywords = %v, want %v", got, want)
	}
}

func TestExtractKeywordsDropsShortWordsAndDuplicates(t *testing.T) {
	got := extractKeywords("Cache the cache in a CACHE")
	if !reflect.DeepEqual(got, []string{"cache"}) {
		t.Errorf("expected one deduplicated keyword, got %v", got)
	}
}

func TestExtractKeywordsStripsPunctuation(t *testing.T) {
	for _, kw := range extractKeywords(`Handle "quoted" values, (parens) and trailing dots.`) {
		for _, r := range `".,()` {
			if len(kw) > 0 && (rune(kw[0]) == r || rune(kw[len(kw)-1]) == r) {
				t.Errorf("keyword %q kept punctuation", kw)
			}
		}
	}
}

func TestShouldSkipPath(t *testing.T) {
	skip := []string{"vendor/pkg/x.go", "node_modules/left-pad/index.js", "dist/bundle.js", "build/out.o", ".git/config"}
	keep := []string{"src/index.js", "internal/vendorlist/x.go", "cmd/build/main.go"}
	for _, p := range skip {
		if !shouldSkipPath(p) {
			t.Errorf("shouldSkipPath(%q) = false, want true", p)
		}
	}
	for _, p := range keep {
		if shouldSkipPath(p) {
			t.Errorf("shouldSkipPath(%q) = true, want false", p)
		}
	}
}

func TestScoreFileCountsMatchingKeywords(t *testing.T) {
	keywords := []string{"login", "session"}
	if got := scoreFile("src/auth/login_session.go", keywords); got != 2 {
		t.Errorf("score = %d, want 2", got)
	}
	if got := scoreFile("src/auth/LOGIN.go", keywords); got != 1 {
		t.Errorf("score should be case-insensitive, got %d", got)
	}
	if got := scoreFile("docs/readme.md", keywords); got != 0 {
		t.Errorf("score = %d, want 0", got)
	}
}

func TestFileExt(t *testing.T) {
	cases := map[string]string{
		"main.go":          ".go",
		"src/app.test.tsx": ".tsx",
		"Makefile":         "",
		"archive.tar.gz":   ".gz",
		// A leading dot with no real extension returns the whole path rather than "".
		// Harmless where it is used — the result is only looked up in codeExtensions,
		// which it never matches — so this pins the behaviour rather than calling it right.
		".github/dependabot": ".github/dependabot",
	}
	for path, want := range cases {
		if got := fileExt(path); got != want {
			t.Errorf("fileExt(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestExtractGoSymbol(t *testing.T) {
	cases := map[string]string{
		"func Exported(a int) error {": "func Exported(a int) error",
		"type Config struct {":         "type Config struct",
		"func unexported() {":          "",
		"type config struct {":         "",
		"// func Commented() {":        "",
	}
	for line, want := range cases {
		if got := extractGoSymbol(line); got != want {
			t.Errorf("extractGoSymbol(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestExtractTSSymbol(t *testing.T) {
	cases := map[string]string{
		"export function parse(input: string) {": "export function parse",
		"export class Client {":                  "export class Client",
		"export interface Options {":             "export interface Options",
		"function notExported() {":               "",
		"const x = 1":                            "",
	}
	for line, want := range cases {
		if got := extractTSSymbol(line); got != want {
			t.Errorf("extractTSSymbol(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestExtractPySymbol(t *testing.T) {
	cases := map[string]string{
		"def handler(request):": "def handler",
		"async def main():":     "async def main",
		"class Widget:":         "class Widget",
		"x = 1":                 "",
	}
	for line, want := range cases {
		if got := extractPySymbol(line); got != want {
			t.Errorf("extractPySymbol(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestIsUpper(t *testing.T) {
	for _, r := range "AZM" {
		if !isUpper(r) {
			t.Errorf("isUpper(%q) = false", r)
		}
	}
	for _, r := range "az9_(" {
		if isUpper(r) {
			t.Errorf("isUpper(%q) = true", r)
		}
	}
}
