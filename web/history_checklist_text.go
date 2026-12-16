package web

import (
	"context"
	"errors"
	"maps"
	"math"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const checklistTextHistoryField = "checklistItemsAsText"

type checklistTextHistoryEntry struct {
	id, title string
	lifecycle bool
	value     map[string]any
}

// checklistTextHistoryEntries accepts the two snapshot shapes produced by
// WeKan. Kept entries contain order and completion only. Lifecycle entries
// carry a whole item and must match the history row's checklist and card.
func checklistTextHistoryEntries(content any, boardID, cardID, checklistID string) ([]checklistTextHistoryEntry, bool) {
	snapshot, ok := content.(map[string]any)
	if !ok || snapshot["field"] != checklistTextHistoryField {
		return nil, false
	}
	value, ok := historyValue(snapshot)
	if !ok {
		return nil, false
	}
	items, ok := value.([]any)
	if !ok || len(items) == 0 {
		return nil, false
	}
	seen := make(map[string]bool, len(items))
	out := make([]checklistTextHistoryEntry, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		id := docString(entry, "id")
		title := docString(entry, "title")
		lifecycle, _ := entry["lifecycle"].(bool)
		raw, exists := entry["value"]
		if !validID(id) || seen[id] || !exists {
			return nil, false
		}
		if raw == nil && lifecycle {
			out = append(out, checklistTextHistoryEntry{id: id, title: title, lifecycle: true})
			seen[id] = true
			continue
		}
		value, ok := raw.(map[string]any)
		if !ok {
			return nil, false
		}
		order := historyNumber(value["sort"])
		if math.IsNaN(order) || math.IsInf(order, 0) {
			return nil, false
		}
		if finished, present := value["isFinished"]; present {
			if _, ok := finished.(bool); !ok {
				return nil, false
			}
		} else if !lifecycle {
			return nil, false
		}
		if lifecycle {
			if value["_id"] != id || value["cardId"] != cardID || value["checklistId"] != checklistID ||
				(value["boardId"] != nil && value["boardId"] != boardID) {
				return nil, false
			}
			if _, ok := value["title"].(string); !ok {
				return nil, false
			}
		} else if len(value) != 2 {
			return nil, false
		}
		out = append(out, checklistTextHistoryEntry{id: id, title: title, lifecycle: lifecycle, value: value})
		seen[id] = true
	}
	return out, true
}

func checklistTextHistoryRow(row map[string]any) bool {
	return row["entityType"] == "checklist" && row["group"] == "checklists" &&
		historyViewContent(row)["field"] == checklistTextHistoryField
}

func (s *Server) checklistTextLive(ctx context.Context, row map[string]any, entries []checklistTextHistoryEntry) (map[string]bson.M, error) {
	out := make(map[string]bson.M, len(entries))
	coll := s.db.Collection("checklistItems")
	board, card, checklist := docString(row, "boardId"), docString(row, "cardId"), docString(row, "entityId")
	for _, entry := range entries {
		var item bson.M
		err := coll.FindOne(ctx, bson.M{"_id": eq(entry.id)}).Decode(&item)
		if errors.Is(err, mongo.ErrNoDocuments) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if item["checklistId"] != checklist || item["cardId"] != card || (item["boardId"] != nil && item["boardId"] != board) {
			return nil, checklistTextConflict()
		}
		out[entry.id] = item
	}
	return out, nil
}

func checklistTextValue(item bson.M, lifecycle bool) map[string]any {
	if item == nil {
		return nil
	}
	doc := plain(item).(map[string]any)
	if !lifecycle {
		return map[string]any{"sort": doc["sort"], "isFinished": doc["isFinished"] == true}
	}
	delete(doc, "modifiedAt")
	return doc
}

func (s *Server) currentChecklistTextHistory(ctx context.Context, row map[string]any) any {
	entries, ok := checklistTextHistoryEntries(historyViewContent(row), docString(row, "boardId"), docString(row, "cardId"), docString(row, "entityId"))
	if !ok {
		return nil
	}
	live, err := s.checklistTextLive(ctx, row, entries)
	if err != nil {
		return nil
	}
	out := make([]any, 0, len(entries))
	for _, entry := range entries {
		var value any
		if item := checklistTextValue(live[entry.id], entry.lifecycle); item != nil {
			value = item
		}
		out = append(out, map[string]any{"id": entry.id, "title": entry.title, "lifecycle": entry.lifecycle, "value": value})
	}
	return historyContent(checklistTextHistoryField, out, true)
}

func checklistTextConflict() error {
	return &methodError{"history-conflict", "Checklist items changed after this history entry."}
}

func checklistTextMatches(a, b map[string]any, lifecycle bool) bool {
	if lifecycle && a != nil && b != nil {
		a, b = maps.Clone(a), maps.Clone(b)
		for _, k := range []string{"createdAt", "userId"} {
			delete(a, k)
			delete(b, k)
		}
	}
	return !historyChanged(a, a != nil, b, b != nil)
}

// Replay guards each write against the observed document. FerretDB v1 does
// not support multi-document transactions, so reverse earlier writes if a
// later item conflicts, without overwriting subsequent edits.
func (s *Server) replayChecklistTextHistory(ctx context.Context, u *User, row map[string]any, direction string) (bool, error) {
	boardID, cardID, checklistID := docString(row, "boardId"), docString(row, "cardId"), docString(row, "entityId")
	board, err := s.historyBoardWrite(ctx, u, boardID)
	if err != nil {
		return false, err
	}
	var card Card
	if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID), "boardId": eq(boardID), "archived": bson.M{"$ne": true}, "deletedAt": nil}).Decode(&card) != nil ||
		s.db.Collection("checklists").FindOne(ctx, bson.M{"_id": eq(checklistID), "cardId": eq(cardID), "$or": bson.A{bson.M{"boardId": bson.M{"$eq": nil}}, bson.M{"boardId": eq(boardID)}}}).Err() != nil {
		return false, nil
	}
	if !board.WritableIn(ctx, s, u, "write", &card) {
		return false, &methodError{"not-authorized", "You cannot edit this checklist."}
	}
	target, expected := row["newContent"], row["previousContent"]
	if direction == "undo" {
		target, expected = expected, target
	} else if direction == "restore" && target == nil {
		target = expected
	}
	entries, ok := checklistTextHistoryEntries(target, boardID, cardID, checklistID)
	if !ok {
		return false, nil
	}
	live, err := s.checklistTextLive(ctx, row, entries)
	if err != nil {
		return false, err
	}
	if direction != "restore" {
		before, ok := checklistTextHistoryEntries(expected, boardID, cardID, checklistID)
		if !ok || len(before) != len(entries) {
			return false, nil
		}
		for i, entry := range before {
			if entry.id != entries[i].id || entry.lifecycle != entries[i].lifecycle {
				return false, nil
			}
			if !checklistTextMatches(checklistTextValue(live[entry.id], entry.lifecycle), entry.value, entry.lifecycle) {
				return false, checklistTextConflict()
			}
		}
	}
	writes := make([]checklistTextWrite, 0, len(entries))
	for _, entry := range entries {
		before := live[entry.id]
		if checklistTextMatches(checklistTextValue(before, entry.lifecycle), entry.value, entry.lifecycle) {
			continue
		}
		var after bson.M
		if entry.lifecycle {
			if before != nil && entry.value != nil {
				return false, checklistTextConflict()
			}
			if entry.value != nil {
				after = maps.Clone(bson.M(entry.value))
			}
		} else {
			if before == nil {
				return false, checklistTextConflict()
			}
			after = maps.Clone(before)
			after["sort"], after["isFinished"] = entry.value["sort"], entry.value["isFinished"]
		}
		if after != nil {
			after["modifiedAt"] = time.Now().UTC().Truncate(time.Millisecond)
		}
		writes = append(writes, checklistTextWrite{before, after})
	}
	if err := s.applyChecklistTextWrites(ctx, writes, nil); err != nil {
		return false, err
	}
	s.hub.publish(boardID, "board-changed")
	return true, nil
}

