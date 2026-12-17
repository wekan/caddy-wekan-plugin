package web

// Change history, step 3: a list's soft delete, recorded, and undo and redo
// of one's own last change on a board (WeKan's server/models/lists.js
// softRemoveList and lists.softRemove, server/models/changeHistory.js
// changeHistory.undoLast and changeHistory.redoLast, models/lib/
// listLifecycleRestore.js, models/lib/undoRedoSelection.js).
//
// A deleted list and the cards deleted with it share a batch id: undo
// clears the marks of that batch only, so a card deleted on its own before
// stays deleted; redo marks the list and its live cards again. Each undo
// and redo is recorded too, as a checkpoint ("restored") row - in the
// timeline, out of the undo stack. A row is claimed before it is applied,
// so two tabs pressing undo at once apply it once. A row whose integrity
// fails in its chain is refused and recorded (HistoryIntegrity).
//
// The other kinds of change - titles, positions, cards' fields - are
// recorded and undone in later steps; until then undo answers not-applicable
// for such a row and leaves it on the stack.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// softDeleteSet is WeKan's: when, who, and the batch.
func softDeleteSet(userID, batchID string, at time.Time) bson.M {
	set := bson.M{"deletedAt": at}
	if userID != "" {
		set["deletedBy"] = userID
	}
	if batchID != "" {
		set["deleteBatchId"] = batchID
	}
	return set
}

var softRestore = bson.M{"$unset": bson.M{"deletedAt": "", "deletedBy": "", "deleteBatchId": ""}}

// softRemoveList is WeKan's: the list and its live cards marked deleted as
// one batch, and the lifecycle row recorded.
func (s *Server) softRemoveList(ctx context.Context, u *User, list bson.M) (string, bool, error) {
	at := time.Now().UTC().Truncate(time.Millisecond)
	batch := randomID()
	listID, boardID := docString(list, "_id"), docString(list, "boardId")
	scope := bson.M{"_id": eq(listID), "boardId": eq(boardID), "deletedAt": nil}
	res, err := s.db.Collection("lists").UpdateOne(ctx, scope, bson.M{"$set": softDeleteSet(u.ID, batch, at)})
	if err != nil {
		return "", false, err
	}
	if res.ModifiedCount == 0 {
		return "", false, nil
	}
	if _, err := s.db.Collection("cards").UpdateMany(ctx,
		bson.M{"listId": eq(listID), "boardId": eq(boardID), "deletedAt": nil},
		bson.M{"$set": softDeleteSet(u.ID, batch, at)}); err != nil {
		return batch, true, err
	}
	s.activity(ctx, u.ID, "removeList", bson.M{"boardId": boardID, "listId": listID, "title": list["title"]}) // document, not a filter
	s.recordHistory(ctx, historyChange{BoardID: boardID, SwimlaneID: list["swimlaneId"], ListID: listID, EntityType: "list", EntityID: listID,
		Group: "lifecycle", ChangeType: "removed", PreviousContent: map[string]any{"deleted": false, "deleteBatchId": batch},
		NewContent: map[string]any{"deleted": true, "deletedAt": at, "deleteBatchId": batch}, UserID: u.ID, BatchID: batch})
	s.hub.publish(boardID, "board-changed")
	return batch, true, nil
}

// historyBoardWrite is requireBoardWrite: a board whose role table lets the
// caller write.
func (s *Server) historyBoardWrite(ctx context.Context, u *User, boardID string) (*Board, error) {
	var b Board
	if !validID(boardID) || s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(boardID)}).Decode(&b) != nil || !(u.IsAdmin || b.Can(u.ID, "write")) {
		return nil, &methodError{"not-authorized", "You cannot change this board."}
	}
	return &b, nil
}

func (s *Server) methodListSoftRemove(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	listID, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	var list bson.M
	if !validID(listID) || s.db.Collection("lists").FindOne(ctx, bson.M{"_id": eq(listID)}).Decode(&list) != nil {
		return nil, &methodError{"not-found", "List not found"}
	}
	if _, err := s.historyBoardWrite(ctx, u, docString(list, "boardId")); err != nil {
		return nil, &methodError{"not-authorized", "You cannot modify this board."}
	}
	if list["deletedAt"] != nil {
		return map[string]any{"deleted": true, "batchId": list["deleteBatchId"]}, nil
	}
	batch, removed, err := s.softRemoveList(ctx, u, list)
	if err != nil {
		return nil, err
	}
	if !removed {
		if err := s.db.Collection("lists").FindOne(ctx, bson.M{"_id": eq(listID), "boardId": eq(docString(list, "boardId"))}).Decode(&list); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": list["deletedAt"] != nil, "batchId": list["deleteBatchId"]}, nil
	}
	return map[string]any{"deleted": true, "batchId": batch}, nil
}

// requireHistoryIntegrity is WeKan's: the row's own hash, its predecessor
// on the board, and it the only one after that predecessor (or the only
// root). A row from before the hashes existed passes.
func (s *Server) requireHistoryIntegrity(r *http.Request, u *User, row map[string]any) error {
	if docString(row, "integrityHash") == "" {
		return nil
	}
	ctx := r.Context()
	coll := s.db.Collection("changeHistory")
	boardID := docString(row, "boardId")
	valid := rowHashIsValid(row)
	if prev := docString(row, "previousHash"); valid && prev != "" {
		valid = coll.FindOne(ctx, bson.M{"boardId": eq(boardID), "integrityHash": eq(prev)}).Err() == nil
		if valid {
			n, _ := coll.CountDocuments(ctx, bson.M{"boardId": eq(boardID), "previousHash": eq(prev)})
			valid = n == 1
		}
	} else if valid {
		n, _ := coll.CountDocuments(ctx, bson.M{"boardId": eq(boardID), "previousHash": nil, "integrityHash": bson.M{"$nin": bson.A{nil, ""}}})
		valid = n == 1
	}
	if valid {
		return nil
	}
	observed := "row-changed"
	if rowHashIsValid(row) {
		observed = "row-valid"
	}
	// Detected, never the caller's attempt: their account is not disabled.
	s.recordSecurity(r, securityEvent{Key: "integrity.history", Action: "detected", Source: "changeHistory", UserID: u.ID,
		Detail: "history row=" + docString(row, "_id") + " board=" + boardID + " observed=" + observed + "; restore/undo/redo refused"})
	return &methodError{"history-integrity-failed", "Change history verification failed; the operation was refused."}
}

// votingHistoryKey selects the question when both snapshots have it and the
// estimate did not change. Legacy snapshots can contain both properties.
func votingHistoryKey(row map[string]any, field string) string {
	if field != "poker" {
		return "question"
	}
	previous, _ := row["previousContent"].(map[string]any)
	current, _ := row["newContent"].(map[string]any)
	before, _ := previous["value"].(map[string]any)
	after, _ := current["value"].(map[string]any)
	_, hasBeforeQuestion := before["question"]
	_, hasAfterQuestion := after["question"]
	if hasBeforeQuestion && hasAfterQuestion &&
		((before["estimation"] == nil && after["estimation"] == nil) ||
			historyNumber(before["estimation"]) == historyNumber(after["estimation"])) {
		return "question"
	}
	return "estimation"
}

// currentHistoryContent is currentContentOf for what Weddy applies: a
// list's lifecycle.
func (s *Server) currentHistoryContent(ctx context.Context, row map[string]any) any {
	field := docString(historyViewContent(row), "field")
	if docString(row, "entityType") == "card" && (field == "vote.end" || field == "poker.end") {
		card := s.findDoc(ctx, "cards", bson.M{"_id": eq(docString(row, "entityId")), "boardId": eq(docString(row, "boardId"))})
		settings, _ := card[strings.TrimSuffix(field, ".end")].(map[string]any)
		return historyContent(field, settings["end"], true)
	}
	if docString(row, "entityType") == "card" && (field == "vote" || field == "poker") {
		card := s.findDoc(ctx, "cards", bson.M{"_id": eq(docString(row, "entityId")), "boardId": eq(docString(row, "boardId"))})
		settings, _ := card[field].(map[string]any)
		key := votingHistoryKey(row, field)
		return historyContent(field, map[string]any{key: settings[key]}, true)
	}
	if docString(row, "entityType") == "board" && docString(historyViewContent(row), "field") == "backgroundImageURL" {
		board := s.findDoc(ctx, "boards", bson.M{"_id": eq(docString(row, "boardId"))})
		if board != nil {
			return historyContent("backgroundImageURL", docString(board, "backgroundImageURL"), true)
		}
		return nil
	}
	if docString(row, "entityType") == "board" && docString(row, "group") == "labels" {
		return s.currentBoardLabelHistory(ctx, row)
	}
	if docString(row, "entityType") == "card" && docString(historyViewContent(row), "field") == "coverId" {
		card := s.findDoc(ctx, "cards", bson.M{"_id": eq(docString(row, "entityId")), "boardId": eq(docString(row, "boardId"))})
		if card != nil {
			return historyContent("coverId", docString(card, "coverId"), true)
		}
		return nil
	}
	if docString(row, "entityType") == "checklist" && docString(historyViewContent(row), "field") == "checklistCard" {
		checklist := s.findDoc(ctx, "checklists", bson.M{"_id": eq(docString(row, "entityId")),
			"boardId": bson.M{"$in": bson.A{queryText(docString(row, "boardId")), nil}}})
		if cardID := docString(checklist, "cardId"); cardID != "" {
			return historyContent("checklistCard", cardID, true)
		}
		return nil
	}
	if docString(row, "entityType") == "checklistItem" && docString(historyViewContent(row), "field") == "checklistPosition" {
		item := s.findDoc(ctx, "checklistItems", bson.M{"_id": eq(docString(row, "entityId")),
			"boardId": bson.M{"$in": bson.A{queryText(docString(row, "boardId")), nil}}})
		if item != nil {
			return map[string]any{"field": "checklistPosition", "value": map[string]any{
				"cardId": item["cardId"], "checklistId": item["checklistId"], "sort": item["sort"],
			}}
		}
		return nil
	}
	if checklistTextHistoryRow(row) {
		return s.currentChecklistTextHistory(ctx, row)
	}
	if docString(row, "entityType") == "rule" {
		return s.ruleSnapshot(ctx, docString(row, "entityId"))
	}
	if docString(row, "entityType") == "scrum" {
		return s.scrumHistorySnapshot(ctx, row)
	}
	if docString(row, "entityType") == "attachment" && (docString(row, "group") == "lifecycle" || attachmentUploadHistoryRow(row)) {
		var a Attachment
		filter := bson.M{"_id": eq(docString(row, "entityId")), "meta.boardId": eq(docString(row, "boardId")), "meta.cardId": eq(docString(row, "cardId"))}
		if s.db.Collection("attachments").FindOne(ctx, filter).Decode(&a) == nil {
			return map[string]any{"deleted": a.DeletedAt != nil, "name": a.Name}
		}
		return nil
	}
	if attachmentNameHistoryRow(row) {
		var a Attachment
		filter := attachmentNameFilter(docString(row, "entityId"), docString(row, "boardId"), docString(row, "cardId"))
		if s.db.Collection("attachments").FindOne(ctx, filter).Decode(&a) == nil {
			return historyContent("name", a.Name, true)
		}
		return nil
	}
	for _, side := range []string{"newContent", "previousContent"} {
		if c, ok := row[side].(map[string]any); ok {
			if field, ok := c["field"].(string); ok {
				var d bson.M
				if s.db.Collection(historyCollections[docString(row, "entityType")]).FindOne(ctx, bson.M{"_id": eq(docString(row, "entityId"))}).Decode(&d) != nil {
					return nil
				}
				v, present := plain(d).(map[string]any)[field]
				return historyContent(field, v, present || ((field == "dueAt" || field == "assigneeId") && docString(row, "group") == "checklists"))
			}
		}
	}
	if docString(row, "entityType") != "list" || docString(row, "group") != "lifecycle" {
		return nil
	}
	var l bson.M
	if s.db.Collection("lists").FindOne(ctx, bson.M{"_id": eq(docString(row, "entityId"))}).Decode(&l) != nil {
		return nil
	}
	batch := docString(l, "deleteBatchId")
	for _, side := range []string{"newContent", "previousContent"} {
		if batch == "" {
			if m, ok := row[side].(map[string]any); ok {
				batch, _ = m["deleteBatchId"].(string)
			}
		}
	}
	if batch == "" {
		batch = docString(row, "batchId")
	}
	var at any
	if v, ok := plain(l["deletedAt"]).(time.Time); ok {
		at = v
	}
	var b any
	if batch != "" {
		b = batch
	}
	return map[string]any{"deleted": l["deletedAt"] != nil, "deletedAt": at, "deleteBatchId": b}
}

