package web

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	jiraWikiImage          = regexp.MustCompile(`!([^!\s|][^!|\n]*?)(?:\|[^!\n]*)?!`)
	jiraWikiImageExtension = regexp.MustCompile(`(?i)\.(png|jpe?g|gif|bmp|webp|svg)$`)
	jiraWikiCitation       = regexp.MustCompile(`(^|[^\w?])\?\?([^\s?](?:[^\n]*?[^\s?])?)\?\?($|[^\w?])`)
	jiraWikiSuper          = regexp.MustCompile(`(^|[^\^])\^([^\s^]+)\^($|[^\^])`)
	jiraWikiSub            = regexp.MustCompile(`(^|[^~])~([^\s~]+)~($|[^~])`)
	jiraWikiQuoteBlock     = regexp.MustCompile(`(?s)\{quote\}(.*?)\{quote\}`)
	jiraWikiPanel          = regexp.MustCompile(`\{panel(?::[^}]*)?\}`)
	jiraWikiRule           = regexp.MustCompile(`^\s*-{4,}\s*$`)
	jiraWikiAutolink       = regexp.MustCompile(`(?i)\[((?:https?|ftp)://[^\[\]\s|]+|mailto:[^\[\]\s|]+)\]`)
	jiraWikiInsert         = regexp.MustCompile(`(^|[^\w+])\+([^\s+](?:[^+\n]*[^\s+])?)\+($|[^\w+])`)
	jiraWikiTableEdge      = regexp.MustCompile(`^\|\|?|\|\|?$`)
	jiraWikiCellSeparator  = regexp.MustCompile(`\|\|?`)
	jiraWikiHeading        = regexp.MustCompile(`^\s*h([1-6])\.\s+(.*)$`)
	jiraWikiQuote          = regexp.MustCompile(`^\s*bq\.\s+(.*)$`)
	jiraWikiList           = regexp.MustCompile(`^\s*([*#]+|-)\s+(.*)$`)
	jiraWikiLink           = regexp.MustCompile(`\[([^\[\]|\n]*)\|([^\[\]\n]+)\]`)
	jiraWikiMention        = regexp.MustCompile(`\[~([^\[\]\n]+)\]`)
	jiraWikiCode           = regexp.MustCompile(`(?s)\{code(?::([^}]*))?\}(.*?)\{code\}`)
	jiraWikiNoFormat       = regexp.MustCompile(`(?s)\{noformat(?::[^}]*)?\}(.*?)\{noformat\}`)
	jiraWikiInlineCode     = regexp.MustCompile(`\{\{([^\n]*?)\}\}`)
	jiraWikiColor          = regexp.MustCompile(`\{(?:color(?::[^}]*)?|anchor:[^}]*)\}`)
	jiraWikiLanguage       = regexp.MustCompile(`^[A-Za-z0-9_+#.-]+$`)
	jiraWikiTicks          = regexp.MustCompile(`[\x60]+`)
	jiraWikiToken          = regexp.MustCompile(`\x00(\d+)\x00`)
	jiraWikiBreak          = regexp.MustCompile(`[ \t]*\\\\[ \t]*`)
	jiraWikiBlank          = regexp.MustCompile(`\n{3,}`)
	jiraWikiBold           = regexp.MustCompile(`(^|[^\w*])\*([^\s*](?:[^*\n]*[^\s*])?)\*($|[^\w*])`)
	jiraWikiDelete         = regexp.MustCompile(`(^|[\s(])-([^\s-](?:[^-\n]*[^\s-])?)-($|[\s).,;:!?])`)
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
	text = jiraWikiQuoteBlock.ReplaceAllStringFunc(text, func(match string) string {
		body := strings.Trim(jiraWikiQuoteBlock.FindStringSubmatch(match)[1], "\n")
		lines := strings.Split(body, "\n")
		for index, line := range lines {
			lines[index] = strings.TrimRight("> "+line, " \t")
		}
		return "\n" + strings.Join(lines, "\n") + "\n"
	})
	text = jiraWikiPanel.ReplaceAllString(text, "\n")
	links := func(line string) string {
		return jiraWikiLink.ReplaceAllStringFunc(line, func(match string) string {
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
	}
	images := func(line string) string {
		return jiraWikiImage.ReplaceAllStringFunc(line, func(match string) string {
			source := strings.TrimSpace(jiraWikiImage.FindStringSubmatch(match)[1])
			lower := strings.ToLower(source)
			web := strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://")
			if !web && (strings.Contains(source, ":") || strings.HasPrefix(source, "//") || !jiraWikiImageExtension.MatchString(source)) {
				return match
			}
			name := source[strings.LastIndex(source, "/")+1:]
			return keep("![" + name + "](" + source + ")")
		})
	}
	inline := func(line string) string {
		line = images(links(line))
		line = jiraWikiAutolink.ReplaceAllStringFunc(line, func(match string) string {
			url := match[1 : len(match)-1]
			if strings.HasPrefix(strings.ToLower(url), "mailto:") {
				url = url[len("mailto:"):]
			}
			return keep("<" + url + ">")
		})
		line = jiraWikiMention.ReplaceAllString(line, "@${1}")
		line = jiraWikiColor.ReplaceAllString(line, "")
		line = jiraWikiCitation.ReplaceAllString(line, "${1}<cite>${2}</cite>${3}")
		line = jiraWikiSuper.ReplaceAllString(line, "${1}<sup>${2}</sup>${3}")
		line = jiraWikiSub.ReplaceAllString(line, "${1}<sub>${2}</sub>${3}")
		for range 2 {
			line = jiraWikiBold.ReplaceAllString(line, "${1}**${2}**${3}")
			line = jiraWikiDelete.ReplaceAllString(line, "${1}~~${2}~~${3}")
			line = jiraWikiInsert.ReplaceAllString(line, "${1}${2}${3}")
		}
		return jiraWikiBreak.ReplaceAllString(line, "  \n")
	}
	var lines []string
	var table [][]string
	header := false
	flushTable := func() {
		if len(table) == 0 {
			return
		}
		width := 0
		for _, row := range table {
			width = max(width, len(row))
		}
		head := make([]string, width)
		if header {
			copy(head, table[0])
			table = table[1:]
		}
		if len(lines) > 0 && lines[len(lines)-1] != "" {
			lines = append(lines, "")
		}
		lines = append(lines, "| "+strings.Join(head, " | ")+" |", "|"+strings.Repeat(" --- |", width))
		for _, row := range table {
			// Markdown treats omitted trailing cells as empty.
			lines = append(lines, "| "+strings.Join(row, " | ")+" |")
		}
		lines = append(lines, "")
		table = nil
	}
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) > 1 && trimmed[0] == '|' && trimmed[len(trimmed)-1] == '|' {
			if len(table) == 0 {
				header = strings.HasPrefix(trimmed, "||")
			}
			cells := jiraWikiCellSeparator.Split(jiraWikiTableEdge.ReplaceAllString(images(links(trimmed)), ""), -1)
			for index, cell := range cells {
				cell = strings.ReplaceAll(inline(strings.TrimSpace(cell)), "|", "\\|")
				cells[index] = jiraWikiToken.ReplaceAllStringFunc(cell, func(token string) string {
					id, err := strconv.Atoi(token[1 : len(token)-1])
					if err == nil && id < len(literals) && strings.Contains(literals[id], "|") {
						return keep(strings.ReplaceAll(literals[id], "|", "\\|"))
					}
					return token
				})
			}
			table = append(table, cells)
			continue
		}
		flushTable()
		prefix := ""
		switch {
		case jiraWikiRule.MatchString(line):
			line = "---"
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
		lines = append(lines, prefix+inline(line))
	}
	flushTable()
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