type checklistTextWrite struct{ before, after bson.M }

func (s *Server) applyChecklistTextWrites(ctx context.Context, writes []checklistTextWrite, finish func() error) error {
	coll := s.db.Collection("checklistItems")
	rollback := func(applied int, err error) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for i := applied - 1; i >= 0; i-- {
			if reverseErr := writeChecklistTextItem(ctx, coll, writes[i].after, writes[i].before); reverseErr != nil {
				err = errors.Join(err, reverseErr)
			}
		}
		return err
	}
	for i, change := range writes {
		if err := writeChecklistTextItem(ctx, coll, change.before, change.after); err != nil {
			return rollback(i, err)
		}
	}
	if finish != nil {
		if err := finish(); err != nil {
			return rollback(len(writes), err)
		}
	}
	return nil
}

func writeChecklistTextItem(ctx context.Context, coll *mongo.Collection, before, after bson.M) error {
	if before == nil {
		_, err := coll.InsertOne(ctx, after)
		if mongo.IsDuplicateKeyError(err) {
			return checklistTextConflict()
		}
		return err
	}
	id, ok := before["_id"].(string)
	if !ok || id == "" {
		return checklistTextConflict()
	}
	filter := bson.M{"_id": eq(id), "modifiedAt": bson.M{"$exists": false}}
	for field, value := range before {
		if field == "_id" {
			continue
		}
		if field == "" || unsafeMapKey(field) || strings.ContainsRune(field, 0) {
			return checklistTextConflict()
		}
		comparison := historyLiteral(value)
		if _, ok := comparison["$eq"]; !ok {
			return checklistTextConflict()
		}
		comparison["$exists"] = true
		filter[field] = comparison
	}
	if after == nil {
		deleted, err := coll.DeleteOne(ctx, filter)
		if err != nil {
			return err
		}
		if deleted.DeletedCount == 1 {
			return nil
		}
	} else {
		changed, err := coll.ReplaceOne(ctx, filter, after)
		if err != nil {
			return err
		}
		if changed.MatchedCount == 1 {
			return nil
		}
	}
	return checklistTextConflict()
}
