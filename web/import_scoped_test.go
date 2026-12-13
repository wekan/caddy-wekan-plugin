package web

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// sortsAfter is insertPosition.js's: at the top, after the last, or evenly
// in the gap.
func TestSortsAfter(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	for _, c := range []struct {
		existing []float64
		target   *float64
		count    int
		want     []float64
	}{
		{nil, nil, 2, []float64{0, 1}},
		{nil, f(4), 2, []float64{5, 6}},
		{[]float64{3, 1, 2}, nil, 2, []float64{-1, 0}},
		{[]float64{0, 1, 2}, f(2), 2, []float64{3, 4}},
		{[]float64{0, 1, 2}, f(1), 1, []float64{1.5}},
		{[]float64{0, 4}, f(0), 3, []float64{1, 2, 3}},
		{[]float64{0, 1}, f(0), 0, nil},
	} {
		if got := sortsAfter(c.existing, c.target, c.count); !reflect.DeepEqual(got, c.want) {
			t.Errorf("sortsAfter(%v, %v, %d) = %v, not %v", c.existing, c.target, c.count, got, c.want)
		}
	}
}

// importScoped, as WeKan's ScopedImporter: a list after the list whose menu
// was used, a card below the card, a document's swimlanes at the top of the
// board with its lists matched by title, custom fields by name, the
// selection's parts only - and a list, swimlane or card of another board
// refused, recorded, and nothing written.
func TestImportScoped(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	a, bt := login(t, w, "ann"), login(t, w, "bob")
	b := newRESTBoard(t, w, a, "Into")
	other := newRESTBoard(t, w, bt, "Private")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	_, _ = w.db.Collection("customFields").InsertOne(ctx, bson.M{"_id": "fieldOnBoard001", "boardIds": bson.A{b.ID}, "name": "Size", "type": "text"}) // inserted, not a filter
	doc := map[string]any{"_format": "wekan-board-1.0.0",
		"swimlanes": []any{map[string]any{"_id": "laneX", "title": "Imported lane"}},
		"lists":     []any{map[string]any{"_id": "listX", "title": "L"}, map[string]any{"_id": "listY", "title": "New list", "scrum": map[string]any{"category": "doing"}, "wipLimit": map[string]any{"value": 7, "enabled": false, "soft": true}}},
		"cards": []any{map[string]any{"_id": "cardX", "title": "planted", "color": "#245789", "cardKind": "story", "splitDone": true, "flow": map[string]any{"blocked": true, "blockedReason": "Waiting for review"}, "listId": "listX", "swimlaneId": "laneX", "description": "D",
			"dueAt": "2026-10-10", "dueComplete": true, "reminderAt": "2026-10-09T09:00:00+01:00", "recurrenceInterval": "weekly", "watchers": []any{ann.ID, ann.ID, bob.ID}, "members": []any{ann.ID, ann.ID, bob.ID}, "assignees": []any{ann.ID, bob.ID}, "customFields": []any{map[string]any{"_id": "fieldFromFile1", "value": "XL"}}}},
		"customFields": []any{map[string]any{"_id": "fieldFromFile1", "name": "Size"}},
		"comments":     []any{map[string]any{"_id": "cm1", "cardId": "cardX", "text": "a comment", "userId": bob.ID}},
		"checklists":   []any{map[string]any{"_id": "cl1", "cardId": "cardX", "title": "Steps", "hideCheckedChecklistItems": true, "hideAllChecklistItems": false, "showChecklistAtMinicard": true, "dueAt": "2026-10-10", "finishedAt": "2026-10-09"}},
		"checklistItems": []any{
			map[string]any{"_id": "ci1", "checklistId": "cl1", "cardId": "cardX", "title": "One", "assigneeId": ann.ID, "isFinished": true, "dueAt": "2026-10-10T09:00:00+01:00"},
			map[string]any{"_id": "ci2", "checklistId": "cl1", "cardId": "cardX", "title": "Outside assignee", "assigneeId": bob.ID, "dueAt": "2026-10-11"},
		},
	}
	// Both card references exist, but the checklist belongs to only one.
	mismatch, _ := json.Marshal([]any{
		map[string]any{"boardId": b.ID, "cardId": b.Card},
		map[string]any{
			"cards": []any{
				map[string]any{"_id": "owner", "title": "Checklist owner", "parentId": "other", "cardDependencies": []any{map[string]any{"cardId": "other", "type": "blocks", "color": "#245789", "icon": "flag"}, map[string]any{"cardId": b.Card}}},
				map[string]any{"_id": "other", "title": "Other imported card", "cardDependencies": []any{"owner"}},
			},
			"checklists": []any{map[string]any{"_id": "list", "cardId": "owner", "title": "Mismatch fixture"}},
			"checklistItems": []any{
				map[string]any{"_id": "valid", "checklistId": "list", "cardId": "owner", "title": "Matching item", "linkedCardId": "other"},
				map[string]any{"_id": "implicit", "checklistId": "list", "title": "Checklist-only item", "linkedCardId": b.Card},
				map[string]any{"_id": "invalid", "checklistId": "list", "cardId": "other", "title": "Mismatched item"},
			},
		},
		[]string{"checklists", "subtasks", "dependencies"},
	})
	response, err := c.Post(w.srv.URL+"/_methods/importScoped", "application/json", strings.NewReader(string(mismatch)))
	if err != nil {
		t.Fatal(err)
	}
	if raw := body(t, response); response.StatusCode != http.StatusOK || !strings.Contains(raw, `"result"`) {
		t.Fatalf("checklist import: %d %s", response.StatusCode, raw)
	}
	for title, want := range map[string]int64{"Matching item": 1, "Checklist-only item": 1, "Mismatched item": 0} {
		got, err := w.db.Collection("checklistItems").CountDocuments(ctx, bson.M{"boardId": b.ID, "title": title})
		if err != nil || got != want {
			t.Fatalf("%s: got %d, want %d, error %v", title, got, want, err)
		}
	}

	linked := w.s.findDoc(ctx, "cards", bson.M{"boardId": b.ID, "title": "Other imported card"})
	matching := w.s.findDoc(ctx, "checklistItems", bson.M{"boardId": b.ID, "title": "Matching item"})
	checklistOnly := w.s.findDoc(ctx, "checklistItems", bson.M{"boardId": b.ID, "title": "Checklist-only item"})
	if linked["_id"] == nil || matching["linkedCardId"] != linked["_id"] || checklistOnly["linkedCardId"] != nil {
		t.Fatalf("checklist links: linked card %v, matching item %v, checklist-only item %v", linked, matching, checklistOnly)
	}

	owner := w.s.findDoc(ctx, "cards", bson.M{"boardId": b.ID, "title": "Checklist owner"})
	deps, _ := owner["cardDependencies"].([]any)
	if owner["parentId"] != linked["_id"] || len(deps) != 1 || asM(deps[0])["cardId"] != linked["_id"] || asM(deps[0])["type"] != "blocks" ||
		asM(deps[0])["color"] != "#245789" || asM(deps[0])["icon"] != "flag" {
		t.Fatalf("scoped card relations: %v", owner)
	}

	legacy, _ := linked["cardDependencies"].([]any)
	if len(legacy) != 1 || asM(legacy[0])["cardId"] != owner["_id"] || asM(legacy[0])["type"] != "related-to" {
		t.Fatalf("legacy scoped dependency: %v", linked)
	}

	for _, fixture := range []struct{ collection, id string }{{"lists", "archived-list"}, {"swimlanes", "archived-lane"}} {
		if _, err := w.db.Collection(fixture.collection).InsertOne(ctx, bson.M{
			"_id": fixture.id, "boardId": b.ID, "title": fixture.id, "archived": true, "sort": -100,
		}); err != nil {
			t.Fatal(err)
		}
	}
	fallback, _ := json.Marshal([]any{map[string]any{"boardId": b.ID},
		map[string]any{"cards": []any{map[string]any{"_id": "fallback", "title": "Fallback placement"}}}, nil})
	response, err = c.Post(w.srv.URL+"/_methods/importScoped", "application/json", strings.NewReader(string(fallback)))
	if err != nil {
		t.Fatal(err)
	}
	if raw := body(t, response); response.StatusCode != http.StatusOK || !strings.Contains(raw, `"result"`) {
		t.Fatalf("fallback import: %d %s", response.StatusCode, raw)
	}
	placed := w.s.findDoc(ctx, "cards", bson.M{"boardId": b.ID, "title": "Fallback placement"})
	if placed["listId"] != b.List || placed["swimlaneId"] != b.Swimlane {
		t.Fatalf("fallback should select the active list and swimlane: %v", placed)
	}

	empty := newRESTBoard(t, w, a, "No active list")
	if _, err := w.db.Collection("lists").UpdateOne(ctx, bson.M{"_id": empty.List},
		bson.M{"$set": bson.M{"archived": true}}); err != nil {
		t.Fatal(err)
	}
	noPlacement, _ := json.Marshal([]any{map[string]any{"boardId": empty.ID},
		map[string]any{"cards": []any{map[string]any{"_id": "missing", "title": "Unplaced card"}}}, nil})
	response, err = c.Post(w.srv.URL+"/_methods/importScoped", "application/json", strings.NewReader(string(noPlacement)))
	if err != nil {
		t.Fatal(err)
	}
	if raw := body(t, response); !strings.Contains(raw, "imported cards need an active destination list and swimlane") {
		t.Fatalf("missing placement error: %d %s", response.StatusCode, raw)
	}

	explicit, _ := json.Marshal([]any{map[string]any{"boardId": empty.ID, "listId": empty.List},
		map[string]any{"cards": []any{map[string]any{"_id": "archived-target", "title": "Archived destination card"}}}, nil})
	response, err = c.Post(w.srv.URL+"/_methods/importScoped", "application/json", strings.NewReader(string(explicit)))
	if err != nil {
		t.Fatal(err)
	}
	if raw := body(t, response); !strings.Contains(raw, "import destination listId is archived or deleted") {
		t.Fatalf("archived destination error: %d %s", response.StatusCode, raw)
	}
	if card := w.s.findDoc(ctx, "cards", bson.M{"boardId": empty.ID, "title": "Archived destination card"}); card != nil {
		t.Fatalf("archived destination import wrote a card: %v", card)
	}

	for _, parent := range []struct{ collection, id string }{{"lists", b.List}, {"swimlanes", b.Swimlane}} {
		filter := bson.M{"_id": parent.id}
		if _, err := w.db.Collection(parent.collection).UpdateOne(ctx, filter,
			bson.M{"$set": bson.M{"archived": true}}); err != nil {
			t.Fatal(err)
		}
		target, _ := json.Marshal([]any{map[string]any{"boardId": b.ID, "cardId": b.Card},
			map[string]any{"cards": []any{map[string]any{"_id": "unplaced", "title": "Archived parent import"}}}, nil})
		response, err := c.Post(w.srv.URL+"/_methods/importScoped", "application/json", strings.NewReader(string(target)))
		if err != nil {
			t.Fatal(err)
		}
		if raw := body(t, response); !strings.Contains(raw, "import destination card needs an active list and swimlane") {
			t.Fatalf("archived %s: %d %s", parent.collection, response.StatusCode, raw)
		}
		if card := w.s.findDoc(ctx, "cards", bson.M{"boardId": b.ID, "title": "Archived parent import"}); card != nil {
			t.Fatalf("archived %s import wrote a card: %v", parent.collection, card)
		}
		if _, err := w.db.Collection(parent.collection).UpdateOne(ctx, filter,
			bson.M{"$set": bson.M{"archived": false}}); err != nil {
			t.Fatal(err)
		}
	}

	call := func(target map[string]any, fields any) map[string]any {
		raw, _ := json.Marshal([]any{target, doc, fields})
		req, _ := http.NewRequest("POST", w.srv.URL+"/_methods/importScoped", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return out
	}
	planted := func() []bson.M {
		cur, _ := w.db.Collection("cards").Find(ctx, bson.M{"title": "planted"})
		var out []bson.M
		_ = cur.All(ctx, &out)
		return out
	}
	// The attack: another board's list, swimlane and card.
	for _, target := range []map[string]any{{"listId": other.List, "swimlaneId": other.Swimlane}, {"swimlaneId": other.Swimlane}, {"cardId": other.Card}, {"cardId": "doesNotExistAnywhere1"}} {
		target["boardId"] = b.ID
		if out := call(target, nil); out["error"] != "error-import-placement" || !strings.HasSuffix(strOf(out["reason"]), "does not belong to this board.") {
			t.Errorf("negative: %v is refused: %v", target, out)
		}
	}
	if len(planted()) != 0 {
		t.Fatal("negative: nothing is planted")
	}
	if n, _ := w.db.Collection("eventlog").CountDocuments(ctx, bson.M{"bleed": "ImportPlacementBleed", "source": "method:importScoped"}); n != 1 {
		t.Errorf("the refusals are in Admin Panel -> Problems: %d", n)
	}
	// Another board altogether: refused as not writable.
	conflicting := map[string]any{"boardId": b.ID, "cardId": b.Card, "swimlaneId": "active-other-lane"}
	if _, err := w.db.Collection("swimlanes").InsertOne(ctx, bson.M{
		"_id": "active-other-lane", "boardId": b.ID, "title": "Another active lane", "archived": false,
	}); err != nil {
		t.Fatal(err)
	}
	if out := call(conflicting, nil); out["error"] != "error-import-placement" {
		t.Fatalf("conflicting card and swimlane: %v", out)
	}

	if out := call(map[string]any{"boardId": other.ID}, nil); out["error"] == nil {
		t.Errorf("negative: a board ann may not change: %v", out)
	}
	// Beside the board's own card: below it, in its list and swimlane, with
	// the selection's parts.
	out := call(map[string]any{"boardId": b.ID, "cardId": b.Card}, []any{"description", "checklists", "custom-fields"})
	res, _ := out["result"].(map[string]any)
	if res["cards"] != float64(1) || res["checklists"] != float64(1) || res["comments"] != float64(0) {
		t.Fatalf("a card's import: %v", out)
	}
	var target, got bson.M
	_ = w.db.Collection("cards").FindOne(ctx, bson.M{"_id": b.Card}).Decode(&target)
	got = planted()[0]
	if got["listId"] != target["listId"] || got["swimlaneId"] != target["swimlaneId"] || got["description"] != "D" || got["color"] != "#245789" || got["cardKind"] != "story" || got["splitDone"] != true || got["dueAt"] != nil || got["dueComplete"] != nil || got["reminderAt"] != nil || got["recurrenceInterval"] != nil || got["watchers"] != nil {
		t.Errorf("below the card, its list and lane, description but no dates: %v", got)
	}
	if flow := asM(got["flow"]); flow["blocked"] != true || flow["blockedReason"] != "Waiting for review" {
		t.Fatalf("imported blocked state: %v", flow)
	}
	if ts, _ := toFloat(plain(target["sort"])); func() bool { gs, _ := toFloat(plain(got["sort"])); return gs <= ts }() {
		t.Errorf("below the card: sort %v after %v", got["sort"], target["sort"])
	}
	if cf, _ := got["customFields"].(bson.A); len(cf) != 1 || docMap(cf[0].(bson.D))["_id"] != "fieldOnBoard001" {
		t.Errorf("the custom field by name: %v", got["customFields"])
	}
	var checklist bson.M
	if err := w.db.Collection("checklists").FindOne(ctx, bson.M{"cardId": got["_id"]}).Decode(&checklist); err != nil ||
		checklist["boardId"] != b.ID || checklist["hideCheckedChecklistItems"] != true || checklist["hideAllChecklistItems"] != false || checklist["showChecklistAtMinicard"] != true || checklist["dueAt"] != nil || checklist["finishedAt"] != nil {
		t.Fatalf("checklist visibility: %v, %v", checklist, err)
	}
	var checklistItem bson.M
	if err := w.db.Collection("checklistItems").FindOne(ctx, bson.M{"cardId": got["_id"], "title": "One"}).Decode(&checklistItem); err != nil || checklistItem["boardId"] != b.ID || checklistItem["dueAt"] != nil || checklistItem["assigneeId"] != nil {
		t.Fatalf("checklist item without Dates: %v, %v", checklistItem, err)
	}
	// A list's import: the document's lists after it, as new lists.
	before, _ := w.db.Collection("lists").CountDocuments(ctx, bson.M{"boardId": b.ID})
	out = call(map[string]any{"boardId": b.ID, "listId": b.List}, nil)
	if res, _ := out["result"].(map[string]any); res["lists"] != float64(2) {
		t.Errorf("a list's import makes its lists: %v", out)
	}
	if n, _ := w.db.Collection("lists").CountDocuments(ctx, bson.M{"boardId": b.ID}); n != before+2 {
		t.Errorf("two new lists: %d", n-before)
	}
	importedList := w.s.findDoc(ctx, "lists", bson.M{"boardId": b.ID, "title": "New list"})
	limit := asM(importedList["wipLimit"])
	if value, _ := toFloat(limit["value"]); value != 7 || limit["enabled"] != false || limit["soft"] != true {
		t.Fatalf("imported WIP limit: %v", limit)
	}
	if asM(importedList["scrum"])["category"] != "doing" {
		t.Fatalf("imported Scrum category: %v", importedList)
	}

	importedListID := importedList["_id"]
	if _, err := w.db.Collection("lists").UpdateOne(ctx, bson.M{"_id": importedListID},
		bson.M{"$set": bson.M{"archived": true}}); err != nil {
		t.Fatal(err)
	}
	// The board's import: its swimlanes, and the lists matched by title.
	before, _ = w.db.Collection("lists").CountDocuments(ctx, bson.M{"boardId": b.ID, "title": "L"})
	out = call(map[string]any{"boardId": b.ID}, nil)
	if res, _ := out["result"].(map[string]any); res["swimlanes"] != float64(1) || res["cards"] != float64(1) || res["comments"] != float64(1) {
		t.Errorf("the board's import: %v", out)
	}
	activeList := w.s.findDoc(ctx, "lists", bson.M{"boardId": b.ID, "title": "New list", "archived": false})
	if activeList["_id"] == nil || activeList["_id"] == importedListID {
		t.Fatalf("want a new active list when only an archived title matches: %v", activeList)
	}
	if n, _ := w.db.Collection("lists").CountDocuments(ctx, bson.M{"boardId": b.ID, "title": "L"}); n != before {
		t.Errorf("negative: a list of the same title is reused, not made again: %d -> %d", before, n)
	}
	datedChecklists, err := w.db.Collection("checklists").CountDocuments(ctx, bson.M{
		"title": "Steps", "dueAt": time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC),
		"finishedAt": time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC),
	})
	if err != nil || datedChecklists != 2 {
		t.Fatalf("want two dated checklist imports: %d, %v", datedChecklists, err)
	}
	dueItems, err := w.db.Collection("checklistItems").CountDocuments(ctx, bson.M{
		"title": "One", "assigneeId": ann.ID, "dueAt": time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC),
	})
	if err != nil || dueItems != 2 {
		t.Fatalf("want two checklist imports with Dates: %d, %v", dueItems, err)
	}
	dateOnlyItems, err := w.db.Collection("checklistItems").CountDocuments(ctx, bson.M{
		"title": "Outside assignee", "dueAt": time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC),
	})
	if err != nil || dateOnlyItems != 2 {
		t.Fatalf("want two checklist items with date-only due dates: %d, %v", dateOnlyItems, err)
	}
	outsideItems, err := w.db.Collection("checklistItems").CountDocuments(ctx, bson.M{
		"title": "Outside assignee", "assigneeId": bson.M{"$exists": false},
	})
	if err != nil || outsideItems != 3 {
		t.Fatalf("want each outside assignee omitted: %d, %v", outsideItems, err)
	}
	count, err := w.db.Collection("cards").CountDocuments(ctx, bson.M{
		"boardId": b.ID, "title": "planted", "recurrenceInterval": "weekly", "dueComplete": true, "dueAt": time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC),
	})
	if err != nil || count != 2 {
		t.Fatalf("want two imports with Dates preserving recurrence: %d, %v", count, err)
	}
	count, err = w.db.Collection("cards").CountDocuments(ctx, bson.M{
		"boardId": b.ID, "title": "planted", "watchers": bson.A{ann.ID}, "members": bson.A{ann.ID}, "assignees": bson.A{ann.ID},
	})
	if err != nil || count != 2 {
		t.Fatalf("want two imports with People retaining the destination watcher once: %d, %v", count, err)
	}
	count, err = w.db.Collection("cards").CountDocuments(ctx, bson.M{
		"boardId": b.ID, "title": "planted", "reminderAt": time.Date(2026, 10, 9, 8, 0, 0, 0, time.UTC),
	})
	if err != nil || count != 2 {
		t.Fatalf("want two imports with Dates preserving the reminder timestamp: %d, %v", count, err)
	}
	var comment bson.M
	_ = w.db.Collection("card_comments").FindOne(ctx, bson.M{"text": "a comment"}).Decode(&comment)
	if comment["userId"] == bob.ID {
		t.Error("negative: a comment is the importer's, not its exported author's")
	}
}

