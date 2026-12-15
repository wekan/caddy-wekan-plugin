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

func TestArchiveRejectsInvalidBatchBeforeFirstWrite(t *testing.T) {
	var s Server
	if err := s.archiveTemplateListCards(context.Background(), "user", "board", "list", true, time.Now(), []string{"card", "bad.id"}, "replay"); err == nil {
		t.Fatal("accepted invalid batch")
	}
}