// replayHistoryRow applies card people changes with the same permissions as
// the picker. Undo and redo also pin the expected list in the update selector.
func (s *Server) replayHistoryRow(ctx context.Context, u *User, row map[string]any, direction string) (bool, error) {
	// Only additions and removals can omit an empty field. Keep the
	// original snapshots intact for integrity checks and checkpoints.
	if direction != "restore" {
		side := ""
		if row["changeType"] == "added" {
			side = "previousContent"
		} else if row["changeType"] == "removed" {
			side = "newContent"
		}
		if side != "" && row[side] == nil {
			field := docString(historyViewContent(row), "field")
			var empty any
			switch field {
			case "customFields", "cardDependencies":
				empty = []any{}
			case "coverId", "backgroundImageURL":
				empty = ""
			case "archived":
				empty = false
			}
			if empty != nil {
				row = maps.Clone(row)
				row[side] = map[string]any{"field": field, "value": empty}
			}
		}
	}
	// Older checklist field rows omit the empty side. Normalize a copy so the
	// original signed entry stays intact for checkpoints and retries.
	if direction != "restore" && (row["entityType"] == "checklist" || row["entityType"] == "checklistItem") &&
		row["group"] == "checklists" {
		side := ""
		if row["changeType"] == "added" {
			side = "previousContent"
		} else if row["changeType"] == "removed" {
			side = "newContent"
		}
		if side != "" && row[side] == nil {
			field := docString(historyViewContent(row), "field")
			var value any
			supported := true
			switch field {
			case "dueAt", "assigneeId":
				value = nil
			case "resetInterval":
				value = "none"
			case "isFinished", "hideCheckedChecklistItems", "hideAllChecklistItems", "showChecklistAtMinicard":
				value = false
			default:
				supported = false
			}
			if supported && historyGroupFor(docString(row, "entityType"), field) == "checklists" {
				row = maps.Clone(row)
				row[side] = map[string]any{"field": field, "value": value}
			}
		}
	}
	if docString(row, "entityType") == "card" && docString(row, "group") == "position" {
		side := "newContent"
		if direction == "undo" {
			side = "previousContent"
		}
		content, _ := row[side].(map[string]any)
		return s.applyCardPosition(ctx, u, row, content, direction)
	}
	if docString(row, "entityType") == "board" && docString(row, "group") == "labels" {
		return s.replayBoardLabelHistory(ctx, u, row, direction)
	}
	if attachmentUploadHistoryRow(row) || (direction != "restore" && docString(row, "entityType") == "attachment" &&
		docString(row, "group") == "lifecycle" && docString(row, "changeType") == "removed" && docString(row, "batchId") != "") {
		return s.replayAttachmentChange(ctx, u, row, direction)
	}
	if attachmentNameHistoryRow(row) {
		return s.replayAttachmentName(ctx, u, row, direction)
	}
	if checklistTextHistoryRow(row) {
		return s.replayChecklistTextHistory(ctx, u, row, direction)
	}
	if (direction == "undo" || direction == "redo") && commentLifecycleHistoryRow(row) {
		if err := s.requireCommentLifecycleAccess(ctx, u, row); err != nil {
			return false, err
		}
		return s.applyHistoryRow(ctx, row, direction), nil
	}
	if row["entityType"] == "comment" && !commentLifecycleHistoryRow(row) {
		return s.replayCommentText(ctx, u, row, direction)
	}
	field := docString(historyViewContent(row), "field")
	var setting string
	switch field {
	case "backgroundImageURL":
		return s.replayBoardBackground(ctx, u, row, direction)
	case "vote", "poker", "vote.end", "poker.end":
		return s.replayVotingField(ctx, u, row, direction, field)
	case "coverId":
		return s.replayCardCover(ctx, u, row, direction)
	case "checklistCard":
		return s.replayChecklistCard(ctx, u, row, direction)
	case "checklistPosition":
		return s.replayChecklistItemPosition(ctx, u, row, direction)
	case "assigneeId":
		if docString(row, "entityType") != "checklistItem" || docString(row, "group") != "checklists" {
			return false, nil
		}
		side := "newContent"
		if direction == "undo" {
			side = "previousContent"
		}
		snapshot, _ := row[side].(map[string]any)
		if id := docString(snapshot, "value"); id != "" {
			board, err := s.historyBoardWrite(ctx, u, docString(row, "boardId"))
			if err != nil {
				return false, err
			}
			if !validID(id) || !board.MemberOf(id) {
				return false, nil
			}
		}
		return s.applyHistoryRow(ctx, row, direction), nil
	case "cardDependencies":
		return s.replayDependencyHistory(ctx, u, row, direction)
	case "members", "assignees", "labelIds":
		// These lists have no optional board setting.
	case "requesters":
		setting = "allowsRequestedBy"
	case "assigners":
		setting = "allowsAssignedBy"
	default:
		return s.applyHistoryRow(ctx, row, direction), nil
	}
	if docString(row, "entityType") != "card" || historyGroupFor("card", field) != docString(row, "group") {
		return false, nil
	}
	board, err := s.historyBoardWrite(ctx, u, docString(row, "boardId"))
	if err != nil {
		return false, err
	}
	filter := bson.M{"_id": eq(docString(row, "entityId")), "boardId": eq(board.ID), "deletedAt": nil}
	cards := s.db.Collection("cards")
	var card Card
	if cards.FindOne(ctx, filter).Decode(&card) != nil {
		return false, nil
	}
	if setting != "" && !s.canEditCardPeopleList(ctx, board, u, &card, setting) {
		return false, &methodError{"not-authorized", "You cannot change this card's people list."}
	}

	next, previous := row["newContent"], row["previousContent"]
	put, expected := next, previous
	if direction == "undo" {
		put, expected = previous, next
	} else if direction == "restore" && put == nil {
		put = previous
	}
	read := func(content any) (bson.A, bool) {
		snapshot, ok := content.(map[string]any)
		if !ok || snapshot["field"] != field {
			return nil, false
		}
		items, ok := snapshot["value"].([]any)
		if !ok {
			return nil, false
		}
		ids := make(bson.A, 0, len(items))
		for _, item := range items {
			id, ok := item.(string)
			if !ok || !validID(id) {
				return nil, false
			}
			ids = append(ids, queryText(id))
		}
		return ids, true
	}

	if direction != "restore" {
		// Older additions and removals omit the empty list. An incomplete
		// edit, however, cannot tell us what to compare or write.
		if (previous == nil && row["changeType"] != "added") || (next == nil && row["changeType"] != "removed") {
			return false, nil
		}
		ids := bson.A{}
		if expected != nil {
			var ok bool
			ids, ok = read(expected)
			if !ok {
				return false, nil
			}
		}
		if len(ids) == 0 {
			filter["$or"] = bson.A{bson.M{field: bson.M{"$exists": false}}, bson.M{field: bson.M{"$eq": ids}}}
		} else {
			filter[field] = bson.M{"$eq": ids}
		}
	}
	update := bson.M{"$unset": bson.M{field: ""}}
	if put != nil {
		ids, ok := read(put)
		if !ok {
			return false, nil
		}
		for _, item := range ids {
			id := item.(string)
			if field == "labelIds" {
				found := false
				for _, label := range board.Labels {
					if label.ID == id {
						found = true
						break
					}
				}
				if !found {
					return false, nil
				}
				continue
			}
			person := s.findDoc(ctx, "users", bson.M{"_id": eq(id)})
			if !board.MemberOf(id) || person == nil || person["loginDisabled"] == true {
				return false, nil
			}
		}
		update = bson.M{"$set": bson.M{field: ids}}
	}
	result, err := cards.UpdateOne(ctx, filter, update)
	if err != nil {
		return false, err
	}
	if result.MatchedCount != 1 {
		if direction != "restore" {
			return false, &methodError{"history-conflict", "It changed after this history entry."}
		}
		return false, nil
	}
	s.hub.publish(board.ID, "board-changed")
	return true, nil
}

// dependencyHistoryEdges reads the saved list, including legacy bare IDs.
// Reject ambiguous or malformed edges instead of silently dropping them.
func dependencyHistoryEdges(value any) ([]dependency, map[string]dependency, bool) {
	edges := []dependency{}
	byID := map[string]dependency{}
	if value == nil {
		return edges, byID, true
	}
	items, ok := plain(value).([]any)
	if !ok {
		return nil, nil, false
	}
	for _, item := range items {
		var d dependency
		switch v := item.(type) {
		case string:
			d.CardID = v
		case map[string]any:
			d.CardID = docString(v, "cardId")
			for key, dst := range map[string]*string{"type": &d.Type, "color": &d.Color, "icon": &d.Icon} {
				if field, exists := v[key]; exists {
					text, ok := field.(string)
					if !ok {
						return nil, nil, false
					}
					*dst = text
				}
			}
		default:
			return nil, nil, false
		}
		if !validID(d.CardID) {
			return nil, nil, false
		}
		if _, exists := byID[d.CardID]; exists {
			return nil, nil, false
		}
		d = d.normalized()
		edges = append(edges, d)
		byID[d.CardID] = d
	}
	return edges, byID, true
}

