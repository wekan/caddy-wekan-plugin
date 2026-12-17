package web

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Only the source owns the schedule. Each due time has one stable copy ID,
// including when another worker races us or the source stamp needs a retry.
func (s *Server) scanCardRecurrences(ctx context.Context, now time.Time) {
	cards := s.db.Collection("cards")
	cursor, err := cards.Find(ctx, bson.M{"recurrenceInterval": bson.M{"$in": bson.A{"daily", "weekly", "monthly"}}, "archived": bson.M{"$ne": true}, "deletedAt": nil})
	if err != nil {
		s.log.Warn("find recurring cards", "error", err)
		return
	}
	defer cursor.Close(ctx)
	for cursor.Next(ctx) {
		var source bson.M
		if err := cursor.Decode(&source); err != nil {
			s.log.Warn("read recurring card", "error", err)
			continue
		}
		base := source["lastRecurrenceAt"]
		if base == nil {
			base = source["createdAt"]
		}
		from, ok := timeOf(base)
		if !ok {
			if text, ok := base.(string); ok {
				from, _ = time.Parse(time.RFC3339Nano, text)
			}
		}
		interval, _ := source["recurrenceInterval"].(string)
		due := checklistResetDeadline(from.UTC(), interval)
		if due.IsZero() || now.Before(due) {
			continue
		}
		id, _ := source["_id"].(string)
		board, _ := source["boardId"].(string)
		if id == "" || board == "" || s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(board), "archived": bson.M{"$ne": true}}).Err() != nil {
			continue
		}
		scope := bson.M{"_id": eq(id), "boardId": eq(board), "archived": bson.M{"$ne": true}, "deletedAt": nil, "recurrenceInterval": interval, "lastRecurrenceAt": source["lastRecurrenceAt"]}
		if cards.FindOne(ctx, scope).Err() != nil {
			continue
		}
		key := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", id, due.UnixMilli())))
		copyID := fmt.Sprintf("rec%x", key[:16])
		number, err := s.nextCardNumber(ctx, board)
		if err != nil {
			s.log.Warn("number recurring card", "error", err)
			continue
		}
		copy := bson.M{"_id": copyID, "recurrenceSourceId": id, "cardNumber": number, "createdAt": now, "modifiedAt": now, "dateLastActivity": now, "listEnteredAt": now, "type": "cardType-card", "archived": false, "members": bson.A{}, "assignees": bson.A{}}
		for _, field := range []string{"title", "description", "boardId", "listId", "swimlaneId", "userId", "sort", "labelIds", "customFields"} {
			if v, ok := source[field]; ok {
				copy[field] = v
			}
		}
		if _, err = cards.InsertOne(ctx, copy); err != nil {
			if !mongo.IsDuplicateKeyError(err) || cards.FindOne(ctx, bson.M{"_id": eq(copyID), "recurrenceSourceId": eq(id)}).Err() != nil {
				s.log.Warn("copy recurring card", "error", err)
				continue
			}
		}
		if _, err = cards.UpdateOne(ctx, scope, bson.M{"$set": bson.M{"lastRecurrenceAt": now}}); err != nil {
			s.log.Warn("stamp recurring card", "error", err)
		}
		s.hub.publish(board, "board-changed")
	}
	if err := cursor.Err(); err != nil {
		s.log.Warn("scan recurring cards", "error", err)
	}
}
