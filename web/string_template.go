package web

import (
	"encoding/json"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A string-template custom field's display, as Node.js WeKan's
// models/lib/customFieldStringTemplate.js: each non-blank value of the field
// put through its format, joined by its separator. A format names only
// %{value} or {%value} and the card's, board's, list's and swimlane's titles
// the same way, optionally |urlencode, or applies a ${"regex": ..., "flags":
// ..., "replace": ...} - never a document's other properties. Anything else,
// or a malformed token, stays visible as it was written.
//
// The regex runs on Go's RE2, which never backtracks, so a catastrophic
// pattern - WeKan's ReDoS of 2026-10-02 - cannot stall Weddy, and no time
// limit is needed. RE2 has no lookaround or backreference; a pattern using
// them does not compile, and its token stays as written, as WeKan leaves a
// pattern it cannot run.

var templateTokens = regexp.MustCompile(`\$\{(?:[^"{}]|"(?:\\.|[^"\\])*")*\}|%\{[^{}]*\}|\{%[^{}]*\}`)

var templateContextKeys = map[string]bool{"card.title": true, "board.title": true, "list.title": true, "swimlane.title": true}

const (
	maxTemplateRegex  = 200
	maxTemplateValue  = 10000
	maxTemplateOutput = 1024 * 1024
)

// encodeURIComponent is JavaScript's: everything but A-Z a-z 0-9 - _ . ! ~ * ' ( ).
func encodeURIComponent(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
		} else {
			b.WriteString("%" + strings.ToUpper(strconv.FormatInt(int64(c)|0x100, 16)[1:]))
		}
	}
	return b.String()
}

// jsReplacement expands a JavaScript replacement string for one match.
func jsReplacement(repl, value string, m []int, names []string, hasNames bool, limit int) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(repl); i++ {
		if b.Len() > limit {
			return "", false
		}
		if repl[i] != '$' || i+1 >= len(repl) {
			b.WriteByte(repl[i])
			continue
		}
		next := repl[i+1]
		switch {
		case next == '$':
			b.WriteByte('$')
			i++
		case next == '&':
			b.WriteString(value[m[0]:m[1]])
			i++
		case next == 0x60: // prefix
			b.WriteString(value[:m[0]])
			i++
		case next == '\'': // suffix
			b.WriteString(value[m[1]:])
			i++
		case next == '<' && hasNames:
			end := strings.IndexByte(repl[i+2:], '>')
			if end < 0 {
				b.WriteByte('$')
				continue
			}
			name := repl[i+2 : i+2+end]
			for group, candidate := range names {
				if name != "" && candidate == name && m[2*group] >= 0 {
					b.WriteString(value[m[2*group]:m[2*group+1]])
					break
				}
			}
			i += end + 2
		case next >= '0' && next <= '9':
			// Two digits when that group exists, as JavaScript reads them.
			n, width := int(next-'0'), 1
			if i+2 < len(repl) && repl[i+2] >= '0' && repl[i+2] <= '9' {
				if two := n*10 + int(repl[i+2]-'0'); two >= 1 && two < len(m)/2 {
					n, width = two, 2
				}
			}
			if n >= 1 && n < len(m)/2 {
				if m[2*n] >= 0 {
					b.WriteString(value[m[2*n]:m[2*n+1]])
				}
				i += width
			} else {
				b.WriteByte('$')
			}
		default:
			b.WriteByte('$')
		}
	}
	return b.String(), b.Len() <= limit
}

// These atoms always consume one character. The class body accepts escaped
// members without interpreting its closing bracket as part of the atom.
const templateRepeatProperty = `\\[pP](?:[A-Za-z]|\{[A-Za-z][A-Za-z0-9_]*\})`

const templateRepeatNumeric = `\\[0-7]{3}|\\x(?:[0-9A-Fa-f]{2}|\{0*[0-9A-Fa-f]{1,6}\})`

const templateRepeatAtom = `[\p{L}\p{N}]|\.|\\[.*+?()\[\]{}^$|\\dDsSwWatnfrv]|` + templateRepeatProperty + `|` + templateRepeatNumeric +
	`|\[\^?(?:\[:\^?[a-z]+:\]|[\p{L}\p{N}|-]|\\[dDsSwWatnfrv.\[\]\\-]|` + templateRepeatProperty + `|` + templateRepeatNumeric + `)+\]`

// Capture only the final iteration while keeping its name.
var nestedExactLiteral = regexp.MustCompile(`^([\p{L}\p{M}\p{N}_]*)\((\?:|\?<[A-Za-z_][A-Za-z0-9_]*>)?(` + templateRepeatAtom + `)\{([0-9]{1,5})\}\)\{([0-9]{1,5})(,([0-9]{0,5}))?\}(\?)?([\p{L}\p{M}\p{N}_]*)$`)

var wideLiteralRepeat = regexp.MustCompile(`^([\p{L}\p{M}\p{N}_]*?)(\((?:\?:|\?<[A-Za-z_][A-Za-z0-9_]*>)?)?(` + templateRepeatAtom + `)(\{[0-9]{1,5}(?:,[0-9]{0,5})?\}\??)(\))?([\p{L}\p{M}\p{N}_]*)$`)

// A sequence can contain several wide repeats. Tokenize the
// supported syntax so escapes and character classes stay intact.
var templateRepeatSequenceToken = regexp.MustCompile(`^(?:` +
	`\((?:\?:|\?<[A-Za-z_][A-Za-z0-9_]*>)?(?:` + templateRepeatAtom + `)\{[0-9]{1,5}(?:,[0-9]{0,5})?\}\??\)(?:\{[0-9]{1,5}(?:,[0-9]{0,5})?\}\??)?|` +
	`(?:` + templateRepeatAtom + `)\{[0-9]{1,5}(?:,[0-9]{0,5})?\}\??|` +
	`\\[AzR]|\((?:\?:|\?<[A-Za-z_][A-Za-z0-9_]*>)?(?:[\p{L}\p{M}\p{N}_]|\\[.*+?()\[\]{}^$|\\])+\)|[\p{L}\p{M}\p{N}_!,:;^$|-])`)

// A group of fixed literal alternatives can keep its original capture while
// each branch is rewritten independently to fit RE2's repeat limit.
var templateWideAlternativeGroup = regexp.MustCompile(
	`^(\((?:\?:|\?<[A-Za-z_][A-Za-z0-9_]*>)?)([\p{L}\p{N}_{},?|]+)\)`)

func flattenTemplateRepeatSequence(pattern string) (string, bool) {
	var rewritten strings.Builder
	for pattern != "" {
		if group := templateWideAlternativeGroup.FindStringSubmatch(pattern); group != nil && strings.Contains(group[2], "|") {
			body, ok := flattenTemplateRepeatSequence(group[2])
			if !ok || rewritten.Len()+len(group[1])+len(body)+1 > maxTemplateValue*16 {
				return "", false
			}
			rewritten.WriteString(group[1])
			rewritten.WriteString(body)
			rewritten.WriteByte(')')
			pattern = pattern[len(group[0]):]
			continue
		}
		token := templateRepeatSequenceToken.FindString(pattern)
		if token == "" {
			return "", false
		}
		pattern = pattern[len(token):]
		if strings.Contains(token, "{") {
			part, _, ok := flattenTemplateExactLiteral(token, "", "")
			if !ok {
				return "", false
			}
			token = part
		}
		if rewritten.Len()+len(token) > maxTemplateValue*16 {
			return "", false
		}
		rewritten.WriteString(token)
	}
	return rewritten.String(), true
}

func templateRepeatEnvelope(pattern string) (start, body, end string) {
	for _, anchor := range []string{`\A`, "^"} {
		if body, ok := strings.CutPrefix(pattern, anchor); ok {
			start, pattern = anchor, body
			break
		}
	}
	for _, anchor := range []string{`\z`, "$"} {
		if body, ok := strings.CutSuffix(pattern, anchor); ok {
			end, pattern = anchor, body
			break
		}
	}
	// Only plain trailing punctuation is peeled off. This leaves group
	// boundaries and capture numbering intact when rebuilding the pattern.
	for len(pattern) > 0 && strings.ContainsRune("!,:;-", rune(pattern[len(pattern)-1])) {
		last := len(pattern) - 1
		if last > 0 && pattern[last-1] == '\\' {
			break
		}
		end = pattern[last:] + end
		pattern = pattern[:last]
	}
	return start, pattern, end
}

func flattenTemplateExactLiteral(pattern, subject, flags string) (string, []string, bool) {
	start, pattern, end := templateRepeatEnvelope(pattern)
	if match := wideLiteralRepeat.FindStringSubmatch(pattern); match != nil && (match[2] == "") == (match[5] == "") {
		if body, ok := flattenTemplateExactLiteralBody("(?:" + match[3] + "{1})" + match[4]); ok {
			return start + match[1] + match[2] + body + match[5] + match[6] + end, nil, true
		}
	}
	body, ok := flattenTemplateExactLiteralBody(pattern)
	if ok {
		return start + body + end, nil, true
	}
	body, capture, ok := expandTemplateBoundedGroup(pattern, subject, flags, end)
	return start + body + end, capture, ok
}

func flattenTemplateExactLiteralBody(pattern string) (string, bool) {
	match := nestedExactLiteral.FindStringSubmatch(pattern)
	if match == nil {
		return "", false
	}
	inner, _ := strconv.Atoi(match[4])
	minimum, _ := strconv.Atoi(match[5])
	maximum := minimum
	open := match[6] != "" && match[7] == ""
	if match[7] != "" {
		maximum, _ = strconv.Atoi(match[7])
	}
	if inner < 1 || inner > maxTemplateValue || minimum > maximum || inner*max(1, maximum) > maxTemplateValue {
		return "", false
	}
	block := strings.Repeat(match[3], inner)

	quantifier := func(minimum, maximum int) string {
		if open {
			return "{" + strconv.Itoa(minimum) + ",}" + match[8]
		}
		if minimum == maximum {
			return "{" + strconv.Itoa(minimum) + "}"
		}
		return "{" + strconv.Itoa(minimum) + "," + strconv.Itoa(maximum) + "}" + match[8]
	}
	repeated := func(minimum, maximum int) string {
		if maximum <= 1000 {
			return "(?:" + block + ")" + quantifier(minimum, maximum)
		}
		prefix := strings.Repeat(block, minimum)
		if open {
			return prefix + "(?:" + block + ")*" + match[8]
		}
		for remaining := maximum - minimum; remaining > 0; remaining -= min(remaining, 1000) {
			prefix += "(?:" + block + ")" + quantifier(0, min(remaining, 1000))
		}
		return prefix
	}
	if match[2] == "?:" {
		return match[1] + repeated(minimum, maximum) + match[9], true
	}
	if maximum == 0 && !open {
		return match[1] + "(" + match[2] + block + "){0}" + match[9], true
	}
	required := max(1, minimum)
	body := repeated(required-1, maximum-1) + "(" + match[2] + block + ")"
	if minimum == 0 {
		body = "(?:" + body + ")?" + match[8]
	}
	return match[1] + body + match[9], true
}

