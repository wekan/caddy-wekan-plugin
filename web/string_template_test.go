package web

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// WeKan's tests/customFieldStringTemplate.test.cjs, case for case, and its
// tests/templateRegexDos.test.cjs's pattern.
func TestFormatStringTemplate(t *testing.T) {
	ctx := map[string]string{"card.title": "Card", "board.title": "Board", "list.title": "List", "swimlane.title": "Lane"}
	for _, c := range []struct {
		raw              any
		format, sep, out string
		ctx              map[string]string
	}{
		{[]any{"one", "", " ", "two"}, "%{VALUE}", ", ", "one, two", nil},
		{nil, "%{value}", "", "", nil},
		{[]any{nil, 42.0, "x"}, "%{value}", "", "x", nil},
		{[]any{"a", "b"}, "%{card.title}/{%board.title}/%{LIST.TITLE}/{%swimlane.title}:%{value}", ";", "Card/Board/List/Lane:a;Card/Board/List/Lane:b", ctx},
		{[]any{"Ö & # ? / $&"}, "https://example.org/?v=%{value|urlencode}&c=%{card.title|urlencode}", "",
			"https://example.org/?v=%C3%96%20%26%20%23%20%3F%20%2F%20%24%26&c=Card%20%26%20title", map[string]string{"card.title": "Card & title"}},
		{[]any{"\xed\xa0\x80"}, "%{value|urlencode}", "", "%{value|urlencode}", nil},
		// Negative: unknown, missing and arbitrary paths stay literal.
		{[]any{"x"}, "%{card.secret} %{constructor} %{card.title.toUpperCase()} %{swimlane.title} %{value|eval} %{value|urlencode|eval}", "",
			"%{card.secret} %{constructor} %{card.title.toUpperCase()} %{swimlane.title} %{value|eval} %{value|urlencode|eval}", map[string]string{"card.secret": "secret"}},
		// Negative: what is inserted is not read again.
		{[]any{"%{card.title} $&"}, "%{value} / %{card.title}", "", "%{card.title} $& / %{value}", map[string]string{"card.title": "%{value}"}},
		{[]any{"aaaBB"}, `${"regex":"(a{2,3})","flags":"gi","replace":"[$1]"}`, "", "[aaa]BB", nil},
		{[]any{"abc"}, `${"regex":"abc","replace":"123"}`, "", "123", nil},
		{[]any{`a"b`}, `${"regex":"a\"b","replace":"ok"}`, "", "ok", nil},
		{[]any{"a-a-a"}, `${"regex":"a","replace":"b"}`, "", "b-a-a", nil}, // no g: the first only
		{[]any{"a-a-a"}, `${"regex":"a","flags":"g","replace":"<$&>"}`, "", "<a>-<a>-<a>", nil},
	} {
		if got := formatStringTemplate(c.raw, c.format, c.sep, c.ctx); got != c.out {
			t.Errorf("%q on %v: %q, want %q", c.format, c.raw, got, c.out)
		}
	}
	// Negative: a regex it cannot run stays visible.
	for _, spec := range []string{`${"regex":"[","replace":"x"}`, `${"regex":"a","flags":"bad","replace":"b"}`,
		`${"regex":"a"}`, `${bad}`, `${"regex":2,"replace":"b"}`, `${value}`, `${"regex":"(?<=a)b","replace":"x"}`} {
		if got := formatStringTemplate([]any{"a"}, spec, "", nil); got != spec {
			t.Errorf("negative: %q stays as written: %q", spec, got)
		}
	}
	// Negative: over the caps, the token stays; and a catastrophic pattern
	// (WeKan's ReDoS) answers at once on RE2.
	long := `${"regex":"` + strings.Repeat("a", maxTemplateRegex+1) + `","replace":"x"}`
	if got := formatStringTemplate([]any{"a"}, long, "", nil); got != long {
		t.Error("negative: a pattern over 200 characters is not run")
	}
	start := time.Now()
	_ = formatStringTemplate([]any{strings.Repeat("a", 5000) + "!"}, `${"regex":"(a+)+$","replace":"x"}`, "", nil)
	if time.Since(start) > time.Second {
		t.Errorf("negative: (a+)+$ takes %s", time.Since(start))
	}
}

func TestTemplateRegexReplacementContext(t *testing.T) {
	got, ok := templateRegexReplace("猫1a2", `\d`, "g", "$"+string(rune(96))+"|$&|$'")
	if !ok || got != "猫猫|1|a2a猫1a|2|" {
		t.Fatalf("global replacement = %q, %t", got, ok)
	}
	if _, ok := templateRegexReplace(strings.Repeat("a", 2000), "a", "g", "$'"); ok {
		t.Fatal("replacement exceeded the output limit")
	}
}

func TestTemplateRegexNamedReplacement(t *testing.T) {
	tests := []struct {
		value, pattern, replacement, want string
	}{
		{"a12 34", "(?<word>a+)?(?P<number>[0-9]+)", "[$<word>:$<number>:$<missing>]", "[a:12:] [:34:]"},
		{"a", "(a)", "$<word>", "$<word>"},
		{"a", "(?<word>a)", "$<word", "$<word"},
		{"ab", "(?<v>a)|(?<v>b)", "<$<v>>", "<a><b>"},
		{"aaab!ccc!", "(?:(?<left>a{3}(?<inner>b)?)?(?<right>c{3})?){2,}?!", "[$<left>/$<inner>/$<right>]", "[//][//]"},
	}
	for _, test := range tests {
		got, ok := templateRegexReplace(test.value, test.pattern, "g", test.replacement)
		if !ok || got != test.want {
			t.Errorf("%s: got %q with success %v, want %q", test.pattern, got, ok, test.want)
		}
	}
}

func TestTemplateRegexNestedExactLiteral(t *testing.T) {
	value := strings.Repeat("a", 2000)
	got, ok := templateRegexReplace(value+"!", "(?:a{1000}){2}", "", "matched")
	if !ok || got != "matched!" {
		t.Fatalf("nested count: success %v, output length %d", ok, len(got))
	}
	got, ok = templateRegexReplace(value[:len(value)-1], "(?:a{1000}){2}", "", "matched")
	if !ok || got != value[:len(value)-1] {
		t.Fatal("short subject should remain unchanged")
	}
	if _, ok := templateRegexReplace(value, "(?:a{1000}){1000}", "", "matched"); ok {
		t.Fatal("expanded pattern exceeds the subject budget")
	}
}

func TestTemplateRegexCapsWideNullableRangeToSubject(t *testing.T) {
	value := strings.Repeat("a", 600) + "!"
	for _, pattern := range []string{
		"^(?:(?<inner>a{600})?){1,10000}!$",
		"^(?:(?<inner>a{600})??){1,10000}?!$",
	} {
		got, ok := templateRegexReplace(value, pattern, "", "[$<inner>]")
		if !ok || got != "["+value[:600]+"]" {
			t.Fatalf("%s: output length %d, ok = %v", pattern, len(got), ok)
		}
	}
}

