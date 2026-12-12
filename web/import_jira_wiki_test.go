package web

import (
	"strings"
	"testing"
)

func TestJiraWikiDescriptionsAndComments(t *testing.T) {
	description := "h2. Steps\r\n* *Bold* [Docs|https://example.test]\n{code:Go}\n*literal*\n{code}"
	comment := "bq. [~alice] use {{*literal*}}"
	for _, markdown := range []bool{false, true} {
		fields := jsObject{{"description", description}, {"comment", jsObject{{"comments", []any{
			jsObject{{"body", comment}},
		}}}}}
		doc := jsObject{{"issues", []any{jsObject{{"key", "T-1"}, {"fields", fields}}}}}
		wantDescription, wantComment := description, comment
		if markdown {
			doc.set("wekanTextFormat", "markdown")
		} else {
			wantDescription = "## Steps\n- **Bold** [Docs](https://example.test)\n\n```go\n*literal*\n```"
			wantComment = "> @alice use `*literal*`"
		}
		imported, err := parseJira(doc)
		if err != nil {
			t.Fatal(err)
		}
		task := importTasks(imported)[0]
		if got := jsGet(task, "description"); got != wantDescription {
			t.Errorf("markdown=%v description = %q, want %q", markdown, got, wantDescription)
		}
		comments, _ := jsGet(task, "comments").([]any)
		if len(comments) != 1 || jsGet(comments[0], "text") != wantComment {
			t.Errorf("markdown=%v comments = %v, want %q", markdown, comments, wantComment)
		}
	}
}

func TestJiraWikiTable(t *testing.T) {
	for input, want := range map[string]string{
		"Before\n|| First || Second ||\n| *Bold* | {{a|b}} |\n| Short |\nAfter": "Before\n\n| First | Second |\n| --- | --- |\n| **Bold** | `a\\|b` |\n| Short |\n\nAfter",
		"| A | B |": "|  |  |\n| --- | --- |\n| A | B |",
		"|| Link ||\n| [Docs|https://example.test] |": "| Link |\n| --- |\n| [Docs](https://example.test) |",
	} {
		if got := jiraWikiMarkdown(input); got != want {
			t.Errorf("table = %q, want %q", got, want)
		}
	}
}

func TestJiraWikiBlocksAndAutolinks(t *testing.T) {
	input := "{panel:title=Note}\n{quote}\n*Bold* +added+\n[mailto:alice@example.test]\n{quote}\n----\n[https://example.test]\n{panel}"
	want := "> **Bold** added\n> <alice@example.test>\n\n---\n<https://example.test>"
	if got := jiraWikiMarkdown(input); got != want {
		t.Errorf("converted text = %q, want %q", got, want)
	}
}

func TestJiraWikiImagesAndInlineEffects(t *testing.T) {
	input := "??quoted?? x^2^ H~2~O\n\n|| Diagram ||\n| !diagram.png|thumbnail! |\n\n!https://example.test/photo.jpg! !custom:local.png!"
	want := "<cite>quoted</cite> x<sup>2</sup> H<sub>2</sub>O\n\n| Diagram |\n| --- |\n| ![diagram.png](diagram.png) |\n\n![photo.jpg](https://example.test/photo.jpg) !custom:local.png!"
	if got := jiraWikiMarkdown(input); got != want {
		t.Errorf("converted text = %q, want %q", got, want)
	}
}