func (s *Server) replayDependencyHistory(ctx context.Context, u *User, row map[string]any, direction string) (bool, error) {
	if docString(row, "entityType") != "card" || docString(row, "group") != "dependencies" {
		return false, nil
	}
	board, err := s.historyBoardWrite(ctx, u, docString(row, "boardId"))
	if err != nil {
		return false, err
	}
	id := docString(row, "entityId")
	if !validID(id) || board.Archived {
		return false, nil
	}
	cards := s.db.Collection("cards")
	filter := bson.M{"_id": eq(id), "boardId": eq(board.ID), "archived": false, "deletedAt": nil}
	var raw bson.D
	if cards.FindOne(ctx, filter).Decode(&raw) != nil {
		return false, nil
	}
	encoded, err := bson.Marshal(raw)
	if err != nil {
		return false, err
	}
	var source Card
	if err := bson.Unmarshal(encoded, &source); err != nil {
		return false, err
	}
	if !mayEditDependency(board, u, &source) {
		return false, &methodError{"not-authorized", "You cannot change this card's dependencies."}
	}

	next, _ := row["newContent"].(map[string]any)
	previous, _ := row["previousContent"].(map[string]any)
	put, expected := next, previous
	if direction == "undo" {
		put, expected = previous, next
	} else if direction == "restore" && put == nil {
		put = previous
	}
	if docString(put, "field") != "cardDependencies" {
		return false, nil
	}
	wanted, ok := put["value"]
	if !ok || wanted == nil {
		return false, nil
	}
	edges, _, ok := dependencyHistoryEdges(wanted)
	if !ok {
		return false, nil
	}

	current, present := docMap(raw)["cardDependencies"]
	_, liveEdges, ok := dependencyHistoryEdges(current)
	if !ok {
		return false, nil
	}
	if direction != "restore" {
		value, exists := expected["value"]
		if docString(expected, "field") != "cardDependencies" || !exists {
			return false, nil
		}
		_, expectedEdges, valid := dependencyHistoryEdges(value)
		if !valid {
			return false, nil
		}
		if !maps.Equal(liveEdges, expectedEdges) {
			return false, &methodError{"history-conflict", "Dependencies changed after this history entry."}
		}
	}
	for _, edge := range edges {
		var target Card
		if edge.CardID == id || cards.FindOne(ctx, bson.M{"_id": eq(edge.CardID), "boardId": eq(board.ID),
			"archived": false, "deletedAt": nil}).Decode(&target) != nil {
			return false, nil
		}
		if !mayEditDependency(board, u, &target) {
			return false, &methodError{"not-authorized", "You cannot change the dependency target."}
		}
	}
	filter["cardDependencies"] = bson.M{"$exists": false}
	if present {
		filter["cardDependencies"] = bson.M{"$eq": current, "$exists": true}
	}
	result, err := cards.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"cardDependencies": edges}})
	if err != nil {
		return false, err
	}
	if result.MatchedCount != 1 {
		return false, &methodError{"history-conflict", "Dependencies changed during replay."}
	}
	s.hub.publish(board.ID, "board-changed")
	return true, nil
}

func attachmentUploadHistoryRow(row map[string]any) bool {
	return docString(row, "entityType") == "attachment" && docString(row, "group") == "attachments" &&
		docString(row, "changeType") == "added"
}

func (s *Server) replayAttachmentChange(ctx context.Context, u *User, row map[string]any, direction string) (bool, error) {
	snapshot, _ := row["newContent"].(map[string]any)
	doc, _ := snapshot["document"].(map[string]any)
	id, cardID, boardID := docString(row, "entityId"), docString(row, "cardId"), docString(row, "boardId")
	name := docString(doc, "name")
	batch := "history-upload-" + docString(row, "_id")
	remove := direction == "undo"
	if !attachmentUploadHistoryRow(row) {
		before, _ := row["previousContent"].(map[string]any)
		name = docString(before, "name")
		batch = docString(row, "batchId")
		remove = direction == "redo"
	} else if docString(doc, "_id") != id {
		return false, nil
	}
	if name == "" || !validID(id) || !validID(cardID) || !validID(boardID) {
		return false, nil
	}
	board, err := s.historyBoardWrite(ctx, u, boardID)
	if err != nil {
		return false, err
	}
	var card Card
	if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID), "boardId": eq(boardID), "deletedAt": nil,
		"archived": bson.M{"$ne": true}}).Decode(&card) != nil || !board.WritableIn(ctx, s, u, "write", &card) {
		return false, &methodError{"not-authorized", "You cannot change this attachment."}
	}
	filter := bson.M{"_id": eq(id), "meta.cardId": eq(cardID), "meta.boardId": eq(boardID), "name": eq(name)}
	now := time.Now().UTC()
	var update bson.M
	kind := "addAttachment"
	if remove {
		filter["deletedAt"] = nil
		update = bson.M{"$set": bson.M{"deletedAt": now, "deletedBy": u.ID, "deleteBatchId": batch}}
		kind = "deleteAttachment"
	} else {
		filter["deleteBatchId"] = eq(batch)
		filter["deletedAt"] = bson.M{"$ne": nil}
		update = bson.M{"$unset": bson.M{"deletedAt": "", "deletedBy": "", "deleteBatchId": ""}}
	}
	result, err := s.db.Collection("attachments").UpdateOne(ctx, filter, update)
	if err != nil || result.ModifiedCount != 1 {
		return false, err
	}
	if remove {
		_, _ = s.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": eq(cardID), "coverId": eq(id)},
			bson.M{"$unset": bson.M{"coverId": ""}})
	}
	s.activity(ctx, u.ID, kind, bson.M{"type": "card", "attachmentId": id, "attachmentName": name,
		"boardId": boardID, "cardId": cardID, "listId": card.ListID, "swimlaneId": card.SwimlaneID})
	return true, nil
}

func attachmentReplayDeletion(row map[string]any, direction string, content map[string]any) (bool, bool) {
	deleted, ok := content["deleted"].(bool)
	if !ok && content == nil && direction == "undo" && docString(row, "changeType") == "restored" &&
		docString(row, "restoredFromId") != "" {
		next, _ := row["newContent"].(map[string]any)
		live, recorded := next["deleted"].(bool)
		deleted, ok = true, recorded && !live
	}
	return deleted, ok
}

