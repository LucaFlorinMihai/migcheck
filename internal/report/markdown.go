package report

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/LucaFlorinMihai/migcheck/internal/estimate"
)

// renderMarkdown renders r as a pull request comment. The author of the pull
// request chooses the file name, the SQL and the names in the database, so those,
// and the errors, warnings and hints that may quote them, go in code blocks and
// code spans: nothing in them is read as Markdown or mentions anyone.
func renderMarkdown(r estimate.Result) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s %s\n", r.Status, codeSpan(r.Migration))
	if r.Status == estimate.StatusFails {
		if r.FailedSQL != "" {
			b.WriteString("\n" + codeBlock("sql", r.FailedSQL))
		}
		if r.Error != "" {
			b.WriteString("\nError:\n\n" + codeBlock("", r.Error))
		}
	} else {
		for _, s := range r.Statements {
			b.WriteString("\n" + codeBlock("sql", s.SQL) + "\n")
			for _, d := range details(s, codeSpan) {
				fmt.Fprintf(&b, "- %s: %s\n", d.label, d.value)
			}
		}
	}

	paragraph := func(text string) {
		b.WriteString("\n" + text + "\n")
	}
	if r.Hint != "" {
		paragraph("Hint: " + codeSpan(r.Hint))
	}
	if r.Load != nil {
		paragraph("Delayed: " + delayed(*r.Load))
	}
	for _, warning := range warnings(r) {
		paragraph("Warning: " + codeSpan(warning))
	}
	if r.Status != estimate.StatusFails {
		paragraph(syntheticData)
	}
	return []byte(b.String())
}

// lineEndings turns the other line endings of Markdown into "\n".
var lineEndings = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// codeBlock fences content with more backticks than it contains in a row.
func codeBlock(language, content string) string {
	content = lineEndings.Replace(content)
	fence := strings.Repeat("`", max(longestBackticks(content)+1, 3))
	return fence + language + "\n" + content + "\n" + fence + "\n"
}

var controls = regexp.MustCompile(`\p{Cc}+`)

// codeSpan is codeBlock for text inside a line. A newline would end the line and
// the span with it, so control characters become spaces.
func codeSpan(content string) string {
	content = controls.ReplaceAllString(content, " ")
	n := longestBackticks(content)
	if n == 0 {
		return "`" + content + "`"
	}
	fence := strings.Repeat("`", n+1)
	// The spaces keep a backtick at either end apart from the fence.
	if strings.HasPrefix(content, "`") || strings.HasSuffix(content, "`") {
		content = " " + content + " "
	}
	return fence + content + fence
}

// longestBackticks returns the length of the longest run of backticks in s.
func longestBackticks(s string) int {
	longest, run := 0, 0
	for _, c := range s {
		if c != '`' {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	return longest
}
