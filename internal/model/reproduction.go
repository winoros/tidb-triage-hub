package model

import (
	"regexp"
	"strings"
)

var reproHeading = regexp.MustCompile(`(?i)^(?:[0-9]+[.)]\s*)?(?:minimal reproduc(?:e|tion)(?: steps?)?|reproduce|reproduction(?: to verify)?|steps to reproduce|how to reproduce|what did you do\??|(?:最小|可)?复现步骤)(?:\s*\(required\))?[：:]?$`)

// Older TiDB templates used numbered questions without Markdown headings.
var numberedQuestion = regexp.MustCompile(`(?i)^[2-9][.)]\s*(?:what did you (?:expect|see)|what version|what is your tidb version|what is the version)\b`)

// ReproductionSteps returns the reporter's Markdown from the reproduction section.
func ReproductionSteps(body string) string {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	start, level := -1, 0
	numbered := false
	var fence string
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if fence != "" {
			if len(line) >= len(fence) && strings.Trim(line, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fence = line[:len(line)-len(strings.TrimLeft(line, line[:1]))]
			continue
		}
		title := strings.TrimLeft(line, "#")
		depth := len(line) - len(title)
		if depth == 0 {
			question := strings.Trim(line, "*")
			if numbered && numberedQuestion.MatchString(question) {
				lines = lines[:i]
				break
			}
			if start < 0 && strings.HasPrefix(question, "1.") && reproHeading.MatchString(question) {
				start, level, numbered = i+1, 1, true
			}
			continue
		}
		if depth > 6 || !strings.HasPrefix(title, " ") {
			continue
		}
		if start >= 0 && depth <= level {
			lines = lines[:i]
			break
		}
		if start < 0 && reproHeading.MatchString(strings.TrimSpace(title)) {
			start, level = i+1, depth
		}
	}
	if start < 0 {
		return ""
	}
	steps := strings.TrimSpace(strings.Join(lines[start:], "\n"))
	return strings.TrimSpace(strings.TrimPrefix(steps, "<!-- a step by step guide for reproducing the bug. -->"))
}
