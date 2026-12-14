package web

import (
	"context"
	"reflect"
	"slices"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Server) replayBoardLabelHistory(ctx context.Context, u *User, row map[string]any, direction string) (bool, error) {
	boardID, labelID := docString(row, "boardId"), docString(row, "entityId")
	board, err := s.historyBoardWrite(ctx, u, boardID)
	if err != nil {
		return false, err
	}
	if !u.IsAdmin && !board.AdminOf(u.ID) {
		return false, &methodError{"not-authorized", "Only a board admin can restore or remove labels."}
	}
	snapshot, _ := row["previousContent"].(map[string]any)
	label, _ := snapshot["label"].(map[string]any)
	cardIDs, validCards := snapshot["cardIds"].([]any)
	index := historyNumber(snapshot["index"])
	if docString(row, "changeType") != "removed" || docString(label, "_id") != labelID ||
		labelID == "" || !validCards || !validHistoryLabelIndex(index) || snapshot["index"] == nil {
		return false, nil
	}
	for _, cardID := range cardIDs {
		if id, ok := cardID.(string); !ok || !validID(id) {
			return false, nil
		}
	}

	boards := s.db.Collection("boards")
	var doc bson.M
	if err := boards.FindOne(ctx, bson.M{"_id": eq(boardID)}).Decode(&doc); err != nil {
		return false, err
	}
	labels, _ := doc["labels"].(bson.A)
	existing := slices.IndexFunc(labels, func(raw any) bool {
		candidate, _ := plain(raw).(map[string]any)
		return docString(candidate, "_id") == labelID
	})
	if existing >= 0 && !reflect.DeepEqual(plain(labels[existing]), label) {
		return false, nil
	}

	selectedCards := bson.M{"boardId": eq(boardID)}
	var update bson.M
	if direction == "redo" {
		if existing >= 0 {
			update = bson.M{"$pull": bson.M{"labels": bson.M{"_id": eq(labelID)}}}
		}
		selectedCards["labelIds"] = eq(labelID)
	} else {
		if existing < 0 {
			position := int(min(index, float64(len(labels))))
			update = bson.M{"$push": bson.M{"labels": bson.M{"$each": bson.A{label}, "$position": position}}}
		}
		selectedCards["_id"] = bson.M{"$in": cardIDs}
	}
	if update != nil {
		result, err := boards.UpdateOne(ctx, restRevisionScope(doc, bson.M{"labels": nil}), update)
		if err != nil || result.MatchedCount != 1 {
			return false, err
		}
	}
	cards := s.db.Collection("cards")
	operator := "$addToSet"
	if direction == "redo" {
		operator = "$pull"
	}
	_, err = cards.UpdateMany(ctx, selectedCards, bson.M{operator: bson.M{"labelIds": labelID}})
	if err == nil {
		s.hub.publishFrom(boardID, "board-changed", "")
	}
	return err == nil, err
}

func validHistoryLabelIndex(index float64) bool {
	return index >= 0 && index <= 9007199254740991 && index == float64(int64(index))
}

func boardLabelHistoryWebSource(row map[string]any) string {
	if docString(row, "entityType") == "board" && docString(row, "group") == "labels" {
		return "web"
	}
	return ""
}

func (s *Server) currentBoardLabelHistory(ctx context.Context, row map[string]any) any {
	boardID, labelID := docString(row, "boardId"), docString(row, "entityId")
	board := s.findDoc(ctx, "boards", bson.M{"_id": eq(boardID)})
	labels, _ := plain(board["labels"]).([]any)
	for index, raw := range labels {
		label, _ := raw.(map[string]any)
		if docString(label, "_id") != labelID {
			continue
		}
		cursor, err := s.db.Collection("cards").Find(ctx, bson.M{"boardId": eq(boardID), "labelIds": eq(labelID)},
			options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetProjection(bson.M{"_id": 1}))
		if err != nil {
			return nil
		}
		var assignments []struct {
			ID string `bson:"_id"`
		}
		if cursor.All(ctx, &assignments) != nil {
			return nil
		}
		ids := make([]string, 0, len(assignments))
		for _, assignment := range assignments {
			ids = append(ids, assignment.ID)
		}
		return bson.M{"label": label, "index": index, "cardIds": ids}
	}
	return nil
}
