package web

import (
	"context"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestHistoryLiteral(t *testing.T) {
	for _, v := range []any{nil, false, 1.5, time.Unix(42, 0), "$title", bson.M{"$ne": nil}} {
		if got := historyLiteral(v); !reflect.DeepEqual(got, bson.M{"$eq": v}) {
			t.Errorf("snapshot comparison for %v became %v", v, got)
		}
	}
}

func TestChecklistTextRejectsUnsafeSnapshotKeysBeforeWrite(t *testing.T) {
	for _, field := range []string{"", "$or", "title.value"} {
		if err := writeChecklistTextItem(context.Background(), nil, bson.M{"_id": "item", field: "value"}, nil); err == nil {
			t.Errorf("accepted field %q", field)
		}
	}
}

func TestChecklistTextRequiresItemIdentityBeforeWrite(t *testing.T) {
	for _, before := range []bson.M{
		{"title": "untitled"},
		{"_id": ""},
		{"_id": 123},
	} {
		for _, after := range []bson.M{nil, {"_id": "item"}} {
			if err := writeChecklistTextItem(context.Background(), nil, before, after); err == nil {
				t.Fatalf("accepted a snapshot without an item ID: %v", before)
			}
		}
	}
}

func TestChecklistTextReplayKeepsOtherItemsAndConcurrentEdits(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	items := w.db.Collection("checklistItems")
	current := bson.M{"_id": "item", "title": "Current title", "sort": 1.0, "isFinished": false}
	neighbor := bson.M{"_id": "other", "title": "Current title", "sort": 1.0, "isFinished": false}
	if _, err := items.InsertMany(ctx, []bson.M{current, neighbor}); err != nil {
		t.Fatal(err)
	}
	stale := bson.M{"_id": "item", "title": "Previous title", "sort": 1.0, "isFinished": false}
	if err := writeChecklistTextItem(ctx, items, stale, nil); err == nil {
		t.Fatal("stale replay deleted an item edited after the snapshot")
	}
	if err := writeChecklistTextItem(ctx, items, current, nil); err != nil {
		t.Fatalf("replay of the unchanged item failed: %v", err)
	}
	if n, err := items.CountDocuments(ctx, bson.M{"_id": eq("item")}); err != nil || n != 0 {
		t.Fatalf("target item remains after replay: count %d, error %v", n, err)
	}
	if n, err := items.CountDocuments(ctx, bson.M{"_id": eq("other")}); err != nil || n != 1 {
		t.Fatalf("replay changed the matching neighbor: count %d, error %v", n, err)
	}
}

func TestArchiveRejectsInvalidBatchBeforeFirstWrite(t *testing.T) {
	var s Server
	if err := s.archiveTemplateListCards(context.Background(), "user", "board", "list", true, time.Now(), []string{"card", "bad.id"}, "replay"); err == nil {
		t.Fatal("accepted invalid batch")
	}
}

func TestHistoryWIPOperands(t *testing.T) {
	for key, value := range map[string]any{"enabled": true, "soft": false, "value": 3.0} {
		if got, ok := historyWIPOperand(key, value); !ok || got != value {
			t.Fatalf("rejected %s = %v", key, value)
		}
		for _, invalid := range []any{bson.M{"$ne": nil}, "3", nil} {
			if _, ok := historyWIPOperand(key, invalid); ok {
				t.Fatalf("accepted %s = %v", key, invalid)
			}
		}
	}
}

func TestChecklistReplayFilterUsesFixedFields(t *testing.T) {
	doc := bson.M{"_id": "item", "title": "$title", "sort": 2.0, "modifiedAt": time.Now(), "$or": bson.A{}}
	filter := checklistReplayFilter(doc)
	want := bson.M{"_id": eq("item"), "title": eq("$title"), "sort": historyLiteral(2.0),
		"boardId": eq(""), "cardId": eq(""), "createdAt": historyLiteral(nil), "dueAt": historyLiteral(nil)}
	if !reflect.DeepEqual(filter, want) {
		t.Fatalf("unexpected checklist filter: %#v", filter)
	}
}
