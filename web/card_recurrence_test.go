package web

import (
	"context"
	"go.mongodb.org/mongo-driver/v2/bson"
	"testing"
	"time"
)

func TestCardRecurrenceSchedule(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	now := time.Date(2027, 3, 3, 12, 0, 0, 0, time.UTC)
	if _, err := w.db.Collection("boards").InsertOne(ctx, bson.M{"_id": "repeatboard"}); err != nil {
		t.Fatal(err)
	}
	cards := w.db.Collection("cards")
	for _, id := range []string{"daily", "weekly", "monthly", "archived", "deleted", "recent", "off"} {
		c := bson.M{"_id": id, "boardId": "repeatboard", "title": id, "listId": "list", "userId": "owner", "createdAt": now.AddDate(0, 0, -1), "dueAt": now, "recurrenceInterval": "daily", "labelIds": bson.A{"label"}, "customFields": bson.A{bson.M{"_id": "field", "value": 42}}}
		switch id {
		case "weekly":
			c["recurrenceInterval"] = "weekly"
			c["createdAt"] = now.AddDate(0, 0, -7)
		case "monthly":
			c["recurrenceInterval"] = "monthly"
			c["createdAt"] = time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC)
		case "archived":
			c["archived"] = true
		case "deleted":
			c["deletedAt"] = now
		case "recent":
			c["lastRecurrenceAt"] = now
		case "off":
			c["recurrenceInterval"] = "none"
		}
		if _, err := cards.InsertOne(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		at    time.Time
		count int64
	}{{now.Add(-time.Millisecond), 0}, {now, 3}, {now, 3}, {now.Add(24 * time.Hour), 5}} {
		w.s.scanCardRecurrences(ctx, step.at)
		n, err := cards.CountDocuments(ctx, bson.M{"boardId": "repeatboard", "recurrenceSourceId": bson.M{"$exists": true}})
		if err != nil || n != step.count {
			t.Fatalf("at %v copies %d expected %d: %v", step.at, n, step.count, err)
		}
	}
	// Simulate an interrupted write after the copy was inserted but before
	// the source timestamp was saved. Retrying must repair only the stamp.
	if _, err := cards.UpdateOne(ctx, bson.M{"_id": "weekly"}, bson.M{"$unset": bson.M{"lastRecurrenceAt": ""}}); err != nil {
		t.Fatal(err)
	}
	w.s.scanCardRecurrences(ctx, now.Add(24*time.Hour))
	if n, err := cards.CountDocuments(ctx, bson.M{"recurrenceSourceId": "weekly"}); err != nil || n != 1 {
		t.Fatalf("weekly retry: %d %v", n, err)
	}
	if err := cards.FindOne(ctx, bson.M{"_id": "weekly", "lastRecurrenceAt": now.Add(24 * time.Hour)}).Err(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"daily", "weekly", "monthly"} {
		var c bson.M
		if err := cards.FindOne(ctx, bson.M{"recurrenceSourceId": id}).Decode(&c); err != nil {
			t.Fatal(err)
		}
		if c["title"] != id || c["dueAt"] != nil || c["recurrenceInterval"] != nil || c["labelIds"] == nil || c["customFields"] == nil || c["cardNumber"] == nil {
			t.Fatal(c)
		}
	}
}
