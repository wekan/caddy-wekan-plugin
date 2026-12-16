package web

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/wekan/caddy-ferretdb-plugin/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestChecklistResetDeadline(t *testing.T) {
	from := time.Date(2027, time.January, 31, 12, 0, 0, 123000000, time.UTC)
	for interval, expected := range map[string]time.Time{
		"daily":   time.Date(2027, time.February, 1, 12, 0, 0, 123000000, time.UTC),
		"weekly":  time.Date(2027, time.February, 7, 12, 0, 0, 123000000, time.UTC),
		"monthly": time.Date(2027, time.March, 3, 12, 0, 0, 123000000, time.UTC),
		"none":    {},
		"yearly":  {},
	} {
		if got := checklistResetDeadline(from, interval); !got.Equal(expected) {
			t.Errorf("%s deadline = %s, want %s", interval, got, expected)
		}
	}
}

func TestScanChecklistResets(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	const boardID = "scheduled-board"
	const legacyBoardID = "legacy-scheduled-board"
	const legacyCardID = "legacy-scheduled-card"
	if _, err := w.db.Collection("cards").InsertOne(ctx, bson.M{"_id": legacyCardID, "boardId": legacyBoardID}); err != nil {
		t.Fatal(err)
	}
	legacyEvents := w.s.hub.subscribe(legacyBoardID)
	defer w.s.hub.unsubscribe(legacyBoardID, legacyEvents)
	events := w.s.hub.subscribe(boardID)
	defer w.s.hub.unsubscribe(boardID, events)
	now := time.Date(2027, time.March, 3, 12, 0, 0, 0, time.UTC)
	fixtures := []struct {
		id, interval string
		created      time.Time
		resets       bool
	}{
		{"daily", "daily", now.AddDate(0, 0, -1), true},
		{"weekly", "weekly", now.AddDate(0, 0, -6), false},
		{"weekly-due", "weekly", now.AddDate(0, 0, -7), true},
		{"monthly", "monthly", time.Date(2027, time.January, 31, 12, 0, 0, 0, time.UTC), true},
		{"disabled", "none", now.AddDate(-1, 0, 0), false},
	}
	for _, fixture := range fixtures {
		checklist := bson.M{"_id": fixture.id, "boardId": boardID, "resetInterval": fixture.interval, "createdAt": fixture.created}
		if fixture.id == "monthly" {
			delete(checklist, "boardId")
			checklist["cardId"] = legacyCardID
		}
		if _, err := w.db.Collection("checklists").InsertOne(ctx, checklist); err != nil {
			t.Fatal(err)
		}
		if _, err := w.db.Collection("checklistItems").InsertOne(ctx, bson.M{
			"_id": fixture.id, "checklistId": fixture.id, "isFinished": true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	w.s.scanChecklistResets(ctx, now)
	select {
	case event := <-events:
		if event != "board-changed" {
			t.Fatalf("unexpected live event %q", event)
		}
	default:
		t.Fatal("scheduled checklist reset did not publish a board change")
	}
	select {
	case event := <-events:
		t.Fatalf("duplicate live event %q", event)
	default:
	}
	select {
	case event := <-legacyEvents:
		if event != "board-changed" {
			t.Fatalf("unexpected legacy board event %q", event)
		}
	default:
		t.Fatal("reset did not notify the board of the legacy checklist's parent card")
	}
	for _, fixture := range fixtures {
		var item struct {
			IsFinished bool `bson:"isFinished"`
		}
		if err := w.db.Collection("checklistItems").FindOne(ctx, bson.M{"_id": fixture.id}).Decode(&item); err != nil {
			t.Fatal(err)
		}
		if item.IsFinished == fixture.resets {
			t.Errorf("%s checked = %v, want %v", fixture.id, item.IsFinished, !fixture.resets)
		}
		var checklist struct {
			LastResetAt time.Time `bson:"lastResetAt"`
		}
		if err := w.db.Collection("checklists").FindOne(ctx, bson.M{"_id": fixture.id}).Decode(&checklist); err != nil {
			t.Fatal(err)
		}
		if (fixture.resets && !checklist.LastResetAt.Equal(now)) || (!fixture.resets && !checklist.LastResetAt.IsZero()) {
			t.Errorf("%s unexpected reset timestamp: %s", fixture.id, checklist.LastResetAt)
		}
	}
	// A later completion must survive the next scan before the interval elapses.
	if _, err := w.db.Collection("checklistItems").UpdateOne(ctx, bson.M{"_id": "daily"},
		bson.M{"$set": bson.M{"isFinished": true}}); err != nil {
		t.Fatal(err)
	}
	w.s.scanChecklistResets(ctx, now.Add(time.Hour))
	var completed struct {
		IsFinished bool `bson:"isFinished"`
	}
	if err := w.db.Collection("checklistItems").FindOne(ctx, bson.M{"_id": "daily"}).Decode(&completed); err != nil {
		t.Fatal(err)
	}
	if !completed.IsFinished {
		t.Fatal("a completed item was unchecked before its next scheduled reset")
	}

}

func TestChecklistResetWorkerStartsWithoutWaitingForTick(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &Server{db: st.DB, hub: newHub(), log: slog.New(slog.DiscardHandler)}
	const id = "startup-checklist"
	if _, err := st.DB.Collection("checklists").InsertOne(ctx, bson.M{
		"_id": id, "boardId": "startup-board", "resetInterval": "daily", "createdAt": time.Now().Add(-48 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Collection("checklistItems").InsertOne(ctx, bson.M{
		"_id": id, "checklistId": id, "isFinished": true,
	}); err != nil {
		t.Fatal(err)
	}
	events := s.hub.subscribe("startup-board")
	defer s.hub.unsubscribe("startup-board", events)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		s.runChecklistResets(stop)
	}()
	defer func() { close(stop); <-done }()
	select {
	case event := <-events:
		if event != "board-changed" {
			t.Fatalf("unexpected live event %q", event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startup reset did not run")
	}
}
