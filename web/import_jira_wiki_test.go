package web

import "testing"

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