// applyHistoryRow is applyRow for a list's lifecycle (listLifecyclePlan):
// false when it cannot be applied.
func (s *Server) applyHistoryRow(ctx context.Context, row map[string]any, direction string) bool {
	content, _ := row["newContent"].(map[string]any)
	switch {
	case direction == "undo":
		content, _ = row["previousContent"].(map[string]any)
	case direction == "restore" && content == nil:
		// A removal: restoring it puts back what it removed.
		content, _ = row["previousContent"].(map[string]any)
	}
	if content == nil && direction != "restore" {
		field := docString(historyViewContent(row), "field")
		if (field == "color" || field == "description") &&
			((direction == "undo" && row["previousContent"] == nil && row["changeType"] == "added") ||
				(direction == "redo" && row["newContent"] == nil && row["changeType"] == "removed")) {
			content = map[string]any{"field": field, "value": ""}
		}
	}
	// A one-sided entry clears nullable values and resets switches and
	// recurrence to the same defaults used when reading an older card.
	unsetCardField := false
	if content == nil && row["entityType"] == "card" &&
		((direction == "undo" && row["changeType"] == "added" && row["previousContent"] == nil) ||
			(direction == "redo" && row["changeType"] == "removed" && row["newContent"] == nil)) {
		field := docString(historyViewContent(row), "field")
		if value, ok := cardHistoryDefault(field); ok {
			content = map[string]any{"field": field, "value": value}
			unsetCardField = value == nil
		}
	}
	if content == nil && docString(row, "entityType") == "list" && docString(row, "group") == "title" {
		side := ""
		switch {
		case direction == "undo" && docString(row, "changeType") == "added":
			side = "newContent"
		case direction == "redo" && docString(row, "changeType") == "removed":
			side = "previousContent"
		}
		other, _ := row[side].(map[string]any)
		if docString(other, "field") == "wipLimit" {
			content = map[string]any{"field": "wipLimit", "value": nil}
		}
	}
	if docString(row, "entityType") == "checklist" && docString(row, "group") == "checklists" &&
		docString(historyViewContent(row), "field") == "" {
		switch docString(row, "changeType") {
		case "added":
			if direction != "restore" {
				snapshot, _ := row["newContent"].(map[string]any)
				return s.replayChecklistLifecycle(ctx, row, snapshot, direction == "undo", true)
			}
		case "removed":
			snapshot, _ := row["previousContent"].(map[string]any)
			return s.replayChecklistLifecycle(ctx, row, snapshot, direction == "redo", false)
		}
	}
	if commentLifecycleHistoryRow(row) {
		added := docString(row, "changeType") == "added"
		if added && direction == "restore" {
			return false
		}
		remove := (added && direction == "undo") || (!added && direction == "redo")
		if remove {
			side := "previousContent"
			if added {
				side = "newContent"
			}
			content, _ = row[side].(map[string]any)
		}
		return s.replayCommentLifecycle(ctx, row, content, remove, added)
	}
	if docString(row, "entityType") == "checklistItem" && docString(row, "group") == "checklists" &&
		docString(historyViewContent(row), "field") == "" {
		switch docString(row, "changeType") {
		case "added":
			if direction != "restore" {
				snapshot, _ := row["newContent"].(map[string]any)
				return s.replayChecklistItemLifecycle(ctx, row, snapshot, direction == "undo", true)
			}
		case "removed":
			snapshot, _ := row["previousContent"].(map[string]any)
			return s.replayChecklistItemLifecycle(ctx, row, snapshot, direction == "redo", false)
		}
	}
	// Older selected restores recorded only the live state on the new side.
	if docString(row, "entityType") == "attachment" && docString(row, "group") == "lifecycle" {
		deleted, ok := attachmentReplayDeletion(row, direction, content)
		if !ok {
			return false
		}
		var a Attachment
		if s.db.Collection("attachments").FindOne(ctx, bson.M{"_id": eq(docString(row, "entityId"))}).Decode(&a) != nil {
			return false
		}
		r, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
		by := &User{ID: docString(row, "userId")}
		if id := docString(row, "restoredByUserId"); id != "" && !deleted {
			by.ID = id
		}
		var err error
		if deleted {
			_, err = s.softDeleteAttachmentAs(r, &a, by, false)
		} else {
			err = s.restoreAttachmentAs(r, &a, by, false)
		}
		s.hub.publish(a.Meta.BoardID, "board-changed")
		return err == nil
	}
	// A field's content: the field set back (applyFieldContent), directly -
	// the reversal's own row is written by the caller, not by this write.
	if field, ok := content["field"].(string); ok && historyGroupFor(docString(row, "entityType"), field) != "" {
		value, ok := historyValue(content)
		coll := historyCollections[docString(row, "entityType")]
		if !ok || coll == "" || coll == "card_comments" {
			return false
		}
		filter := bson.M{"_id": eq(docString(row, "entityId"))}
		update := bson.M{"$set": bson.M{field: value}}
		if (coll == "cards" || coll == "lists" || coll == "swimlanes") && (field == "title" || field == "color" || field == "description") {
			if row["group"] != historyGroupFor(docString(row, "entityType"), field) {
				return false
			}
			if _, valid := value.(string); !valid && (field == "title" || value != nil) {
				return false
			}
			filter["boardId"] = eq(docString(row, "boardId"))
			if coll != "swimlanes" {
				filter["deletedAt"] = nil
			}
			if direction != "restore" {
				side, missingChange := "previousContent", "added"
				if direction == "undo" {
					side, missingChange = "newContent", "removed"
				}
				snapshot, _ := row[side].(map[string]any)
				expected, present := snapshot["value"]
				if row[side] == nil && row["changeType"] == missingChange && field != "title" {
					expected = ""
				} else if snapshot["field"] != field || !present {
					return false
				}
				if field != "title" && (expected == nil || expected == "") {
					filter[field] = bson.M{"$in": bson.A{nil, ""}}
				} else if text, valid := expected.(string); valid {
					filter[field] = eq(text)
				} else {
					return false
				}
			}
		}
		if coll == "cards" {
			if _, supported := cardHistoryDefault(field); supported {
				if !guardCardHistoryValue(filter, row, direction, field, value) {
					return false
				}
			}
		}
		if field == "customFields" && coll == "cards" {
			if docString(row, "group") != "customFields" {
				return false
			}
			filter["boardId"] = eq(docString(row, "boardId"))
			filter["deletedAt"] = nil
			if direction != "restore" {
				side := "previousContent"
				if direction == "undo" {
					side = "newContent"
				}
				var raw bson.D
				if s.db.Collection(coll).FindOne(ctx, filter).Decode(&raw) != nil {
					return false
				}
				current, present := docMap(raw)[field]
				snapshot := historyContent(field, current, present)
				if !present {
					snapshot = historyContent(field, []any{}, true)
				}
				if canonical(snapshot) != canonical(row[side]) {
					return false
				}
				// Compare the exact BSON array, preserving document key order, so a
				// concurrent edit between the read and update cannot be overwritten.
				filter[field] = bson.M{"$exists": false}
				if present {
					filter[field] = bson.M{"$exists": true, "$eq": current}
				}
			}
		}
		if field == "resetInterval" && coll == "checklists" {
			interval, _ := value.(string)
			if !validChecklistResetInterval(interval) || row["group"] != "checklists" {
				return false
			}
			filter["cardId"] = eq(docString(row, "cardId"))
			if direction != "restore" {
				side := "previousContent"
				if direction == "undo" {
					side = "newContent"
				}
				snapshot, _ := row[side].(map[string]any)
				expected := docString(snapshot, "value")
				if snapshot["field"] != field || !validChecklistResetInterval(expected) {
					return false
				}
				if expected == "none" {
					filter[field] = bson.M{"$in": bson.A{nil, "none"}}
				} else {
					filter[field] = eq(expected)
				}
			}
		}
		if (coll == "checklists" || coll == "checklistItems") &&
			(field == "title" || field == "isFinished" || field == "hideCheckedChecklistItems" || field == "hideAllChecklistItems" || field == "showChecklistAtMinicard") {
			cardID := docString(row, "cardId")
			validValue := func(v any) bool {
				if field == "title" {
					title, ok := v.(string)
					return ok && strings.TrimSpace(title) != "" && !strings.ContainsRune(title, 0)
				}
				_, ok := v.(bool)
				return ok
			}
			if row["group"] != "checklists" || !validID(cardID) || !validValue(value) {
				return false
			}
			filter["cardId"] = eq(cardID)
			filter["boardId"] = bson.M{"$in": bson.A{nil, docString(row, "boardId")}}
			if direction != "restore" {
				side := "previousContent"
				if direction == "undo" {
					side = "newContent"
				}
				snapshot, _ := row[side].(map[string]any)
				expected, ok := historyValue(snapshot)
				if !ok || snapshot["field"] != field || !validValue(expected) {
					return false
				}
				if expected == false {
					// Older documents omit flags until the first toggle.
					filter[field] = bson.M{"$in": bson.A{false, nil}}
				} else {
					filter[field] = historyLiteral(expected)
				}
			}
		}
		if field == "sort" && coll == "checklistItems" {
			sort, valid := toFloat(value)
			cardID := docString(row, "cardId")
			if !valid || math.IsNaN(sort) || math.IsInf(sort, 0) || !validID(cardID) || docString(row, "group") != "checklists" {
				return false
			}
			filter["cardId"] = eq(cardID)
			if direction != "restore" {
				side := "previousContent"
				if direction == "undo" {
					side = "newContent"
				}
				snapshot, _ := row[side].(map[string]any)
				expected, valid := toFloat(snapshot["value"])
				if !valid || math.IsNaN(expected) || math.IsInf(expected, 0) || snapshot["field"] != field {
					return false
				}
				filter["sort"] = expected
			}
		}
		if field == "dueAt" && (coll == "checklists" || coll == "checklistItems") {
			if docString(row, "group") != "checklists" {
				return false
			}
			if _, date := value.(time.Time); value != nil && !date {
				return false
			}
			filter["cardId"] = eq(docString(row, "cardId"))
			if direction != "restore" {
				side := "previousContent"
				if direction == "undo" {
					side = "newContent"
				}
				snapshot, _ := row[side].(map[string]any)
				expected, ok := historyValue(snapshot)
				if !ok || snapshot["field"] != field {
					return false
				}
				switch date := expected.(type) {
				case nil:
					filter["dueAt"] = nil
				case time.Time:
					filter["dueAt"] = historyLiteral(date)
				default:
					return false
				}
			}
		}
		if field == "assigneeId" && coll == "checklistItems" {
			if docString(row, "group") != "checklists" || !validID(docString(row, "cardId")) {
				return false
			}
			id, stringValue := value.(string)
			if value != nil && !stringValue {
				return false
			}
			filter["cardId"] = eq(docString(row, "cardId"))
			if id == "" {
				update = bson.M{"$unset": bson.M{field: ""}}
			}
			if direction != "restore" {
				side := "previousContent"
				if direction == "undo" {
					side = "newContent"
				}
				snapshot, _ := row[side].(map[string]any)
				expected, ok := historyValue(snapshot)
				expectedID, stringValue := expected.(string)
				if !ok || snapshot["field"] != field || (expected != nil && !stringValue) {
					return false
				}
				if expectedID == "" {
					filter["assigneeId"] = bson.M{"$in": bson.A{nil, ""}}
				} else {
					filter["assigneeId"] = eq(expectedID)
				}
			}
		}
		if unsetCardField {
			update = bson.M{"$unset": bson.M{field: ""}}
		}
		if coll == "swimlanes" && field == "archived" {
			snapshot, _ := row["newContent"].(map[string]any)
			if _, grouped := snapshot["swimlaneArchiveCards"]; grouped {
				return s.replaySwimlaneArchive(ctx, row, content, direction)
			}
			filter["swimlaneArchivePending"] = nil
		}
		if coll == "lists" && field == "archived" {
			snapshot, _ := row["newContent"].(map[string]any)
			if snapshot["archiveGrouped"] == true {
				return s.replayTemplateListArchive(ctx, row, content, direction)
			}
		}
		if field == "archived" {
			archived, boolean := value.(bool)
			if !boolean || docString(row, "group") != "lifecycle" {
				return false
			}
			filter["boardId"] = eq(docString(row, "boardId"))
			if coll != "swimlanes" {
				filter["deletedAt"] = nil
			}
			if coll == "lists" {
				filter["archiveCascadePending"] = nil
			}
			if direction != "restore" {
				side := "previousContent"
				if direction == "undo" {
					side = "newContent"
				}
				expected, _ := row[side].(map[string]any)
				state, valid := expected["value"].(bool)
				if !valid || expected["field"] != field {
					return false
				}
				filter["archived"] = state
				if !state {
					filter["archived"] = bson.M{"$in": bson.A{nil, false}}
				}
			}
			now := time.Now().UTC()
			set := bson.M{"archived": archived, "modifiedAt": now}
			update = bson.M{"$set": set}
			if archived {
				set["archivedAt"] = now
			} else {
				update["$unset"] = bson.M{"archivedAt": ""}
			}
		}
		if coll == "lists" && field == "wipLimit" {
			filter["boardId"] = eq(docString(row, "boardId"))
			snapshot, isObject := value.(map[string]any)
			if value != nil && !isObject {
				return false
			}
			var expected map[string]any
			if direction != "restore" {
				side := "previousContent"
				if direction == "undo" {
					side = "newContent"
				}
				other, _ := row[side].(map[string]any)
				if other != nil {
					prior, ok := historyValue(other)
					if !ok || other["field"] != field {
						return false
					}
					expected, isObject = prior.(map[string]any)
					if prior != nil && !isObject {
						return false
					}
				}
			}
			set, unset := bson.M{}, bson.M{}
			for _, key := range []string{"value", "enabled", "soft"} {
				path := "wipLimit." + key
				if direction != "restore" {
					if item, exists := expected[key]; exists {
						operand, valid := historyWIPOperand(key, item)
						if !valid {
							return false
						}
						filter[path] = bson.M{"$eq": operand, "$exists": true}
					} else {
						filter[path] = bson.M{"$exists": false}
					}
				}
				if item, exists := snapshot[key]; exists {
					operand, valid := historyWIPOperand(key, item)
					if !valid {
						return false
					}
					set[path] = operand
				} else {
					unset[path] = ""
				}
			}
			update = bson.M{}
			if len(set) != 0 {
				update["$set"] = set
			}
			if len(unset) != 0 {
				update["$unset"] = unset
			}
		}
		res, err := s.db.Collection(coll).UpdateOne(ctx, filter, update)
		if err != nil || res.MatchedCount == 0 {
			return false
		}
		s.hub.publish(docString(row, "boardId"), "board-changed")
		return true
	}
	if docString(row, "entityType") != "list" || docString(row, "group") != "lifecycle" || content == nil {
		return false
	}
	deleted, ok := content["deleted"].(bool)
	if !ok {
		return false
	}
	var l bson.M
	listID := docString(row, "entityId")
	if s.db.Collection("lists").FindOne(ctx, bson.M{"_id": eq(listID)}).Decode(&l) != nil || docString(l, "boardId") != docString(row, "boardId") {
		return false
	}
	batch, _ := content["deleteBatchId"].(string)
	for _, b := range []string{docString(l, "deleteBatchId"), docString(row, "batchId"), docString(row, "_id")} {
		if batch == "" {
			batch = b
		}
	}
	scope := bson.M{"boardId": eq(docString(l, "boardId")), "listId": eq(listID)}
	if deleted {
		at := time.Now().UTC().Truncate(time.Millisecond)
		if t, ok := plain(content["deletedAt"]).(time.Time); ok {
			at = t
		}
		set := bson.M{"$set": softDeleteSet(docString(row, "userId"), batch, at)}
		scope["deletedAt"] = nil
		_, _ = s.db.Collection("cards").UpdateMany(ctx, scope, set)
		_, _ = s.db.Collection("lists").UpdateOne(ctx, bson.M{"_id": eq(listID)}, set)
	} else {
		// Only this batch: a card deleted on its own keeps its own state.
		scope["deleteBatchId"] = eq(batch)
		_, _ = s.db.Collection("cards").UpdateMany(ctx, scope, softRestore)
		_, _ = s.db.Collection("lists").UpdateOne(ctx, bson.M{"_id": eq(listID)}, softRestore)
	}
	s.hub.publish(docString(l, "boardId"), "board-changed")
	return true
}