var boundedTemplateGroup = regexp.MustCompile(`^\((\?:|\?<[A-Za-z_][A-Za-z0-9_]*>)?(.*)\)\{([0-9]{1,5})(,([0-9]{0,5}))?\}(\?)?$`)

// Expand a bounded group. Variable-count captures are collapsed to the last
// participating iteration when substituting the match.
func expandTemplateBoundedGroup(pattern, subject, flags, end string) (string, []string, bool) {
	subjectLength := utf8.RuneCountInString(subject)
	match := boundedTemplateGroup.FindStringSubmatch(pattern)
	if match == nil {
		return "", nil, false
	}
	minimum, _ := strconv.Atoi(match[3])
	maximum := minimum
	open := match[4] != "" && match[5] == ""
	if match[5] != "" {
		maximum, _ = strconv.Atoi(match[5])
	}
	group := "(?:" + match[2] + ")"
	if maximum < 1 || maximum < minimum {
		return "", nil, false
	}
	parsed, err := syntax.Parse(flags+"("+match[2]+")", syntax.Perl)
	if err != nil {
		if rewritten, compiled := compileTemplateNestedRepeat(match[2]); compiled != nil {
			match[2] = rewritten
			group = "(?:" + rewritten + ")"
			parsed, err = syntax.Parse(flags+"("+rewritten+")", syntax.Perl)
		}
	}
	if err != nil || parsed.Op != syntax.OpCapture {
		return "", nil, false
	}
	body := parsed.Sub[0]
	hasCaptures := match[1] != "?:" || parsed.MaxCap() > 1
	if width := templateRegexMinimumWidth(body); hasCaptures && width > 0 && templateFixedSequence(body) && !open {
		// All copies have the same width and capture layout. Only the
		// final copy contributes captures to the replacement.
		// Sequence rewriting passes an empty subject when its length
		// is unknown. In that case use the field length limit.
		if subjectLength == 0 {
			subjectLength = maxTemplateValue
		}
		maximum = min(maximum, subjectLength/width)
		if minimum > maximum {
			return `\b\B`, nil, true
		}
		captured := "(" + match[1] + match[2] + ")"
		if maximum == 0 {
			return captured + "{0}", nil, true
		}
		plain := "(?:" + templateUncapturedBlock(body) + ")"
		if len(plain)*maximum > maxTemplateValue*16 {
			return "", nil, false
		}
		var out strings.Builder
		if minimum == 0 {
			out.WriteString("(?:")
		}
		required := max(1, minimum) - 1
		out.WriteString(strings.Repeat(plain, required))
		for remaining := maximum - 1 - required; remaining > 0; remaining -= min(remaining, 1000) {
			out.WriteString(plain + "{0," + strconv.Itoa(min(remaining, 1000)) + "}" + match[6])
		}
		out.WriteString(captured)
		if minimum == 0 {
			out.WriteString(")?" + match[6])
		}
		return out.String(), nil, true
	}
	if maximum > maxTemplateValue {
		return "", nil, false
	}
	// With one capture around the entire consuming block, every
	// iteration overwrites it. Keep branch order inside the lazy loop
	// so a shorter branch can fail and retry a longer one at this start.
	if match[1] == "?:" && match[6] == "?" && body.Op == syntax.OpQuest && body.Flags&syntax.NonGreedy != 0 &&
		body.Sub[0].Op == syntax.OpCapture && body.Sub[0].Sub[0].MaxCap() == 0 {
		block := body.Sub[0]
		width := templateRegexMinimumWidth(block)
		if width > 0 && (open || subjectLength/width <= maximum) {
			return "(?:" + block.String() + ")*?", nil, true
		}
	}
	// Mark the final consuming block so captures from earlier branches
	// can be discarded without changing the order of alternatives.
	if match[1] == "?:" && match[6] == "?" && body.Op == syntax.OpQuest && body.Flags&syntax.NonGreedy != 0 {
		block := body.Sub[0]
		width := templateRegexMinimumWidth(block)
		if width > 0 && (open || subjectLength/width <= maximum) && block.MaxCap() > 0 && templateBlockCaptures(block) {
			names := parsed.CapNames()[1:]
			names[0] = "#lastBlock"
			return "(" + block.String() + ")*?", names, true
		}
	}
	// Lazy optional blocks skip empty slots first. If every block consumes
	// a unique prefix and the upper bound cannot bind, the same choices are
	// made by a lazy star. Its captures come from the last consumed block.
	if match[1] == "?:" && match[6] == "?" && body.Op == syntax.OpQuest && body.Flags&syntax.NonGreedy != 0 &&
		templateDeterministicBlock(body.Sub[0], templateBlockBoundaries(body.Sub[0], end)) {
		width := templateRegexMinimumWidth(body.Sub[0])
		if width > 0 && (open || subjectLength/width <= maximum) {
			// RE2 retains old captures on skipped branches. Capture only
			// the final block and leave every earlier block uncaptured.
			block := body.Sub[0]
			return "(?:(?:" + templateUncapturedBlock(block) + ")*?(?:" + block.String() + "))??", nil, true
		}
		if width > 0 {
			// Only the last block contributes captures. Split the preceding
			// lazy range into chunks within RE2's counted-repeat limit.
			// Each length consumes the same prefix whichever chunk took it.
			block := body.Sub[0]
			plain := templateUncapturedBlock(block)
			if maximum*len(plain) > maxTemplateValue*16 {
				return "", nil, false
			}
			var bounded strings.Builder
			bounded.WriteString("(?:")
			for remaining := maximum - 1; remaining > 0; {
				n := min(remaining, 1000)
				bounded.WriteString("(?:" + plain + "){0," + strconv.Itoa(n) + "}?")
				remaining -= n
			}
			bounded.WriteString("(?:" + block.String() + "))??")
			return bounded.String(), nil, true
		}
	}
	// An optional wrapper may contain another nullable sequence.
	// Its consuming width comes from the nested terms, not the wrapper.
	sequence := match[1] == "?:" && match[6] == "?" && (body.Op == syntax.OpConcat ||
		body.Op == syntax.OpQuest && templateRegexMinimumWidth(body.Sub[0]) == 0)
	if sequence && body.Op == syntax.OpConcat {
		for _, term := range body.Sub {
			// A zero-width assertion has the same result at every copy
			// of an empty iteration. Leave it in the expanded pattern.
			switch term.Op {
			case syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText,
				syntax.OpWordBoundary, syntax.OpNoWordBoundary:
				continue
			}
			if term.Op != syntax.OpQuest {
				sequence = false
				break
			}
		}
	}
	if body.Op == syntax.OpQuest && (body.Flags&syntax.NonGreedy == 0 || ((!open || match[6] == "?") && match[1] == "?:")) {
		if width := templateRegexMinimumWidth(body.Sub[0]); width > 0 {
			// Keep one empty slot beyond the consuming bound. A lazy
			// optional body can skip it before the final consuming match.
			if match[6] == "?" && match[1] == "?:" &&
				templateRegexIsUnanchored(body.Sub[0]) {
				if subjectLength/width > 16 {
					subjectLength = templateScalarBudget(body.Sub[0], subject)
				}
				minimum = min(minimum, subjectLength/width+1)
			}
			bound := max(minimum, subjectLength/width+1)
			if open {
				maximum = bound
			} else {
				maximum = min(maximum, bound)
			}
			open = false
		}
	}
	// Only consuming optional iterations can help a lazy repeat reach its
	// suffix. Required iterations may still match the empty string.
	if match[6] == "?" && templateRegexMinimumWidth(body) == 0 {
		width := templateRegexMinimumPositiveWidth(body)
		// Keep space for every consuming iteration plus an empty one.
		// Identical empty copies cannot advance the match. Preserve the
		// order of the terms so lazy choices can still consume last.
		if sequence {
			if subjectLength/width > 16 {
				subjectLength = templateScalarBudget(body, subject)
			}
			minimum = min(minimum, subjectLength/width+1)
		}
		bound := minimum + subjectLength/width
		if open {
			maximum, open = bound, false
		} else {
			maximum = min(maximum, bound)
		}
	}
	// When width alone gives too many copies, bound the repeat by the
	// number of positions where its nonempty optional body can start.
	if maximum > 32 && match[1] == "?:" && body.Op == syntax.OpQuest &&
		templateRegexMinimumWidth(body.Sub[0]) > 0 && len(subject) <= 2048 &&
		templateRegexIsUnanchored(body.Sub[0]) {
		if consuming, err := regexp.Compile(flags + `\A(?:` + body.Sub[0].String() + ")"); err == nil {
			starts := 0
			for i := range subject {
				if consuming.MatchString(subject[i:]) {
					starts++
				}
			}
			maximum = min(maximum, max(minimum, starts+minimum))
		}
	}
	if maximum*len(group) > maxTemplateValue {
		return "", nil, false
	}
	if parsed.MaxCap() > 1 {
		captureCount := maximum
		if open {
			captureCount++
		}
		capturesPerIteration := parsed.MaxCap()
		if match[1] == "?:" {
			capturesPerIteration-- // The parser added a capture around the body.
		}
		if captureCount*capturesPerIteration > 64 ||
			(open && templateRegexMinimumWidth(parsed.Sub[0]) == 0) {
			return "", nil, false
		}
		iteration := "(" + match[1] + match[2] + ")"
		compiled, err := regexp.Compile(iteration)
		if err != nil {
			return "", nil, false
		}
		if open {
			// RE2 retains the last participating capture within the repeated
			// tail. The substitution also considers the required iterations.
			tail := "(?:" + iteration + ")*" + match[6]
			return strings.Repeat(iteration, minimum) + tail, compiled.SubexpNames()[1:], true
		}
		singleOptionalCapture := match[1] == "?:" &&
			body.Op == syntax.OpQuest && body.Sub[0].Op == syntax.OpCapture &&
			templateRegexMinimumWidth(body.Sub[0]) > 0
		if (sequence || capturesPerIteration > 1 || singleOptionalCapture && match[6] == "?") && templateRegexMinimumWidth(body) == 0 &&
			(match[6] == "?" || singleOptionalCapture) {
			// A separate capture marks each iteration, even if its inner
			// captures did not participate. JavaScript resets them together.
			required := 1
			if singleOptionalCapture || sequence {
				required = minimum
			}
			names := append([]string{"#iteration:" + strconv.Itoa(required)}, compiled.SubexpNames()[1:]...)
			return expandTemplateIterations("("+iteration+")", minimum, maximum, match[6]), names, true
		}
		return expandTemplateIterations(iteration, minimum, maximum, match[6]), compiled.SubexpNames()[1:], true
	}
	if open {
		if match[1] == "?:" {
			return strings.Repeat(group, minimum) + group + "*" + match[6], nil, true
		}
		if templateRegexMinimumWidth(parsed.Sub[0]) == 0 {
			return "", nil, false
		}
		captured := "(" + match[2] + ")"
		return strings.Repeat(group, minimum-1) + captured + captured + "*" + match[6], []string{strings.TrimSuffix(strings.TrimPrefix(match[1], "?<"), ">")}, true
	}
	var prefix strings.Builder
	// The optional iterations are nested so an earlier iteration's choices
	// are explored before moving on to the next iteration.
	const maxRangeExpansion = 64
	if maximum-minimum > maxRangeExpansion {
		return "", nil, false
	}
	if maximum == minimum {
		return strings.Repeat(group, minimum-1) + "(" + match[1] + match[2] + ")", nil, true
	}
	var capture []string
	if match[1] != "?:" {
		capture = []string{strings.TrimSuffix(strings.TrimPrefix(match[1], "?<"), ">")}
		group = "(" + match[2] + ")"
		// Earlier required iterations never supply the final capture.
		if minimum > 0 {
			prefix.WriteString(strings.Repeat("(?:"+match[2]+")", minimum-1))
			prefix.WriteString(group)
		}
	} else {
		prefix.WriteString(strings.Repeat(group, minimum))
	}
	return prefix.String() + expandTemplateIterations(group, 0, maximum-minimum, match[6]), capture, true
}