func TestScopedJiraLabels(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Into")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	_, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"labels": Label{ID: "existing", Name: "Review", Color: "blue"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"First", "Second"} {
		input := `{"issues":[{"key":"J-1","fields":{"summary":"` + title + `","labels":["Review","New"]}}],"wekanLabelColors":[{"name":"New","color":"red"}]}`
		raw, err := json.Marshal([]any{map[string]string{"boardId": b.ID, "cardId": b.Card}, json.RawMessage(input), []string{"labels"}})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Post(w.srv.URL+"/_methods/importScoped", "application/json", strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		if result := body(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(result, `"result"`) {
			t.Fatalf("scoped import: %d %s", resp.StatusCode, result)
		}
	}
	var board Board
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&board); err != nil {
		t.Fatal(err)
	}
	var id string
	for _, label := range board.Labels {
		if label.Name == "New" {
			if id != "" || label.Color != "red" {
				t.Fatalf("unexpected imported label: %+v", label)
			}
			id = label.ID
		}
	}
	for _, title := range []string{"[J-1] First", "[J-1] Second"} {
		card := w.s.findDoc(ctx, "cards", bson.M{"boardId": b.ID, "title": title})
		ids := cdList(plain(card["labelIds"]))
		if id == "" || len(ids) != 2 || ids[0] != "existing" || ids[1] != id {
			t.Fatalf("%s labels: %v", title, ids)
		}
	}
}