// reverseLast is undoLast (direction "undo") and redoLast ("redo").
// historyStackTop is the row an undo or redo takes: the user's newest
// change on the board, or most recently undone one.
func (s *Server) historyStackTop(ctx context.Context, u *User, boardID, direction string) map[string]any {
	filter := bson.M{"userId": eq(u.ID), "boardId": eq(boardID), "undone": direction == "redo", "isCheckpoint": bson.M{"$ne": true}, "superseded": bson.M{"$ne": true}, "newContent.archiveCascadeChild": bson.M{"$ne": true}}
	sortBy := "createdAt"
	if direction == "redo" {
		sortBy = "undoneAt"
	}
	var raw bson.M
	if s.db.Collection("changeHistory").FindOne(ctx, filter, options.FindOne().SetSort(bson.D{{Key: sortBy, Value: -1}})).Decode(&raw) != nil {
		return nil
	}
	return plain(raw).(map[string]any)
}

func (s *Server) reverseLast(r *http.Request, u *User, boardID, direction string, requestID *string) (map[string]any, error) {
	ctx := r.Context()
	if _, err := s.historyBoardWrite(ctx, u, boardID); err != nil {
		return nil, err
	}
	key := map[string]string{"undo": "undone", "redo": "redone"}[direction]
	if requestID != nil {
		return s.requestedScrumReversal(r, u, boardID, direction, *requestID)
	}
	// A large undo or redo still running keeps the stack still.
	if err := s.assertNoBatchJob(ctx, boardID); err != nil {
		return nil, err
	}
	// An interrupted Scrum operation of this user's, in this direction, is
	// the one to finish first (pendingScrumHistoryRow).
	row, err := s.pendingScrumHistoryRow(ctx, boardID, u.ID, direction)
	if err != nil {
		return nil, err
	}
	if row == nil {
		row = s.historyStackTop(ctx, u, boardID, direction)
	}
	if row == nil {
		return map[string]any{key: false}, nil
	}
	if err := s.requireHistoryIntegrity(r, u, row); err != nil {
		return nil, err
	}
	if err := s.requireHistoryRowAccess(ctx, u, row); err != nil {
		return nil, err
	}
	// A Scrum row is its own durable operation (scrum_journal.go), which
	// flags the row itself.
	if docString(row, "entityType") == "scrum" {
		if err := s.applyScrumHistoryJournaled(ctx, u, row, direction, nil); err != nil {
			return nil, err
		}
		res := map[string]any{key: true, "entityType": row["entityType"], "entityId": row["entityId"], "group": row["group"]}
		// The rest of its batch, as one logical change.
		if err := s.continueBatch(r, u, row, direction, "", res); err != nil {
			return nil, err
		}
		return res, nil
	}
	before := s.currentHistoryContent(ctx, row)
	// Claimed first: of two that picked the same row, one applies it.
	at := time.Now().UTC().Truncate(time.Millisecond)
	sel, taken, released := bson.M{"_id": eq(docString(row, "_id")), "undone": false, "superseded": bson.M{"$ne": true}},
		bson.M{"undone": true, "undoneAt": at}, bson.M{"undone": false, "undoneAt": nil}
	if direction == "redo" {
		sel["undone"] = true
		taken, released = bson.M{"undone": false, "undoneAt": nil}, bson.M{"undone": true, "undoneAt": row["undoneAt"]}
	}
	res, err := s.db.Collection("changeHistory").UpdateOne(ctx, sel, bson.M{"$set": taken})
	if err != nil || res.ModifiedCount == 0 {
		return map[string]any{key: false, "reason": "conflict"}, nil
	}
	var applied bool
	if docString(row, "entityType") == "rule" {
		applied, err = s.applyRuleHistory(ctx, u, row, direction)
	} else {
		applied, err = s.replayHistoryRow(ctx, u, row, direction)
	}
	if err != nil || !applied {
		back := bson.M{"_id": eq(docString(row, "_id"))}
		for k, v := range taken {
			back[k] = v
		}
		_, _ = s.db.Collection("changeHistory").UpdateOne(ctx, back, bson.M{"$set": released})
		if err != nil {
			return nil, err
		}
		return map[string]any{key: false, "reason": "not-applicable"}, nil
	}
	// The reversal itself, in the timeline and out of the stack.
	s.recordHistory(ctx, historyChange{BoardID: boardID, SwimlaneID: row["swimlaneId"], ListID: row["listId"], CardID: row["cardId"],
		EntityType: docString(row, "entityType"), EntityID: docString(row, "entityId"), Group: docString(row, "group"), ChangeType: "restored",
		PreviousContent: before, NewContent: s.currentHistoryContent(ctx, row), UserID: u.ID, RestoredFromID: docString(row, "_id"),
		RestoredByUserID: u.ID, IsCheckpoint: true, Source: boardLabelHistoryWebSource(row)})
	return map[string]any{key: true, "entityType": row["entityType"], "entityId": row["entityId"], "group": row["group"]}, nil
}

func (s *Server) historyMethods() map[string]methodFunc {
	reverse := func(direction string) methodFunc {
		return func(r *http.Request, u *User, args []json.RawMessage) (any, error) {
			boardID, err := stringArg(args, 0)
			if err != nil {
				return nil, err
			}
			// check(requestId, Match.Maybe(String)).
			var requestID *string
			if v, given := scrumArg(args, 1); given && v != nil {
				id, ok := v.(string)
				if !ok {
					return nil, &methodError{"Match.Error", "Expected string"}
				}
				requestID = &id
			}
			return s.reverseLast(r, u, boardID, direction, requestID)
		}
	}
	return map[string]methodFunc{
		"lists.softRemove":       s.methodListSoftRemove,
		"changeHistory.undoLast": reverse("undo"),
		"changeHistory.redoLast": reverse("redo"),
		"changeHistory.page":     s.methodHistoryPage,
		"changeHistory.restore":  s.methodHistoryRestore,
	}
}

// applyCardPosition is applyCardContent's position: the card back on its
// board, swimlane and list, at its sort; to another board through the move
// that takes its comments, checklists and attachments along.
func (s *Server) applyCardPosition(ctx context.Context, u *User, row, content map[string]any, direction string) (bool, error) {
	var card bson.M
	if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(docString(row, "entityId"))}).Decode(&card) != nil {
		return false, nil
	}
	boardID, _ := content["boardId"].(string)
	if boardID == "" {
		boardID = docString(card, "boardId")
	}
	lane, _ := content["swimlaneId"].(string)
	list, _ := content["listId"].(string)
	if !validID(boardID) || !validID(list) {
		return false, nil
	}
	conflict := &methodError{"history-conflict", "The card moved after this History entry."}
	filter := bson.M{"_id": eq(docString(card, "_id")), "deletedAt": nil}
	for _, field := range []string{"boardId", "swimlaneId", "listId", "sort", "lastMoveReason"} {
		filter[field] = bson.M{"$eq": card[field]}
	}
	if direction != "restore" {
		side := "previousContent"
		if direction == "undo" {
			side = "newContent"
		}
		expected, _ := row[side].(map[string]any)
		for _, field := range []string{"boardId", "swimlaneId", "listId", "lastMoveReason"} {
			if _, present := expected[field]; present && docString(card, field) != docString(expected, field) {
				return false, conflict
			}
		}
		if value, present := expected["sort"]; present &&
			(canonical(plain(card["sort"])) != canonical(plain(value))) {
			return false, conflict
		}
	}
	set := bson.M{} // the $set below
	set["swimlaneId"], set["listId"] = lane, list
	if v, ok := content["sort"].(float64); ok {
		set["sort"] = v
	}
	if r, ok := content["lastMoveReason"].(string); ok {
		set["lastMoveReason"] = r
	}
	if boardID == docString(card, "boardId") && list != docString(card, "listId") {
		set["listEnteredAt"] = time.Now().UTC()
	}
	if boardID != docString(card, "boardId") {
		from, fromErr := s.boardFor(ctx, docString(card, "boardId"), u)
		to, toErr := s.boardFor(ctx, boardID, u)
		if fromErr != nil || toErr != nil || !from.Writable(u, "write", nil) || !to.Writable(u, "write", nil) {
			return false, &methodError{"not-authorized", "You cannot move this card between these boards."}
		}
		live := bson.M{"boardId": eq(boardID), "archived": bson.M{"$ne": true}, "deletedAt": nil}
		for coll, id := range map[string]string{"lists": list, "swimlanes": lane} {
			live["_id"] = eq(id)
			if !validID(id) || s.db.Collection(coll).FindOne(ctx, live).Err() != nil {
				return false, &methodError{"history-conflict", "The saved destination is unavailable."}
			}
		}
		if s.refuseInList(ctx, from, docString(card, "listId"), u, "moveCard", "list-locked:move-out") ||
			s.refuseInList(ctx, to, list, u, "moveCard", "list-locked:move-into") {
			return false, &methodError{"not-authorized", "This list does not allow the move."}
		}
		reason, _ := content["lastMoveReason"].(string)
		move, err := s.crossBoardMoveFields(ctx, u, card, from, to, lane, list, &reason)
		if err != nil {
			return false, err
		}
		for field, value := range set {
			move[field] = value
		}
		res, err := s.db.Collection("cards").UpdateOne(ctx,
			filter, bson.M{"$set": move})
		if err != nil {
			return false, err
		}
		if res.MatchedCount != 1 {
			return false, conflict
		}
		s.finishCrossBoardMove(ctx, u, card, from, to, lane, list, reason)
		s.hub.publish(from.ID, "board-changed")
		s.hub.publish(to.ID, "board-changed")
		return true, nil
	}
	res, err := s.db.Collection("cards").UpdateOne(ctx, filter, bson.M{"$set": set})
	if err != nil {
		return false, err
	}
	if res.MatchedCount != 1 {
		return false, conflict
	}
	s.hub.publish(boardID, "board-changed")
	return true, nil
}

func cardHistoryDefault(field string) (any, bool) {
	switch field {
	case "receivedAt", "startAt", "dueAt", "endAt", "spentTime":
		return nil, true
	case "isOvertime", "dueComplete", "showListOnMinicard":
		return false, true
	case "recurrenceInterval":
		return "none", true
	}
	return nil, false
}

// Keep the comparison in the write so a concurrent edit cannot slip
// between reading the card and undoing or redoing its change.
func guardCardHistoryValue(filter bson.M, row map[string]any, direction, field string, target any) bool {
	if row["group"] != historyGroupFor("card", field) {
		return false
	}
	valid := func(value any) bool {
		switch field {
		case "isOvertime", "dueComplete", "showListOnMinicard":
			_, ok := value.(bool)
			return ok
		case "recurrenceInterval":
			interval, ok := value.(string)
			return ok && validChecklistResetInterval(interval)
		case "spentTime":
			n := historyNumber(value)
			return value == nil || (n >= 0 && !math.IsInf(n, 0))
		default:
			_, ok := value.(time.Time)
			return ok || value == nil
		}
	}
	if !valid(target) {
		return false
	}
	filter["boardId"] = eq(docString(row, "boardId"))
	filter["deletedAt"] = nil
	if direction == "restore" {
		return true
	}
	side, empty := "previousContent", "added"
	if direction == "undo" {
		side, empty = "newContent", "removed"
	}
	snapshot, _ := row[side].(map[string]any)
	expected, ok := historyValue(snapshot)
	if row[side] == nil && row["changeType"] == empty {
		expected, ok = cardHistoryDefault(field)
	} else if snapshot["field"] != field {
		return false
	}
	if !ok || !valid(expected) {
		return false
	}
	if expected == nil {
		filter[field] = nil
	} else if expected == false || expected == "none" {
		filter[field] = bson.M{"$in": bson.A{nil, expected}}
	} else {
		filter[field] = historyLiteral(expected)
	}
	return true
}