var smallTemplateGroupRepeat = regexp.MustCompile(`^\{([0-8])(?:,([0-8]))?\}(\?)?`)

// RE2 limits the product of nested repeat counts. Expand small outer
// counts explicitly while leaving the inner runs compact.
func compileTemplateNestedRepeat(pattern string) (string, *regexp.Regexp) {
	var groups []int
	inClass := false
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '[':
			inClass = true
		case ']':
			inClass = false
		case '(':
			if !inClass {
				groups = append(groups, i)
			}
		case ')':
			if inClass || len(groups) == 0 {
				continue
			}
			start := groups[len(groups)-1]
			groups = groups[:len(groups)-1]
			if !strings.HasPrefix(pattern[start:], "(?:") {
				continue
			}
			count := smallTemplateGroupRepeat.FindStringSubmatch(pattern[i+1:])
			if count == nil {
				continue
			}
			minimum, _ := strconv.Atoi(count[1])
			maximum := minimum
			if count[2] != "" {
				maximum, _ = strconv.Atoi(count[2])
			}
			body, err := syntax.Parse(pattern[start+3:i], syntax.Perl)
			if err != nil || body.MaxCap() != 0 || maximum < minimum || maximum < 2 {
				continue
			}
			group := pattern[start : i+1]
			replacement := expandTemplateIterations(group, minimum, maximum, count[3])
			if len(pattern)+len(replacement) > maxTemplateValue {
				return "", nil
			}
			pattern = pattern[:start] + replacement + pattern[i+1+len(count[0]):]
			i = start + len(replacement) - 1
		}
	}
	compiled, _ := regexp.Compile(pattern)
	return pattern, compiled
}

// A single match cannot cross a scalar that no term consumes. Even
// global replacements need only enough copies for the longest run.
func templateScalarBudget(body *syntax.Regexp, subject string) int {
	var terms []syntax.Inst
	var collect func(*syntax.Regexp) bool
	collect = func(re *syntax.Regexp) bool {
		switch re.Op {
		case syntax.OpLiteral:
			for i := range re.Rune {
				terms = append(terms, syntax.Inst{Op: syntax.InstRune, Rune: re.Rune[i : i+1], Arg: uint32(re.Flags & syntax.FoldCase)})
			}
		case syntax.OpCharClass:
			terms = append(terms, syntax.Inst{Op: syntax.InstRune, Rune: re.Rune})
		case syntax.OpConcat, syntax.OpCapture, syntax.OpQuest, syntax.OpRepeat, syntax.OpAlternate, syntax.OpStar, syntax.OpPlus:
			for _, child := range re.Sub {
				if !collect(child) {
					return false
				}
			}
		case syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText, syntax.OpWordBoundary, syntax.OpNoWordBoundary, syntax.OpEmptyMatch:
			// Assertions and empty matches consume no characters.
		default:
			return false
		}
		return true
	}
	length := utf8.RuneCountInString(subject)
	if !collect(body) || len(terms)*length > 1000000 {
		return length
	}
	longest, run := 0, 0
nextRune:
	for _, r := range subject {
		for i := range terms {
			if terms[i].MatchRune(r) {
				run++
				longest = max(longest, run)
				continue nextRune
			}
		}
		run = 0
	}
	return longest
}

// Testing subject suffixes preserves the meaning only of expressions whose
// assertions do not depend on the position or the preceding character.
func templateRegexIsUnanchored(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return false
	}
	for _, child := range re.Sub {
		if !templateRegexIsUnanchored(child) {
			return false
		}
	}
	return true
}

func expandTemplateIterations(group string, minimum, maximum int, lazy string) string {
	return strings.Repeat(group, minimum) +
		strings.Repeat("(?:"+group, maximum-minimum) +
		strings.Repeat(")?"+lazy, maximum-minimum)
}

// Remove captures and exact counts from a deterministic block before wrapping
// it in a counted repeat. RE2 limits the product of nested counts.
func templateUncapturedBlock(re *syntax.Regexp) string {
	switch re.Op {
	case syntax.OpCapture:
		return templateUncapturedBlock(re.Sub[0])
	case syntax.OpRepeat:
		return strings.Repeat(templateUncapturedBlock(re.Sub[0]), re.Min)
	case syntax.OpConcat, syntax.OpAlternate:
		parts := make([]string, len(re.Sub))
		for i, sub := range re.Sub {
			parts[i] = templateUncapturedBlock(sub)
		}
		if re.Op == syntax.OpAlternate {
			return "(?:" + strings.Join(parts, "|") + ")"
		}
		return strings.Join(parts, "")
	}
	return re.String()
}

// Record mandatory literals at known offsets. Stop at variable-width
// terms so a later literal cannot be compared at the wrong position.
func templateLiteralOffsets(re *syntax.Regexp) map[int]rune {
	out := map[int]rune{}
	offset := 0
	var visit func(*syntax.Regexp) bool
	visit = func(term *syntax.Regexp) bool {
		switch term.Op {
		case syntax.OpCapture:
			return visit(term.Sub[0])
		case syntax.OpConcat:
			for _, child := range term.Sub {
				if !visit(child) {
					return false
				}
			}
		case syntax.OpLiteral:
			for _, r := range term.Rune {
				if term.Flags&syntax.FoldCase == 0 {
					out[offset] = r
				}
				offset++
			}
		case syntax.OpRepeat:
			if term.Min < 1 || !visit(term.Sub[0]) {
				return false
			}
			offset += (term.Min - 1) * templateRegexMinimumWidth(term.Sub[0])
		default:
			if !templateUniformWidth(term) {
				return false
			}
			offset += templateRegexMinimumWidth(term)
		}
		return true
	}
	visit(re)
	return out
}

func templateUniformWidth(re *syntax.Regexp) bool {
	if re.Op == syntax.OpPlus {
		return false
	}
	for _, sub := range re.Sub {
		if re.Op == syntax.OpAlternate && templateRegexMinimumWidth(sub) != templateRegexMinimumWidth(re) {
			return false
		}
		if !templateUniformWidth(sub) {
			return false
		}
	}
	return true
}

// A trailing delimiter may itself be part of the class. In that case
// the next block or the suffix must start outside it.
func templateBlockBoundaries(block *syntax.Regexp, end string) []rune {
	if block.Op != syntax.OpAlternate || end == "" || !strings.ContainsRune("!,:;-", rune(end[0])) {
		return nil
	}
	starts := []rune{rune(end[0])}
	for _, branch := range block.Sub {
		if branch.Op != syntax.OpConcat {
			return nil
		}
		first := branch.Sub[0]
		if first.Op != syntax.OpLiteral || first.Flags&syntax.FoldCase != 0 {
			return nil
		}
		starts = append(starts, first.Rune[0])
	}
	return starts
}

func templateDeterministicBlock(re *syntax.Regexp, boundaries []rune) bool {
	switch re.Op {
	case syntax.OpAlternate:
		offsets := make([]map[int]rune, len(re.Sub))
		for i, branch := range re.Sub {
			if !templateDeterministicBlock(branch, boundaries) {
				return false
			}
			offsets[i] = templateLiteralOffsets(branch)
			for j, other := range re.Sub[:i] {
				if templateUniformWidth(branch) && templateUniformWidth(other) && templateRegexMinimumWidth(branch) == templateRegexMinimumWidth(other) {
					continue
				}
				distinct := false
				for pos, r := range offsets[i] {
					if prev, ok := offsets[j][pos]; ok && prev != r {
						distinct = true
						break
					}
				}
				if !distinct {
					return false
				}
			}
		}
		return true
	case syntax.OpLiteral, syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return true
	case syntax.OpCapture, syntax.OpConcat:
	nextTerm:
		for i, sub := range re.Sub {
			// A repeated scalar followed by an excluded delimiter has
			// one possible end. Never infer offsets after the run.
			if re.Op == syntax.OpConcat && i+1 < len(re.Sub) {
				run := sub
				for run.Op == syntax.OpCapture {
					run = run.Sub[0]
				}
				next := re.Sub[i+1]
				if run.Op == syntax.OpPlus && next.Op == syntax.OpLiteral && next.Flags&syntax.FoldCase == 0 {
					member := run.Sub[0]
					if member.Op == syntax.OpCharClass || member.Op == syntax.OpLiteral && len(member.Rune) == 1 {
						inst := syntax.Inst{Op: syntax.InstRune, Rune: member.Rune, Arg: uint32(member.Flags & syntax.FoldCase)}
						// The first excluded scalar fixes the entire delimiter's
						// position, even when the class also matches its prefix.
						for _, r := range next.Rune {
							if !inst.MatchRune(r) {
								continue nextTerm
							}
						}
						if i+2 == len(re.Sub) && len(boundaries) > 0 {
							for _, r := range boundaries {
								if inst.MatchRune(r) {
									return false
								}
							}
							continue nextTerm
						}
					}
				}
			}
			if !templateDeterministicBlock(sub, nil) {
				return false
			}
		}
		return true
	case syntax.OpRepeat:
		// A nested counted repeat could retain a capture from its
		// own earlier iteration even inside the final outer block.
		return re.Min > 0 && re.Min == re.Max && re.Sub[0].MaxCap() == 0 && templateDeterministicBlock(re.Sub[0], nil)
	}
	return false
}

