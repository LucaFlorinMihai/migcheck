package report

import (
	"fmt"
	"strings"

	"migcheck/internal/estimate"
)

// renderMarkdown renders r as a pull request comment. SQL and errors go in code
// blocks, so that nothing in them is read as Markdown or mentions anyone.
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
			for _, d := range details(s) {
				fmt.Fprintf(&b, "- %s: %s\n", d.label, d.value)
			}
		}
	}

	paragraph := func(text string) {
		b.WriteString("\n" + text + "\n")
	}
	if r.Hint != "" {
		paragraph("Hint: " + r.Hint)
	}
	if r.Load != nil {
		paragraph("Delayed: " + delayed(*r.Load))
	}
	for _, warning := range warnings(r) {
		paragraph("Warning: " + warning)
	}
	if r.Status != estimate.StatusFails {
		paragraph(syntheticData)
	}
	return []byte(b.String())
}

// codeBlock fences content with more backticks than it contains in a row.
func codeBlock(language, content string) string {
	fence := strings.Repeat("`", max(longestBackticks(content)+1, 3))
	return fence + language + "\n" + content + "\n" + fence + "\n"
}

// codeSpan is codeBlock for text inside a line.
func codeSpan(content string) string {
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