// A WIP limit has a numeric value and two boolean flags. Check both
// snapshots before building the comparison or the replacement.
func historyWIPOperand(key string, value any) (any, bool) {
	switch key {
	case "enabled", "soft":
		flag, ok := value.(bool)
		return flag, ok
	case "value":
		n, ok := toFloat(value)
		return n, ok && !math.IsNaN(n) && !math.IsInf(n, 0)
	}
	return nil, false
}

func listWipHistoryRow(row map[string]any) bool {
	if docString(row, "entityType") != "list" {
		return false
	}
	for _, side := range []string{"previousContent", "newContent"} {
		content, _ := row[side].(map[string]any)
		if docString(content, "field") == "wipLimit" {
			return true
		}
	}
	return false
}

// requireHistoryRowAccess is WeKan's: a row the caller may read
// (historyReadScope), its card one they may edit where it is NOW, and the
// board on the row one they may write. A row's board is the one it was
// recorded on; a card moved since to a board the caller cannot reach is not
// written through History.
func commentLifecycleHistoryRow(row map[string]any) bool {
	return docString(row, "entityType") == "comment" && docString(row, "group") == "comments" &&
		(docString(row, "changeType") == "added" || docString(row, "changeType") == "removed")
}

func removedCommentHistoryRow(row map[string]any) bool {
	return docString(row, "entityType") == "comment" && docString(row, "group") == "comments" &&
		docString(row, "changeType") == "removed"
}

func (s *Server) requireCommentLifecycleAccess(ctx context.Context, u *User, row map[string]any) error {
	side := "previousContent"
	if docString(row, "changeType") == "added" {
		side = "newContent"
	}
	content, _ := row[side].(map[string]any)
	comment, _ := content["document"].(map[string]any)
	return s.requireCommentAuthor(ctx, u, row, comment)
}

func (s *Server) replayCommentText(ctx context.Context, u *User, row map[string]any, direction string) (bool, error) {
	boardID, cardID := docString(row, "boardId"), docString(row, "cardId")
	if row["group"] != "comments" || !validID(cardID) {
		return false, nil
	}
	target, source := "newContent", "previousContent"
	if direction == "undo" {
		target, source = source, target
	}
	content, _ := row[target].(map[string]any)
	text, ok := content["value"].(string)
	if content["field"] != "text" || !ok || strings.TrimSpace(text) == "" || strings.ContainsRune(text, 0) {
		return false, nil
	}
	filter := bson.M{"_id": eq(docString(row, "entityId")), "boardId": eq(boardID), "cardId": eq(cardID)}
	comment := s.findDoc(ctx, "card_comments", filter)
	if comment == nil {
		return false, nil
	}
	if err := s.requireCommentAuthor(ctx, u, row, comment); err != nil {
		return false, err
	}
	current, ok := comment["text"].(string)
	if !ok {
		return false, nil
	}
	if direction != "restore" {
		expected, _ := row[source].(map[string]any)
		if expected["field"] != "text" || expected["value"] != current {
			return false, nil
		}
	}
	filter["userId"] = eq(docString(comment, "userId"))
	filter["text"] = eq(current)
	result, err := s.db.Collection("card_comments").UpdateOne(ctx, filter, bson.M{"$set": bson.M{"text": text, "modifiedAt": time.Now().UTC()}})
	if err != nil || result.MatchedCount == 0 {
		return false, nil
	}
	s.hub.publish(boardID, "board-changed")
	return true, nil
}

func (s *Server) requireCommentAuthor(ctx context.Context, u *User, row, comment map[string]any) error {
	if docString(comment, "userId") == u.ID {
		return nil
	}
	boardID := docString(row, "boardId")
	board, err := s.boardFor(ctx, boardID, u)
	raw := s.findDoc(ctx, "boards", bson.M{"_id": eq(boardID)})
	if err != nil || !board.AdminOf(u.ID) || raw["restrictCommentEditing"] == true {
		return &methodError{"not-authorized", "You cannot change this comment."}
	}
	return nil
}

func (s *Server) replayCommentLifecycle(ctx context.Context, row, content map[string]any, remove, added bool) bool {
	doc, ok := content["document"].(map[string]any)
	if !ok {
		return false
	}
	id, boardID, cardID := docString(row, "entityId"), docString(row, "boardId"), docString(row, "cardId")
	author, text := docString(doc, "userId"), docString(doc, "text")
	if !validID(id) || !validID(cardID) || author == "" || text == "" ||
		docString(doc, "_id") != id || docString(doc, "boardId") != boardID || docString(doc, "cardId") != cardID {
		return false
	}
	if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID), "boardId": eq(boardID), "deletedAt": nil}).Err() != nil {
		return false
	}
	restored := bson.M{"_id": id, "boardId": boardID, "cardId": cardID, "userId": author, "text": text} // document, not a filter
	if parent := docString(doc, "parentId"); parent != "" {
		restored["parentId"] = parent
	}
	for _, field := range []string{"createdAt", "modifiedAt"} {
		if stamp, err := time.Parse(time.RFC3339Nano, docString(doc, field)); err == nil {
			restored[field] = stamp.UTC()
		}
	}
	if remove {
		if added && s.findDoc(ctx, "card_comments", bson.M{"boardId": eq(boardID), "cardId": eq(cardID), "parentId": eq(id)}) != nil {
			return false
		}
		filter := bson.M{"_id": eq(id), "boardId": eq(boardID), "cardId": eq(cardID),
			"userId": eq(author), "text": eq(text)}
		for _, field := range []string{"parentId", "createdAt", "modifiedAt"} {
			filter[field] = historyLiteral(restored[field])
		}
		result, err := s.db.Collection("card_comments").DeleteOne(ctx, filter)
		return err == nil && result.DeletedCount == 1
	}
	_, err := s.db.Collection("card_comments").InsertOne(ctx, restored)
	return err == nil
}

func (s *Server) replayChecklistLifecycle(ctx context.Context, row, content map[string]any, remove, added bool) bool {
	doc, _ := content["document"].(map[string]any)
	id, boardID, cardID := docString(row, "entityId"), docString(row, "boardId"), docString(row, "cardId")
	if !validID(id) || !validID(boardID) || !validID(cardID) ||
		docString(doc, "_id") != id || docString(doc, "cardId") != cardID {
		return false
	}
	if source := docString(doc, "boardId"); source != "" && source != boardID {
		return false
	}
	checklist := checklistRestoreDocument(doc, id, boardID, cardID)
	savedItems, ok := doc["items"].([]any)
	if checklist == nil || (!added && !ok) || s.findDoc(ctx, "cards", bson.M{"_id": eq(cardID), "boardId": eq(boardID), "deletedAt": nil}) == nil ||
		(!remove && s.findDoc(ctx, "checklists", bson.M{"_id": eq(id)}) != nil) {
		return false
	}
	for _, field := range []string{"hideCheckedChecklistItems", "hideAllChecklistItems", "showChecklistAtMinicard"} {
		checklist[field] = doc[field] == true
	}
	if interval := docString(doc, "resetInterval"); interval != "" {
		checklist["resetInterval"] = interval
	}
	for _, field := range []string{"finishedAt", "lastResetAt"} {
		if stamp, err := time.Parse(time.RFC3339Nano, docString(doc, field)); err == nil {
			checklist[field] = stamp.UTC()
		}
	}
	var board Board
	_ = s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(boardID)}).Decode(&board)
	items := make([]bson.M, 0, len(savedItems))
	for _, raw := range savedItems {
		saved, _ := raw.(map[string]any)
		itemID := docString(saved, "_id")
		item := checklistRestoreDocument(saved, itemID, boardID, cardID)
		source := docString(saved, "boardId")
		if !validID(itemID) || item == nil || docString(saved, "cardId") != cardID ||
			docString(saved, "checklistId") != id || (source != "" && source != boardID) {
			return false
		}
		item["checklistId"], item["isFinished"] = id, saved["isFinished"] == true
		if assignee := docString(saved, "assigneeId"); validID(assignee) && board.MemberOf(assignee) {
			item["assigneeId"] = assignee
		}
		items = append(items, item)
	}
	if remove {
		return s.removeChecklistFromHistory(ctx, checklist, items, added && docString(doc, "boardId") == "")
	}
	// Insert the checklist last so readers cannot see a partially restored checklist.
	coll := s.db.Collection("checklistItems")
	inserted := make(bson.A, 0, len(items))
	complete := false
	defer func() {
		if !complete && len(inserted) != 0 {
			_, _ = coll.DeleteMany(context.WithoutCancel(ctx), bson.M{"_id": dbIn(inserted), "checklistId": eq(id)})
		}
	}()
	for _, item := range items {
		if _, err := coll.InsertOne(ctx, item); err != nil {
			return false
		}
		inserted = append(inserted, item["_id"])
	}
	_, err := s.db.Collection("checklists").InsertOne(ctx, checklist)
	complete = err == nil
	return complete
}

// Replay compares scalar fields, including null for absent optional fields.
// Never pass a snapshot document, array or BSON operator through to a query.
// An unsupported value must match nothing, even on a document missing the field.
func historyLiteral(value any) bson.M {
	switch v := value.(type) {
	case time.Time:
		return bson.M{"$eq": bson.NewDateTimeFromTime(v)}
	case bson.DateTime:
		return bson.M{"$eq": v.Time()}
	case int:
		return bson.M{"$eq": v}
	case int32:
		return bson.M{"$eq": v}
	case int64:
		return bson.M{"$eq": v}
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			return bson.M{"$eq": v}
		}
	default:
		if scalar, ok := historyScalar(value); ok {
			return bson.M{"$eq": scalar}
		}
	}
	return bson.M{"$in": bson.A{}}
}

// Match only the fields reconstructed by checklistRestoreDocument.
// modifiedAt is regenerated on restore and cannot identify the original.
func checklistReplayFilter(doc bson.M) bson.M {
	return bson.M{
		"_id": eq(docString(doc, "_id")), "boardId": eq(docString(doc, "boardId")),
		"cardId": eq(docString(doc, "cardId")), "title": eq(docString(doc, "title")),
		"sort": historyLiteral(doc["sort"]), "createdAt": historyLiteral(doc["createdAt"]),
		"dueAt": historyLiteral(doc["dueAt"]),
	}
}

