package web

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	jiraWikiHeading    = regexp.MustCompile(`^\s*h([1-6])\.\s+(.*)$`)
	jiraWikiQuote      = regexp.MustCompile(`^\s*bq\.\s+(.*)$`)
	jiraWikiList       = regexp.MustCompile(`^\s*([*#]+|-)\s+(.*)$`)
	jiraWikiLink       = regexp.MustCompile(`\[([^\[\]|\n]*)\|([^\[\]\n]+)\]`)
	jiraWikiMention    = regexp.MustCompile(`\[~([^\[\]\n]+)\]`)
	jiraWikiCode       = regexp.MustCompile(`(?s)\{code(?::([^}]*))?\}(.*?)\{code\}`)
	jiraWikiNoFormat   = regexp.MustCompile(`(?s)\{noformat(?::[^}]*)?\}(.*?)\{noformat\}`)
	jiraWikiInlineCode = regexp.MustCompile(`\{\{([^\n]*?)\}\}`)
	jiraWikiColor      = regexp.MustCompile(`\{(?:color(?::[^}]*)?|anchor:[^}]*)\}`)
	jiraWikiLanguage   = regexp.MustCompile(`^[A-Za-z0-9_+#.-]+$`)
	jiraWikiTicks      = regexp.MustCompile(`[\x60]+`)
	jiraWikiToken      = regexp.MustCompile(`\x00(\d+)\x00`)
	jiraWikiBreak      = regexp.MustCompile(`[ \t]*\\\\[ \t]*`)
	jiraWikiBlank      = regexp.MustCompile(`\n{3,}`)
	jiraWikiBold       = regexp.MustCompile(`(^|[^\w*])\*([^\s*](?:[^*\n]*[^\s*])?)\*($|[^\w*])`)
	jiraWikiDelete     = regexp.MustCompile(`(^|[\s(])-([^\s-](?:[^-\n]*[^\s-])?)-($|[\s).,;:!?])`)
)

func jiraWikiMarkdown(text string) string {
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
	var literals []string
	keep := func(value string) string {
		token := "\x00" + strconv.Itoa(len(literals)) + "\x00"
		literals = append(literals, value)
		return token
	}
	ticks := func(body string, minimum int) string {
		for _, run := range jiraWikiTicks.FindAllString(body, -1) {
			minimum = max(minimum, len(run)+1)
		}
		return strings.Repeat("`", minimum)
	}
	block := func(body, lang string) string {
		body = strings.Trim(body, "\n")
		fence := ticks(body, 3)
		return "\n" + keep(fence+lang+"\n"+body+"\n"+fence) + "\n"
	}
	text = jiraWikiCode.ReplaceAllStringFunc(text, func(match string) string {
		parts := jiraWikiCode.FindStringSubmatch(match)
		lang := ""
		for _, option := range strings.Split(parts[1], "|") {
			if option = strings.TrimSpace(option); jiraWikiLanguage.MatchString(option) {
				lang = strings.ToLower(option)
				break
			}
		}
		return block(parts[2], lang)
	})
	text = jiraWikiNoFormat.ReplaceAllStringFunc(text, func(match string) string {
		return block(jiraWikiNoFormat.FindStringSubmatch(match)[1], "")
	})
	text = jiraWikiInlineCode.ReplaceAllStringFunc(text, func(match string) string {
		body := jiraWikiInlineCode.FindStringSubmatch(match)[1]
		fence := ticks(body, 1)
		if strings.HasPrefix(body, "`") || strings.HasSuffix(body, "`") {
			body = " " + body + " "
		}
		return keep(fence + body + fence)
	})
	lines := strings.Split(text, "\n")
	for index, line := range lines {
		prefix := ""
		switch {
		case jiraWikiHeading.MatchString(line):
			parts := jiraWikiHeading.FindStringSubmatch(line)
			prefix, line = strings.Repeat("#", int(parts[1][0]-'0'))+" ", parts[2]
		case jiraWikiQuote.MatchString(line):
			prefix, line = "> ", jiraWikiQuote.FindStringSubmatch(line)[1]
		case jiraWikiList.MatchString(line):
			parts := jiraWikiList.FindStringSubmatch(line)
			mark := "- "
			if strings.HasSuffix(parts[1], "#") {
				mark = "1. "
			}
			prefix, line = strings.Repeat("   ", len(parts[1])-1)+mark, parts[2]
		}
		line = jiraWikiLink.ReplaceAllStringFunc(line, func(match string) string {
			parts := jiraWikiLink.FindStringSubmatch(match)
			target, _, _ := strings.Cut(parts[2], "|")
			target = strings.TrimSpace(target)
			lower := strings.ToLower(target)
			if !strings.HasPrefix(lower, "https:") && !strings.HasPrefix(lower, "http:") &&
				!strings.HasPrefix(lower, "mailto:") && !strings.HasPrefix(lower, "ftp:") && !strings.HasPrefix(lower, "#") {
				return match
			}
			label := strings.TrimSpace(parts[1])
			if label == "" {
				label = target
			}
			return keep("[" + label + "](" + target + ")")
		})
		line = jiraWikiMention.ReplaceAllString(line, "@${1}")
		line = jiraWikiColor.ReplaceAllString(line, "")
		for range 2 {
			line = jiraWikiBold.ReplaceAllString(line, "${1}**${2}**${3}")
			line = jiraWikiDelete.ReplaceAllString(line, "${1}~~${2}~~${3}")
		}
		lines[index] = prefix + jiraWikiBreak.ReplaceAllString(line, "  \n")
	}
	text = jiraWikiBlank.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")
	text = jiraWikiToken.ReplaceAllStringFunc(text, func(token string) string {
		index, err := strconv.Atoi(token[1 : len(token)-1])
		if err == nil && index < len(literals) {
			return literals[index]
		}
		return token
	})
	return strings.Trim(text, "\n")
}
