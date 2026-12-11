package web

import (
	"context"
	"net/http/httptest"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestAttachmentReplayDeletionLegacyRestore(t *testing.T) {
	row := map[string]any{
		"changeType": "restored", "restoredFromId": "removed-attachment",
		"newContent": map[string]any{"deleted": false},
	}
	if deleted, ok := attachmentReplayDeletion(row, "undo", nil); !ok || !deleted {
		t.Fatalf("legacy restore undo: deleted=%v ok=%v", deleted, ok)
	}
	if deleted, ok := attachmentReplayDeletion(row, "redo", row["newContent"].(map[string]any)); !ok || deleted {
		t.Fatalf("legacy restore redo: deleted=%v ok=%v", deleted, ok)
	}
	delete(row, "restoredFromId")
	if _, ok := attachmentReplayDeletion(row, "undo", nil); ok {
		t.Fatal("a row without a restore source must not infer the old state")
	}
}

func TestSignedLegacyAttachmentRestoreReplay(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	user := w.seedUser(t, "ann", "pw")
	board := newRESTBoard(t, w, login(t, w, "ann"), "Legacy attachment history")
	const id = "legacy-file"
	if _, err := w.db.Collection("attachments").InsertOne(ctx, bson.M{
		"_id": id, "name": "legacy.txt", "userId": user.ID,
		"meta": bson.M{"boardId": board.ID, "cardId": board.Card, "listId": board.List},
	}); err != nil {
		t.Fatal(err)
	}
	if w.s.recordHistory(ctx, historyChange{
		BoardID: board.ID, CardID: board.Card, ListID: board.List,
		EntityType: "attachment", EntityID: id, Group: "lifecycle", ChangeType: "restored",
		NewContent:     map[string]any{"deleted": false, "name": "legacy.txt"},
		RestoredFromID: "older-removal", RestoredByUserID: user.ID, UserID: user.ID,
	}) == "" {
		t.Fatal("could not write signed legacy row")
	}
	for _, step := range []struct {
		direction string
		result    string
		deleted   bool
	}{{"undo", "undone", true}, {"redo", "redone", false}} {
		out, err := w.s.reverseLast(httptest.NewRequest("POST", "/", nil), user, board.ID, step.direction, nil)
		if err != nil || out[step.result] != true {
			t.Fatalf("%s: %v, %v", step.direction, out, err)
		}
		var attachment Attachment
		err = w.db.Collection("attachments").FindOne(ctx, bson.M{"_id": id}).Decode(&attachment)
		if err != nil || (attachment.DeletedAt != nil) != step.deleted {
			t.Fatalf("%s: attachment deletion state %v, %v", step.direction, attachment.DeletedAt, err)
		}
	}
}