func (s *Server) removeChecklistFromHistory(ctx context.Context, checklist bson.M, items []bson.M, legacyBoard bool) bool {
	itemsCollection := s.db.Collection("checklistItems")
	scope := bson.M{"checklistId": eq(docString(checklist, "_id"))}
	count, err := itemsCollection.CountDocuments(ctx, scope)
	if err != nil || count != int64(len(items)) {
		return false
	}
	filters := make([]bson.M, 0, len(items))
	for _, item := range items {
		filter := checklistReplayFilter(item)
		filter["checklistId"] = eq(docString(item, "checklistId"))
		filter["isFinished"] = historyLiteral(item["isFinished"])
		filter["assigneeId"] = historyLiteral(item["assigneeId"])
		if itemsCollection.FindOne(ctx, filter).Err() != nil {
			return false
		}
		filters = append(filters, filter)
	}
	checklists := s.db.Collection("checklists")
	filter := checklistReplayFilter(checklist)
	filter["finishedAt"] = historyLiteral(checklist["finishedAt"])
	filter["resetInterval"] = historyLiteral(checklist["resetInterval"])
	filter["lastResetAt"] = historyLiteral(checklist["lastResetAt"])
	if legacyBoard {
		filter["boardId"] = bson.M{"$in": bson.A{queryText(docString(checklist, "boardId")), nil}}
	}
	for _, field := range []string{"hideCheckedChecklistItems", "hideAllChecklistItems", "showChecklistAtMinicard"} {
		filter[field] = historyLiteral(checklist[field])
		if checklist[field] == false {
			filter[field] = bson.M{"$in": bson.A{false, nil}}
		}
	}
	var removed bson.M
	if err := checklists.FindOneAndDelete(ctx, filter).Decode(&removed); err != nil {
		return false
	}
	// The stores used by Weddy do not all support multi-document transactions.
	// Keep any concurrently changed item and put back the documents already removed.
	deleted := make([]bson.M, 0, len(filters))
	complete := false
	defer func() {
		if complete {
			return
		}
		recovery := context.WithoutCancel(ctx)
		for _, prior := range deleted {
			_, _ = itemsCollection.InsertOne(recovery, prior)
		}
		_, _ = checklists.InsertOne(recovery, removed)
	}()
	for _, filter := range filters {
		var item bson.M
		if err := itemsCollection.FindOneAndDelete(ctx, filter).Decode(&item); err != nil {
			return false
		}
		deleted = append(deleted, item)
	}
	count, err = itemsCollection.CountDocuments(ctx, scope)
	complete = err == nil && count == 0
	return complete
}

func checklistRestoreDocument(saved map[string]any, id, boardID, cardID string) bson.M {
	title := docString(saved, "title")
	sort, ok := toFloat(saved["sort"])
	if strings.TrimSpace(title) == "" || !ok || math.IsNaN(sort) || math.IsInf(sort, 0) {
		return nil
	}
	doc := bson.M{"_id": id, "boardId": boardID, "cardId": cardID, "title": title, "sort": sort, "modifiedAt": time.Now().UTC()} // document, not a filter
	for _, field := range []string{"createdAt", "dueAt"} {
		if stamp, err := time.Parse(time.RFC3339Nano, docString(saved, field)); err == nil {
			doc[field] = stamp.UTC()
		}
	}
	return doc
}

func (s *Server) replayChecklistItemLifecycle(ctx context.Context, row, content map[string]any, remove, added bool) bool {
	doc, _ := content["document"].(map[string]any)
	id, boardID, cardID := docString(row, "entityId"), docString(row, "boardId"), docString(row, "cardId")
	checklistID, title := docString(doc, "checklistId"), docString(doc, "title")
	if !validID(id) || !validID(boardID) || !validID(cardID) || !validID(checklistID) || strings.TrimSpace(title) == "" ||
		docString(doc, "_id") != id || docString(doc, "cardId") != cardID {
		return false
	}
	if source := docString(doc, "boardId"); source != "" && source != boardID {
		return false
	}
	if s.findDoc(ctx, "cards", bson.M{"_id": eq(cardID), "boardId": eq(boardID), "deletedAt": nil}) == nil ||
		s.findDoc(ctx, "checklists", bson.M{"_id": eq(checklistID), "cardId": eq(cardID), "boardId": bson.M{"$in": bson.A{queryText(boardID), nil}}}) == nil {
		return false
	}
	sort, ok := toFloat(doc["sort"])
	if !ok || math.IsNaN(sort) || math.IsInf(sort, 0) {
		return false
	}
	item := bson.M{"_id": id, "boardId": boardID, "cardId": cardID, "checklistId": checklistID, // document, not a filter
		"title": title, "sort": sort, "isFinished": doc["isFinished"] == true, "modifiedAt": time.Now().UTC()}
	for _, field := range []string{"createdAt", "dueAt"} {
		if stamp, err := time.Parse(time.RFC3339Nano, docString(doc, field)); err == nil {
			item[field] = stamp.UTC()
		}
	}
	if assignee := docString(doc, "assigneeId"); validID(assignee) {
		var board Board
		if s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(boardID)}).Decode(&board) == nil && board.MemberOf(assignee) {
			item["assigneeId"] = assignee
		}
	}
	if remove {
		filter := bson.M{"_id": eq(id), "boardId": eq(boardID), "cardId": eq(cardID), "checklistId": eq(checklistID),
			"title": eq(title), "sort": sort}
		if added && docString(doc, "boardId") == "" {
			filter["boardId"] = bson.M{"$in": bson.A{queryText(boardID), nil}}
		}
		if item["isFinished"] == true {
			filter["isFinished"] = true
		} else {
			filter["isFinished"] = bson.M{"$in": bson.A{false, nil}}
		}
		for _, field := range []string{"createdAt", "dueAt", "assigneeId"} {
			filter[field] = historyLiteral(item[field])
		}
		result, err := s.db.Collection("checklistItems").DeleteOne(ctx, filter)
		return err == nil && result.DeletedCount == 1
	}
	_, err := s.db.Collection("checklistItems").InsertOne(ctx, item)
	return err == nil
}

func (s *Server) replayBoardBackground(ctx context.Context, u *User, row map[string]any, direction string) (bool, error) {
	boardID := docString(row, "boardId")
	if docString(row, "entityType") != "board" || docString(row, "group") != "attachments" ||
		docString(row, "entityId") != boardID {
		return false, nil
	}
	board, err := s.historyBoardWrite(ctx, u, boardID)
	if err != nil {
		return false, err
	}
	if !board.AdminOf(u.ID) {
		return false, &methodError{"not-authorized", "Only a board admin can change the background."}
	}
	before, _ := row["previousContent"].(map[string]any)
	after, _ := row["newContent"].(map[string]any)
	if direction == "undo" {
		before, after = after, before
	}
	expected, expectedOK := before["value"].(string)
	target, targetOK := after["value"].(string)
	if before["field"] != "backgroundImageURL" || after["field"] != "backgroundImageURL" || !expectedOK || !targetOK ||
		(direction != "restore" && expected != board.BackgroundImageURL) || target == board.BackgroundImageURL {
		return false, nil
	}
	id := ""
	if target != "" {
		var ok bool
		id, ok = strings.CutPrefix(target, "/cdn/storage/attachments/")
		var image Attachment
		if !ok || !validID(id) || s.db.Collection("attachments").FindOne(ctx, bson.M{"_id": eq(id),
			"meta.boardId": eq(boardID), "deletedAt": nil}).Decode(&image) != nil || image.PreviewKind() != "image" {
			return false, nil
		}
	}
	filter := bson.M{"_id": eq(boardID)}
	if board.BackgroundImageURL == "" {
		filter["backgroundImageURL"] = bson.M{"$in": bson.A{nil, ""}}
	} else {
		filter["backgroundImageURL"] = eq(board.BackgroundImageURL)
	}
	result, err := s.db.Collection("boards").UpdateOne(ctx, filter,
		bson.M{"$set": bson.M{"backgroundImageURL": target, "backgroundImageId": id}})
	return err == nil && result.ModifiedCount == 1, err
}

func (s *Server) replayVotingField(ctx context.Context, u *User, row map[string]any, direction, field string) (bool, error) {
	cardID, boardID := docString(row, "entityId"), docString(row, "boardId")
	if docString(row, "entityType") != "card" || docString(row, "group") != "customFields" || !validID(cardID) {
		return false, nil
	}
	board, err := s.historyBoardWrite(ctx, u, boardID)
	if err != nil {
		return false, err
	}
	filter := bson.M{"_id": eq(cardID), "boardId": eq(boardID), "archived": bson.M{"$ne": true}, "deletedAt": nil}
	var card Card
	if s.db.Collection("cards").FindOne(ctx, filter).Decode(&card) != nil {
		return false, nil
	}
	if !board.WritableIn(ctx, s, u, "write", &card) {
		return false, &methodError{"not-authorized", "You cannot change this vote."}
	}
	deadline := strings.HasSuffix(field, ".end")
	key := votingHistoryKey(row, field)
	normalize := func(value any) (any, bool) {
		if key == "question" {
			if value == nil {
				return nil, true
			}
			if _, ok := value.(bool); field == "poker" && (ok || value == nil) {
				return value, true
			}
			question, ok := value.(string)
			return question, ok && !strings.ContainsRune(question, 0)
		}
		if value == nil {
			return nil, true
		}
		estimate := historyNumber(value)
		return estimate, !math.IsNaN(estimate) && !math.IsInf(estimate, 0)
	}
	read := func(side string) (any, bool) {
		snapshot, _ := row[side].(map[string]any)
		if deadline {
			if snapshot["field"] != field {
				return nil, false
			}
			value, ok := historyValue(snapshot)
			if value == nil && ok {
				return nil, true
			}
			date, ok := value.(time.Time)
			return date, ok
		}
		value, _ := snapshot["value"].(map[string]any)
		if snapshot["field"] != field || value == nil {
			return nil, false
		}
		property, exists := value[key]
		if !exists {
			return nil, false
		}
		return normalize(property)
	}
	before, beforeOK := read("previousContent")
	after, afterOK := read("newContent")
	if direction == "undo" {
		before, after = after, before
		beforeOK, afterOK = afterOK, beforeOK
	}
	if !beforeOK || !afterOK || before == after {
		return false, nil
	}
	var path string
	switch field {
	case "vote.end":
		path = "vote.end"
	case "poker.end":
		path = "poker.end"
	case "vote":
		path = "vote.question"
	case "poker":
		path = "poker.question"
		if key == "estimation" {
			path = "poker.estimation"
		}
	default:
		return false, nil
	}
	filter[path] = historyLiteral(before)
	update := bson.M{"$set": bson.M{path: after}}
	if after == nil {
		update = bson.M{"$unset": bson.M{path: ""}}
	}
	result, err := s.db.Collection("cards").UpdateOne(ctx, filter, update)
	return err == nil && result.ModifiedCount == 1, err
}