func TestScopedJiraWorklogs(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Into")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	input := json.RawMessage(`{"wekanTextFormat":"markdown","issues":[{"key":"TIME-1","wekanListName":"Local review","fields":{"summary":"Review","status":{"name":"External review"},"priority":{"id":"3","name":"Medium"},"timespent":7200,"worklog":{"worklogs":[{"timeSpentSeconds":3600,"started":"2028-04-04T23:30:00-03:00","author":{"displayName":"Taylor"},"comment":"Worked on review"}]}}}]}`)
	for _, fields := range [][]string{{"description"}, {"dates"}, {"dates", "people", "comments"}} {
		raw, err := json.Marshal([]any{map[string]string{"boardId": b.ID, "cardId": b.Card}, input, fields})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Post(w.srv.URL+"/_methods/importScoped", "application/json", strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		if result := body(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(result, `"result"`) {
			t.Fatalf("scoped import: %d %s", resp.StatusCode, result)
		}
	}
	cards := w.s.findDocs(ctx, "cards", bson.M{"boardId": b.ID, "title": "[TIME-1] Review"}, nil)
	if len(cards) != 3 {
		t.Fatalf("want three imported Jira cards, got %v", cards)
	}
	for _, card := range cards {
		priority := asM(card["jiraSourcePriority"])
		if card["jiraSourceStatus"] != "External review" || priority["id"] != "3" || priority["name"] != "Medium" {
			t.Fatalf("missing source status or priority: %v", card)
		}
	}
	logs := w.s.findDocs(ctx, "timeEntries", bson.M{"boardId": b.ID}, nil)
	if len(logs) != 4 {
		t.Fatalf("want two manual and two legacy entries, got %v", logs)
	}
	withNotes, manual := 0, 0
	for _, row := range logs {
		if numberOf(row["hours"]) != 1 {
			t.Fatalf("unexpected hours: %v", row)
		}
		if row["source"] == "manual" {
			manual++
			if row["date"] != "2028-04-04" {
				t.Fatalf("unexpected calendar date: %v", row)
			}
			if row["note"] == "Taylor: Worked on review" {
				withNotes++
			} else if row["note"] != nil {
				t.Fatalf("unexpected note: %v", row)
			}
		}
	}
	if manual != 2 || withNotes != 1 {
		t.Fatalf("unexpected worklogs: %v", logs)
	}
}
