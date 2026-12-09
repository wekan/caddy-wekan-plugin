package web

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestChecklistTextEditPlan(t *testing.T) {
	items := []checklistTextItem{
		{id: "first", checklistTextLine: checklistTextLine{title: "Same"}},
		{id: "removed", checklistTextLine: checklistTextLine{title: "Gone"}},
		{id: "second", checklistTextLine: checklistTextLine{title: "Same", finished: true}},
	}
	if got := formatChecklistText(items); got != "[ ] Same\n[ ] Gone\n[x] Same" {
		t.Fatalf("formatted text = %q", got)
	}
	lines := parseChecklistText("\uFEFF [X] Same\r\n\n[ ] 🧪 new\u3000\nSame\nSame\n[x]\n[?] Plain")
	want := []checklistTextLine{{"Same", true}, {"🧪 new", false}, {"Same", false}, {"Same", false}, {"[?] Plain", false}}
	if !slices.Equal(lines, want) {
		t.Fatalf("parsed %+v, want %+v", lines, want)
	}
	plan := planChecklistText(items, lines)
	var ids []string
	for i, item := range plan.lines {
		if item.sort != i || item.checklistTextLine != want[i] {
			t.Fatalf("item %d = %+v", i, item)
		}
		ids = append(ids, item.itemID)
	}
	if !slices.Equal(ids, []string{"first", "", "second", "", ""}) || !slices.Equal(plan.removed, items[1:2]) {
		t.Fatalf("IDs = %v, removed = %+v", ids, plan.removed)
	}
}

func TestChecklistTextEditWrites(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	items := []checklistTextItem{{id: "itemOne", checklistTextLine: checklistTextLine{title: "Keep"}}}
	documents := map[string]bson.M{"itemOne": {"_id": "itemOne", "checklistId": "listOne", "cardId": "cardOne", "title": "Keep", "sort": 8.5, "dueAt": now, "assigneeId": "userOne"}}
	plan := planChecklistText(items, parseChecklistText("[x] Keep"))
	writes, before, after := checklistTextEditWrites(plan, items, documents, "boardOne", "cardOne", "listOne", now)
	if len(writes) != 1 || writes[0].after["sort"] != 8.5 || writes[0].after["dueAt"] != now || writes[0].after["assigneeId"] != "userOne" {
		t.Fatalf("kept item lost metadata: %#v", writes)
	}
	out, ok := checklistTextHistoryEntries(historyContent(checklistTextHistoryField, after, true), "boardOne", "cardOne", "listOne")
	if !ok || len(out) != 1 || out[0].lifecycle || out[0].value["isFinished"] != true {
		t.Fatalf("editor history did not parse: %#v", out)
	}
	if len(before) != 1 || documents["itemOne"]["isFinished"] != nil {
		t.Fatal("planning mutated the original checklist item")
	}
}

func TestChecklistTextEditor(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Editor")
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	const checklist = "checklistEdit"
	const keep = "itemKeep"
	const gone = "itemGone"
	if _, err := w.db.Collection("checklists").InsertOne(ctx, bson.M{"_id": checklist, "cardId": b.Card, "boardId": b.ID, "title": "Edit checklist"}); err != nil {
		t.Fatal(err)
	}
	items := w.db.Collection("checklistItems")
	for _, doc := range []bson.M{
		{"_id": keep, "cardId": b.Card, "checklistId": checklist, "title": "Keep <item>", "sort": 8, "assigneeId": "ann"},
		{"_id": gone, "cardId": b.Card, "checklistId": checklist, "title": "Remove", "sort": 9, "dueAt": time.Now().UTC()},
	} {
		if _, err := items.InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	cardPath := w.srv.URL + "/b/" + b.ID + "/editor/" + b.Card
	_, cardPage := get(t, client, cardPath)
	menuURL := "/b/" + b.ID + "/cards/" + b.Card + "/checklists/" + checklist + "/items/text"
	if !strings.Contains(cardPage, `data-edit-text="`+menuURL+`"`) ||
		!strings.Contains(cardPage, `class="js-edit-checklist-items-as-text" href="#"`) ||
		!strings.Contains(cardPage, `<noscript><a class="js-edit-checklist-items-as-text"`) {
		t.Fatal("checklist action menu or JavaScript-free editor link missing")
	}
	path := w.srv.URL + "/b/" + b.ID + "/cards/" + b.Card + "/checklists/" + checklist + "/items/text"
	if response, html := get(t, client, path); response.StatusCode != 200 || !strings.Contains(html, "js-checklist-items-as-text") || !strings.Contains(html, "Keep &lt;item&gt;") {
		t.Fatalf("editor page = %d, escaped item = %v", response.StatusCode, strings.Contains(html, "Keep &lt;item&gt;"))
	}
	edit := func(token string) checklistTextResult {
		t.Helper()
		args, _ := json.Marshal([]any{checklist, "[x] Keep <item>\nNew", token})
		status, res := methodCall(t, w, client, "checklists.editItemsAsText", string(args))
		if status != 200 || res["error"] != nil {
			t.Fatalf("edit = %d %v", status, res)
		}
		raw, _ := json.Marshal(res["result"])
		var out checklistTextResult
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	preview := edit("").Preview
	if preview == nil || preview.Kept != 1 || preview.Added != 1 || len(preview.Removed) != 1 || !preview.Removed[0].HasDue {
		t.Fatalf("preview = %+v", preview)
	}
	if _, err := items.UpdateOne(ctx, bson.M{"_id": gone}, bson.M{"$set": bson.M{"assigneeId": "ann"}}); err != nil {
		t.Fatal(err)
	}
	fresh := edit(preview.Token).Preview
	if fresh == nil || fresh.Token == preview.Token || !fresh.Removed[0].HasAssignee {
		t.Fatalf("stale confirmation = %+v", fresh)
	}
	if result := edit(fresh.Token); !result.Applied {
		t.Fatalf("confirmation = %+v", result)
	}
	var kept bson.M
	if err := items.FindOne(ctx, bson.M{"_id": keep}).Decode(&kept); err != nil || kept["assigneeId"] != "ann" || kept["isFinished"] != true {
		t.Fatalf("kept item = %+v, error %v", kept, err)
	}
	if err := w.db.Collection("changeHistory").FindOne(ctx, bson.M{"entityId": checklist, "newContent.field": checklistTextHistoryField}).Err(); err != nil {
		t.Fatalf("missing bulk History row: %v", err)
	}
}
