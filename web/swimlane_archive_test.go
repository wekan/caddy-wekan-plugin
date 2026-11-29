package web

import (
	"context"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestSwimlaneArchiveResumesPendingBatch(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	ctx := context.Background()
	b, err := w.s.CreateBoard(ctx, u, "Resume lane")
	if err != nil {
		t.Fatal(err)
	}
	var lane Swimlane
	lanes := w.db.Collection("swimlanes")
	if err := lanes.FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&lane); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Millisecond)
	const batch = "interrupted-batch"
	if _, err := lanes.UpdateOne(ctx, bson.M{"_id": lane.ID}, bson.M{"$set": bson.M{
		"type": "template-swimlane", "swimlaneArchivePending": "archive", "swimlaneArchiveTime": at, "swimlaneArchiveBatch": batch,
	}}); err != nil {
		t.Fatal(err)
	}
	cards := w.db.Collection("cards")
	if _, err := cards.InsertMany(ctx, []bson.M{
		{"_id": "already-in-batch", "boardId": b.ID, "swimlaneId": lane.ID, "archived": true, "archivedAt": at, "swimlaneArchiveBatch": batch},
		{"_id": "independently-archived", "boardId": b.ID, "swimlaneId": lane.ID, "archived": true, "archivedAt": at},
		{"_id": "still-live", "boardId": b.ID, "swimlaneId": lane.ID, "archived": false},
	}); err != nil {
		t.Fatal(err)
	}
	lists := w.db.Collection("lists")
	if _, err := lists.InsertOne(ctx, bson.M{"_id": "template-list", "boardId": b.ID, "swimlaneId": lane.ID, "archived": false}); err != nil {
		t.Fatal(err)
	}
	check := func(collection, id string, archived bool) {
		t.Helper()
		var doc struct{ Archived bool }
		if err := w.db.Collection(collection).FindOne(ctx, bson.M{"_id": id}).Decode(&doc); err != nil || doc.Archived != archived {
			t.Fatalf("%s/%s archived=%v, want %v: %v", collection, id, doc.Archived, archived, err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := w.s.changeSwimlaneArchive(ctx, u.ID, b.ID, lane.ID, true); err != nil {
			t.Fatal(err)
		}
	}
	check("cards", "still-live", true)
	check("lists", "template-list", true)
	n, err := w.db.Collection("activities").CountDocuments(ctx, bson.M{"swimlaneId": lane.ID, "activityType": "archivedSwimlane"})
	if err != nil || n != 1 {
		t.Fatalf("archive activities = %d: %v", n, err)
	}
	if err := w.s.changeSwimlaneArchive(ctx, u.ID, b.ID, lane.ID, false); err != nil {
		t.Fatal(err)
	}
	check("cards", "already-in-batch", false)
	check("cards", "independently-archived", true)
	check("cards", "still-live", false)
	check("lists", "template-list", false)
}
