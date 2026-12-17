package web

import (
	"context"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func checklistResetDeadline(base time.Time, interval string) time.Time {
	if base.IsZero() {
		return time.Time{}
	}
	switch interval {
	case "daily":
		return base.Add(24 * time.Hour)
	case "weekly":
		return base.Add(7 * 24 * time.Hour)
	case "monthly":
		// AddDate carries excess days into the following month, as Date.setMonth does.
		return base.AddDate(0, 1, 0)
	default:
		return time.Time{}
	}
}

func (s *Server) scanChecklistResets(ctx context.Context, now time.Time) {
	lists := s.db.Collection("checklists")
	items := s.db.Collection("checklistItems")
	cursor, err := lists.Find(ctx, bson.M{"resetInterval": bson.M{"$in": bson.A{"daily", "weekly", "monthly"}}})
	if err != nil {
		s.log.Warn("find scheduled checklist resets", "error", err)
		return
	}
	defer cursor.Close(ctx)
	changedBoards := map[string]bool{}
	defer func() {
		for boardID := range changedBoards {
			s.hub.publish(boardID, "board-changed")
		}
	}()
	for cursor.Next(ctx) {
		var checklist struct {
			BoardID     string    `bson:"boardId"`
			CardID      string    `bson:"cardId"`
			ID          string    `bson:"_id"`
			Interval    string    `bson:"resetInterval"`
			LastResetAt time.Time `bson:"lastResetAt"`
			CreatedAt   time.Time `bson:"createdAt"`
		}
		if err := cursor.Decode(&checklist); err != nil {
			s.log.Warn("read scheduled checklist", "error", err)
			continue
		}
		base := checklist.LastResetAt
		if base.IsZero() {
			base = checklist.CreatedAt
		}
		deadline := checklistResetDeadline(base.UTC(), checklist.Interval)
		if deadline.IsZero() || now.Before(deadline) {
			continue
		}
		var last any
		if !checklist.LastResetAt.IsZero() {
			last = checklist.LastResetAt
		}
		scope := bson.M{"_id": eq(checklist.ID), "resetInterval": checklist.Interval, "lastResetAt": last}
		if lists.FindOne(ctx, scope).Err() != nil {
			continue
		}
		// Unchecking is idempotent. Stamp only after the items are written so a
		// failed or interrupted pass can retry on the next scan.
		updated, err := items.UpdateMany(ctx, bson.M{"checklistId": eq(checklist.ID), "isFinished": true},
			bson.M{"$set": bson.M{"isFinished": false}})
		if err == nil && updated.ModifiedCount != 0 {
			boardID := checklist.BoardID
			if boardID == "" && checklist.CardID != "" {
				card := s.findDoc(ctx, "cards", bson.M{"_id": eq(checklist.CardID)})
				boardID = docString(card, "boardId")
			}
			if boardID != "" {
				changedBoards[boardID] = true
			}
		}
		if err == nil {
			_, err = lists.UpdateOne(ctx, scope, bson.M{"$set": bson.M{"lastResetAt": now}})
		}
		if err != nil {
			s.log.Warn("reset scheduled checklist", "checklist", checklist.ID, "error", err)
		}
	}
	if err := cursor.Err(); err != nil {
		s.log.Warn("scan scheduled checklists", "error", err)
	}
}

func (s *Server) runChecklistResets(stop <-chan struct{}) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		s.scanChecklistResets(ctx, time.Now().UTC())
		s.scanCardRecurrences(ctx, time.Now().UTC())
		cancel()
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}