// Captures from previous blocks can be cleared by position. At a shared
// boundary an empty capture and an unset capture both substitute empty text.
func templateBlockCaptures(re *syntax.Regexp) bool {
	// A repeated child needs its own iteration boundary.
	if (re.Op == syntax.OpPlus || re.Op == syntax.OpStar || re.Op == syntax.OpRepeat && re.Max != 1) && re.MaxCap() > 0 {
		return false
	}
	for _, child := range re.Sub {
		if !templateBlockCaptures(child) {
			return false
		}
	}
	return true
}

// A positive minimum bounds the number of consuming iterations.
func templateRegexMinimumWidth(re *syntax.Regexp) int {
	switch re.Op {
	case syntax.OpLiteral:
		return len(re.Rune)
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return 1
	case syntax.OpCapture, syntax.OpPlus:
		return templateRegexMinimumWidth(re.Sub[0])
	case syntax.OpRepeat:
		return min(maxTemplateValue+1, re.Min*templateRegexMinimumWidth(re.Sub[0]))
	case syntax.OpConcat:
		width := 0
		for _, child := range re.Sub {
			width = min(maxTemplateValue+1, width+templateRegexMinimumWidth(child))
		}
		return width
	case syntax.OpAlternate:
		width := maxTemplateValue + 1
		for _, child := range re.Sub {
			width = min(width, templateRegexMinimumWidth(child))
		}
		return width
	}
	return 0
}

// templateRegexMinimumPositiveWidth bounds the shortest consuming match.
func templateRegexMinimumPositiveWidth(re *syntax.Regexp) int {
	if width := templateRegexMinimumWidth(re); width > 0 {
		return width
	}
	switch re.Op {
	case syntax.OpCapture, syntax.OpQuest, syntax.OpStar, syntax.OpPlus:
		return templateRegexMinimumPositiveWidth(re.Sub[0])
	case syntax.OpRepeat:
		if re.Max != 0 {
			return templateRegexMinimumPositiveWidth(re.Sub[0])
		}
	case syntax.OpConcat, syntax.OpAlternate:
		width := maxTemplateValue + 1
		for _, child := range re.Sub {
			width = min(width, templateRegexMinimumPositiveWidth(child))
		}
		return width
	}
	return maxTemplateValue + 1
}

// templateEmptyMatches finds the empty matches that FindAll skips immediately
// after a consuming match. Keep assertions and captures in the original subject.
func templateEmptyMatches(re *regexp.Regexp, value string, matches [][]int) [][]int {
	if len(matches) == 0 {
		return matches
	}
	expression, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil || templateRegexMinimumWidth(expression) > 0 {
		return matches
	}
	var emptyOnly func(*syntax.Regexp)
	emptyOnly = func(node *syntax.Regexp) {
		switch node.Op {
		case syntax.OpLiteral, syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
			node.Op = syntax.OpNoMatch
		default:
			for _, child := range node.Sub {
				emptyOnly(child)
			}
		}
	}
	emptyOnly(expression)
	empty, err := regexp.Compile(expression.String())
	if err != nil || empty.NumSubexp() != re.NumSubexp() {
		return matches
	}
	atEnd := make(map[int][]int)
	for _, match := range empty.FindAllStringSubmatchIndex(value, -1) {
		atEnd[match[0]] = match
	}
	merged := make([][]int, 0, len(matches))
	for _, match := range matches {
		merged = append(merged, match)
		if end := match[1]; match[0] < end && atEnd[end] != nil {
			merged = append(merged, atEnd[end])
		}
	}
	return merged
}

// templateRegexReplace is String.prototype.replace with new RegExp(regex,
// flags): flag g replaces every match, i, m and s are RE2's own. ok is false
// for flags or a pattern it cannot run.
// expandTemplateLineBreaks translates the PCRE newline atom for Go's matcher.
// Leave quoted text and character classes to the regular expression parser.
func expandTemplateLineBreaks(pattern, lineBreak string) string {
	if !strings.Contains(pattern, `\R`) {
		return pattern
	}
	var out strings.Builder
	inClass, quoted := false, false
	classFirst := -1
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if inClass && c == '[' && strings.HasPrefix(pattern[i:], "[:") {
			if end := strings.Index(pattern[i+2:], ":]"); end >= 0 {
				end += i + 4
				out.WriteString(pattern[i:end])
				i = end - 1
				continue
			}
		}
		if c == '\\' && i+1 < len(pattern) {
			next := pattern[i+1]
			if !inClass && !quoted && next == 'R' {
				out.WriteString(lineBreak)
				i++
				continue
			}
			if !inClass && !quoted && next == 'Q' {
				quoted = true
			} else if quoted && next == 'E' {
				quoted = false
			} else if quoted {
				out.WriteByte(c)
				continue
			}
			out.WriteString(pattern[i : i+2])
			i++
			continue
		}
		if !quoted {
			switch c {
			case '[':
				if !inClass {
					inClass = true
					classFirst = i + 1
					if classFirst < len(pattern) && pattern[classFirst] == '^' {
						classFirst++
					}
				}
			case ']':
				if i != classFirst {
					inClass = false
				}
			}
		}
		out.WriteByte(c)
	}
	return out.String()
}

// Compare two feasible lengths in backtracking order. Each preferred
// partition has a prefix of full (lazy: minimum) widths, at most one
// intermediate width, then the opposite extreme. Skip equal prefixes.
func preferRunLength(a, b, p, q, lo, hi int, lazy, outerLazy bool) bool {
	count := func(n int) int {
		if lazy {
			return min(hi, n/p)
		}
		return max(lo, (n+q-1)/q)
	}
	x, y := count(a), count(b)
	for x > 0 && y > 0 {
		u, v := max(p, a-(x-1)*q), max(p, b-(y-1)*q)
		if !lazy {
			u, v = min(q, a-(x-1)*p), min(q, b-(y-1)*p)
		}
		if u != v {
			return (u < v) == lazy
		}
		k := 1
		if u == p {
			k = min((x*q-a)/(q-p), (y*q-b)/(q-p))
		}
		if u == q {
			k = min((a-x*p)/(q-p), (b-y*p)/(q-p))
		}
		a, b, x, y = a-k*u, b-k*v, x-k, y-k
	}
	return (x < y) == outerLazy
}

// Keep the suffix separate so its own quantifiers and character classes
// are matched at each candidate boundary. Resolve captures only at the chosen boundary.
var repeatedRunPrefix = regexp.MustCompile(strings.Replace(strings.TrimSuffix(boundedTemplateGroup.String(), "$"), "(.*)", "(.*?)", 1) + "(.*)$")

type compositeTerm struct {
	matcher   *regexp.Regexp
	low, high int
	lazy      bool
}

type compositeMatch struct{ last, end, finish int }

// For each term, reserve space for the remaining terms and a feasible
// number of later blocks. A greedy term leaves the smallest feasible
// remainder, a lazy one the largest. Only the last block is captured.
func mixedBlockWidth(n, lo, hi, width, maximum int, terms []compositeTerm) int {
	for n > 0 {
		start := n
		lo = max(0, lo-1)
		hi--
		low, high := width, maximum
		for _, term := range terms {
			low -= term.low
			high -= term.high
			least := max(lo, (n-high-term.high+maximum-1)/maximum)
			most := min(hi, (n-low-term.low)/width)
			take := min(term.high, n-low-least*width)
			if term.lazy {
				take = max(term.low, n-high-most*maximum)
			}
			n -= take
		}
		if n == 0 {
			return start
		}
	}
	return 0
}

// Each cell describes the counts that can still reach a suffix from
// this term and scalar. Keep disjoint ranges separate so a count
// between two valid alternatives never becomes a match.
func compositeIntervals(value string, offsets, stops []int, terms []compositeTerm, lo, hi int, lazy bool, work int) (map[int]compositeMatch, bool) {
	type interval struct{ low, high int }
	type spans []interval
	viable := func(set spans, low, high int) bool {
		for _, r := range set {
			if r.low > high {
				break
			}
			if r.high >= low {
				return true
			}
		}
		return false
	}
	// Merge sorted sets into a fresh row. Published rows are immutable.
	merge := func(a, b spans) spans {
		if len(a) == 0 {
			return b
		}
		if len(b) == 0 {
			return a
		}
		work -= len(a) + len(b)
		out := make(spans, 0, len(a)+len(b))
		for len(a)+len(b) > 0 {
			if len(a) == 0 || len(b) > 0 && b[0].low < a[0].low {
				a, b = b, a
			}
			r := a[0]
			a = a[1:]
			if n := len(out); n > 0 && r.low <= out[n-1].high+1 {
				out[n-1].high = max(out[n-1].high, r.high)
			} else {
				out = append(out, r)
			}
		}
		return out
	}
	size := len(offsets)
	if size > work/(len(terms)+1) {
		return nil, false
	}
	rows := make([][]spans, len(terms)+1)
	for k := range rows {
		rows[k] = make([]spans, size)
	}
	runs := make([]int, len(terms))

	tail := rows[len(terms)]
	for i := size - 1; i >= 0; i-- {
		for k := len(terms) - 1; k >= 0; k-- {
			t := terms[k]
			if i+1 < size && t.matcher.MatchString(value[offsets[i]:offsets[i+1]]) {
				runs[k]++
			} else {
				runs[k] = 0
			}
			var span spans
			for j := i + t.low; j <= i+min(t.high, runs[k]); j++ {
				work--
				if work < 0 {
					return nil, false
				}
				span = merge(span, rows[k+1][j])
			}
			rows[k][i] = span
		}
		if stops[i] >= 0 {
			tail[i] = spans{{0, 0}}
		}
		more := make(spans, 0, len(rows[0][i]))
		for _, r := range rows[0][i] {
			if r.low >= hi {
				break
			}
			more = append(more, interval{r.low + 1, min(hi, r.high+1)})
		}
		tail[i] = merge(tail[i], more)
		// Once the count at i is known, earlier starts can finish a
		// consuming block at i by skipping its trailing optional terms.
		for k := len(terms) - 1; k >= 0 && terms[k].low == 0; k-- {
			rows[k][i] = merge(rows[k][i], tail[i])
		}
		if work < 0 {
			return nil, false
		}
	}
	results := make(map[int]compositeMatch)
	for start := 0; start < size; start++ {
		if !viable(tail[start], lo, hi) {
			continue
		}
		pos, last := start, -1
		for n := 0; ; n++ {
			stop := n >= lo && stops[pos] >= 0
			r := rows[0][pos]
			if stop && (lazy || n == hi || !viable(r, 0, hi-n-1)) {
				break
			}
			if n >= hi {
				return nil, false
			}
			last = offsets[pos]
			for k, t := range terms {
				chosen := -1
				for j := pos; j < size && j-pos <= t.high; j++ {
					work--
					if work < 0 {
						return nil, false
					}
					if j > pos && !t.matcher.MatchString(value[offsets[j-1]:offsets[j]]) {
						break
					}
					r = rows[k+1][j]
					if j-pos >= t.low && viable(r, lo-n-1, hi-n-1) {
						chosen = j
						if t.lazy {
							break
						}
					}
				}
				if chosen < 0 {
					return nil, false
				}
				pos = chosen
			}
		}
		results[offsets[start]] = compositeMatch{last, offsets[pos], stops[pos]}
		// Global search resumes after the whole match.
		for start+1 < size && offsets[start+1] < stops[pos] {
			start++
		}
	}
	return results, true
}