func (s *Server) replayCardCover(ctx context.Context, u *User, row map[string]any, direction string) (bool, error) {
	cardID, boardID := docString(row, "entityId"), docString(row, "boardId")
	if docString(row, "entityType") != "card" || docString(row, "group") != "attachments" || !validID(cardID) {
		return false, nil
	}
	board, err := s.historyBoardWrite(ctx, u, boardID)
	if err != nil {
		return false, err
	}
	scope := bson.M{"_id": eq(cardID), "boardId": eq(boardID), "deletedAt": nil, "archived": bson.M{"$ne": true}}
	var card Card
	if s.db.Collection("cards").FindOne(ctx, scope).Decode(&card) != nil {
		return false, nil
	}
	if !board.WritableIn(ctx, s, u, "write", &card) {
		return false, &methodError{"not-authorized", "You cannot change this card cover."}
	}
	before, _ := row["previousContent"].(map[string]any)
	after, _ := row["newContent"].(map[string]any)
	if direction == "undo" {
		before, after = after, before
	}
	expected, expectedOK := before["value"].(string)
	cover, coverOK := after["value"].(string)
	if before["field"] != "coverId" || after["field"] != "coverId" || !expectedOK || !coverOK ||
		(direction != "restore" && expected != card.CoverID) || cover == card.CoverID {
		return false, nil
	}
	if cover != "" {
		var image Attachment
		if !validID(cover) || s.db.Collection("attachments").FindOne(ctx, bson.M{"_id": eq(cover),
			"meta.cardId": eq(cardID), "meta.boardId": eq(boardID), "deletedAt": nil}).Decode(&image) != nil ||
			image.PreviewKind() != "image" {
			return false, nil
		}
	}
	if card.CoverID == "" {
		scope["coverId"] = bson.M{"$in": bson.A{nil, ""}}
	} else {
		scope["coverId"] = eq(card.CoverID)
	}
	update := bson.M{"$set": bson.M{"coverId": cover}}
	if cover == "" {
		update = bson.M{"$unset": bson.M{"coverId": ""}}
	}
	result, err := s.db.Collection("cards").UpdateOne(ctx, scope, update)
	return err == nil && result.ModifiedCount == 1, err
}

func (s *Server) replayChecklistCard(ctx context.Context, u *User, row map[string]any, direction string) (bool, error) {
	id, boardID := docString(row, "entityId"), docString(row, "boardId")
	if docString(row, "entityType") != "checklist" || docString(row, "group") != "checklists" || !validID(id) {
		return false, nil
	}
	board, err := s.historyBoardWrite(ctx, u, boardID)
	if err != nil {
		return false, err
	}
	cards := make([]string, 0, 2)
	for _, side := range []string{"previousContent", "newContent"} {
		snapshot, _ := row[side].(map[string]any)
		cardID := docString(snapshot, "value")
		if docString(snapshot, "field") != "checklistCard" || !validID(cardID) {
			return false, nil
		}
		var card Card
		if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID), "boardId": eq(boardID), "deletedAt": nil,
			"archived": bson.M{"$ne": true}}).Decode(&card) != nil {
			return false, nil
		}
		if !board.WritableIn(ctx, s, u, "write", &card) {
			return false, &methodError{"not-authorized", "You cannot change both cards."}
		}
		cards = append(cards, cardID)
	}
	from, to := cards[0], cards[1]
	if direction == "undo" {
		from, to = to, from
	}
	return s.transferChecklist(ctx, id, boardID, from, boardID, to)
}

func (s *Server) replayChecklistItemPosition(ctx context.Context, u *User, row map[string]any, direction string) (bool, error) {
	if docString(row, "entityType") != "checklistItem" || docString(row, "group") != "checklists" ||
		!validID(docString(row, "entityId")) {
		return false, nil
	}
	boardID := docString(row, "boardId")
	board, err := s.historyBoardWrite(ctx, u, boardID)
	if err != nil {
		return false, err
	}
	type position struct {
		cardID, checklistID string
		sort                float64
	}
	var positions [2]position
	for index, side := range [2]string{"previousContent", "newContent"} {
		snapshot, _ := row[side].(map[string]any)
		location, _ := snapshot["value"].(map[string]any)
		cardID, checklistID := docString(location, "cardId"), docString(location, "checklistId")
		sort, ok := toFloat(location["sort"])
		if snapshot["field"] != "checklistPosition" || !validID(cardID) || !validID(checklistID) ||
			!ok || math.IsNaN(sort) || math.IsInf(sort, 0) {
			return false, nil
		}
		var card Card
		if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID), "boardId": eq(boardID), "deletedAt": nil,
			"archived": bson.M{"$ne": true}}).Decode(&card) != nil || card.Type == "cardType-linkedCard" ||
			s.findDoc(ctx, "checklists", bson.M{"_id": eq(checklistID), "cardId": eq(cardID),
				"boardId": bson.M{"$in": bson.A{queryText(boardID), nil}}}) == nil {
			return false, nil
		}
		if !board.WritableIn(ctx, s, u, "write", &card) {
			return false, &methodError{"not-authorized", "You cannot change both checklists."}
		}
		positions[index] = position{cardID: cardID, checklistID: checklistID, sort: sort}
	}
	from, to := positions[0], positions[1]
	if direction == "undo" {
		from, to = to, from
	}
	filter := bson.M{"_id": eq(docString(row, "entityId")), "boardId": bson.M{"$in": bson.A{queryText(boardID), nil}},
		"cardId": eq(from.cardID), "checklistId": eq(from.checklistID), "sort": from.sort}
	update := bson.M{"cardId": to.cardID, "checklistId": to.checklistID, "sort": to.sort, "modifiedAt": time.Now().UTC()}
	result, err := s.db.Collection("checklistItems").UpdateOne(ctx, filter, bson.M{"$set": update})
	return err == nil && result.ModifiedCount == 1, err
}

func (s *Server) requireHistoryRowAccess(ctx context.Context, u *User, row map[string]any) error {
	denied := &methodError{"not-authorized", "This history entry is outside your current access."}
	hr := &historyReader{s: s, ctx: ctx, u: u, boards: map[string]*historyBoardScope{}}
	if !hr.readable(row) {
		return denied
	}
	if listWipHistoryRow(row) {
		list := s.findDoc(ctx, "lists", bson.M{"_id": eq(docString(row, "entityId")), "boardId": eq(docString(row, "boardId"))})
		if list == nil {
			return denied
		}
		board, err := s.boardFor(ctx, docString(row, "boardId"), u)
		if err != nil || !board.AdminOf(u.ID) {
			return denied
		}
	}
	cardID := docString(row, "cardId")
	if cardID == "" && docString(row, "entityType") == "card" {
		cardID = docString(row, "entityId")
	}
	if cardID != "" {
		var c Card
		if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID)}).Decode(&c) != nil {
			return denied
		}
		b, err := s.boardFor(ctx, c.BoardID, u)
		if err != nil || !b.Writable(u, "write", &c) {
			return &methodError{"not-authorized", "You cannot edit this card through History."}
		}
	}
	return nil
}

// methodHistoryRestore is changeHistory.restore(selected): the rows applied
// oldest first, each as the value its row shows, and each recorded twice -
// for whoever made the change and whoever restored it - in one batch.
func (s *Server) methodHistoryRestore(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	if len(args) < 1 {
		return nil, &methodError{"Match.Error", "Match failed"}
	}
	var ids []string
	var one string
	var set map[string]bool
	switch {
	case json.Unmarshal(args[0], &ids) == nil:
	case json.Unmarshal(args[0], &one) == nil:
		ids = []string{one}
	case json.Unmarshal(args[0], &set) == nil:
		for id, on := range set {
			if on {
				ids = append(ids, id)
			}
		}
	default:
		return nil, &methodError{"Match.Error", "Match failed"}
	}
	seen := map[string]bool{}
	clean := ids[:0]
	for _, id := range ids {
		if validID(id) && !seen[id] {
			seen[id] = true
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return map[string]any{"restored": 0, "skipped": 0}, nil
	}
	ctx := r.Context()
	ids2 := bson.A{}
	for _, id := range clean {
		ids2 = append(ids2, id)
	}
	cur, err := s.db.Collection("changeHistory").Find(ctx, bson.M{"_id": dbIn(ids2)}, options.Find().SetSort(bson.D{{Key: "createdAt", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var raws []bson.M
	_ = cur.All(ctx, &raws)
	batch := fmt.Sprintf("restore-%d-%s", time.Now().UnixMilli(), u.ID)
	restored, skipped := 0, 0
	for _, raw := range raws {
		row := plain(raw).(map[string]any)
		if _, err := s.historyBoardWrite(ctx, u, docString(row, "boardId")); err != nil {
			return nil, err
		}
		if err := s.requireHistoryIntegrity(r, u, row); err != nil {
			return nil, err
		}
		if err := s.requireHistoryRowAccess(ctx, u, row); err != nil {
			return nil, err
		}
		// A Scrum row's Restore writes its own restore rows (scrum_journal.go).
		if docString(row, "entityType") == "scrum" {
			if err := s.applyScrumHistoryJournaled(ctx, u, row, "restore", nil); err != nil {
				return nil, err
			}
			restored++
			continue
		}
		if removedCommentHistoryRow(row) {
			if err := s.requireCommentLifecycleAccess(ctx, u, row); err != nil {
				return nil, err
			}
		}
		displaced := s.currentHistoryContent(ctx, row)
		field := docString(historyViewContent(row), "field")
		voting := field == "vote" || field == "poker"
		if field == "vote.end" || field == "poker.end" {
			row["previousContent"] = displaced
		}
		if voting {
			key := votingHistoryKey(row, field)
			snapshot, _ := row["newContent"].(map[string]any)
			value, _ := snapshot["value"].(map[string]any)
			row["newContent"] = historyContent(field, map[string]any{key: value[key]}, true)
			row["previousContent"] = displaced
		}
		applied := false
		if docString(row, "entityType") == "rule" {
			ok, rerr := s.applyRuleHistory(ctx, u, row, "restore")
			if rerr != nil {
				return nil, rerr
			}
			applied = ok
		} else {
			var replayErr error
			applied, replayErr = s.replayHistoryRow(ctx, u, row, "restore")
			if replayErr != nil {
				return nil, replayErr
			}
		}
		if !applied {
			skipped++
			continue
		}
		restored++
		content := row["newContent"]
		if content == nil {
			content = row["previousContent"]
		}
		if voting || attachmentUploadHistoryRow(row) {
			content = s.currentHistoryContent(ctx, row)
		}
		if snapshot, ok := content.(map[string]any); ok && snapshot["archiveCascadeChild"] == true {
			copy := maps.Clone(snapshot)
			delete(copy, "archiveCascadeChild")
			content = copy
		}
		common := historyChange{BoardID: docString(row, "boardId"), SwimlaneID: row["swimlaneId"], ListID: row["listId"], CardID: row["cardId"],
			EntityType: docString(row, "entityType"), EntityID: docString(row, "entityId"), Group: docString(row, "group"), ChangeType: "restored", Source: boardLabelHistoryWebSource(row),
			PreviousContent: displaced, NewContent: content, BatchID: batch, RestoredFromID: docString(row, "_id"), RestoredByUserID: u.ID}
		if attachmentUploadHistoryRow(row) {
			common.Group = "lifecycle"
		}
		author := common
		author.UserID = docString(row, "userId")
		s.recordHistory(ctx, author)
		if author.UserID != u.ID {
			common.UserID = u.ID
			s.recordHistory(ctx, common)
		}
	}
	return map[string]any{"restored": restored, "skipped": skipped}, nil
}