func TestTemplateRegexWideCharacterClass(t *testing.T) {
	value := strings.Repeat("12", 599) + "89!"
	for _, pattern := range []string{
		`^(?<last>[0-9]{2}){600}!$`,
		`^(?<last>[[:digit:]]{2}){600}!$`,
		`^(?<last>\d{2}){600}!$`,
		`^(?<last>[\dA-Z]{2}){600}!$`,
	} {
		got, ok := templateRegexReplace(value, pattern, "", "[$<last>]")
		if !ok || got != "[89]" {
			t.Fatalf("%s: output length %d, ok = %v", pattern, len(got), ok)
		}
	}
	got, ok := templateRegexReplace(value, `^(?<run>[0-9]{1001,1200})!$`, "", "[$<run>]")
	if !ok || got != "["+value[:1200]+"]" {
		t.Fatalf("wide class range: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexWideUnicodeAtom(t *testing.T) {
	value := strings.Repeat("猫", 1198) + "é𐐀!"
	for _, pattern := range []string{
		`^(?<last>\p{L}{2}){600}!$`,
		`^(?<last>[\p{L}0-9]{2}){600}!$`,
	} {
		got, ok := templateRegexReplace(value, pattern, "", "[$<last>]")
		if !ok || got != "[é𐐀]" {
			t.Fatalf("%s: output length %d, ok = %v", pattern, len(got), ok)
		}
	}
	for _, pattern := range []string{
		`^猫{1200}$`,
		`^\x{732B}{1200}$`,
		`^\x{00000000732B}{1200}$`,
		`^[\x{732B}a]{1200}$`,
	} {
		got, ok := templateRegexReplace(strings.Repeat("猫", 1200), pattern, "", "matched")
		if !ok || got != "matched" {
			t.Fatalf("%s: output length %d, ok = %v", pattern, len(got), ok)
		}
	}
}

func TestTemplateRegexWideAlternativesWithLiteralPipes(t *testing.T) {
	pattern := `^\|{1200}(left)$|^[b|]{1300}(right)$`
	for _, test := range []struct{ value, want string }{
		{strings.Repeat("|", 1200) + "left", "left:"},
		{strings.Repeat("b", 1299) + "|right", ":right"},
	} {
		got, ok := templateRegexReplace(test.value, pattern, "", "$1:$2")
		if !ok || got != test.want {
			t.Fatalf("literal pipe alternative: output length %d, ok = %v", len(got), ok)
		}
	}
}

func TestTemplateRegexWideNamedAlternatives(t *testing.T) {
	pattern := `^a{1200}(?<left>left)$|^b{1300}(?<right>right)$`
	for _, test := range []struct{ value, want string }{
		{strings.Repeat("a", 1200) + "left", "left::"},
		{strings.Repeat("b", 1300) + "right", ":right:"},
	} {
		got, ok := templateRegexReplace(test.value, pattern, "", "$<left>:$<right>:$<missing>")
		if !ok || got != test.want {
			t.Fatalf("named alternative: output length %d, ok = %v", len(got), ok)
		}
	}
}

func TestTemplateRegexWideGlobalCapturedAlternatives(t *testing.T) {
	value := "pre " + strings.Repeat("b", 1300) + "right / " + strings.Repeat("a", 1200) + "left end"
	pattern := `a{1200}(?<left>left)|b{1300}(?<right>right)`
	got, ok := templateRegexReplace(value, pattern, "g", "[$<left>:$<right>]")
	if !ok || got != "pre [:right] / [left:] end" {
		t.Fatalf("global captured alternatives: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexWideGlobalCapturedLiteralPipes(t *testing.T) {
	value := strings.Repeat("b", 1300) + "|right / " + strings.Repeat("a", 1200) + "left|"
	got, ok := templateRegexReplace(value, `a{1200}(left\|)|b{1300}(\|right)`, "g", "[$1:$2]")
	if !ok || got != "[:|right] / [left|:]" {
		t.Fatalf("global captured literal pipes: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexWideGlobalLiteralAlternatives(t *testing.T) {
	value := "pre " + strings.Repeat("b", 1300) + " / " + strings.Repeat("a", 1200) + " end"
	got, ok := templateRegexReplace(value, `a{1200}|b{1300}`, "g", "X")
	if !ok || got != "pre X / X end" {
		t.Fatalf("global literal alternatives: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexWideMultilineAlternatives(t *testing.T) {
	left := strings.Repeat("a", 1200) + "left"
	right := strings.Repeat("b", 1300) + "right"
	value := "header\n" + right + "\n" + left
	pattern := `^a{1200}(left)$|^b{1300}(right)$`
	got, ok := templateRegexReplace(value, pattern, "m", "$1:$2")
	if !ok || got != "header\n:right\n"+left {
		t.Fatalf("multiline alternatives: output length %d, ok = %v", len(got), ok)
	}
	got, ok = templateRegexReplace(value, pattern, "gm", "$1:$2")
	if !ok || got != "header\n:right\nleft:" {
		t.Fatalf("global multiline alternatives: output length %d, ok = %v", len(got), ok)
	}
	got, ok = templateRegexReplace(right+"\r\n"+left, pattern, "gm", "$1:$2")
	if !ok || got != right+"\r\nleft:" {
		t.Fatalf("global CRLF alternatives: output length %d, ok = %v", len(got), ok)
	}
	value = "$1 header\n" + left + "\n$2 footer"
	got, ok = templateRegexReplace(value, pattern, "gm", "$`[$1]$'")
	if !ok || got != "$1 header\n$1 header\n[left]\n$2 footer\n$2 footer" {
		t.Fatalf("global multiline replacement context: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexNestedMultilineAlternatives(t *testing.T) {
	input := "header\naaa\nend\nbbbbb\nend\nfooter"
	pattern := `^(?:(?<left>a{2,4})|(?<right>b{3,5}))\nend$`
	got, ok := templateRegexReplace(input, pattern, "gm", "[$<left>/$<right>]")
	if !ok || got != "header\n[aaa/]\n[/bbbbb]\nfooter" {
		t.Fatalf("got %q with success %v", got, ok)
	}
}

func TestTemplateRegexNestedMultilineAlternativesWithPrefix(t *testing.T) {
	input := "header\nstart\naaa\nstart\nbbbbb\nfooter"
	pattern := `^start\n(?:(?<left>a{2,4})|(?<right>b{3,5}))$`
	got, ok := templateRegexReplace(input, pattern, "gm", "[$<left>/$<right>]")
	if !ok || got != "header\n[aaa/]\n[/bbbbb]\nfooter" {
		t.Fatalf("got %q with success %v", got, ok)
	}
}

func TestTemplateRegexNestedMultilineAlternativesWithCRLF(t *testing.T) {
	input := "start\r\naaa\r\nend\nstart\r\nbbbbb\r\nend"
	pattern := `^start\r\n(?:(?<left>a{2,4})|(?<right>b{3,5}))\r\nend$`
	got, ok := templateRegexReplace(input, pattern, "gm", "[$<left>/$<right>]")
	if !ok || got != "[aaa/]\n[/bbbbb]" {
		t.Fatalf("got %q with success %v", got, ok)
	}
}

func TestTemplateRegexNamedMultilineWrapperWithVariableNewlines(t *testing.T) {
	input := "start\r\naaa\nend\nstart\nbbbbb\r\nend"
	pattern := `^start\R(?<outer>(?<left>a{2,4})|(?<right>b{3,5}))\Rend$`
	got, ok := templateRegexReplace(input, pattern, "gm", "[$<outer>/$<left>/$<right>]")
	if !ok || got != "[aaa/aaa/]\n[bbbbb//bbbbb]" {
		t.Fatalf("got %q with success %v", got, ok)
	}
	for _, pattern := range []string{`\Q\R\E`, `\\R`} {
		if got, ok := templateRegexReplace(`\R`, pattern, "", "literal"); !ok || got != "literal" {
			t.Fatalf("literal %q: got %q with success %v", pattern, got, ok)
		}
	}
}

func TestTemplateRegexVariableNewlinesRespectCharacterClasses(t *testing.T) {
	for _, test := range []struct{ pattern, input string }{
		{`^[[:alpha:]x]\R$`, "A\n"},
		{`^[]x]\R$`, "]\r\n"},
		{`^[^]x]\R$`, "A\n"},
	} {
		if got, ok := templateRegexReplace(test.input, test.pattern, "", "matched"); !ok || got != "matched" {
			t.Errorf("%s: got %q with success %v", test.pattern, got, ok)
		}
	}
	for _, pattern := range []string{`[[:alpha:]\R]`, `[]\R]`, `[^]\R]`} {
		if _, ok := templateRegexReplace("R", pattern, "", "matched"); ok {
			t.Errorf("%s: accepted an unsupported atom inside a character class", pattern)
		}
	}
}

func TestTemplateRegexExplicitLF(t *testing.T) {
	for _, test := range []struct{ pattern, flags, want string }{
		{`(*LF)^.+$`, "gm", "X\nX"},
		{`(*LF)(*BSR_ANYCRLF)\R`, "", "aXb"},
		{`(*LF)(*UTF)^.+$`, "gm", "X\nX"},
	} {
		if got, ok := templateRegexReplace("a\r\nb", test.pattern, test.flags, "X"); !ok || got != test.want {
			t.Errorf("%s: got %q with success %v, want %q", test.pattern, got, ok, test.want)
		}
	}
	if _, ok := templateRegexReplace("a", `a(*LF)`, "", "X"); ok {
		t.Error("accepted an LF directive after pattern text")
	}
}

func TestTemplateRegexExplicitUTF(t *testing.T) {
	for _, test := range []struct{ input, pattern, want string }{
		{"😀", `(*UTF)^.$`, "X"},
		{"猫", `(*UTF)\A猫\z`, "X"},
		{"猫\r\n😀", `(*UTF)(*BSR_ANYCRLF)^猫\R😀$`, "X"},
	} {
		if got, ok := templateRegexReplace(test.input, test.pattern, "", "X"); !ok || got != test.want {
			t.Errorf("%s: got %q with success %v, want %q", test.pattern, got, ok, test.want)
		}
	}
	if _, ok := templateRegexReplace("a", `a(*UTF)`, "", "X"); ok {
		t.Error("accepted a UTF directive after consuming pattern text")
	}
}

func TestTemplateRegexVariableNewlineDirectives(t *testing.T) {
	input := "\r\n\u2028\v\r\n"
	for _, test := range []struct{ pattern, want string }{
		{`(*BSR_ANYCRLF)\R+`, "X\u2028\vX"},
		{`(*BSR_ANYCRLF)(*BSR_UNICODE)\R+`, "X"},
		{`(*BSR_UNICODE)(*BSR_ANYCRLF)\R+`, "X\u2028\vX"},
	} {
		if got, ok := templateRegexReplace(input, test.pattern, "g", "X"); !ok || got != test.want {
			t.Errorf("%s: got %q with success %v, want %q", test.pattern, got, ok, test.want)
		}
	}
}

func TestTemplateRegexWideRepeatWithVariableNewlines(t *testing.T) {
	input := "start\r\n" + strings.Repeat("a", 1200) + "\nend"
	got, ok := templateRegexReplace(input, `^start\R(a{1200})\Rend$`, "", "[$1]")
	if !ok || got != "["+strings.Repeat("a", 1200)+"]" {
		t.Fatalf("got length %d with success %v, want the wide capture", len(got), ok)
	}
}

func TestTemplateRegexNamedMultilineWrapperWithCRLF(t *testing.T) {
	input := "start\r\naaa\r\nend\nstart\r\nbbbbb\r\nend"
	pattern := `^start\r\n(?<outer>(?<left>a{2,4})|(?<right>b{3,5}))\r\nend$`
	got, ok := templateRegexReplace(input, pattern, "gm", "[$<outer>/$<left>/$<right>]")
	if !ok || got != "[aaa/aaa/]\n[bbbbb//bbbbb]" {
		t.Fatalf("got %q with success %v", got, ok)
	}
}

func TestTemplateRegexWideRepeatAlternatives(t *testing.T) {
	for _, test := range []struct{ value, want string }{
		{strings.Repeat("a", 1200) + "left", "left:"},
		{strings.Repeat("b", 1300) + "right", ":right"},
	} {
		for _, pattern := range []string{
			`^a{1200}(left)$|^b{1300}(right)$`,
			`\Aa{1200}(left)\z|\Ab{1300}(right)\z`,
		} {
			got, ok := templateRegexReplace(test.value, pattern, "", "$1:$2")
			if !ok || got != test.want {
				t.Fatalf("%s: output length %d, ok = %v", pattern, len(got), ok)
			}
		}
	}
}

func TestTemplateRegexWideRepeatWithNamedDelimiter(t *testing.T) {
	value := strings.Repeat("a", 1200) + "."
	got, ok := templateRegexReplace(value, `^(?<run>a{1200})(?<delimiter>\.)$`, "", "[$<delimiter>]")
	if !ok || got != "[.]" {
		t.Fatalf("named delimiter: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexWideRepeatWithNumberedCaptures(t *testing.T) {
	value := "start" + strings.Repeat("a", 1200) + "end"
	got, ok := templateRegexReplace(value, `^(start)(a{1200})(end)$`, "", "$3:$1")
	if !ok || got != "end:start" {
		t.Fatalf("numbered captures: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexTwoWideRepeats(t *testing.T) {
	left, right := strings.Repeat("a", 1200), strings.Repeat("b", 1300)
	got, ok := templateRegexReplace(left+":"+right, `^(?<left>a{1200}):(?<right>b{1300})$`, "", "[$<right>:$<left>]")
	if !ok || got != "["+right+":"+left+"]" {
		t.Fatalf("two wide repeats: output length %d, ok = %v", len(got), ok)
	}
	got, ok = templateRegexReplace(left+":"+right, `^(?<left>a{2}){600}:(?<right>b{1300})$`, "", "[$<left>:$<right>]")
	if !ok || got != "[aa:"+right+"]" {
		t.Fatalf("nested and standalone repeats: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexWideRepeatWithLiteralSuffix(t *testing.T) {
	value := strings.Repeat(".", 1200) + "END"
	got, ok := templateRegexReplace(value, `^(?<run>\.{1001,1200}?)END$`, "", "[$<run>]")
	if !ok || got != "["+value[:1200]+"]" {
		t.Fatalf("escaped repeat before literal suffix: output length %d, ok = %v", len(got), ok)
	}
	got, ok = templateRegexReplace("START"+value, `^START(?<run>\.{1001,1200}?)END$`, "", "[$<run>]")
	if !ok || got != "["+value[:1200]+"]" {
		t.Fatalf("escaped repeat between delimiters: output length %d, ok = %v", len(got), ok)
	}
	got, ok = templateRegexReplace("START"+value, `^START(?<run>\.{2}){600}END$`, "", "[$<run>]")
	if !ok || got != "[..]" {
		t.Fatalf("nested repeat between delimiters: output length %d, ok = %v", len(got), ok)
	}
	got, ok = templateRegexReplace("始"+strings.Repeat(".", 1200)+"終", `^始(?<run>\.{2}){600}終$`, "", "[$<run>]")
	if !ok || got != "[..]" {
		t.Fatalf("nested repeat between Unicode delimiters: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexWideControlEscapes(t *testing.T) {
	value := strings.Repeat("\t", 1198) + "\n\t!"
	got, ok := templateRegexReplace(value, `^(?<last>[\n\t]{2}){600}!$`, "", "[$<last>]")
	if !ok || got != "[\n\t]" {
		t.Fatalf("control escapes: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexWideWildcard(t *testing.T) {
	value := strings.Repeat("a", 1198) + "b\n!"
	pattern := `^(?<last>.{2}){600}!$`
	for _, test := range []struct{ flags, want string }{
		{"", value},
		{"s", "[b\n]"},
	} {
		got, ok := templateRegexReplace(value, pattern, test.flags, "[$<last>]")
		if !ok || got != test.want {
			t.Fatalf("flags %q: output length %d, ok = %v", test.flags, len(got), ok)
		}
	}
}

func TestTemplateRegexWideOctalEscape(t *testing.T) {
	value := strings.Repeat("a", 1200)
	for _, pattern := range []string{`^\141{1200}$`, `^[\141b]{1200}$`} {
		got, ok := templateRegexReplace(value, pattern, "", "matched")
		if !ok || got != "matched" {
			t.Fatalf("%s: output length %d, ok = %v", pattern, len(got), ok)
		}
	}
}

func TestTemplateRegexWideMixedClass(t *testing.T) {
	value := strings.Repeat("12", 599) + "A]!"
	got, ok := templateRegexReplace(value, `^(?<last>[\dA-Z\]]{2}){600}!$`, "", "[$<last>]")
	if !ok || got != "[A]]" {
		t.Fatalf("mixed class: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexWideEscapedLiteral(t *testing.T) {
	value := strings.Repeat(".", 1200) + "!"
	got, ok := templateRegexReplace(value, `^(?<last>\.{2}){600}!$`, "", "[$<last>]")
	if !ok || got != "[..]" {
		t.Fatalf("escaped block: output length %d, ok = %v", len(got), ok)
	}
	got, ok = templateRegexReplace(value, `^(?<run>\.{1001,1200})!$`, "", "[$<run>]")
	if !ok || got != "["+value[:1200]+"]" {
		t.Fatalf("escaped range: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexWideStandaloneRange(t *testing.T) {
	value := strings.Repeat("a", 1199) + "A!"
	for _, test := range []struct{ pattern, want string }{
		{"^(?<run>a{1001,1200})!$", "[" + value[:1200] + "]"},
		{"^(?<run>a{1001,1200}?)", "[" + value[:1001] + "]" + value[1001:]},
		{"^(?<run>a{1001,}?)!", "[" + value[:1200] + "]"},
	} {
		got, ok := templateRegexReplace(value, test.pattern, "i", "[$<run>]")
		if !ok || got != test.want {
			t.Fatalf("%s: output length %d, ok = %v", test.pattern, len(got), ok)
		}
	}
}

func TestTemplateRegexFixedWidthSubjectLimit(t *testing.T) {
	value := strings.Repeat("a", maxTemplateValue-1) + "A"
	for _, test := range []struct{ pattern, want string }{
		{"^(?<last>a{1}){10000}$", "[A]"},
		{"^(?<last>a{10000}){1}$", "[" + value + "]"},
		{"^(?<last>a{10000})$", "[" + value + "]"},
	} {
		got, ok := templateRegexReplace(value, test.pattern, "i", "[$<last>]")
		if !ok || got != test.want {
			t.Fatalf("%s: output length %d, ok = %v", test.pattern, len(got), ok)
		}
	}
}

func TestTemplateRegexManyFixedWidthIterations(t *testing.T) {
	value := strings.Repeat("aa", 1199) + "AA!"
	for _, test := range []struct{ pattern, replacement, want string }{
		{"^(?:a{2}){1200}!$", "matched", "matched"},
		{"^(?<last>a{2}){1200}!$", "[$<last>]", "[AA]"},
		{"^(?<last>a{2}){1,1200}!$", "[$<last>]", "[AA]"},
		{"^(?<last>a{2}){1,1200}?!$", "[$<last>]", "[AA]"},
		{"^(?<last>a{2}){1199,}", "[$<last>]", "[AA]!"},
		{"^(?<last>a{2}){1199,}?", "[$<last>]", "[aa]AA!"},
		{"^(?<last>a{2}){1,1200}", "[$<last>]", "[AA]!"},
		{"^(?<last>a{2}){1,1200}?", "[$<last>]", "[aa]" + value[2:]},
	} {
		got, ok := templateRegexReplace(value, test.pattern, "i", test.replacement)
		if !ok || got != test.want {
			t.Fatalf("%s: output length %d, ok = %v", test.pattern, len(got), ok)
		}
	}
}

func TestTemplateRegexWideFixedWidthCapture(t *testing.T) {
	lower, upper := strings.Repeat("a", 1200), strings.Repeat("A", 1200)
	got, ok := templateRegexReplace(lower+upper+"!", "^(?<last>a{1200}){2}!$", "i", "[$<last>]")
	if !ok || got != "["+upper+"]" {
		t.Fatalf("wide fixed-width capture: output length %d, ok = %v", len(got), ok)
	}
}

func TestTemplateRegexNestedExactCapture(t *testing.T) {
	value := strings.Repeat("a", 1000) + strings.Repeat("A", 1000)
	for _, test := range []struct{ pattern, replacement string }{
		{"(a{1000}){2}", "$1"},
		{"(?<last>a{1000}){2}", "$<last>"},
	} {
		got, ok := templateRegexReplace(value+"!", test.pattern, "i", test.replacement)
		if !ok || got != strings.Repeat("A", 1000)+"!" {
			t.Errorf("%s: success %v, output length %d", test.pattern, ok, len(got))
		}
	}
}

func TestTemplateRegexNestedLiteralRange(t *testing.T) {
	lower, upper := strings.Repeat("a", 1000), strings.Repeat("A", 1000)
	value := lower + upper
	tests := []struct{ pattern, replacement, want string }{
		{"(?:a{1000}){1,2}", "X", "X"},
		{"(?:a{1000}){1,2}?", "X", "X" + upper},
		{"(a{1000}){1,2}", "[$1]", "[" + upper + "]"},
		{"(?<last>a{1000}){1,2}?", "[$<last>]", "[" + lower + "]" + upper},
		{"(a{1000}){0,2}?", "[$1]", "[]" + value},
	}
	for _, test := range tests {
		got, ok := templateRegexReplace(value, test.pattern, "i", test.replacement)
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexAnchoredNestedRepeat(t *testing.T) {
	value := strings.Repeat("a", 2000)
	for _, test := range []struct{ value, pattern, flags, want string }{
		{value, `\A(?:a{1000}){2}\z`, "", "X"},
		{value + "!", `\A(?:a{1000}){2}\z`, "", value + "!"},
		{"before\n" + value + "\nafter", "^(?:a{1000}){2}$", "m", "before\nX\nafter"},
	} {
		got, ok := templateRegexReplace(test.value, test.pattern, test.flags, "X")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexOpenNestedLiteralRepeat(t *testing.T) {
	lower, upper := strings.Repeat("a", 600), strings.Repeat("A", 600)
	value := lower + upper + lower
	for _, test := range []struct{ pattern, want string }{
		{"(a{600}){2,}", "[" + lower + "]"},
		{"(a{600}){2,}?", "[" + upper + "]" + lower},
	} {
		got, ok := templateRegexReplace(value, test.pattern, "i", "[$1]")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d", test.pattern, ok, len(got))
		}
	}
}

func TestTemplateRegexExactVariableWidthGroup(t *testing.T) {
	value := strings.Repeat("a", 600) + "b" + strings.Repeat("a", 601) + "b"
	got, ok := templateRegexReplace(value, `\A(a{600,601}b){2}\z`, "", "$1")
	if !ok || got != strings.Repeat("a", 601)+"b" {
		t.Fatalf("variable-width repeat: success %v, output length %d", ok, len(got))
	}
}

func TestTemplateRegexBoundedVariableWidthGroup(t *testing.T) {
	block := strings.Repeat("a", 600) + "b"
	for _, test := range []struct{ pattern, want string }{
		{`(?:a{600,601}b){1,2}`, "X"},
		{`(?:a{600,601}b){1,2}?`, "X" + block},
	} {
		got, ok := templateRegexReplace(block+block, test.pattern, "", "X")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d", test.pattern, ok, len(got))
		}
	}
}

func TestTemplateRegexBoundedVariableWidthCapture(t *testing.T) {
	first := strings.Repeat("a", 600) + "b"
	second := strings.Repeat("a", 601) + "b"
	for _, test := range []struct{ pattern, replacement, want string }{
		{`(a{600,601}b){1,2}`, "[$1:$2]", "[" + second + ":$2]"},
		{`(?<last>a{600,601}b){1,2}?`, "[$<last>]", "[" + first + "]" + second},
	} {
		got, ok := templateRegexReplace(first+second, test.pattern, "", test.replacement)
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d", test.pattern, ok, len(got))
		}
	}
}

func TestTemplateRegexZeroMinimumVariableWidthCapture(t *testing.T) {
	block := strings.Repeat("a", 600) + "b"
	for _, test := range []struct{ value, pattern, want string }{
		{block, "(a{600,601}b){0,2}?", "[:$2]" + block},
		{"x", "(a{600,601}b){0,2}", "[:$2]x"},
		{block, "(a{600,601}b){0,2}", "[" + block + ":$2]"},
	} {
		got, ok := templateRegexReplace(test.value, test.pattern, "", "[$1:$2]")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexOpenVariableWidthCapture(t *testing.T) {
	first := strings.Repeat("a", 600) + "b"
	second := strings.Repeat("a", 601) + "b"
	for _, test := range []struct{ pattern, want string }{
		{"(a{600,601}b){2,}", "[" + first + "]"},
		{"(a{600,601}b){2,}?", "[" + second + "]" + first},
	} {
		got, ok := templateRegexReplace(first+second+first, test.pattern, "", "[$1]")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexLargeRequiredVariableWidthRange(t *testing.T) {
	block := strings.Repeat("a", 16) + "b"
	last := strings.Repeat("a", 17) + "b"
	value := strings.Repeat(block, 64) + last
	for _, test := range []struct{ pattern, want string }{
		{"(a{16,17}b){64,65}", "[" + last + "]"},
		{"(a{16,17}b){64,65}?", "[" + block + "]" + last},
	} {
		got, ok := templateRegexReplace(value, test.pattern, "", "[$1]")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexNestedOptionalCaptureRetention(t *testing.T) {
	block := strings.Repeat("a", 600)
	got, ok := templateRegexReplace("x"+block+block, `((?<prefix>x)?a{600}){2}`, "", "$<prefix>:$1:$3")
	if !ok || got != "x:"+block+":$3" {
		t.Fatalf("nested captures: success %v, output length %d", ok, len(got))
	}
}

func TestTemplateRegexNestedCaptureRange(t *testing.T) {
	block := strings.Repeat("a", 600)
	for _, test := range []struct{ pattern, want string }{
		{`((?<prefix>x)?a{600}){1,2}`, "x:" + block + ":$3"},
		{`((?<prefix>x)?a{600}){1,2}?`, "x:x" + block + ":$3" + block},
	} {
		got, ok := templateRegexReplace("x"+block+block, test.pattern, "", "$<prefix>:$1:$3")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexOpenNestedCapture(t *testing.T) {
	block := strings.Repeat("a", 600)
	value := "x" + block + "y" + block + block
	for _, test := range []struct{ pattern, want string }{
		{`((?<prefix>[xy])?a{600}){2,}`, "y:" + block + ":$3"},
		{`((?<prefix>[xy])?a{600}){2,}?`, "y:y" + block + ":$3" + block},
	} {
		got, ok := templateRegexReplace(value, test.pattern, "", "$<prefix>:$1:$3")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexNullableNonCapturingRange(t *testing.T) {
	block := strings.Repeat("a", 600)
	for _, test := range []struct{ value, pattern, want string }{
		{block + block, `(?:(?:a{600})?){1,2}`, "X"},
		{block + block, `(?:(?:a{600})?){1,2}?`, "X" + block},
		{"!", `\A(?:(?:a{600})?){1,2}\z`, "!"},
		{"", `\A(?:(?:a{600})?){1,2}\z`, "X"},
	} {
		got, ok := templateRegexReplace(test.value, test.pattern, "", "X")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexOpenNullableNonCapturingRepeat(t *testing.T) {
	block := strings.Repeat("a", 600)
	for _, test := range []struct{ pattern, want string }{
		{"(?:(?:a{600})?){2,}", "X"},
		{"(?:(?:a{600})?){2,}?", "X" + block},
	} {
		got, ok := templateRegexReplace(block+block+block, test.pattern, "", "X")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexNullableCaptureRange(t *testing.T) {
	block := strings.Repeat("a", 600)
	for _, test := range []struct{ value, pattern, replacement, want string }{
		{block, "((?:a{600})?){1,2}", "[$1]", "[]"},
		{block, "((?:a{600})?){1,2}?", "[$1]", "[" + block + "]"},
		{block, "((?<inner>a{600})?){1,2}", "[$1:$<inner>]", "[:" + block + "]"},
	} {
		got, ok := templateRegexReplace(test.value, test.pattern, "", test.replacement)
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexOpenOptionalLiteralCapture(t *testing.T) {
	block := strings.Repeat("a", 600)
	for _, test := range []struct{ value, pattern, want string }{
		{block + block + block, "((?:a{600})?){2,}", "[" + block + "]"},
		{block + block + block, "((?:a{600})?){2,}?", "[" + block + "]" + block},
		{"!", "((?:a{600})?){2,}", "[]!"},
	} {
		got, ok := templateRegexReplace(test.value, test.pattern, "", "[$1]")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexOpenOptionalInnerCapture(t *testing.T) {
	block := strings.Repeat("a", 600)
	for _, test := range []struct{ value, pattern, replacement, want string }{
		{block + block + block, "((?<inner>a{600})?){2,}", "[$1:$<inner>]", "[" + block + ":" + block + "]"},
		{block + block + block, "((?<inner>a{600})?){2,}?", "[$1:$<inner>]", "[" + block + ":" + block + "]" + block},
		{block + block + block, "(?:(a{600})?){2,}", "[$1]", "[" + block + "]"},
		{"!", "((?<inner>a{600})?){2,}", "[$1:$<inner>]", "[:]!"},
	} {
		got, ok := templateRegexReplace(test.value, test.pattern, "", test.replacement)
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexOpenOptionalLiteralRangeCapture(t *testing.T) {
	block := strings.Repeat("a", 600)
	for _, test := range []struct{ pattern, want string }{
		{"((?<inner>a{600,601})?){2,}", "[" + block + ":" + block + "]"},
		{"((?<inner>a{600,601})?){2,}?", "[" + block + ":" + block + "]"},
	} {
		got, ok := templateRegexReplace(block+block+"a", test.pattern, "", "[$1:$<inner>]")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexOpenOptionalSequenceCapture(t *testing.T) {
	first := strings.Repeat("a", 600) + "b"
	second := strings.Repeat("a", 601) + "b"
	for _, test := range []struct{ pattern, want string }{
		{"((?<inner>a{600,601}b)?){2,}", "[" + first + ":" + first + "]"},
		{"((?<inner>a{600,601}b)?){2,}?", "[" + second + ":" + second + "]" + first},
	} {
		got, ok := templateRegexReplace(first+second+first, test.pattern, "", "[$1:$<inner>]")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexOpenOptionalSequenceEmptyRequiredCapture(t *testing.T) {
	value := strings.Repeat("a", 601) + "b!"
	got, ok := templateRegexReplace(value, "((?<inner>a{600,601}b)?){2,}", "", "[$1:$<inner>]")
	if !ok || got != "[:]!" {
		t.Fatalf("empty required iteration: success %v, output %q", ok, got)
	}
}

func TestTemplateRegexOpenOptionalSequenceSingleRequiredCapture(t *testing.T) {
	first := strings.Repeat("a", 600) + "b"
	second := strings.Repeat("a", 601) + "b"
	got, ok := templateRegexReplace(first+second, "((?<inner>a{600,601}b)?){1,}", "", "[$1:$<inner>]")
	if !ok || got != "["+second+":"+second+"]" {
		t.Fatalf("single required capture: success %v, output length %d", ok, len(got))
	}
}

func TestTemplateRegexOpenOptionalSequenceCaptureBeforeDelimiter(t *testing.T) {
	block := strings.Repeat("a", 601) + "b"
	for _, tc := range []struct{ pattern, prefix, suffix string }{
		{"^((?<inner>a{600,601}b)?){1,}!$", "", ""},
		{"((?<inner>a{600,601}b)?){1,}!", "before ", " after"},
	} {
		got, ok := templateRegexReplace(tc.prefix+block+"!"+tc.suffix, tc.pattern, "", "[$1:$<inner>]")
		want := tc.prefix + "[" + block + ":" + block + "]" + tc.suffix
		if !ok || got != want {
			t.Errorf("%s: got %q with success %v, want %q", tc.pattern, got, ok, want)
		}
	}
}

func TestTemplateRegexOpenOptionalAlternativesCapture(t *testing.T) {
	first := strings.Repeat("a", 600) + "b"
	second := strings.Repeat("c", 601) + "d"
	for _, test := range []struct{ pattern, want string }{
		{`((?<inner>a{600}b|c{601}d)?){1,}`, "[" + first + ":" + first + "]"},
		{`((?<inner>a{600}b|c{601}d)?){2,}?`, "[" + second + ":" + second + "]" + first},
	} {
		got, ok := templateRegexReplace(first+second+first, test.pattern, "", "[$1:$<inner>]")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexSubjectBoundsFiniteOptionalRepeat(t *testing.T) {
	block := strings.Repeat("a", 600)
	for _, test := range []struct{ pattern, want string }{
		{"((?<inner>a{600})?){2,1000}", "[:" + block + "]"},
		{"((?<inner>a{600})?){2,1000}?", "[" + block + ":" + block + "]" + block},
	} {
		got, ok := templateRegexReplace(block+block+block, test.pattern, "", "[$1:$<inner>]")
		if !ok || got != test.want {
			t.Errorf("%s: success %v, output length %d, want %d", test.pattern, ok, len(got), len(test.want))
		}
	}
}

func TestTemplateRegexAnchoredLazyOptionalSequence(t *testing.T) {
	block := strings.Repeat("a", 600)
	for _, value := range []string{block, block + block} {
		got, ok := templateRegexReplace(value, "^((?<inner>a{600})??){1,2}$", "", "[$1:$<inner>]")
		want := "[" + block + ":" + block + "]"
		if !ok || got != want {
			t.Errorf("subject length %d: success %v, output length %d, want %d", len(value), ok, len(got), len(want))
		}
	}
}

func TestTemplateRegexMaximumOptionalRepeatBeforeSuffix(t *testing.T) {
	short := strings.Repeat("a", 1000) + "!"
	for _, test := range []struct{ value, want string }{
		{"!", "[]"},
		{short, short},
	} {
		got, ok := templateRegexReplace(test.value, "^((?:a{1000}b{1000})?){1,1000}!$", "", "[$1]")
		if !ok || got != test.want {
			t.Errorf("subject length %d: success %v, output length %d, want %d", len(test.value), ok, len(got), len(test.want))
		}
	}
}

func TestWideStringTemplateCardHTML(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Wide templates")
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	_, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsCustomFieldsOnMinicard": true}})
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct{ id, format, value, want string }{
		{"wide-fixed", `${"regex":"^(?<last>a{2}){1200}!$","flags":"i","replace":"Wide fixed [$<last>]"}`, strings.Repeat("a", 2398) + "AA!", "Wide fixed [AA]"},
		{"wide-nullable", `${"regex":"^(?:(?<inner>a{600})?){1,10000}!$","replace":"Wide nullable [$<inner>]"}`, strings.Repeat("a", 600) + "!", "Wide nullable [" + strings.Repeat("a", 600) + "]"},
		{"wide-delimited", `${"regex":"^始(?<run>\\.{2}){600}終$","replace":"Wide delimited [$<run>]"}`, "始" + strings.Repeat(".", 1200) + "終", "Wide delimited [..]"},
	} {
		_, err := w.db.Collection("customFields").InsertOne(ctx, bson.M{"_id": fixture.id, "boardIds": bson.A{b.ID}, "name": fixture.id, "type": "stringtemplate",
			"showOnCard": true, "showLabelOnMiniCard": true, "settings": bson.M{"stringtemplateFormat": fixture.format}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": b.Card}, bson.M{"$set": bson.M{"customFields": bson.A{bson.M{"_id": fixture.id, "value": bson.A{fixture.value}}}}})
		if err != nil {
			t.Fatal(err)
		}
		for _, suffix := range []string{"", "/" + b.Card} {
			resp, html := get(t, client, w.srv.URL+"/b/"+b.ID+"/wide-templates"+suffix)
			if resp.StatusCode != 200 || !strings.Contains(html, fixture.want) {
				t.Fatalf("%s (%s): expected rendered template, HTTP %d", fixture.id, suffix, resp.StatusCode)
			}
		}
	}
}

func TestTemplateNullableLineEndAlternatives(t *testing.T) {
	got, ok := templateRegexReplace("x123\ncat", `(?<digits>\d*)$|(cat)$`, "gm", "[$<digits>/$2]")
	if !ok || got != "x[123/][/]\n[/cat][/]" {
		t.Fatalf("got %q, ok=%t", got, ok)
	}
}

func TestTemplateWideGroupedAlternatives(t *testing.T) {
	value := strings.Repeat("b", 1300)
	got, ok := templateRegexReplace("pre"+value+"end", `^pre(?<part>a{1200}|b{1300})end$`, "", "[$<part>]")
	if !ok || got != "["+value+"]" {
		t.Fatalf("got %q, ok=%t", got, ok)
	}
}

func TestTemplateRegexWideLazyNullableRangeWithRequiredIterations(t *testing.T) {
	const pattern = "^(?:(?<last>a{600})?){2,1200}?!$"
	const capture = "[$<last>]"
	last := strings.Repeat("a", 599) + "A"
	for _, test := range []struct{ name, input, want string }{
		{"required iterations", strings.Repeat("a", 600) + last + "!", "[" + last + "]"},
		{"optional iteration", strings.Repeat("a", 1200) + last + "!", "[" + last + "]"},
		{"missing delimiter", strings.Repeat("a", 1200) + last + "?", strings.Repeat("a", 1200) + last + "?"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := templateRegexReplace(test.input, pattern, "i", capture)
			if !ok || got != test.want {
				t.Fatalf("got %q with success %v, want %q", got, ok, test.want)
			}
		})
	}
}

func TestTemplateRegexClearsNestedCaptureInFinalNullableIteration(t *testing.T) {
	a, b := strings.Repeat("a", 600), strings.Repeat("b", 700)
	for _, repeat := range []string{"{1,10000}", "{1,}"} {
		pattern := `^(?:(?<inner>(?:a{600}|b{700})(?<mark>x)?)?)` + repeat + `!$`
		got, ok := templateRegexReplace(a+"x"+b+"!", pattern, "", "[$<mark>]")
		if !ok || got != "[]" {
			t.Fatalf("%s: got %q with success %v, want an empty capture", repeat, got, ok)
		}
	}
}

func TestTemplateRegexLazyNullableRequiredEmptyCaptures(t *testing.T) {
	input := strings.Repeat("a", 600) + "x!"
	pattern := `^(?:(?<inner>(?:a{600}|b{700})(?<mark>x)?)?){1200,10000}?!$`
	got, ok := templateRegexReplace(input, pattern, "", "[$<inner>/$<mark>]")
	if !ok || got != "[/]" {
		t.Fatalf("got %q with success %v, want both captures cleared", got, ok)
	}
}

func TestTemplateRegexLazyNullableRequiredSingleCapture(t *testing.T) {
	input := strings.Repeat("a", 600) + "!"
	pattern := `^(?:(?<last>a{600})?){1200,10000}?!$`
	got, ok := templateRegexReplace(input, pattern, "", "[$<last>]")
	if !ok || got != "[]" {
		t.Fatalf("got %q with success %v, want the final required iteration to clear the capture", got, ok)
	}
}

func TestTemplateRegexWideNestedRepeatCount(t *testing.T) {
	a, b, c := strings.Repeat("a", 601), strings.Repeat("b", 700), strings.Repeat("c", 701)
	pattern := `^(?:(?<inner>a{600,602}x|(?:b{700,702}|c{700,702}?){2,3}y{1,2})?){1,10000}!$`
	got, ok := templateRegexReplace(a+"x"+b+c+"yy!", pattern, "", "[$<inner>]")
	if !ok || got != "["+b+c+"yy]" {
		t.Fatalf("got %q with success %v, want the final nested branch", got, ok)
	}
}

func TestTemplateRegexRequiredNullableSequence(t *testing.T) {
	got, ok := templateRegexReplace(strings.Repeat("a", 28)+"b!", `^(?:(?<last>a{28})?b?){2,}?!$`, "", "[$<last>]")
	if !ok || got != "[]" {
		t.Errorf("single capture: got %q (%t)", got, ok)
	}

	for _, tc := range []struct{ input, repeat, want string }{
		{"bbbbaaa!", "{1200,10000}", "[/]"},
		{"aaabbbb!", "{1200,}", "[/]"},
		{"bbbbaaa?", "{1200,}", "bbbbaaa?"},
		{"bbbbaaa!", "{2,10000}", "[aaa/]"},
	} {
		pattern := `^(?:(?<left>a{3})?(?<right>b{4})?)` + tc.repeat + `?!$`
		got, ok := templateRegexReplace(tc.input, pattern, "", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s %q: got %q (%t), want %q", pattern, tc.input, got, ok, tc.want)
		}
	}
}

func TestTemplateRegexLazyOptionalSequence(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"aaabbbb!", "^(?:(?<left>a{3})??(?<right>b{4})?){1200,10000}?!$", "[aaa/bbbb]"},
		{"aaabbbb!", "^(?:(?<left>a{3})?(?<right>b{4})??){1200,}?!$", "[/bbbb]"},
		{"bbbbaaa!", "^(?:(?<left>a{3})??(?<right>b{4})??){1200,10000}?!$", "[aaa/]"},
		{"bbbbaaa?", "^(?:(?<left>a{3})??(?<right>b{4})??){1200,}?!$", "bbbbaaa?"},
		{"bbbb!", "^(?:(?<left>a{3})??(?<right>b{4})?){1200,}?!$", "[/]"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s %q: got %q (%t), want %q", tc.pattern, tc.input, got, ok, tc.want)
		}
	}
}

func TestTemplateRegexAssertionSequence(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"aaabbbb!", "^(?:^(?<left>a{3})?(?<right>b{4})?){1200,10000}?!$", "[aaa/bbbb]"},
		{"bbbbaaa!", "^(?:^(?<left>a{3})?(?<right>b{4})?){1200,}?!$", "bbbbaaa!"},
		{"aaabbbb!", "^(?:\\b(?<left>a{3})??(?<right>b{4})?){1200,10000}?!$", "[aaa/bbbb]"},
		{"aaa!", "^(?:(?<left>a{3})?\\b(?<right>b{4})?){1200,}?!$", "[/]"},
		{"aaabbbb!", "^(?:(?<left>a{3})?(?<right>\\Bb{4})??){1200,10000}?!$", "[/bbbb]"},
		{"aaabbbb?", "^(?:(?<left>^a{3})?(?<right>b{4})?){1200,}?!$", "aaabbbb?"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s %q: got %q (%t), want %q", tc.pattern, tc.input, got, ok, tc.want)
		}
	}
}

func TestTemplateRegexDenseOptional(t *testing.T) {
	const pattern = "^(?:(?<pair>(?<first>[a-z])[0-9])??){1200,10000}?!$"
	for _, tc := range []struct{ input, want string }{
		{strings.Repeat("a1", 1199) + "Z9!", "[Z9/Z]"},
		{strings.Repeat("a1", 800) + "?", strings.Repeat("a1", 800) + "?"},
		{"!", "[/]"},
		{strings.Repeat("a1", 800) + "Z9!", "[Z9/Z]"},
	} {
		got, ok := templateRegexReplace(tc.input, pattern, "i", "[$<pair>/$<first>]")
		if !ok || got != tc.want {
			t.Errorf("dense optional length %d: got length %d (%t)", len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexSeparatedRuns(t *testing.T) {
	const pattern = "(?:(?:(?<left>a{3})?(?<right>b{4})?)??){1200,10000}?!"
	input := strings.Repeat("aaabbbb!bbbb!aaa!", 60)
	want := strings.Repeat("[aaa/bbbb][/bbbb][aaa/]", 60)
	got, ok := templateRegexReplace(input, pattern, "g", "[$<left>/$<right>]")
	if !ok || got != want {
		t.Errorf("separated runs: got %q (%t)", got, ok)
	}
}

func TestTemplateRegexNestedOptionalClasses(t *testing.T) {
	prefix := strings.Repeat("z", 750)
	for _, tc := range []struct{ input, pattern, flags, want string }{
		{"abc1234!", `(?:(?:(?<left>[a-c]{3})?(?<right>[0-9]{4})?)??){1200,10000}?!$`, "", "[abc/1234]"},
		{"abc1234!", `(?:(?:(?<left>[^z0-9!]{3})?(?<right>[0-9]{4})?)??){1200,10000}?!$`, "", "[abc/1234]"},
		{"AaABcDd!", `(?:(?:(?<left>a{3})?(?<right>[b-d]{4})?)??){1200,10000}?!$`, "i", "[AaA/BcDd]"},
		{"123    !", `(?:(?:(?<left>\d{3})?(?<right>\s{4})?)??){1200,10000}?!$`, "", "[123/    ]"},
	} {
		got, ok := templateRegexReplace(prefix+tc.input, tc.pattern, tc.flags, "[$<left>/$<right>]")
		if !ok || got != prefix+tc.want {
			t.Errorf("%s: got %q (%t), want suffix %q", tc.pattern, strings.TrimPrefix(got, prefix), ok, tc.want)
		}
	}
}

func TestTemplateRegexNestedOptionalSequence(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"aaabbbb!", "^(?:(?:(?<left>a{3})?(?<right>b{4})?)?){1200,10000}?!$", "[/]"},
		{"bbbbaaa!", "^(?:(?:(?<left>a{3})?(?<right>b{4})?)?){1200,}?!$", "[/]"},
		{"aaabbbb!", "^(?:(?:(?<left>a{3})?(?<right>b{4})?)??){1200,10000}?!$", "[aaa/bbbb]"},
		{strings.Repeat("z", 750) + "aaabbbb!", "(?:(?:(?<left>a{3})?(?<right>b{4})?)??){1200,10000}?!$", strings.Repeat("z", 750) + "[aaa/bbbb]"},
		{"aaabbbb!", "^(?:(?:(?<left>a{3})?)?(?<right>b{4})??){1200,}?!$", "[/bbbb]"},
		{"aaabbbb!", "^(?:(?<left>a{3})??(?:(?<right>b{4})?)?){1200,10000}?!$", "[aaa/bbbb]"},
		{"aaa!", "^(?:(?<left>(?<right>a{3})?)??){1200,}?!$", "[aaa/aaa]"},
		{"aaa?", "^(?:(?:(?<left>a{3})?(?<right>b{4})?)?){1200,10000}?!$", "aaa?"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s %q: got %q (%t), want %q", tc.pattern, tc.input, got, ok, tc.want)
		}
	}
}

func TestTemplateRegexVariableAlternatives(t *testing.T) {
	const pattern = "^(?:(?<left>a{2}|b{3}|c{4})??){1100,1200}?!$"
	run := strings.Repeat("aabbbcccc", 399)
	for _, tc := range []struct{ input, want string }{
		{run + "ccccaa!", "[aa]"},
		{run + "aabbbcccc!", "[cccc]"},
		{run + "aabbbccccaa!", run + "aabbbccccaa!"},
	} {
		got, ok := templateRegexReplace(tc.input, pattern, "", "[$<left>]")
		if !ok || got != tc.want {
			t.Errorf("variable alternatives length %d: got length %d (%t)", len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexSharedPrefix(t *testing.T) {
	const pattern = "^(?:(?<left>[a-z]b|[a-m]c{2}|[a-f]d{3})??){1100,1200}?!$"
	run := strings.Repeat("abaccaddd", 399)
	for _, tc := range []struct{ input, want string }{
		{run + "adddab!", "[ab]"},
		{run + "abaccaddd!", "[addd]"},
		{run + "abaccadddab!", run + "abaccadddab!"},
	} {
		got, ok := templateRegexReplace(tc.input, pattern, "", "[$<left>]")
		if !ok || got != tc.want {
			t.Errorf("variable alternatives length %d: got length %d (%t)", len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexBranchCaptures(t *testing.T) {
	const pattern = "(?:(?:(?<left>a{2})|(?<right>b{3}))??){1100,1200}?!"
	run := strings.Repeat("aabbb", 600)
	for _, tc := range []struct{ input, want string }{
		{run + "!", "[/bbb]"},
		{run + "!aa!!", "[/bbb][aa/][/]"},
		{run + "aa!", "aa[aa/]"},
	} {
		got, ok := templateRegexReplace(tc.input, pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("branch captures length %d: got length %d (%t)", len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexPartialBranchCaptures(t *testing.T) {
	const pattern = "(?:(?:x(?<left>a{2})y|z(?<right>b{3})q)??){1100,1200}?!"
	run := strings.Repeat("xaayzbbbq", 600)
	for _, tc := range []struct{ input, want string }{
		{run + "!", "[/bbb]"},
		{run + "!xaay!!", "[/bbb][aa/][/]"},
		{run + "xaay!", "xaay[aa/]"},
	} {
		got, ok := templateRegexReplace(tc.input, pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("partial branch captures length %d: got length %d (%t)", len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexDelimitedBranchCaptures(t *testing.T) {
	const pattern = "(?:(?:x(?<left>a+)y|z(?<right>b+)q)??){1100,1200}?!"
	run := strings.Repeat("xaayzbbbq", 600)
	for _, tc := range []struct{ input, want string }{
		{run + "!", "[/bbb]"},
		{run + "!xaaaay!!", "[/bbb][aaaa/][/]"},
		{run + "xaay!", "xaay[aa/]"},
	} {
		got, ok := templateRegexReplace(tc.input, pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("delimited branch captures length %d: got length %d (%t)", len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexDelimitedClassCaptures(t *testing.T) {
	const pattern = "(?:(?:x(?<left>[0-9]+)y|z(?<right>[^q]+)q)??){1100,1200}?!"
	run := strings.Repeat("x12yza3bq", 600)
	for _, tc := range []struct{ input, want string }{
		{run + "!", "[/a3b]"},
		{run + "!x3456y!!", "[/a3b][3456/][/]"},
		{run + "x12y!", "x12y[12/]"},
	} {
		got, ok := templateRegexReplace(tc.input, pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("delimited class branch captures length %d: got length %d (%t)", len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexOverlappingDelimiterCaptures(t *testing.T) {
	const pattern = "(?:(?:x(?<left>[0-9]+)00y|z(?<right>[^q]+)bq)??){1100,1200}?!"
	run := strings.Repeat("x1200yza3bbq", 600)
	for _, tc := range []struct{ input, want string }{
		{run + "!", "[/a3b]"},
		{run + "!x345600y!!", "[/a3b][3456/][/]"},
		{run + "x1200y!", "x1200y[12/]"},
	} {
		got, ok := templateRegexReplace(tc.input, pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("overlapping delimiter branch captures length %d: got length %d (%t)", len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexInternalDelimiterCaptures(t *testing.T) {
	const pattern = "(?:(?:x(?<left>[0-9]+)00|z(?<right>[a-c0-9]+)bb)??){1100,1200}?!"
	run := strings.Repeat("x1200za3bbb", 600)
	for _, tc := range []struct{ input, want string }{
		{run + "!", "[/a3b]"},
		{run + "!x345600!!", "[/a3b][3456/][/]"},
		{run + "x1200!", "x1200[12/]"},
	} {
		got, ok := templateRegexReplace(tc.input, pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("internal delimiter branch captures length %d: got length %d (%t)", len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexFiniteMultiline(t *testing.T) {
	got, ok := templateRegexReplace(strings.Repeat("a", 2402)+"!\nxaa!\naa!", "^(?:(?:(?<left>a{2})|(?<right>a{3}))??){1100,1200}?!$", "gm", "[$1/$2]")
	if !ok || got != "[/aaa]\nxaa!\n[aa/]" {
		t.Errorf("multiline branch search: got length %d (%t)", len(got), ok)
	}
}

func TestTemplateRegexEmptyBranchCaptures(t *testing.T) {
	for _, tc := range []struct {
		n                   int
		pattern, repl, want string
	}{
		{2399, "(?:(?:(?<left>a{2})(?<end>)|(?<start>)(?<right>a{3}))??){1200,}?!", "[$<left>/$<end>/$<start>/$<right>]", "[///aaa][aa///][///]"},
		{2402, "(?:(?:(?<left>a{2})(?<end>)|(?<start>)(?<right>a{3}))??){1100,1200}?!", "[$<left>/$<end>/$<start>/$<right>]", "[///aaa][aa///][///]"},
		{3599, "(?:(?:(?<left>a{2})(?<end>x{0})|(?<start>x{0})(?<right>a{3}))??){1100,1200}?!", "[$1/$2/$3/$4]", "[///aaa][aa///][///]"},
		{2400, "(?:(?:(?<left>a{2})(?<end>x{0})|(?<start>x{0})(?<right>a{3}))??){1200,}?!", "[$1/$2/$3/$4]", "[aa///][aa///][///]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aa!!", tc.pattern, "g", tc.repl)
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got length %d (%t)", tc.pattern, tc.n, len(got), ok)
		}
	}
}

func TestTemplateRegexOverlappingRanges(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{2400, "(?:(?:(?<left>a{2,4})|(?<right>a{3,5}))??){1200,}?!", "[aaaa/][aa/][/]"},
		{2400, "(?:(?:(?<left>a{2,4}?)|(?<right>a{3,5}))??){1200,}?!", "[aa/][aa/][/]"},
		{3000, "(?:(?:(?<left>a{2,4})|(?<right>a{3,5}))??){1100,2000}?!", "[aaaa/][aa/][/]"},
		{3000, "(?:(?:(?<left>a{2,4}?)|(?<right>a{3,5}))??){1100,2000}?!", "[/aaaaa][aa/][/]"},
		{5999, "(?:(?:(?<left>a{2,4})|(?<right>a{3,5}))??){1100,1200}?!", "[/aaaaa][aa/][/]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aa!!", tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexOverlappingSequences(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{3016, "(?:(?:a(?<left>a{1,3})a|(?<right>a{2,3})a{1,3})??){1200,}?!", "[a/][a/][/]"},
		{3016, "(?:(?:a(?<left>a{1,3}?)a|(?<right>a{2,3})a{1,3})??){1200,}?!", "[aa/][a/][/]"},
		{19, "(?:(?:a(?<left>a{1,3})a|(?<right>a{2,3})a{1,3})??){1199,1200}?!", "[aa/][a/][/]"},
		{19, "(?:(?:a(?<left>a{1,3}?)a|(?<right>a{2,3})a{1,3})??){1199,1200}?!", "[/aaa][a/][/]"},
		{7199, "(?:(?:a(?<left>a{1,3})a|(?<right>a{2,3})a{1,3})??){1100,1200}?!", "[/aaa][a/][/]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aaa!!", tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexNullableRangeTerms(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{3011, "(?:(?:a(?<left>a?)a|(?<right>a{0,2})aa)??){1200,}?!", "[/][/][/]"},
		{3011, "(?:(?:a(?<left>a??)a|(?<right>a{0,2})aa)??){1200,}?!", "[a/][/][/]"},
		{9, "(?:(?:a(?<left>a?)a|(?<right>a{0,2})aa)??){1199,1200}?!", "[a/][/][/]"},
		{9, "(?:(?:a(?<left>a??)a|(?<right>a{0,2})aa)??){1199,1200}?!", "[/aa][/][/]"},
		{4799, "(?:(?:a(?<left>a?)a|(?<right>a{0,2})aa)??){1100,1200}?!", "[/aa][/][/]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aa!!", tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexNullableRangeBranches(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{2400, "(?:(?:(?<left>a{0,2})|(?<right>a{3}))??){1200,}?!", "[aa/][aa/][/]"},
		{2400, "(?:(?:(?<left>a{0,2}?)|(?<right>a{3}))??){1200,}?!", "[a/][a/][/]"},
		{9, "(?:(?:(?<left>a{0,2})|(?<right>a{3}))??){1199,1200}?!", "[/aaa][aa/][/]"},
		{9, "(?:(?:(?<left>a{0,2}?)|(?<right>a{3}))??){1199,1200}?!", "[/aaa][aa/][/]"},
		{3599, "(?:(?:(?<left>a{0,2})|(?<right>a{3}))??){1100,1200}?!", "[/aaa][aa/][/]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aa!!", tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexSharedNullableBranches(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{2400, "(?:(?<last>a{0,2}?|a{0,3})??){1200,}?!", "[a][a][]"},
		{9, "(?:(?<last>a{0,2}?|a{0,3})??){1199,1200}?!", "[aaa][aa][]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aa!!", tc.pattern, "g", "[$<last>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexUnboundedRuns(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{4800, "(?:(?:(?<left>a+?)|(?<right>[ab]+))??){1200,}?!", "[a/][/bbb][/]"},
		{6, "(?:(?:(?<left>a+)|(?<right>[ab]+))??){1199,1200}?!", "[aaaaaa/][/aabbb][/]"},
		{6, "(?:(?:(?<left>a+?)|(?<right>[ab]+))??){1197,1200}?!", "[aaaa/][/bbb][/]"},
		{103, "(?:(?:(?<left>a+?)|(?<right>[ab]+))??){1100,1200}?!", "[aaaa/][/bbb][/]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aabbb!!", tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexRunSuffix(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{4800, "(?:(?:(?<left>[a!]*)|(?<right>[ab]+))??){1200,}?!", "[/bbb][/]"},
		{4800, "(?:(?:(?<left>[a!]*?)|(?<right>[ab]+))??){1200,}?!", "[a/][/bbb][/]"},
		{6, "(?:(?:(?<left>[a!]*)|(?<right>[ab]+))??){1199,1200}?!", "[aaaaaa/][/aabbb][/]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aabbb!!", tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexMixedRuns(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{4801, "(?:(?:(?<left>a{1,3})|(?<right>[ab]+))??){1200,}?!", "[a/][/bbb][/]"},
		{10, "(?:(?:(?<left>a{1,3})|(?<right>[ab]+))??){1197,1200}?!", "[/aaaa][/bbb][/]"},
		{10, "(?:(?:(?<left>a{1,3}?)|(?<right>[ab]+))??){1197,1200}?!", "[/aaaaaaaa][/bbb][/]"},
		{10, "(?:(?:(?<left>a{1,3})|(?<right>[ab]+))??){1199,1200}?!", "[/aaaaaaaaaa][/aabbb][/]"},
		{2704, "(?:(?:(?<left>a{1,900})|(?<right>[ab]+))??){1196,1200}?!", "[aaaa/][/bbb][/]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aabbb!!", tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexMixedRunOverflow(t *testing.T) {
	input := strings.Repeat("a", 3601) + "!"
	got, ok := templateRegexReplace(input, "^(?:(?:(?<left>[ab]{1,3})|(?<right>b+))??){1100,1200}?!$", "", "[$1/$2]")
	if !ok || got != input {
		t.Errorf("mixed run exceeded its upper bound: got length %d (%t)", len(got), ok)
	}
}

func TestTemplateRegexUnboundedSequences(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{4800, "(?:(?:(?<left>a+?)a+?|(?<right>[ab]+?)b+)??){1200,}?!", "[a/][/b][/]"},
		{10, "(?:(?:(?<left>a+)a+?|(?<right>[ab]+?)b+)??){1197,1200}?!", "[aaaaaaaaa/][/b][/]"},
		{10, "(?:(?:(?<left>a+?)a+?|(?<right>[ab]+?)b+)??){1197,1200}?!", "[a/][/b][/]"},
		{10, "(?:(?:(?<left>a+)a+?|(?<right>[ab]+?)b+)??){1199,1200}?!", "[aaaaaaaaa/][/aa][/]"},
		{4800, "(?:(?:(?<left>a+?)a+?|(?<right>[ab]+?)b+)??){1100,1200}?!", "[a/][/b][/]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aabbb!!", tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexOptionalTails(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{4800, "(?:(?:(?<left>a+?)a*?|(?<right>[ab]+?)b*)??){1200,}?!", "[a/][/b][/]"},
		{10, "(?:(?:(?<left>a+)a*?|(?<right>[ab]+?)b*)??){1197,1200}?!", "[aaaaaaaaaa/][/b][/]"},
		{10, "(?:(?:(?<left>a+?)a*?|(?<right>[ab]+?)b*)??){1197,1200}?!", "[a/][/b][/]"},
		{10, "(?:(?:(?<left>a+)a*?|(?<right>[ab]+?)b*)??){1199,1200}?!", "[aaaaaaaaaa/][/aa][/]"},
		{4800, "(?:(?:(?<left>a+?)a*?|(?<right>[ab]+?)b*)??){1100,1200}?!", "[a/][/b][/]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aabbb!!", tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexNullableSequences(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{4800, "(?:(?:(?<left>a*?)a*?|(?<right>[ab]*?)b*)??){1200,}?!", "[/][/][/]"},
		{10, "(?:(?:(?<left>a*)a*?|(?<right>[ab]*?)b*)??){1197,1200}?!", "[aaaaaaaaaa/][/][/]"},
		{10, "(?:(?:(?<left>a*?)a*?|(?<right>[ab]*?)b*)??){1197,1200}?!", "[/][/][/]"},
		{10, "(?:(?:(?<left>a*)a*?|(?<right>[ab]*?)b*)??){1199,1200}?!", "[aaaaaaaaaa/][/aa][/]"},
		{4800, "(?:(?:(?<left>a*?)a*?|(?<right>[ab]*?)b*)??){1100,1200}?!", "[/][/][/]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aabbb!!", tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexLargeOuterRanges(t *testing.T) {
	if _, ok := templateRegexReplace("aa!", "(?:(?:(?<left>a{1,3})|(?<right>[ab]+))??){99999,10001}?!", "", "[$1/$2]"); ok {
		t.Fatal("accepted reversed outer range")
	}
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{10, "(?:(?:(?<left>a{1,3})|(?<right>[ab]+))??){10001,10002}?!", "[/aaaaaaaaaa][/aabbb][/]"},
		{10, "(?:(?:(?<left>a{1,3})|(?<right>[ab]+))??){99996,99999}?!", "[/aaaa][/bbb][/]"},
		{4801, "(?:(?:(?<left>a{1,3})|(?<right>[ab]+))??){10000,99999}?!", "[a/][/bbb][/]"},
		{10, "(?:(?:(?<left>a{1,3})|(?<right>[ab]+))??){10001}?!", "[/aaaaaaaaaa][/aabbb][/]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!aabbb!!", tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got %.50q (%t)", tc.pattern, tc.n, got, ok)
		}
	}
}

func TestTemplateRegexLargeFixedRepeats(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a1", 1500) + "z7!", "^(?<pair>(?<letter>[a-z])[0-9]){1001,99999}!$", "[z7/z]"},
		{strings.Repeat("a1", 1500) + "z7!", "^(?<pair>(?<letter>[a-z])[0-9]){1,99999}?!$", "[z7/z]"},
		{strings.Repeat("a1", 0) + "!", "^(?<pair>(?<letter>[a-z])[0-9]){0,99999}!$", "[/]"},
		{strings.Repeat("a1", 2) + "!", "^(?<pair>(?<letter>[a-z])[0-9]){10001,99999}!$", strings.Repeat("a1", 2) + "!"},
		{strings.Repeat("a1", 2) + "?", "^(?<pair>(?<letter>[a-z])[0-9]){1,99999}!$", strings.Repeat("a1", 2) + "?"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexLargeVariableRepeats(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a", 3001) + "!", "^(?<last>a{1,3}){1001,1002}!$", "[a]"},
		{strings.Repeat("a", 3001) + "!", "^(?<last>a{1,3}?){1001,1002}?!$", "[aaa]"},
		{strings.Repeat("a", 0) + "!", "^(?<last>a{2,4}){0,99999}!$", "[]"},
		{strings.Repeat("a", 5) + "!", "^(?<last>a{2,4}){1001,99999}!$", strings.Repeat("a", 5) + "!"},
		{strings.Repeat("a", 4) + "b!", "^(?<last>a{2,4}){1,99999}!$", strings.Repeat("a", 4) + "b!"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<last>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexDelimitedRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"xabaaaa!zaaaaa!", "(?<last>a{1,3}){1,99999}!", "xab[a]z[aa]"},
		{"xaaaaaaa!", "(?<last>a{4,5}){1,99999}!", "xaa[aaaaa]"},
		{"zaaaaa!qaaaa!", "(?<last>a{2,4}?){1,99999}?!", "z[aaa]q[aa]"},
		{"zaaaaa", "(?<last>a{1,3}){1,99999}$", "z[aa]"},
		{"zaaaaa", "(?<last>a{1,3}){1,99999}!", "zaaaaa"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<last>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexBareRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"xaaaaazaaaaaa", "(?<last>a{2,4}){1,99999}", "x[aaaa]az[aa]"},
		{"xaaaaazaaa", "(?<last>a{2,4}){2,99999}", "x[aa]zaaa"},
		{"zaaaaaaa", "(?<last>a{2,4}){1,99999}?", "z[aaaa][aaa]"},
		{"zaaaaaaa", "(?<last>a{2,4}?){1,99999}", "z[aa]a"},
		{"zaaaaaaa", "(?<last>a{2,4}?){1,99999}?", "z[aa][aa][aa]a"},
		{"zaa", "(?<last>a{2,4}){0,99999}", "[]z[aa][]"},
		{"zaaaaa", "(?<last>a{2,4}){10001,99999}", "zaaaaa"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<last>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexOverlapRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"xaa!a!!aaaa!a!z", "(?<last>[a!]{2,4}){1,99999}!", "x[aa!a]z"},
		{"xaa!a!!aaaa!a!z", "(?<last>[a!]{2,4}){1,99999}?!", "x[aa!a][a!a]z"},
		{"xaa!a!!aaaa!a!z", "(?<last>[a!]{2,4}?){1,99999}!", "x[!a]z"},
		{"xaa!a!!aaaa!a!z", "(?<last>[a!]{2,4}?){1,99999}?!", "x[aa][a!][aa]a!z"},
		{"aaaa!aa!", "(?<last>[a!]{4,5}){1,99999}!", "[aaaa]aa!"},
		{"zaaaaa", "(?<last>[a!]{1,3}){1,99999}!", "zaaaaa"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<last>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexSuffixRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"1abcdeend2xxend", "(?<last>[a-z]{2,3}){1,99999}end", "1[de]2[xx]"},
		{"x1234542", "(?<last>[0-9]{1,3}){1,99999}42", "x[45]"},
		{"abcd猫", "(?<last>.{1,2}){1,99999}猫$", "[cd]"},
		{"aaa123!aa44", "(?<last>a{1,2}){1,99999}[0-9]+", "[a]![aa]"},
		{"aaabaaa", "(?<last>a{1,2}){1,99999}b?", "[a][a]"},
		{"zaaaaa", "(?<last>a{1,3}){1,99999}end", "zaaaaa"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<last>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexGroupedSuffixRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"zaaa123!aa45", "(?<last>a{1,2}){1,99999}(?<tail>[0-9]+)", "z[a/123/123]![aa/45/45]"},
		{"zaaabc!aa", "(?<last>a{1,2}){1,99999}(?<tail>bc)?", "z[a/bc/bc]![aa//]"},
		{"zaaabbc", "(?<last>a{1,2}){1,99999}((?<tail>b+)c)", "z[a/bbc/bb]"},
		{"1abcdeend", "(?<last>[a-z]{2,3}){1,99999}(?<tail>end)", "1[de/end/end]"},
		{"aaabcbc", "(?<last>a{1,2}){1,99999}(?<tail>bc){2}", "[a/bc/bc]"},
		{"zaaaa", "(?<last>a{1,2}){1,99999}(?<tail>bc)", "zaaaa"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<last>/$2/$<tail>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexAlternativeSuffixRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"zaaabc", "(?<last>a{1,2}){1,99999}(?<tail>b|bc)", "z[a/b/b]c"},
		{"zaaabc!", "(?<last>a{1,2}){1,99999}(?<tail>b|bc)!", "z[a/bc/bc]"},
		{"zaaab!aacd", "(?<last>a{1,2}){1,99999}(?:(b)|(?<tail>cd))", "z[a/b/]![aa//cd]"},
		{"1abcdeend2xxstop", "(?<last>[a-z]{2,3}){1,99999}(?<tail>end|stop)", "1[de/end/end]2[xx/stop/stop]"},
		{"zaaaa", "(?<last>a{1,2}){1,99999}(?<tail>b|cd)", "zaaaa"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<last>/$2/$<tail>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexVariableSuffixBranches(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"zaaabbb!aacccc", "(?<last>a{1,2}){1,99999}(?:(b+)|(?<tail>c+))", "z[a/bbb/]![aa//cccc]"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<last>/$2/$<tail>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexMultiTermSuffixRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"zaaabbbb!aacd", "(?<last>a{1,2}){1,99999}(?:(b+)(?<tail>b+)|cd)", "z[a/bbb/b]![aa//]"},
		{"zaaabbbb", "(?<last>a{1,2}){1,99999}(?:(b+?)(?<tail>b+)|cd)", "z[a/b/bbb]"},
		{"zaaabbccc", "(?<last>a{1,2}){1,99999}(?:(b+(?<tail>c+))|x)", "z[a/bbccc/ccc]"},
		{"zaaaccc", "(?<last>a{1,2}){1,99999}(?:(b*)(?<tail>c+)|x)", "z[a//ccc]"},
		{"aaabbbbb!", "(?<last>a{1,2}){1,99999}(?:(b+)(?<tail>b+)|cd)b!", "[a/bbb/b]"},
		{"zaaabb", "(?<last>a{1,2}){1,99999}(?:(b+)(?<tail>c+)|x)", "zaaabb"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<last>/$2/$<tail>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexLargeCompositeRepeats(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a1", 1500) + "xyz7!", "^(?<pair>(?<letter>[a-z]+)[0-9]){1001,99999}!$", "[xyz7/xyz]"},
		{strings.Repeat("a1", 1500) + "xyz7!", "^(?<pair>(?<letter>[a-z]+)[0-9]){1,99999}?!$", "[xyz7/xyz]"},
		{strings.Repeat("a1", 0) + "!", "^(?<pair>(?<letter>[a-z]+)[0-9]){0,99999}!$", "[/]"},
		{strings.Repeat("a1", 2) + "!", "^(?<pair>(?<letter>[a-z]+)[0-9]){10001,99999}!$", strings.Repeat("a1", 2) + "!"},
		{strings.Repeat("a1", 2) + "?", "^(?<pair>(?<letter>[a-z]+)[0-9]){1,99999}!$", strings.Repeat("a1", 2) + "?"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexGlobalCompositeRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"1abc1de2!33xy4!", "(?<pair>(?<letter>[a-z]+)[0-9]){1,99999}!", "1[de2/de]33[xy4/xy]"},
		{"abc1de2", "(?<pair>(?<letter>[a-z]+)[0-9]){1,99999}?", "[abc1/abc][de2/de]"},
		{"ab123-xyz45-", "(?<pair>(?<letter>[a-z]+)[0-9]+-){1,99999}", "[xyz45-/xyz]"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexAmbiguousCompositeRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"aa1aaaa2!", "(?<pair>(?<letter>a+)a+[0-9]){1,99999}!", "[aaaa2/aaa]"},
		{"aa1aaaa2!", "(?<pair>(?<letter>a+?)a+[0-9]){1,99999}!", "[aaaa2/a]"},
		{"aa1aaa2", "(?<pair>(?<letter>a*?)a+[0-9]){1,99999}", "[aaa2/]"},
		{"abcd-efghi-!xyz-", "(?<pair>(?<letter>[a-z]+)[a-z]{2}-){1,99999}", "[efghi-/efg]![xyz-/x]"},
		{"aaa", "(?<pair>(?<letter>a+)a+[0-9]){1,99999}", "aaa"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexCompositeLiteralRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"aaa-aaaaa-", "(?<pair>(?<letter>a+)aa-){1,99999}", "[aaaaa-/aaa]"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexLayeredCompositeRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"aaaaaaa!aaaaaa!", "(?<pair>(?<letter>a+)a){2,99999}!", "[aa/a][aa/a]"},
		{"aaaaaaa!aaaaaa!", "(?<pair>(?<letter>a+?)a){2,99999}!", "[aaa/aa][aa/a]"},
		{"aaaaaaa!aaaaaa!", "(?<pair>(?<letter>a)a{1,3}){2,99999}?!", "[aaa/a][aa/a]"},
		{"aaaaaaa!", "(?<pair>(?<letter>a)a{1,3}?){1,99999}?", "[aa/a][aa/a][aa/a]a!"},
		{"aaaa!", "(?<pair>(?<letter>a+)a){10001,99999}!", "aaaa!"},
		{"!", "(?<pair>(?<letter>a+)a){0,99999}!", "[/]"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexNullableCompositeRuns(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"aabb!ab!aa!!", "(?<pair>(?<letter>a*)b*){2,99999}!", "[/][/][/][/]"},
		{"aabb!ab!aa!!", "(?<pair>(?<letter>a*?)b*?){0,99999}!", "[b/][b/][a/a][/]"},
		{"aabb!ab!aa!!", "(?<pair>(?<letter>a*)b*){0,99999}!", "[aabb/aa][ab/a][aa/aa][/]"},
		{"aabb!ab!aa!!", "(?<pair>(?<letter>a??)b??){1,99999}?!", "[b/][b/][a/a][/]"},
		{"aabb!", "(?<pair>(?<letter>a*)b*){0,99999}", "[aabb/aa][/]![/]"},
		{"aa!", "(?<pair>(?<letter>a*)b*){10001,99999}!", "[/]"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexStableCompositeRepeats(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>a+)a){2,99999}!$", "[aa/a]"},
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>a+)a){3,99999}?!$", "[aa/a]"},
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>a*)b*){10001,99999}!$", "[/]"},
		{strings.Repeat("a", 3000) + "?", "^(?<pair>(?<letter>a+)a){1,99999}!$", strings.Repeat("a", 3000) + "?"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexChangingCompositeRepeats(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>a{1,3})a){2,99999}!$", "[aaaa/aaa]"},
		{strings.Repeat("a", 3001) + "!", "^(?<pair>(?<letter>a{1,3})a){2,99999}!$", "[aa/a]"},
		{strings.Repeat("a", 3001) + "!", "^(?<pair>(?<letter>a{1,3}?)a){2,99999}!$", "[aaa/aa]"},
		{strings.Repeat("a", 3000) + "?", "^(?<pair>(?<letter>a{1,3})a){1,99999}!$", strings.Repeat("a", 3000) + "?"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexOptionalTailCompositeRepeats(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a", 3002) + "!", "^(?<pair>(?<letter>a{1,3})b?){2,99999}!$", "[aa/aa]"},
		{strings.Repeat("a", 3002) + "bc!", "^(?<pair>(?<letter>a{1,3})b?c?){2,99999}!$", "[aabc/aa]"},
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>a{1,3})a?){2,99999}!$", "[aaaa/aaa]"},
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>a{1,3})a??){2,99999}!$", "[aaa/aaa]"},
		{strings.Repeat("a", 3002) + "!", "^(?<pair>(?<letter>a??)a??){2,99999}!$", "[a/]"},
		{strings.Repeat("a", 3002) + "?", "^(?<pair>(?<letter>a?)a?){2,99999}!$", strings.Repeat("a", 3002) + "?"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexMixedTailCompositeRepeats(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a", 3002) + "!", "^(?<pair>(?<letter>a)b?a??){2,99999}!$", "[a/a]"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexCountedCompositeRepeats(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>a{1,3})a){1400,99999}!$", "[aa/a]"},
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>a{1,3}?)a){2,1100}!$", "[aaaa/aaa]"},
		{strings.Repeat("a", 3001) + "!", "^(?<pair>(?<letter>a{1,3}?)a){1500}!$", "[aaa/aa]"},
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>[ab]{1,3})a{1,2}){1400,1500}!$", "[aa/a]"},
		{strings.Repeat("a", 4401) + "!", "^(?<pair>(?<letter>a{1,3})a){2,1100}!$", strings.Repeat("a", 4401) + "!"},
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>a{1,3})a){1501,99999}!$", strings.Repeat("a", 3000) + "!"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexMixedCompositeRepeats(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a", 3001) + "!", "^(?<pair>(?<letter>a{1,3})a{1,2}?){2,1100}!$", "[aaaaa/aaa]"},
		{strings.Repeat("a", 3001) + "!", "^(?<pair>(?<letter>a{1,3}?)a{1,2}){2,1100}!$", "[aa/a]"},
		{strings.Repeat("a", 5500) + "!", "^(?<pair>(?<letter>a{1,3}?)a{1,2}){2,1100}!$", "[aaaaa/aaa]"},
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>a{1,3})a{1,2}?){1500,99999}!$", "[aa/a]"},
		{strings.Repeat("a", 5501) + "!", "^(?<pair>(?<letter>a{1,3})a{1,2}?){2,1100}!$", strings.Repeat("a", 5501) + "!"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexIntervalPriority(t *testing.T) {
	// Compare the large-count algorithm directly with RE2 on small
	// patterns for which native counted repetition is available.
	for _, inner := range []string{"", "?"} {
		for _, outer := range []string{"", "?"} {
			terms := []compositeTerm{{regexp.MustCompile("[ab]"), 1, 3, inner == "?"}, {regexp.MustCompile("a"), 1, 1, false}}
			re := regexp.MustCompile("([ab]{1,3}" + inner + "a){1,3}" + outer + "a")
			checked := 0
			for bits := 0; bits < 512; bits++ {
				buf := []byte("aaaaaaaaa")
				offsets, stops := make([]int, 10), make([]int, 10)
				for i := range offsets {
					offsets[i], stops[i] = i, -1
					if i < len(buf) {
						if bits&(1<<i) != 0 {
							buf[i] = 'b'
						} else {
							stops[i] = i + 1
						}
					}
				}
				value := string(buf)
				got, ok := compositeIntervals(value, offsets, stops, terms, 1, 3, outer == "?", 10000)
				if !ok {
					continue
				}
				checked++
				want := re.FindAllStringSubmatchIndex(value, -1)
				if len(got) != len(want) {
					t.Fatalf("%s %s: %v vs %v", re, value, got, want)
				}
				for _, m := range want {
					if got[m[0]] != (compositeMatch{m[2], m[3], m[1]}) {
						t.Fatalf("%s %s: %v vs %v", re, value, got, want)
					}
				}
			}
			if checked != 512 {
				t.Fatalf("only %d interval cases checked", checked)
			}
		}
	}
}

func TestTemplateRegexIntervalCompositeRepeats(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a", 3000) + "ba!", "^(?<pair>(?<letter>[ab]{1,3})a){1400,99999}!$", "[ba/b]"},
		{strings.Repeat("a", 3000) + "!", "^(?<pair>(?<letter>a{1,3})a){1400,1500}a+!$", "[aa/a]"},
		{strings.Repeat("a", 4500) + "!", "^(?<pair>(?<letter>a{1,3})a){2,1100}a+!$", "[aaaa/aaa]"},
		{strings.Repeat("a", 3000) + "b!", "^(?<pair>(?<letter>[ab]{1,3})a){1400,99999}!$", strings.Repeat("a", 3000) + "b!"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexDisjointCompositeRepeats(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a", 1399) + "bab!", "^(?<pair>(?<letter>[ab])c?){1400}b.*$", strings.Repeat("a", 1399) + "bab!"},
		{strings.Repeat("a", 1399) + "bcb!", "^(?<pair>(?<letter>[abc])d?){1399,1401}b.*$", "[c/c]"},
		{strings.Repeat("a", 1399) + "bcb!", "^(?<pair>(?<letter>[abc])d?){1399,1401}?b.*$", "[a/a]"},
		{strings.Repeat("a", 1399) + "bcb!", "^(?<pair>(?<letter>[ab])c?){1400}b.*$", "[bc/b]"},
		{strings.Repeat("a", 1399) + "bcdb!", "^(?<pair>(?<letter>[ab])c?d?){1400}b.*$", "[bcd/b]"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<pair>/$<letter>]")
		if !ok || got != tc.want {
			t.Errorf("%s: got %.50q (%t)", tc.pattern, got, ok)
		}
	}
}

func TestTemplateRegexFiniteBranchSearch(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{strings.Repeat("a", 3602) + "!", "(?:(?:(?<left>a{2})|(?<right>a{3}))??){1100,1200}?!$", "aa[/aaa]"},
		{strings.Repeat("a", 2402) + "!", "^(?:(?:(?<left>a{2})|(?<right>a{3}))??){1100,1200}?!$", "[/aaa]"},
		{strings.Repeat("a", 3601) + "!aa!!", "(?:(?:(?<left>a{2})|(?<right>a{3}))??){1100,1200}?!", "a[/aaa][aa/][/]"},
		{strings.Repeat("a", 2402) + "?", "(?:(?:(?<left>a{2})|(?<right>a{3}))??){1100,1200}?!", strings.Repeat("a", 2402) + "?"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "g", "[$<left>/$<right>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got length %d (%t)", tc.pattern, len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexFiniteAmbiguousBranches(t *testing.T) {
	for _, tc := range []struct {
		n             int
		pattern, want string
	}{
		{2402, "^(?:(?<last>a{2}|a{3})??){1100,1200}?!$", "[aaa]"},
		{3599, "^(?:(?<last>a{3}|a{2})??){1100,1200}?!$", "[aa]"},
		{3601, "^(?:(?<last>a{2}|a{3})??){1100,1200}?!$", strings.Repeat("a", 3601) + "!"},
		{2400, "^(?:(?<last>a{2}|a{3})??){1200}?!$", "[aaa]"},
		{2400, "^(?:(?<last>a{2}|a{3})??){0,1200}?!$", "[aa]"},
	} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!", tc.pattern, "", "[$<last>]")
		if !ok || got != tc.want {
			t.Errorf("%s length %d: got length %d (%t)", tc.pattern, tc.n, len(got), ok)
		}
	}
}

func TestTemplateRegexAmbiguousBranches(t *testing.T) {
	{
		got, ok := templateRegexReplace(strings.Repeat("a", 2399)+"!", "^(?:(?:(?<left>a{2})|(?<right>a{3}))??){1200,}?!$", "", "[$<left>/$<right>]")
		if !ok || got != "[/aaa]" {
			t.Errorf("odd separate captures: got %q (%t)", got, ok)
		}
	}
	{
		got, ok := templateRegexReplace(strings.Repeat("a", 2401)+"!", "^(?:(?:(?<right>a{3})|(?<left>a{2}))??){1200,}?!$", "", "[$<left>/$<right>]")
		if !ok || got != "[aa/]" {
			t.Errorf("reversed separate captures: got %q (%t)", got, ok)
		}
	}
	{
		got, ok := templateRegexReplace(strings.Repeat("a", 2400)+"!", "^(?:(?:(?<left>a{2})|(?<right>a{3}))??){1200,}?!$", "", "[$<left>/$<right>]")
		if !ok || got != "[aa/]" {
			t.Errorf("even separate captures: got %q (%t)", got, ok)
		}
	}
	{
		got, ok := templateRegexReplace(strings.Repeat("a", 0)+"!", "^(?:(?:(?<left>a{2})|(?<right>a{3}))??){1200,}?!$", "", "[$<left>/$<right>]")
		if !ok || got != "[/]" {
			t.Errorf("empty separate captures: got %q (%t)", got, ok)
		}
	}
	for _, tc := range []struct{ branches, input, want string }{
		{"a{2}|a{3}", strings.Repeat("a", 2400) + "!", "[aa]"},
		{"a{3}|a{2}", strings.Repeat("a", 2400) + "!", "[aaa]"},
		{"a{2}|a{3}", strings.Repeat("a", 2399) + "!", "[aaa]"},
		{"a{2}|a{2}b", strings.Repeat("aab", 1200) + "!", "[aab]"},
		{"a{2}|a{3}", strings.Repeat("a", 2400) + "?", strings.Repeat("a", 2400) + "?"},
	} {
		got, ok := templateRegexReplace(tc.input, "^(?:(?<last>"+tc.branches+")??){1200,}?!$", "", "[$<last>]")
		if !ok || got != tc.want {
			t.Errorf("%s input length %d: got length %d (%t)", tc.branches, len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexFiniteAlternatives(t *testing.T) {
	const pattern = "(?:(?<left>[a-c]{3}|(?:[0-9]{2}|[D-F]{2})x)??){1100,1200}?!$"
	run := strings.Repeat("abc12xDFx", 400)
	for _, tc := range []struct{ anchor, input, want string }{
		{"^", run + "!", "[DFx]"},
		{"^", run + "abc!", run + "abc!"},
		{"", run + "abc!", "abc[abc]"},
		{"", run + "abc!\n" + run + "!", "abc[abc]\n[DFx]"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.anchor+pattern, "gm", "[$<left>]")
		if !ok || got != tc.want {
			t.Errorf("finite alternatives length %d: got length %d (%t)", len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexDenseAlternatives(t *testing.T) {
	const pattern = "^(?:(?<left>[a-c]{3}|(?:[0-9]{2}|[D-F]{2})x)??){1200,10000}?!$"
	prefix := strings.Repeat("abc12xDFx", 400)
	for _, tc := range []struct{ input, want string }{
		{prefix + "!", "[DFx]"},
		{prefix + "abc!", "[abc]"},
		{prefix + "?", prefix + "?"},
		{"!", "[]"},
	} {
		got, ok := templateRegexReplace(tc.input, pattern, "", "[$<left>]")
		if !ok || got != tc.want {
			t.Errorf("dense alternatives length %d: got length %d (%t)", len(tc.input), len(got), ok)
		}
	}
}

func TestTemplateRegexLazyAlternative(t *testing.T) {
	for _, tc := range []struct{ input, pattern, want string }{
		{"abc12xDFx!", `^(?:(?<left>[a-c]{3}|(?:[0-9]{2}|[D-F]{2})x)??){1200,10000}?!$`, "[DFx]"},
		{"123DFx  x!", `^(?:(?<left>\d{3}|(?:\s{2}|[D-F]{2})x)??){1200,10000}?!$`, "[  x]"},
		{"123abx!", `^(?:(?<left>[^a-z!]{3}|(?:[a-c]{2}|[d-f]{2})x)??){1200,10000}?!$`, "[abx]"},
		{"abc12xDFx?", `^(?:(?<left>[a-c]{3}|(?:[0-9]{2}|[D-F]{2})x)??){1200,10000}?!$`, "abc12xDFx?"},
		{strings.Repeat("z", 750) + "abc12xDFx!", `(?:(?<left>[a-c]{3}|(?:[0-9]{2}|[D-F]{2})x)??){1200,10000}?!$`, strings.Repeat("z", 750) + "[DFx]"},
		{"aaa!", "^(?:(?<left>a{3}|(?:b{2}|c{2})x)??){1200,10000}?!$", "[aaa]"},
		{"bbx!", "^(?:(?<left>a{3}|(?:b{2}|c{2})x)??){1200,}?!$", "[bbx]"},
		{"aaaccxbbx!", "^(?:(?<left>a{3}|(?:b{2}|c{2})x)??){1200,10000}?!$", "[bbx]"},
		{"!", "^(?:(?<left>a{3}|(?:b{2}|c{2})x)??){1200,}?!$", "[]"},
		{"ccc?", "^(?:(?<left>a{3}|(?:b{2}|c{2})x)??){1200,10000}?!$", "ccc?"},
	} {
		got, ok := templateRegexReplace(tc.input, tc.pattern, "", "[$<left>]")
		if !ok || got != tc.want {
			t.Errorf("%s %q: got %q (%t), want %q", tc.pattern, tc.input, got, ok, tc.want)
		}
	}
}

func TestTemplateRegexCapturedChoices(t *testing.T) {
	for _, tc := range []struct{ pattern, input, flags, repl, want string }{
		{`^(?:(?:ab|x(?<outer>(?:c{2}|(?:d{2}|[e-f]{2}))(?<inner>z{2}))q)??){1100,1200}?!$`, strings.Repeat("ab", 1199) + "xefzzq!", "", "[$<outer>/$<inner>]", "[efzz/zz]"},
		{`(?:(?:ab|x(?<outer>(?:c{2}|(?:d{2}|[e-f]{2}))(?<inner>z{2}))q)??){1100,}?!`, "xddzzq!xcczzqab!!", "g", "[$1/$2]", "[ddzz/zz][/][/]"},
	} {
		if got, ok := templateRegexReplace(tc.input, tc.pattern, tc.flags, tc.repl); !ok || got != tc.want {
			t.Errorf("%s: got %.40q (%t), want %q", tc.pattern, got, ok, tc.want)
		}
	}
}

func TestTemplateRegexCapturedChoicesMixed(t *testing.T) {
	const pattern = `(?:(?:ab|x(?<outer>(?:(?<short>c)|(?<long>cde|ef))(?<inner>z{2}))q)??){1100,1200}?!`
	for _, tc := range []struct{ input, flags, want string }{
		{strings.Repeat("ab", 1199) + "xcdezzq!", "", "[cdezz//cde/zz]"},
		{"abxcdezzq!", "", "[cdezz//cde/zz]"},
		{"xefzzqxczzq!", "", "[czz/c//zz]"},
		{"xcdezzqab!", "", "[///]"},
		{"xcdezzq?", "", "xcdezzq?"},
		{"xcdezzq!xczzq!!", "g", "[cdezz//cde/zz][czz/c//zz][///]"},
	} {
		p := pattern
		if tc.flags == "" {
			p = "^" + pattern + "$"
		}
		if got, ok := templateRegexReplace(tc.input, p, tc.flags, "[$<outer>/$<short>/$<long>/$<inner>]"); !ok || got != tc.want {
			t.Errorf("%.40s: got %.40q (%t), want %q", tc.input, got, ok, tc.want)
		}
	}
}

func TestTemplateRegexCapturedChoicesPriority(t *testing.T) {
	for _, tc := range []struct {
		n    int
		want string
	}{{2400, "[aa//aa]"}, {2, "[a/a/]"}} {
		got, ok := templateRegexReplace(strings.Repeat("a", tc.n)+"!", `^(?:(?:b|(?<outer>(?:(?<one>a)|(?<two>aa))))??){1100,1200}?!$`, "", "[$1/$2/$3]")
		if !ok || got != tc.want {
			t.Errorf("%d: got %.40q (%t), want %q", tc.n, got, ok, tc.want)
		}
	}
}

func TestTemplateRegexCapturedChoicesVariable(t *testing.T) {
	for _, tc := range []struct{ name, pattern, input, flags, want string }{
		{"greedy", `^(?:(?:z|x(?<outer>(?:(?<left>a+)|(?<right>b{1,3}))(?<tail>[ab]+))q)??){1100,1200}?!$`, "xaaaaaq!", "", "[aaaaa/aaaa//a]"},
		{"lazy", `^(?:(?:z|x(?<outer>(?:(?<left>a+?)|(?<right>b{1,3}))(?<tail>[ab]+))q)??){1100,1200}?!$`, "xaaaaaq!", "", "[aaaaa/a//aaaa]"},
		{"bounded", `^(?:(?:z|x(?<outer>(?:(?<left>a+)|(?<right>b{1,3}))(?<tail>[ab]+))q)??){1100,1200}?!$`, "xbbbbq!", "", "[bbbb//bbb/b]"},
		{"bounded lazy", `^(?:(?:z|x(?<outer>(?:(?<left>a+)|(?<right>b{1,3}?))(?<tail>[ab]+))q)??){1100,1200}?!$`, "xbbbbq!", "", "[bbbb//b/bbb]"},
		{"long prefix priority", `^(?:(?:z|x(?<outer>(?<left>a+)(?:(?<right>aa)|(?<tail>a)))q)??){1100,1200}?!$`, strings.Repeat("z", 1199) + "xaaaaaq!", "", "[aaaaa/aaaa//a]"},
		{"prefix priority", `^(?:(?:z|x(?<outer>(?<left>a+)(?:(?<right>aa)|(?<tail>a)))q)??){1100,1200}?!$`, "xaaaaaq!", "", "[aaaaa/aaaa//a]"},
		{"prefix lazy", `^(?:(?:z|x(?<outer>(?<left>a+?)(?:(?<right>aa)|(?<tail>a)))q)??){1100,1200}?!$`, "xaaaaaq!", "", "[aaaaa/aaa/aa/]"},
		{"missing suffix", `^(?:(?:z|x(?<outer>(?:(?<left>a+)|(?<right>b{1,3}))(?<tail>[ab]+))q)??){1100,1200}?!$`, "xaaaaaq?", "", "xaaaaaq?"},
		{"global resets", `(?:(?:z|x(?<outer>(?:(?<left>a+)|(?<right>b{1,3}))(?<tail>[ab]+))q)??){1100,1200}?!`, "xaaaq!xbbq!z!!", "g", "[aaa/aa//a][bb//b/b][///][///]"},
		{"iteration limit", `^(?:(?:z|x(?<outer>(?:(?<left>a+)|(?<right>b{1,3}))(?<tail>[ab]+))q)??){1100,1200}?!$`, strings.Repeat("z", 1199) + "xaaaaaq!", "", "[aaaaa/aaaa//a]"},
	} {
		if got, ok := templateRegexReplace(tc.input, tc.pattern, tc.flags, "[$<outer>/$<left>/$<right>/$<tail>]"); !ok || got != tc.want {
			t.Errorf("%s: got %.40q (%t), want %q", tc.name, got, ok, tc.want)
		}
	}
}