// Work backwards over counts. Each term chooses the first feasible
// endpoint in quantifier order, carrying the final block to the caller.
func compositeLayers(value string, terms []compositeTerm, lo, hi int, lazy bool, suffix *regexp.Regexp, work int) (map[int]compositeMatch, bool) {
	offsets := make([]int, 0, len(value)+1)
	for i := range value {
		offsets = append(offsets, i)
	}
	offsets = append(offsets, len(value))
	size := len(offsets)
	width := 0
	for _, term := range terms {
		width += term.low
	}
	if width == 0 {
		// Only required slots can be empty. Beyond one more slot than
		// input scalars additional required empty slots are redundant.
		hi = min(hi, lo+size-1)
		if lo > size {
			hi -= lo - size
			lo = size
		}
	} else {
		hi = min(hi, (size-1)/width)
	}
	results := make(map[int]compositeMatch)
	if hi < lo {
		return results, true
	}
	stops := make([]int, size)
	for i, offset := range offsets {
		stops[i] = -1
		if m := suffix.FindStringIndex(value[offset:]); m != nil {
			stops[i] = offset + m[1]
		}
	}
	// With a unique suffix start and interchangeable scalar matchers,
	// a block can take every width in [width, maximum]. The preferred
	// partition fills early blocks first for greedy terms and reserves
	// as many blocks as possible for lazy terms.
	if width > 0 && hi > work/size/len(terms) {
		end := -1
		for i, stop := range stops {
			if stop < 0 {
				continue
			}
			if end >= 0 {
				end = -2
				break
			}
			end = i
		}
		if end == -1 {
			return results, true
		}
		maximum, variable := 0, false
		innerLazy, uniform, mixed := false, true, false
		for _, term := range terms {
			maximum += term.high
			if term.low == term.high {
				continue
			}
			if variable && innerLazy != term.lazy {
				mixed = true
			}
			innerLazy, variable = term.lazy, true
		}
		if end >= 0 && uniform && variable && end <= work/len(terms) {
			start := end
			for start > 0 {
				scalar := value[offsets[start-1]:offsets[start]]
				accepts := terms[0].matcher.MatchString(scalar)
				for _, term := range terms[1:] {
					if term.matcher.MatchString(scalar) != accepts {
						uniform = false
						break
					}
				}
				if !uniform || !accepts {
					break
				}
				start--
			}
			if uniform {
				for i := start; i <= end; i++ {
					n := end - i
					least, most := max(lo, (n+maximum-1)/maximum), min(hi, n/width)
					if least > most {
						continue
					}
					last := -1
					if n > 0 {
						length := max(width, n-(least-1)*maximum)
						if mixed {
							length = mixedBlockWidth(n, lo, hi, width, maximum, terms)
						} else if innerLazy {
							length = min(maximum, n-(most-1)*width)
						}
						last = offsets[end-length]
					}
					results[offsets[i]] = compositeMatch{last, offsets[end], stops[end]}
					// A unique suffix can only match again at the end,
					// with zero iterations after a nonempty match.
					if mixed {
						if lo == 0 {
							results[offsets[end]] = compositeMatch{-1, offsets[end], stops[end]}
						}
						break
					}
				}
				return results, true
			}
		}
	}
	next, current := make([]compositeMatch, size), make([]compositeMatch, size)
	ends, row, nearest := make([]int, size), make([]int, size), make([]int, size)
	positive, positiveRow := make([]int, size), make([]int, size)
	// When the upper count cannot bind, every consuming transition
	// leads to an already solved position. Compute optional iterations
	// in one backward pass, then evaluate just the required layers.
	bounded := true
	for _, term := range terms {
		if term.high >= maxTemplateValue {
			bounded = false
		}
	}
	if bounded && width > 0 && hi > work/size/len(terms) {
		if matches, ok := compositeIntervals(value, offsets, stops, terms, lo, hi, lazy, work); ok {
			return matches, true
		}
	}
	first := hi
	unrestricted := (width > 0 && hi == (size-1)/width) || (width == 0 && hi-lo >= size-1)
	if bounded && unrestricted && hi > lo && hi > work/size/len(terms) {
		if size > work/len(terms) {
			return nil, false
		}
		steps := make([][]int, len(terms)+1)
		for k := range steps {
			steps[k] = make([]int, size)
		}
		runs := make([]int, len(terms))
		consumed := make([]bool, len(terms))
		for i := size - 1; i >= 0; i-- {
			// Exclude an empty iteration while solving this start.
			steps[len(terms)][i] = -1
			for k := len(terms) - 1; k >= 0; k-- {
				t := terms[k]
				if i+1 < size && t.matcher.MatchString(value[offsets[i]:offsets[i+1]]) {
					runs[k]++
				} else {
					runs[k] = 0
				}
				steps[k][i] = -1
				consumed[k] = false
				low, high := i+t.low, i+min(runs[k], t.high)
				for low <= high {
					work--
					if work < 0 {
						return nil, false
					}
					j := high
					if t.lazy {
						j = low
						low++
					} else {
						high--
					}
					if steps[k+1][j] >= 0 {
						steps[k][i] = steps[k+1][j]
						consumed[k] = j > i
						break
					}
				}
			}
			j := steps[0][i]
			next[i] = compositeMatch{-1, offsets[i], -1}
			if stops[i] >= 0 && (j < 0 || lazy) {
				next[i].finish = stops[i]
			} else if j >= 0 {
				next[i] = next[j]
				if next[i].last < 0 {
					next[i].last = offsets[i]
				}
			}
			if next[i].finish >= 0 {
				steps[len(terms)][i] = i
				// Earlier starts may now reach i after consuming text
				// and skip any trailing optional terms. A greedy term
				// keeps its preferred consuming split when one exists.
				for k := len(terms) - 1; k >= 0 && terms[k].low == 0; k-- {
					if terms[k].lazy || !consumed[k] {
						steps[k][i] = steps[k+1][i]
					}
				}
			}
		}
		first = lo - 1
	}
	for n := first; n >= 0; n-- {
		for i := range ends {
			ends[i] = -1
			positive[i] = -1
			if n < hi && next[i].finish >= 0 {
				ends[i] = i
			}
		}
		if n < hi {
			// Charge only the layers actually evaluated.
			work -= size * len(terms)
			if work < 0 {
				return nil, false
			}
			for k := len(terms) - 1; k >= 0; k-- {
				t := terms[k]
				pos := -1
				for j := 0; j < size; j++ {
					i := j
					if t.lazy {
						i = size - 1 - j
					}
					if ends[i] >= 0 {
						pos = i
					}
					nearest[i] = pos
				}
				run := 0
				for i := size - 1; i >= 0; i-- {
					if i+1 < size && t.matcher.MatchString(value[offsets[i]:offsets[i+1]]) {
						run++
					} else {
						run = 0
					}
					row[i] = -1
					positiveRow[i] = -1
					if run < t.low {
						continue
					}
					low, high := i+t.low, i+min(run, t.high)
					j := nearest[high]
					if t.lazy {
						j = nearest[low]
					}
					if j >= low && j <= high {
						row[i] = ends[j]
						// Optional iterations must consume. If the preferred
						// split is empty, try the remaining terms first,
						// then advance this lazy term to its next viable end.
						if width == 0 && n >= lo {
							positiveRow[i] = row[i]
							if row[i] == i {
								positiveRow[i] = positive[i]
								if positive[i] < 0 && t.lazy && high > i {
									if k := nearest[i+1]; k > i && k <= high {
										positiveRow[i] = ends[k]
									}
								}
							}
						}
					}
				}
				positive, positiveRow = positiveRow, positive
				ends, row = row, ends
			}
		}
		stable := n < hi
		for i, j := range ends {
			if width == 0 && n >= lo {
				j = positive[i]
			}
			current[i] = compositeMatch{-1, offsets[i], -1}
			if n >= lo && stops[i] >= 0 && (j < 0 || lazy) {
				current[i].finish = stops[i]
			} else if j >= 0 {
				current[i] = next[j]
				if current[i].last < 0 {
					current[i].last = offsets[i]
				}
			}
			if current[i] != next[i] {
				stable = false
			}
		}
		current, next = next, current
		// Equal endpoints and final captures are a fixed point until
		// the transition changes from optional to required iterations.
		if stable {
			if n < lo {
				break
			}
			n = lo
		}
	}
	for i, m := range next {
		if m.finish >= 0 {
			results[offsets[i]] = m
		}
	}
	return results, true
}