func TestJiraImportWatchersAffectedVersionsAndVotes(t *testing.T) {
	source, err := decodeJS([]byte(`{"names":{"customfield_12345":"Jira votes"},"issues":[
		{"key":"P-1","watchers":{"watchers":[{"accountId":"a"},{"name":"a"},{"emailAddress":"b@example.test"}]},
		"fields":{"versions":[{"name":"1.0"}],"votes":{"votes":3},"customfield_12345":"separate"}},
		{"key":"P-2","fields":{"watches":{"watchers":[{"name":"fallback"}]},"votes":{"votes":0}}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	tasks := importTasks(doc)
	raw := string(jsJSON(tasks, ""))
	for _, expected := range []string{
		`"watchers":["a","b@example.test"]`, `"watchers":["fallback"]`,
		`"tags":["affects:1.0"]`, `"Jira votes":3`, `"Jira votes (2)":"separate"`,
	} {
		if !strings.Contains(raw, expected) {
			t.Errorf("missing %s in %s", expected, raw)
		}
	}
}

func TestJiraImportRemoteLinks(t *testing.T) {
	source, err := decodeJS([]byte(`{"issues":[
		{"key":"P-1","fields":{"description":"h2. References"},"remotelinks":[
			{"object":{"title":"Read [guide]\nnow","url":"https://example.test/guide(one)"}},
			{"object":{"url":"javascript:ignored"}}
		]},
		{"key":"P-2","fields":{},"remoteLinks":[{"object":{"url":"http://example.test/"}}]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	for index, want := range []string{
		"## References\n\n**Links**\n\n- [Read \\[guide\\] now](https://example.test/guide%28one%29)",
		"**Links**\n\n- [http://example.test/](http://example.test/)",
	} {
		if got := jsGet(importTasks(doc)[index], "description"); got != want {
			t.Errorf("issue %d: description = %q, want %q", index, got, want)
		}
	}
}

func TestJiraImportAttachmentLossAndSubtaskDeduplication(t *testing.T) {
	source, err := decodeJS([]byte(`{"issues":[
		{"key":"P-1","fields":{"attachment":[{"filename":"missing"},{"content":"https://example.test/file"}],
			"subtasks":[{"key":"P-2"},{"id":"30"},{"key":"P-4","fields":{"summary":"Checklist only"}}]}},
		{"key":"P-2","fields":{"parent":{"key":"P-1"}}},
		{"id":"30","key":"P-3","fields":{"parent":{"key":"P-1"}}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	task := importTasks(doc)[0]
	files, _ := jsGet(task, "attachments").([]any)
	losses, _ := jsGet(doc, "unsupported").([]any)
	if len(files) != 1 || jsGet(files[0], "name") != "attachment" ||
		len(losses) != 1 || jsGet(losses[0], "path") != "/issues/0/fields/attachment/0" {
		t.Fatalf("attachments: %v, losses: %v", files, losses)
	}
	lists, _ := jsGet(task, "checklists").([]any)
	if len(lists) != 1 {
		t.Fatalf("checklists = %v", lists)
	}
	items, _ := jsGet(lists[0], "items").([]any)
	if len(items) != 1 || jsGet(items[0], "title") != "[P-4] Checklist only" {
		t.Fatalf("checklist items = %v", items)
	}
}

func TestJiraImportInfersParentFromSubtaskList(t *testing.T) {
	source, err := decodeJS([]byte(`{"issues":[
		{"key":"P-1","fields":{"subtasks":[{"id":"20"},{"key":"P-3"},{"key":"P-5"}]}},
		{"key":"P-2","id":20,"fields":{"parent":{}}},
		{"key":"P-3","fields":{"parent":{"key":"P-4"}}},
		{"key":"P-4","fields":{"subtasks":[{"key":"P-5"}]}},
		{"key":"P-5","fields":{}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	tasks := importTasks(doc)
	if jsGet(tasks[1], "parent_ref") != jsGet(tasks[0], "ref") ||
		jsGet(tasks[2], "parent_ref") != jsGet(tasks[3], "ref") || jsGet(tasks[4], "parent_ref") != nil {
		t.Fatalf("parent references: %v", tasks)
	}
	losses, _ := jsGet(doc, "unsupported").([]any)
	if len(losses) != 1 || jsGet(losses[0], "path") != "/issues/4/fields/parent" {
		t.Fatalf("ambiguous parents: %v", losses)
	}
}
