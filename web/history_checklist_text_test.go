package web

import (
	"context"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestChecklistTextHistoryEntries(t *testing.T) {
	kept := map[string]any{"id": "itemOne", "value": map[string]any{"sort": 0.5, "isFinished": true}}
	removed := map[string]any{"id": "itemTwo", "lifecycle": true, "value": nil}
	document := map[string]any{"_id": "itemThree", "boardId": "boardOne", "cardId": "cardOne", "checklistId": "listOne", "title": "Original", "sort": 2.0}
	inserted := map[string]any{"id": "itemThree", "lifecycle": true, "value": document}
	validate := func(entries ...any) ([]checklistTextHistoryEntry, bool) {
		return checklistTextHistoryEntries(map[string]any{"field": checklistTextHistoryField, "value": entries}, "boardOne", "cardOne", "listOne")
	}
	if got, ok := validate(kept, removed, inserted); !ok || len(got) != 3 || got[1].value != nil || got[2].value["title"] != "Original" {
		t.Fatalf("valid snapshot rejected: %+v", got)
	}
	if _, ok := validate(kept, kept); ok {
		t.Fatal("duplicate item accepted")
	}
	document["checklistId"] = "otherList"
	if _, ok := validate(kept, inserted); ok {
		t.Fatal("item from another checklist accepted")
	}
	document["checklistId"] = "listOne"
	document["boardId"] = "otherBoard"
	if _, ok := validate(inserted); ok {
		t.Fatal("item from another board accepted")
	}
}

func TestChecklistTextHistoryReplay(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	user := w.seedUser(t, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Checklist History")
	const checklist = "checklistA"
	const kept = "itemKept"
	const removed = "itemRemoved"
	const added = "itemAdded"
	if _, err := w.db.Collection("checklists").InsertOne(ctx, bson.M{"_id": checklist, "cardId": b.Card, "boardId": b.ID}); err != nil {
		t.Fatal(err)
	}
	itemDoc := func(id, title string, order float64) map[string]any {
		return map[string]any{"_id": id, "cardId": b.Card, "checklistId": checklist, "title": title, "sort": order, "isFinished": false}
	}
	keptDoc := itemDoc(kept, "Kept", 1)
	removedDoc := itemDoc(removed, "Removed", 3)
	addedDoc := itemDoc(added, "Added", 2)
	items := w.db.Collection("checklistItems")
	for _, doc := range []map[string]any{keptDoc, removedDoc} {
		if _, err := items.InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func(sort float64, checked bool, old, new any) map[string]any {
		return map[string]any{"field": checklistTextHistoryField, "value": []any{
			map[string]any{"id": kept, "title": "Kept", "lifecycle": false, "value": map[string]any{"sort": sort, "isFinished": checked}},
			map[string]any{"id": removed, "title": "Removed", "lifecycle": true, "value": old},
			map[string]any{"id": added, "title": "Added", "lifecycle": true, "value": new},
		}}
	}
	row := map[string]any{"entityType": "checklist", "group": "checklists", "boardId": b.ID, "cardId": b.Card, "entityId": checklist,
		"previousContent": snapshot(1, false, removedDoc, nil), "newContent": snapshot(0, true, nil, addedDoc)}
	replay := func(direction string, want bool) {
		t.Helper()
		ok, err := w.s.replayHistoryRow(ctx, user, row, direction)
		if ok != want || (err == nil) != want {
			t.Fatalf("%s replay: applied=%v, error=%v", direction, ok, err)
		}
	}
	assertState := func(expected any) {
		t.Helper()
		got := w.s.currentHistoryContent(ctx, row)
		if historyChanged(got, true, expected, true) {
			t.Fatalf("snapshot = %#v; want %#v", got, expected)
		}
	}
	replay("redo", true)
	assertState(row["newContent"])
	replay("undo", true)
	assertState(row["previousContent"])
	if _, err := items.UpdateOne(ctx, bson.M{"_id": kept}, bson.M{"$set": bson.M{"sort": 9}}); err != nil {
		t.Fatal(err)
	}
	replay("redo", false)
	if count, _ := items.CountDocuments(ctx, bson.M{"_id": removed}); count != 1 {
		t.Fatal("conflicting replay removed another item")
	}
	replay("restore", true)
	assertState(row["newContent"])
}