// Composite blocks can be walked without backtracking when a mandatory
// delimiter ends each variable span. RE2 resolves overlap inside the span.
func templateCompositeRun(value, pattern, prefix, repl string, global bool) (string, bool) {
	body, anchored := strings.CutPrefix(pattern, "^")
	g := repeatedRunPrefix.FindStringSubmatch(body)
	if g == nil || g[1] == "?:" || g[4] == "," || strings.Contains(prefix, "m") || strings.ContainsAny(g[7], `|^\`) {
		return "", false
	}
	lo, _ := strconv.Atoi(g[3])
	hi := lo
	if g[5] != "" {
		hi, _ = strconv.Atoi(g[5])
	}
	if hi <= 1000 || hi < lo {
		return "", false
	}
	tree, err := syntax.Parse(prefix+g[2], syntax.Perl)
	if err != nil {
		return "", false
	}
	var terms []*syntax.Regexp
	var flatten func(*syntax.Regexp)
	flatten = func(r *syntax.Regexp) {
		switch r.Op {
		case syntax.OpConcat:
			for _, child := range r.Sub {
				flatten(child)
			}
		case syntax.OpLiteral:
			// The parser merges adjacent literals. Each scalar can
			// independently delimit the preceding variable span.
			for i := range r.Rune {
				scalar := *r
				scalar.Rune = r.Rune[i : i+1]
				terms = append(terms, &scalar)
			}
		case syntax.OpCapture:
			flatten(r.Sub[0])
		default:
			terms = append(terms, r)
		}
	}
	flatten(tree)
	if len(terms) < 2 {
		return "", false
	}
	var pending []*regexp.Regexp
	var layers []compositeTerm
	work := 1000000
	for _, term := range terms {
		unit := term
		variable, optional := false, false
		switch term.Op {
		case syntax.OpPlus, syntax.OpStar, syntax.OpQuest, syntax.OpRepeat:
			unit = term.Sub[0]
			variable = term.Op != syntax.OpRepeat || term.Min != term.Max
			optional = term.Op != syntax.OpPlus && term.Min == 0
			if unit.Op == syntax.OpLiteral && len(unit.Rune) != 1 {
				return "", false
			}
		}
		switch unit.Op {
		case syntax.OpLiteral:
			first := *unit
			first.Rune = unit.Rune[:1]
			unit = &first
		case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		default:
			return "", false
		}
		matcher, err := regexp.Compile("^(?:" + unit.String() + ")$")
		if err != nil {
			return "", false
		}
		t := compositeTerm{matcher, 1, 1, term.Flags&syntax.NonGreedy != 0}
		switch term.Op {
		case syntax.OpPlus:
			t.high = maxTemplateValue
		case syntax.OpQuest:
			t.low = 0
		case syntax.OpStar:
			t.low, t.high = 0, maxTemplateValue
		case syntax.OpRepeat:
			t.low, t.high = term.Min, term.Max
			if t.high < 0 {
				t.high = maxTemplateValue
			}
		}
		layers = append(layers, t)
		if len(pending) > 0 && !optional {
			separate := true
			for _, earlier := range pending {
				for _, r := range value {
					work--
					if work < 0 {
						return "", false
					}
					if earlier.MatchString(string(r)) && matcher.MatchString(string(r)) {
						separate = false
						break
					}
				}
				if !separate {
					break
				}
			}
			if separate {
				pending = nil
			}
		}
		if variable || len(pending) > 0 {
			pending = append(pending, matcher)
		}
	}
	blockPattern := prefix + "^(" + g[1] + g[2] + ")"
	if len(pending) > 0 {
		blockPattern += "$"
	}
	block, err := regexp.Compile(blockPattern)
	if err != nil {
		return "", false
	}
	suffix, err := regexp.Compile(prefix + "^(?:" + g[7] + ")")
	if err != nil || suffix.NumSubexp() != 0 {
		return "", false
	}
	var matches map[int]compositeMatch
	if len(pending) > 0 {
		var ok bool
		matches, ok = compositeLayers(value, layers, lo, hi, g[6] == "?", suffix, work)
		if !ok {
			return "", false
		}
	}
	names := block.SubexpNames()
	named := false
	for _, name := range names {
		if name != "" {
			named = true
		}
	}
	var out strings.Builder
	cursor := 0
	for start := 0; start <= len(value); {
		pos, last, best, finish := start, -1, -1, -1
		limit := len(value)
		if matches != nil {
			if m, ok := matches[start]; ok {
				best, limit, finish = m.last, m.end, m.finish
			}
		}
		for n := 0; matches == nil && n <= hi; n++ {
			work--
			if work < 0 {
				return "", false
			}
			if n >= lo {
				if m := suffix.FindStringIndex(value[pos:]); m != nil {
					best, finish = last, pos+m[1]
					if g[6] == "?" {
						break
					}
				}
			}
			if n == hi {
				break
			}
			m := block.FindStringIndex(value[pos:])
			if m == nil || m[1] == 0 {
				break
			}
			last, pos = pos, pos+m[1]
		}
		if finish >= 0 {
			m := []int{start, finish}
			if best < 0 {
				for range names[1:] {
					m = append(m, -1, -1)
				}
			} else {
				indices := block.FindStringSubmatchIndex(value[best:limit])
				if indices == nil {
					return "", false
				}
				for _, idx := range indices[2:] {
					if idx >= 0 {
						idx += best
					}
					m = append(m, idx)
				}
			}
			out.WriteString(value[cursor:start])
			text, ok := jsReplacement(repl, value, m, names, named, maxTemplateOutput-out.Len())
			if !ok {
				return "", false
			}
			out.WriteString(text)
			cursor = finish
			if !global || anchored {
				break
			}
			if finish > start {
				start = finish
				continue
			}
		}
		if anchored || start == len(value) {
			break
		}
		_, size := utf8.DecodeRuneInString(value[start:])
		start += size
	}
	if out.Len()+len(value)-cursor > maxTemplateOutput {
		return "", false
	}
	out.WriteString(value[cursor:])
	return out.String(), true
}

func templateRepeatedRun(value, pattern, prefix, repl string, global bool) (string, bool) {
	body, anchoredStart := strings.CutPrefix(pattern, "^")
	group := repeatedRunPrefix.FindStringSubmatch(body)
	if strings.Contains(prefix, "m") || group == nil || group[1] == "?:" || group[4] == "," {
		return "", false
	}
	end := group[7]
	if strings.Contains(end, "^") || strings.Contains(end, `\A`) || strings.Contains(end, `\b`) || strings.Contains(end, `\B`) {
		return "", false
	}
	// A top-level alternative belongs to the whole pattern. A leading
	// capture prevents the parser from factoring out a common literal.
	if strings.Contains(end, "|") {
		tree, err := syntax.Parse(prefix+"()"+end, syntax.Perl)
		if err != nil || tree.Op == syntax.OpAlternate {
			return "", false
		}
	}
	suffix, err := regexp.Compile(prefix + "^(?:" + end + ")")
	if err != nil || suffix.NumSubexp() > 98 {
		return "", false
	}
	run, err := syntax.Parse(prefix+group[2], syntax.Perl)
	if err != nil || run.Op != syntax.OpRepeat || run.Min < 1 || run.Max <= run.Min {
		return "", false
	}
	unit := run.Sub[0]
	switch unit.Op {
	case syntax.OpLiteral:
		if len(unit.Rune) != 1 {
			return "", false
		}
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
	default:
		return "", false
	}
	lo, _ := strconv.Atoi(group[3])
	hi := lo
	if group[5] != "" {
		hi, _ = strconv.Atoi(group[5])
	}
	if hi < lo {
		return "", false
	}
	valid, err := regexp.Compile("^(?:" + unit.String() + ")$")
	if err != nil {
		return "", false
	}
	overlap := end != ""
	var next, suffixEnds []int
	work := 1000000
	// Index scalar boundaries once to avoid rescanning failed starts.
	offsets := make([]int, 0, len(value)+1)
	for i := range value {
		offsets = append(offsets, i)
	}
	offsets = append(offsets, len(value))
	if overlap {
		next = make([]int, len(offsets)+1)
		next[len(offsets)] = len(offsets)
		suffixEnds = make([]int, len(offsets))
		pos := len(offsets)
		for i := len(offsets) - 1; i >= 0; i-- {
			if m := suffix.FindStringIndex(value[offsets[i]:]); m != nil {
				suffixEnds[i] = offsets[i] + m[1]
				pos = i
			}
			next[i] = pos
		}
	}
	stops := make([]int, len(offsets))
	for i := len(offsets) - 1; i >= 0; i-- {
		stops[i] = i
		if i+1 < len(offsets) && valid.MatchString(value[offsets[i]:offsets[i+1]]) {
			stops[i] = stops[i+1]
		}
	}
	name := strings.TrimSuffix(strings.TrimPrefix(group[1], "?<"), ">")
	names := append([]string{"", name}, suffix.SubexpNames()[1:]...)
	hasNames := false
	for _, captureName := range names {
		if captureName != "" {
			hasNames = true
			break
		}
	}
	var out strings.Builder
	cursor := 0
	for i := 0; i < len(offsets); i++ {
		if anchoredStart && i != 0 {
			break
		}
		if offsets[i] < cursor {
			continue
		}
		j := stops[i]
		if overlap {
			if (j-i)/run.Min < lo {
				continue
			}
			best := -1
			for k := next[i+lo*run.Min]; k <= j && int64(k-i) <= int64(hi)*int64(run.Max); k = next[k+1] {
				work--
				if work < 0 {
					return "", false
				}
				n := k - i
				if max(lo, (n+run.Max-1)/run.Max) > min(hi, n/run.Min) {
					continue
				}
				if best < 0 || preferRunLength(n, best, run.Min, run.Max, lo, hi, run.Flags&syntax.NonGreedy != 0, group[6] == "?") {
					best = n
				}
			}
			if best < 0 {
				continue
			}
			j = i + best
		}
		if end == "" {
			// Reserve minimum widths for required iterations. Optional
			// iterations leave any tail shorter than one unit untouched.
			if (j-i)/run.Min < lo {
				continue
			}
			count := hi
			if group[6] == "?" {
				count = lo
			}
			if run.Flags&syntax.NonGreedy != 0 {
				j = i + min(count, (j-i)/run.Min)*run.Min
			} else {
				n := int(min(int64(j-i), int64(count)*int64(run.Max)))
				if n/run.Max >= lo && n%run.Max < run.Min {
					n -= n % run.Max
				}
				j = i + n
			}
		}
		n := j - i
		least, most := max(lo, (n+run.Max-1)/run.Max), min(hi, n/run.Min)
		if least > most {
			continue
		}
		matchEnd := offsets[j]
		if overlap {
			matchEnd = suffixEnds[j]
		}
		m := []int{offsets[i], matchEnd, -1, -1}
		if n > 0 {
			width := max(run.Min, n-(least-1)*run.Max)
			if run.Flags&syntax.NonGreedy != 0 {
				width = min(run.Max, n-(most-1)*run.Min)
			}
			m[2], m[3] = offsets[j-width], offsets[j]
		}
		out.WriteString(value[cursor:m[0]])
		if suffix.NumSubexp() > 0 {
			// Suffix offsets are relative to the run end. Keep -1 for
			// optional captures that did not participate in this match.
			indices := suffix.FindStringSubmatchIndex(value[offsets[j]:])
			for _, index := range indices[2:] {
				if index >= 0 {
					index += offsets[j]
				}
				m = append(m, index)
			}
		}
		text, ok := jsReplacement(repl, value, m, names, hasNames, maxTemplateOutput-out.Len())
		if !ok {
			return "", false
		}
		out.WriteString(text)
		cursor = m[1]
		if !global {
			break
		}
	}
	if out.Len()+len(value)-cursor > maxTemplateOutput {
		return "", false
	}
	out.WriteString(value[cursor:])
	return out.String(), true
}

// templateChoicePaths distributes nested choices in scalar runs, retaining
// left-to-right priority. The original expression still extracts captures.
// Bound both the intermediate products and the suffix tables they require.
func templateChoicePaths(node *syntax.Regexp, budget *int) ([][]*syntax.Regexp, bool) {
	switch node.Op {
	case syntax.OpCapture:
		return templateChoicePaths(node.Sub[0], budget)
	case syntax.OpAlternate, syntax.OpConcat:
		var paths [][]*syntax.Regexp
		if node.Op == syntax.OpConcat {
			paths = [][]*syntax.Regexp{nil}
		}
		for _, child := range node.Sub {
			parts, ok := templateChoicePaths(child, budget)
			if !ok {
				return nil, false
			}
			if node.Op == syntax.OpAlternate {
				paths = append(paths, parts...)
				continue
			}
			var joined [][]*syntax.Regexp
			for _, left := range paths {
				for _, right := range parts {
					*budget -= 1 + len(left) + len(right)
					if *budget < 0 {
						return nil, false
					}
					joined = append(joined, append(left[:len(left):len(left)], right...))
				}
			}
			paths = joined
		}
		return paths, true
	default:
		*budget--
		if *budget < 0 {
			return nil, false
		}
		switch node.Op {
		case syntax.OpPlus, syntax.OpStar, syntax.OpQuest, syntax.OpRepeat:
			if !templateFixedSequence(node.Sub[0]) || templateRegexMinimumWidth(node.Sub[0]) != 1 {
				return nil, false
			}
		default:
			if !templateFixedSequence(node) {
				return nil, false
			}
		}
		if node.Op == syntax.OpLiteral && len(node.Rune) > 1 {
			var run []*syntax.Regexp
			for i := range node.Rune {
				letter := *node
				letter.Rune = node.Rune[i : i+1]
				run = append(run, &letter)
			}
			return [][]*syntax.Regexp{run}, true
		}
		return [][]*syntax.Regexp{{node}}, true
	}
}

// For finite lazy optional repeats, required slots try empty first.
// Work backwards to find the fewest slots needed at each position, then
// follow branch order with the remaining budget. Only the final block
// contributes captures. Search starts share the same suffix table.
func templateFiniteBranches(value, pattern, prefix, repl string, global bool) (string, bool) {
	start, body, end := templateRepeatEnvelope(pattern)
	multiline := strings.Contains(prefix, "m")
	group := boundedTemplateGroup.FindStringSubmatch(body)
	if group == nil || group[1] != "?:" || group[6] != "?" {
		return "", false
	}
	required, _ := strconv.Atoi(group[3])
	limit := required
	if group[5] != "" {
		limit, _ = strconv.Atoi(group[5])
	}
	if limit < required {
		return "", false
	}
	// Empty required slots are skipped first. Preserve the number of
	// spare slots when capping the consuming iterations at input length.
	if limit > maxTemplateValue {
		required = max(0, maxTemplateValue-(limit-required))
		limit = maxTemplateValue
	}
	opt, err := syntax.Parse(prefix+group[2], syntax.Perl)
	if err != nil || opt.Op != syntax.OpQuest || opt.Flags&syntax.NonGreedy == 0 {
		return "", false
	}
	block := opt.Sub[0]
	if group[4] == "," {
		// The ordinary lazy loop already handles non-nullable blocks.
		if templateRegexMinimumWidth(block) != 0 {
			return "", false
		}
		limit = maxTemplateValue
		required = 0
	}
	alternatives := block
	if block.Op == syntax.OpCapture {
		alternatives = block.Sub[0]
	}
	if alternatives.Op != syntax.OpAlternate || block.MaxCap() == 0 {
		return "", false
	}
	final, err := regexp.Compile("^(?:" + block.String() + ")$")
	if err != nil {
		return "", false
	}
	names := final.SubexpNames()
	hasNames := false
	for _, name := range names {
		hasNames = hasNames || name != ""
	}
	suffix := strings.TrimSuffix(strings.TrimSuffix(end, "$"), `\z`)
	var offsets []int
	for i := range value {
		offsets = append(offsets, i)
	}
	n := len(offsets)
	offsets = append(offsets, len(value))
	type term struct {
		source                        *syntax.Regexp
		width                         int
		re                            *regexp.Regexp
		ends, window, cost, advancing []int
		lazy                          bool
	}
	var branches [][]term
	work := 0
	parts := alternatives.Sub
	budget := 8192
	if paths, ok := templateChoicePaths(alternatives, &budget); ok && len(paths) > len(parts) {
		parts = nil
		cells := 0
		for _, path := range paths {
			cells += (n + 1) * (1 + len(path))
			if cells > 1000000 {
				return "", false
			}
			parts = append(parts, &syntax.Regexp{Op: syntax.OpConcat, Sub: path})
		}
	}
	for _, part := range parts {
		var sequence []term
		var collectRuns func(*syntax.Regexp) bool
		collectRuns = func(run *syntax.Regexp) bool {
			switch run.Op {
			case syntax.OpCapture, syntax.OpConcat:
				for _, child := range run.Sub {
					if !collectRuns(child) {
						return false
					}
				}
				return true
			case syntax.OpEmptyMatch:
				return true
			}
			unit, low, high := run, 1, 1
			switch run.Op {
			case syntax.OpRepeat:
				unit, low, high = run.Sub[0], run.Min, run.Max
			case syntax.OpPlus:
				unit, high = run.Sub[0], -1
			case syntax.OpStar:
				unit, low, high = run.Sub[0], 0, -1
			case syntax.OpQuest:
				unit, low = run.Sub[0], 0
			}
			if !templateFixedSequence(unit) || templateRegexMinimumWidth(unit) != 1 {
				return false
			}
			re, err := regexp.Compile("^(?:" + unit.String() + ")$")
			if err != nil {
				return false
			}
			ends := make([]int, n+1)
			ends[n] = n
			for i := n - 1; i >= 0; i-- {
				ends[i] = i
				if re.MatchString(value[offsets[i]:offsets[i+1]]) {
					ends[i] = ends[i+1]
				}
			}
			if high >= 0 {
				for i := range ends {
					ends[i] = min(ends[i], i+high)
				}
			}
			sequence = append(sequence, term{source: run, width: low, ends: ends, cost: make([]int, n+1), lazy: run.Flags&syntax.NonGreedy != 0})
			return true
		}
		if collectRuns(part) && len(sequence) > 0 {
			for k := range sequence {
				sequence[k].advancing = make([]int, n+1)
			}
			branches = append(branches, sequence)
			continue
		}
		// Visit the variable terms left to right. The first term's
		// preferred width takes priority over all subsequent choices.
		var terms []*syntax.Regexp
		var collect func(*syntax.Regexp)
		collect = func(node *syntax.Regexp) {
			switch node.Op {
			case syntax.OpCapture, syntax.OpConcat:
				for _, child := range node.Sub {
					collect(child)
				}
			case syntax.OpQuest:
				// The final capture matcher is already compiled. Normalize
				// optional terms for the width search, preserving laziness.
				node.Op, node.Min, node.Max = syntax.OpRepeat, 0, 1
				terms = append(terms, node)
			case syntax.OpRepeat:
				if node.Min != node.Max && node.Max >= 0 {
					terms = append(terms, node)
				}
			}
		}
		collect(part)
		var visit func(int) bool
		visit = func(index int) bool {
			if index < len(terms) {
				term := terms[index]
				low, high := term.Min, term.Max
				defer func() { term.Min, term.Max = low, high }()
				for i := low; i <= high; i++ {
					count := i
					if term.Flags&syntax.NonGreedy == 0 {
						count = high - (i - low)
					}
					term.Min, term.Max = count, count
					if !visit(index + 1) {
						return false
					}
				}
				return true
			}
			width := templateRegexMinimumWidth(part)
			work += min(width, n+1) * max(n, 1)
			if !templateFixedSequence(part) || work > 1000000 {
				return false
			}
			// Empty slots are already represented by skipping the lazy
			// optional wrapper. Never add a self-loop to the suffix table.
			if width == 0 || width > n {
				return true
			}
			re, err := regexp.Compile("^(?:" + part.String() + ")$")
			if err != nil {
				return false
			}
			branches = append(branches, []term{{width: width, re: re, cost: make([]int, n+1)}})
			return true
		}
		if !visit(0) {
			return "", false
		}
	}
	need := make([]int, n+1)
	for i := n; i >= 0; i-- {
		after := offsets[i] + len(suffix)
		lineEnd := multiline && strings.HasSuffix(end, "$") && after < len(value) && value[after] == '\n'
		need[i] = limit + 1
		if strings.HasPrefix(value[offsets[i]:], suffix) && (suffix == end || after == len(value) || lineEnd) {
			need[i] = 0
		}
		for _, sequence := range branches {
			// A term's cost counts the slots needed after finishing this
			// branch. Visit the tail first so optional terms can stay put.
			next := need
			for k := len(sequence) - 1; k >= 0; k-- {
				t := &sequence[k]
				j := i + max(1, t.width)
				t.cost[i] = limit + 1
				if t.ends == nil {
					if j <= n && t.re.MatchString(value[offsets[i]:offsets[j]]) {
						t.cost[i] = next[j]
					}
				} else {
					q := t.window
					for len(q) > 0 && q[0] > t.ends[i] {
						q = q[1:]
					}
					if j <= t.ends[i] {
						for len(q) > 0 && next[q[len(q)-1]] >= next[j] {
							q = q[:len(q)-1]
						}
						q = append(q, j)
						t.cost[i] = next[q[0]]
					}
					t.window = q
				}
				// Before consuming anything, skipping a term is valid
				// only if a later term can advance in this same branch.
				if t.width == 0 && k+1 < len(sequence) {
					t.cost[i] = min(t.cost[i], next[i])
				}
				if t.advancing != nil {
					t.advancing[i] = t.cost[i]
				}
				next = t.cost
			}
			need[i] = min(need[i], 1+next[i])
		}
		// Empty trailing terms can continue with any branch at i.
		// Publish that cost only once all branches have been checked.
		for _, sequence := range branches {
			for k := len(sequence) - 1; k >= 0 && sequence[k].width == 0; k-- {
				sequence[k].cost[i] = min(sequence[k].cost[i], need[i])
			}
		}
	}
	var out strings.Builder
	var best, candidate []int
	last := 0
	for at := 0; at <= n; at++ {
		if start != "" && at != 0 && !(multiline && start == "^" && value[offsets[at]-1] == '\n') {
			continue
		}
		if need[at] > limit {
			continue
		}
		slots := max(need[at], limit-required)
		prev, i := at, at
		for need[i] != 0 {
			prev = i
			var winner []term
			best = best[:0]
			for _, sequence := range branches {
				i = prev
				if winner != nil && (sequence[0].source == nil || sequence[0].source != winner[0].source) {
					break
				}
				candidate = candidate[:0]
				if sequence[0].cost[i] >= slots || sequence[0].advancing != nil && sequence[0].advancing[i] >= slots {
					continue
				}
				for k, t := range sequence {
					if t.ends == nil {
						i += t.width
						continue
					}
					next := need
					if k+1 < len(sequence) {
						next = sequence[k+1].cost
					}
					lo, hi := i+t.width, t.ends[i]
					for lo <= hi {
						work++
						if work > 1000000 {
							return "", false
						}
						j := hi
						if t.lazy {
							j = lo
						}
						viable := next[j] < slots
						if j == prev {
							viable = k+1 < len(sequence) && sequence[k+1].advancing[j] < slots
						}
						if viable {
							i = j
							break
						}
						if t.lazy {
							lo++
						} else {
							hi--
						}
					}
					if lo > hi {
						return "", false
					}
					candidate = append(candidate, i)
				}
				// A shared quantifier chooses its width before the nested
				// alternative chooses a branch. Ties keep source order.
				prefer := winner == nil
				for k := 0; k < min(len(best), len(candidate)) && winner[k].source == sequence[k].source; k++ {
					if best[k] != candidate[k] {
						prefer = (candidate[k] < best[k]) == sequence[k].lazy
						break
					}
				}
				if prefer {
					winner = sequence
					best = append(best[:0], candidate...)
					if len(best) == 0 {
						best = append(best, i)
						break
					}
				}
			}
			if winner != nil {
				i = best[len(best)-1]
				slots--
			}
			if i == prev {
				return "", false
			}
		}
		// Match just the last block so skipped captures start unset.
		m := make([]int, 2*len(names))
		for k := range m {
			m[k] = -1
		}
		if i != at {
			m = final.FindStringSubmatchIndex(value[offsets[prev]:offsets[i]])
			if m == nil {
				return "", false
			}
			for k, pos := range m {
				if pos >= 0 {
					m[k] += offsets[prev]
				}
			}
		}
		m[0], m[1] = offsets[at], offsets[i]+len(suffix)
		out.WriteString(value[last:m[0]])
		text, ok := jsReplacement(repl, value, m, names, hasNames, maxTemplateOutput-out.Len())
		if !ok {
			return "", false
		}
		out.WriteString(text)
		last = m[1]
		if !global {
			break
		}
		// The envelope accepts only ASCII punctuation after the block.
		at = max(at, i+len(suffix)-1)
	}
	if out.Len()+len(value)-last > maxTemplateOutput {
		return "", false
	}
	return out.String() + value[last:], true
}

func templateFixedSequence(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpEmptyMatch:
		return true
	case syntax.OpCapture:
		return templateFixedSequence(re.Sub[0])
	case syntax.OpLiteral, syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return true
	case syntax.OpRepeat:
		return re.Min == re.Max && templateFixedSequence(re.Sub[0])
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			if !templateFixedSequence(sub) {
				return false
			}
		}
		return true
	}
	return false
}

func templateRegexReplace(value, pattern, flags, repl string) (string, bool) {
	prefix, global := "", false
	for _, f := range flags {
		switch f {
		case 'g':
			global = true
		case 'i', 'm', 's':
			prefix += string(f)
		case 'u':
		default:
			return "", false
		}
	}
	if prefix != "" {
		prefix = "(?" + prefix + ")"
	}
	lineBreak := `(?:\r\n|[\n\v\f\r\x{85}\x{2028}\x{2029}])`
	for {
		if rest, ok := strings.CutPrefix(pattern, "(*UTF)"); ok {
			// Go already matches Unicode code points.
			pattern = rest
		} else if rest, ok := strings.CutPrefix(pattern, "(*LF)"); ok {
			// Go uses LF for dots and multiline anchors.
			pattern = rest
		} else if rest, ok := strings.CutPrefix(pattern, "(*BSR_ANYCRLF)"); ok {
			pattern, lineBreak = rest, `(?:\r\n|[\r\n])`
		} else if rest, ok := strings.CutPrefix(pattern, "(*BSR_UNICODE)"); ok {
			pattern, lineBreak = rest, `(?:\r\n|[\n\v\f\r\x{85}\x{2028}\x{2029}])`
		} else {
			break
		}
	}
	var capture []string
	re, err := regexp.Compile(prefix + expandTemplateLineBreaks(pattern, lineBreak))
	if err != nil {
		if result, ok := templateRepeatedRun(value, pattern, prefix, repl, global); ok {
			return result, true
		}
		if result, ok := templateCompositeRun(value, pattern, prefix, repl, global); ok {
			return result, true
		}
		if result, ok := templateFiniteBranches(value, pattern, prefix, repl, global); ok {
			return result, true
		}
	}
	// Go accepts a single required iteration of a nullable group, but its
	// unbounded loop can stop before consuming the remaining blocks.
	if err != nil || strings.Contains(pattern, ",}?") || strings.Contains(pattern, "{1,}") {
		if literal, logicalCapture, ok := flattenTemplateExactLiteral(pattern, value, prefix); ok &&
			(err != nil || len(logicalCapture) != 0) {
			if fallback, fallbackErr := regexp.Compile(prefix + expandTemplateLineBreaks(literal, lineBreak)); fallbackErr == nil {
				re, err, capture = fallback, nil, logicalCapture
			}
		}
	}
	if err != nil {
		if sequence, ok := flattenTemplateRepeatSequence(pattern); ok {
			re, err = regexp.Compile(prefix + expandTemplateLineBreaks(sequence, lineBreak))
		}
		if err != nil {
			return "", false
		}
	}
	// Expanded optional empty iterations in an open repeat
	// do not replace the previous consuming captures.
	preserveConsuming := false
	requiredNullable := 0
	if len(capture) != 0 {
		_, bodyPattern, _ := templateRepeatEnvelope(pattern)
		group := boundedTemplateGroup.FindStringSubmatch(bodyPattern)
		preserveConsuming = group != nil && group[4] != "" && group[5] == ""
		if preserveConsuming && group[1] != "?:" {
			body, parseErr := syntax.Parse(group[2], syntax.Perl)
			if parseErr == nil && body.Op == syntax.OpQuest && templateRegexMinimumWidth(body.Sub[0]) > 0 {
				requiredNullable, _ = strconv.Atoi(group[3])
			}
		}
	}
	var b strings.Builder
	names := re.SubexpNames()
	if len(capture) != 0 {
		logicalNames := capture
		if capture[0] == "#lastBlock" || strings.HasPrefix(capture[0], "#iteration:") {
			logicalNames = capture[1:]
		}
		names = append([]string{""}, logicalNames...)
	}
	hasNames := false
	for _, name := range names {
		if name != "" {
			hasNames = true
			break
		}
	}
	last := 0
	matches := re.FindAllStringSubmatchIndex(value, -1)
	if global {
		matches = templateEmptyMatches(re, value, matches)
	}
	for _, m := range matches {
		if len(capture) > 0 && capture[0] == "#lastBlock" {
			for i := 4; i < len(m); i += 2 {
				if m[i] < m[2] {
					m[i], m[i+1] = -1, -1
				}
			}
			m = append(m[:2], m[4:]...)
		} else if len(capture) > 0 && strings.HasPrefix(capture[0], "#iteration:") {
			logical := append([]int(nil), m[:2]...)
			stride := 2 * len(capture)
			minimum, _ := strconv.Atoi(strings.TrimPrefix(capture[0], "#iteration:"))
			for i := len(m) - stride; i >= 2; i -= stride {
				if m[i] >= 0 && (m[i] != m[i+1] || (i-2)/stride < minimum) {
					logical = append(logical, m[i+2:i+stride]...)
					break
				}
			}
			m = logical
		} else if len(capture) != 0 {
			logical := make([]int, 2+2*len(capture))
			logical[0], logical[1] = m[0], m[1]
			for group := range capture {
				start, end := -1, -1
				for i := 2 + 2*group; i < len(m); i += 2 * len(capture) {
					iteration := (i - 2) / (2 * len(capture))
					outer := 2 + iteration*2*len(capture)
					if iteration < requiredNullable && m[outer] >= 0 && m[outer] == m[outer+1] {
						start, end = m[i], m[i+1]
					} else if m[i] >= 0 && (!preserveConsuming || start < 0 || m[i] != m[i+1]) {
						start, end = m[i], m[i+1]
					}
				}
				logical[2+2*group], logical[3+2*group] = start, end
			}
			m = logical
		}
		b.WriteString(value[last:m[0]])
		expanded, ok := jsReplacement(repl, value, m, names, hasNames, maxTemplateOutput-b.Len())
		if !ok {
			return "", false
		}
		b.WriteString(expanded)
		last = m[1]
		if !global {
			break
		}
	}
	if b.Len()+len(value)-last > maxTemplateOutput {
		return "", false
	}
	b.WriteString(value[last:])
	return b.String(), true
}

// formatStringTemplate is WeKan's formatStringTemplate.
func formatStringTemplate(raw any, format, separator string, context map[string]string) string {
	values, ok := raw.([]any)
	if !ok {
		return ""
	}
	var out []string
	for _, v := range values {
		value, ok := v.(string)
		if !ok || strings.TrimSpace(value) == "" {
			continue
		}
		out = append(out, templateTokens.ReplaceAllStringFunc(format, func(token string) string {
			if strings.HasPrefix(token, "${") {
				var spec map[string]any
				if json.Unmarshal([]byte(token[1:]), &spec) == nil {
					regex, rok := spec["regex"].(string)
					repl, pok := spec["replace"].(string)
					flags, fok := spec["flags"].(string)
					if _, has := spec["flags"]; !has {
						fok = true
					}
					if !rok || !pok || !fok {
						return token
					}
					if len([]rune(regex)) > maxTemplateRegex || len([]rune(value)) > maxTemplateValue {
						return token
					}
					if res, ok := templateRegexReplace(value, regex, flags, repl); ok {
						return res
					}
					return token
				}
				return token // not a regex object: WeKan leaves it as written
			}
			parts := strings.Split(strings.ToLower(token[2:len(token)-1]), "|")
			name := parts[0]
			if len(parts) > 2 || (len(parts) == 2 && parts[1] != "urlencode") {
				return token
			}
			var result string
			switch {
			case name == "value":
				result = value
			case templateContextKeys[name]:
				r, has := context[name]
				if !has {
					return token
				}
				result = r
			default:
				return token
			}
			if len(parts) == 2 {
				if !utf8.ValidString(result) {
					return token // JavaScript's encodeURIComponent throws on a lone surrogate
				}
				return encodeURIComponent(result)
			}
			return result
		}))
	}
	return strings.Join(out, separator)
}
