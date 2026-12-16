package web

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Lists and swimlanes archived, restored, copied and moved, and a card moved to
// another board, as Node.js WeKan does (server/models/lists.js,
// server/models/swimlanes.js, server/models/cards.js, models/cards.js move).
func (s *Server) apiLaneRoutes(m *http.ServeMux) {
	list := "/api/boards/{board}/lists/{list}"
	m.HandleFunc("POST "+list+"/archive", s.api(s.apiArchiveList(true)))
	m.HandleFunc("POST "+list+"/unarchive", s.api(s.apiArchiveList(false)))
	m.HandleFunc("POST "+list+"/copy", s.api(s.apiCopyList))
	m.HandleFunc("POST "+list+"/move", s.api(s.apiMoveList))
	sw := "/api/boards/{board}/swimlanes/{swimlane}"
	m.HandleFunc("POST "+sw+"/copy", s.api(s.apiCopySwimlane))
	m.HandleFunc("POST "+sw+"/move", s.api(s.apiMoveSwimlane))
}

// computeSortForIndex is WeKan's: the sort that puts an item at a 0-based
// position among siblings sorted by sort.
func computeSortForIndex(siblings []float64, position int) float64 {
	if len(siblings) == 0 {
		return 0
	}
	switch {
	case position <= 0:
		return siblings[0] - 1
	case position >= len(siblings):
		return siblings[len(siblings)-1] + 1
	}
	return (siblings[position-1] + siblings[position]) / 2
}

// reposition puts a list or swimlane at a 0-based position of its board.
func (s *Server) reposition(ctx context.Context, coll, id, boardID string, position *float64) {
	if position == nil {
		return
	}
	cur, err := s.db.Collection(coll).Find(ctx, bson.M{"boardId": eq(boardID), "archived": false},
		options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	if err != nil {
		return
	}
	var docs []struct {
		ID   string  `bson:"_id"`
		Sort float64 `bson:"sort"`
	}
	_ = cur.All(ctx, &docs)
	sorts := []float64{}
	for _, d := range docs {
		if d.ID != id { // the siblings, not the item itself
			sorts = append(sorts, d.Sort)
		}
	}
	_, _ = s.db.Collection(coll).UpdateOne(ctx, bson.M{"_id": eq(id)},
		bson.M{"$set": bson.M{"sort": computeSortForIndex(sorts, int(math.Floor(*position)))}})
}

// writableBoard is a destination board the caller may write, by its id from a request.
func (s *Server) writableBoard(ctx context.Context, id string, u *User) *Board {
	b, err := s.boardFor(ctx, id, u)
	if err != nil || !b.Writable(u, "write", nil) {
		return nil
	}
	return b
}

// crossBoardLabels is WeKan's planCrossBoardLabels: a card's labels on another
// board are that board's labels of the same names; a missing one is created
// only by an admin of that board.
func crossBoardLabels(from, to *Board, labelIDs []string, canCreate bool) (mapped []string, create []Label) {
	byName := map[string]string{}
	for _, l := range to.Labels {
		if l.Name != "" {
			if _, ok := byName[l.Name]; !ok {
				byName[l.Name] = l.ID
			}
		}
	}
	mapped = []string{}
	for _, l := range from.Labels {
		if l.Name == "" || !slices.Contains(labelIDs, l.ID) {
			continue
		}
		if id, ok := byName[l.Name]; ok {
			if !slices.Contains(mapped, id) {
				mapped = append(mapped, id)
			}
		} else if canCreate {
			n := Label{ID: randomString(idAlphabet, 6), Name: l.Name, Color: l.Color}
			byName[l.Name] = n.ID
			create = append(create, n)
			mapped = append(mapped, n.ID)
		}
	}
	return mapped, create
}

// onBoard is a card's ids of one field that are active members of b.
func onBoard(b *Board, v any) bson.A {
	out := bson.A{}
	arr, _ := v.(bson.A)
	for _, e := range arr {
		if id, ok := e.(string); ok && b.MemberOf(id) {
			out = append(out, id)
		}
	}
	return out
}

// stringsOf is a stored list's strings: decoded (bson.A) or plain ([]any).
func stringsOf(v any) []string {
	out := []string{}
	arr, ok := v.(bson.A)
	if !ok {
		switch x := v.(type) {
		case []any:
			arr = x
		case []string:
			return append(out, x...)
		}
	}
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// boardFields keeps the custom field values of fields of the board (#6800).
func (s *Server) boardFields(ctx context.Context, boardID string, v any) bson.A {
	out := bson.A{}
	arr, _ := v.(bson.A)
	for _, e := range arr {
		d, _ := e.(bson.D)
		m := docMap(d)
		id, _ := m["_id"].(string)
		if id != "" && s.db.Collection("customFields").FindOne(ctx, bson.M{"_id": eq(id), "boardIds": eq(boardID)}).Err() == nil {
			out = append(out, bson.M{"_id": id, "value": m["value"]}) // inserted, not a filter
		}
	}
	return out
}

// topSort is the sort that puts a card on top of a list (WeKan's computeTopSort).
func (s *Server) topSort(ctx context.Context, boardID, listID string) float64 {
	var first struct {
		Sort float64 `bson:"sort"`
	}
	if s.db.Collection("cards").FindOne(ctx, bson.M{"boardId": eq(boardID), "listId": eq(listID), "archived": false},
		options.FindOne().SetSort(bson.D{{Key: "sort", Value: 1}})).Decode(&first) != nil {
		return 0
	}
	return first.Sort - 1
}

// crossBoardFields is what a card becomes on another board: its labels by name,
// a card number there, the custom fields of that board, the members and
// watchers who are members there.
func (s *Server) crossBoardFields(ctx context.Context, u *User, card bson.M, from, to *Board) (bson.M, error) {
	labels, create := crossBoardLabels(from, to, stringsOf(card["labelIds"]), to.AdminOf(u.ID) || u.IsAdmin)
	if len(create) > 0 {
		if _, err := s.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": to.ID}, bson.M{"$push": bson.M{"labels": bson.M{"$each": create}}}); err != nil {
			return nil, err
		}
		to.Labels = append(to.Labels, create...)
	}
	number, err := s.nextCardNumber(ctx, to.ID)
	if err != nil {
		return nil, err
	}
	return bson.M{"labelIds": labels, "cardNumber": number, "customFields": s.boardFields(ctx, to.ID, card["customFields"]),
		"members": onBoard(to, card["members"]), "watchers": onBoard(to, card["watchers"])}, nil
}

// moveCardTo moves a card to a list and swimlane of another board, on top of
// the list, and its comments, checklists and attachments with it (#6793).
func (s *Server) moveCardTo(ctx context.Context, u *User, card bson.M, from, to *Board, swimlaneID, listID string, reasons ...string) error {
	var reason *string
	if len(reasons) != 0 {
		reason = &reasons[0]
	}
	set, err := s.crossBoardMoveFields(ctx, u, card, from, to, swimlaneID, listID, reason)
	if err != nil {
		return err
	}
	id, _ := card["_id"].(string)
	if _, err := s.cardsUpdateOne(ctx, u.ID, bson.M{"_id": eq(id), "boardId": from.ID}, bson.M{"$set": set}); err != nil {
		return err
	}
	s.finishCrossBoardMove(ctx, u, card, from, to, swimlaneID, listID, docString(set, "lastMoveReason"))
	return nil
}

func (s *Server) crossBoardMoveFields(ctx context.Context, u *User, card bson.M, from, to *Board, swimlaneID, listID string, reason *string) (bson.M, error) {
	set, err := s.crossBoardFields(ctx, u, card, from, to)
	if err != nil {
		return nil, err
	}
	set["boardId"], set["swimlaneId"], set["listId"] = to.ID, swimlaneID, listID
	if docString(card, "listId") != listID {
		set["listEnteredAt"] = time.Now().UTC()
	}
	set["sort"], set["modifiedAt"] = s.topSort(ctx, to.ID, listID), time.Now().UTC()
	if reason != nil {
		set["lastMoveReason"] = *reason
	}
	// Its sprint and releases linked by name there, the rest of the board's
	// own dropped (movedScrumMetadata), never pointing at the board left.
	for k, v := range movedScrum(plain(card).(map[string]any), to.ID, s.scrumPlanningPair(ctx, from.ID, to.ID)) {
		set[k] = v
	}
	return set, nil
}

func (s *Server) finishCrossBoardMove(ctx context.Context, u *User, card bson.M, from, to *Board, swimlaneID, listID, reason string) {
	id, _ := card["_id"].(string)
	byCard := bson.M{"cardId": eq(id)}
	_, _ = s.db.Collection("card_comments").UpdateMany(ctx, byCard, bson.M{"$set": bson.M{"boardId": to.ID}})
	_, _ = s.db.Collection("checklists").UpdateMany(ctx, bson.M{"cardId": eq(id), "boardId": bson.M{"$exists": true}}, bson.M{"$set": bson.M{"boardId": to.ID}})
	_, _ = s.db.Collection("attachments").UpdateMany(ctx, bson.M{"meta.cardId": eq(id)},
		bson.M{"$set": bson.M{"meta.boardId": to.ID, "meta.swimlaneId": swimlaneID, "meta.listId": listID}})
	title, _ := card["title"].(string)
	s.activity(ctx, u.ID, "moveCard", bson.M{"boardId": to.ID, "cardId": id, "cardTitle": title, "listId": listID, // inserted, not a filter
		"swimlaneId": swimlaneID, "oldBoardId": from.ID, "oldListId": card["listId"], "oldSwimlaneId": card["swimlaneId"], "moveReason": reason})
}

// copyCardTo is WeKan's Card.copy: the whole card, on the list and swimlane of
// the board, with its checklists, attachments, the subtasks the copier may read
// and its comments.
func clearCardCopySyncState(card bson.M) {
	for _, key := range []string{
		"syncExternalId", "syncSourceType", "syncSourceKey", "syncLastSource",
		"jiraLabelBaseline", "plankaLabelBaseline", "msTodoLabelBaseline", "jiraRemoteLinks",
		"jiraIssueHistory", "jiraSyncedVoterIds", "openProjectTimeEntries", "openProjectTimeEntriesOmitted",
		"syncDependencyKeys", "notionSyncedMemberIds", "teamworkSyncedMemberIds", "asanaSyncedMemberIds",
		"clickupSyncedMemberIds", "linearSyncedMemberIds", "plankaSyncedMemberIds", "wrikeSyncedMemberIds",
		"mondaySyncedMemberIds", "repositorySyncedMemberIds", "taigaSyncedMemberIds", "kanboardSyncedMemberIds",
		"meistertaskSyncedMemberIds", "businessmapSyncedMemberIds", "plannerSyncedMemberIds", "fizzySyncedMemberIds",
		"redmineSyncedMemberIds", "basecampSyncedMemberIds", "planeSyncedMemberIds", "deckSyncedMemberIds",
		"todoistSyncedMemberIds", "kanbanflowSyncedMemberIds", "trelloSyncedMemberIds", "jiraSyncedMemberIds",
		"openProjectSyncedMemberIds", "openProjectSyncedWatcherIds", "syncParentId", "googleTaskOrderBaseline",
		"googleTaskParentBaseline", "syncClosedByWeKan", "syncTodoistOccurrence", "syncArchivedFromSourceAt",
		"syncMsTodoPreviousStatus",
	} {
		delete(card, key)
	}
}

func (s *Server) copyCardTo(r *http.Request, u *User, card bson.M, from, to *Board, swimlaneID, listID string) (string, error) {
	ctx := r.Context()
	doc := bson.M{}
	for k, v := range card {
		doc[k] = v
	}
	for _, k := range []string{"_id", "scrum", "scrumRevision", "linkedId"} {
		delete(doc, k)
	}
	clearCardCopySyncState(doc)
	// AdminFieldBleed: a copy keeps only the custom fields its copier may read,
	// as WeKan's Card.copy for its actor - a member's copy carried an
	// admin-only field's value onto a card they could then read it from.
	if _, has := doc["customFields"]; has {
		doc["customFields"] = s.fieldReaderFor(ctx, from, u).readableFieldsOnly(card["customFields"])
	}
	// The card's Scrum, kept on its board, linked by name on another
	// (scrumCopy.js).
	planning := s.scrumPlanningPair(ctx, from.ID, to.ID)
	for k, v := range copiedScrum(card, to.ID, planning) {
		doc[k] = v
	}
	if from.ID != to.ID {
		set, err := s.crossBoardFields(ctx, u, card, from, to)
		if err != nil {
			return "", err
		}
		for k, v := range set {
			doc[k] = v
		}
		deps := bson.A{}
		for _, d := range normalizeDependencies(card["cardDependencies"]) {
			if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(d.CardID), "boardId": to.ID}).Err() == nil {
				deps = append(deps, d)
			}
		}
		doc["cardDependencies"] = deps
	}
	id := randomID()
	now := time.Now().UTC()
	doc["_id"], doc["boardId"], doc["swimlaneId"], doc["listId"] = id, to.ID, swimlaneID, listID
	doc["createdAt"], doc["modifiedAt"], doc["userId"] = now, now, u.ID
	if _, err := s.db.Collection("cards").InsertOne(ctx, doc); err != nil {
		return "", err
	}
	old, _ := card["_id"].(string)
	s.copyChecklists(ctx, old, id)
	var n, src Card
	_ = s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&n)
	_ = s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(old)}).Decode(&src)
	s.copyCardAttachments(r, u, from, &src, to, &n)
	s.copySubtasksAndComments(r, u, &src, &n, to)
	return id, nil
}

func archiveStateUpdate(archive bool, now time.Time) bson.M {
	set := bson.M{"archived": archive, "modifiedAt": now}
	if archive {
		set["archivedAt"] = now
		return bson.M{"$set": set}
	}
	return bson.M{"$set": set, "$unset": bson.M{"archivedAt": ""}}
}

func (s *Server) templateListArchiveCards(ctx context.Context, boardID, listID string, archive bool) ([]string, error) {
	cards := s.db.Collection("cards")
	scope := bson.M{"boardId": eq(boardID), "listId": eq(listID), "archived": !archive, "deletedAt": nil}
	cur, err := cards.Find(ctx, scope, options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		return nil, err
	}
	var ids []struct {
		ID string `bson:"_id"`
	}
	if err := cur.All(ctx, &ids); err != nil {
		return nil, err
	}
	result := make([]string, 0, len(ids))
	for _, card := range ids {
		result = append(result, card.ID)
	}
	return result, nil
}

type archiveCascadeChildKey struct{}

// Resume only the cards selected when the template-list operation was claimed.
func (s *Server) archiveTemplateListCards(ctx context.Context, userID, boardID, listID string, archive bool, now time.Time, ids []string, replay string) error {
	in, ok := inIDs(ids)
	if !ok {
		return errors.New("invalid archive batch card ID")
	}
	scope := bson.M{"boardId": eq(boardID), "listId": eq(listID), "archived": !archive, "deletedAt": nil}
	update := archiveStateUpdate(archive, now)
	for _, id := range ids {
		scope["_id"] = eq(id)
		if _, err := s.cardsUpdateOne(ctx, userID, scope, update); err != nil {
			return err
		}
	}
	finish := bson.M{"_id": eq(listID), "boardId": eq(boardID), "archived": archive, "archiveCascadePending": archive,
		"archiveCascadeReplay": nil}
	if replay != "" {
		finish["archiveCascadeReplay"] = eq(replay)
		if len(ids) != 0 {
			n, err := s.db.Collection("cards").CountDocuments(ctx, bson.M{"_id": in,
				"boardId": eq(boardID), "listId": eq(listID), "archived": archive, "deletedAt": nil})
			if err != nil {
				return err
			}
			if n != int64(len(ids)) {
				return errors.New("archive batch membership changed")
			}
		}
	}
	_, err := s.db.Collection("lists").UpdateOne(ctx, finish, bson.M{"$unset": bson.M{
		"archiveCascadePending": "", "archiveCascadeCards": "", "archiveCascadeGrouped": "", "archiveCascadeReplay": ""}})
	return err
}

func (s *Server) apiArchiveList(archive bool) apiHandler {
	return func(w http.ResponseWriter, r *http.Request, u *User) {
		b := s.apiBoardFor(w, r, u, true)
		if b == nil {
			return
		}
		s.listArchiveMu.Lock()
		defer s.listArchiveMu.Unlock()
		id := r.PathValue("list")
		var l struct {
			List       `bson:",inline"`
			Pending    *bool     `bson:"archiveCascadePending"`
			ArchivedAt time.Time `bson:"archivedAt"`
			Cards      *[]string `bson:"archiveCascadeCards"`
			Grouped    bool      `bson:"archiveCascadeGrouped"`
			Replay     string    `bson:"archiveCascadeReplay"`
		}
		ctx := r.Context()
		scope := bson.M{"_id": eq(id), "boardId": b.ID, "deletedAt": nil}
		if !validID(id) || s.db.Collection("lists").FindOne(ctx, scope).Decode(&l) != nil ||
			(l.Pending == nil && l.Archived == archive) {
			apiError(w, http.StatusNotFound, "List not found")
			return
		}
		if l.Replay != "" || l.Pending != nil && (l.Type != "template-list" || *l.Pending != archive || l.Archived != archive) {
			apiError(w, http.StatusConflict, "Finish the pending list archive operation first")
			return
		}
		// Pending operations created before the snapshot was introduced pick
		// their remaining IDs once, then resume using that same list.
		if l.Type == "template-list" && l.Cards == nil {
			ids, err := s.templateListArchiveCards(ctx, b.ID, l.ID, archive)
			if err != nil {
				apiError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if l.Pending != nil {
				result, err := s.db.Collection("lists").UpdateOne(ctx,
					bson.M{"_id": l.ID, "boardId": b.ID, "archiveCascadePending": archive, "archiveCascadeCards": nil},
					bson.M{"$set": bson.M{"archiveCascadeCards": ids}})
				if err != nil || result.MatchedCount != 1 {
					apiError(w, http.StatusConflict, "List archive operation changed")
					return
				}
			}
			l.Cards = &ids
		}
		now := time.Now().UTC()
		if l.Pending == nil {
			scope["archived"] = !archive
			scope["archiveCascadePending"] = nil
			update := archiveStateUpdate(archive, now)
			if l.Type == "template-list" {
				asM(update["$set"])["archiveCascadePending"] = archive
				asM(update["$set"])["archiveCascadeCards"] = *l.Cards
				asM(update["$set"])["archiveCascadeGrouped"] = true
				l.Grouped = true
			}
			result, err := s.entityUpdateOne(ctx, u.ID, "list", scope, update)
			if err != nil {
				apiError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if result.MatchedCount == 0 {
				apiError(w, http.StatusNotFound, "List not found")
				return
			}
		} else if archive && !l.ArchivedAt.IsZero() {
			now = l.ArchivedAt
		}
		if l.Type == "template-list" {
			ctx = context.WithValue(ctx, archiveCascadeChildKey{}, l.Grouped)
			if err := s.archiveTemplateListCards(ctx, u.ID, b.ID, l.ID, archive, now, *l.Cards, ""); err != nil {
				apiError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		kind := "archivedList"
		if !archive {
			kind = "restoredList"
		}
		s.activity(r.Context(), u.ID, kind, bson.M{"boardId": b.ID, "listId": l.ID})
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		writeJSON(w, http.StatusOK, map[string]any{"_id": l.ID, "archived": archive})
	}
}

// laneRequest is the body of a list's or swimlane's copy and move.
type laneRequest struct {
	ToBoardID    string   `json:"toBoardId"`
	ToSwimlaneID string   `json:"toSwimlaneId"`
	Position     *float64 `json:"position"`
	Title        string   `json:"title"`
}

// laneSource decodes the body, and finds the source board and the destination.
func (s *Server) laneSource(w http.ResponseWriter, r *http.Request, u *User) (*Board, *Board, *laneRequest) {
	return s.parseLaneSource(w, r, u, false)
}

func (s *Server) parseLaneSource(w http.ResponseWriter, r *http.Request, u *User, listMove bool) (*Board, *Board, *laneRequest) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return nil, nil, nil
	}
	var body struct {
		laneRequest
		Position json.RawMessage `json:"position"`
	}
	if err := decodeJSON(r, &body); err != nil && r.ContentLength > 0 {
		apiError(w, http.StatusBadRequest, err.Error())
		return nil, nil, nil
	}
	req := body.laneRequest
	if len(body.Position) != 0 && string(body.Position) != "null" {
		var position float64
		if err := json.Unmarshal(body.Position, &position); err != nil {
			if !listMove || req.ToBoardID == "" || req.ToBoardID == b.ID {
				apiError(w, http.StatusBadRequest, "Position must be a number")
				return nil, nil, nil
			}
			position = math.Inf(1)
			var value string
			if json.Unmarshal(body.Position, &value) == nil {
				if strings.TrimSpace(value) == "" {
					position = 0
				} else if number, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && !math.IsNaN(number) && !math.IsInf(number, 0) {
					position = number
				}
			}
		}
		req.Position = &position
	}
	to := b
	if req.ToBoardID != "" && req.ToBoardID != b.ID {
		if to = s.writableBoard(r.Context(), req.ToBoardID, u); to == nil {
			apiError(w, http.StatusForbidden, "Forbidden")
			return nil, nil, nil
		}
	}
	if req.ToSwimlaneID != "" && (!validID(req.ToSwimlaneID) ||
		s.db.Collection("swimlanes").FindOne(r.Context(), bson.M{"_id": eq(req.ToSwimlaneID), "boardId": to.ID}).Err() != nil) {
		apiError(w, http.StatusBadRequest, "toSwimlaneId is not a swimlane of the destination board")
		return nil, nil, nil
	}
	return b, to, &req
}

func (s *Server) listOf(w http.ResponseWriter, r *http.Request, b *Board) bson.M {
	id := r.PathValue("list")
	var l bson.M
	if !validID(id) || s.db.Collection("lists").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID, "deletedAt": nil}).Decode(&l) != nil {
		apiError(w, http.StatusNotFound, "List not found")
		return nil
	}
	return l
}

// laneCards is the open cards of a list (and, when swimlane is set, of a swimlane).
func (s *Server) laneCards(ctx context.Context, filter bson.M) []bson.M {
	filter["archived"] = false
	filter["deletedAt"] = nil
	cur, err := s.db.Collection("cards").Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	cards := []bson.M{}
	if err == nil {
		_ = cur.All(ctx, &cards)
	}
	return cards
}

func resetCopiedListSync(doc bson.M) {
	delete(doc, "syncSource")
	delete(doc, "importSyncStatus")
	delete(doc, "syncRevision")
	delete(doc, "syncCredentialGeneration")
	delete(doc, "syncCredentialFence")
	delete(doc, "syncWriteBackError")
	doc["syncCredentialIncarnation"] = randomID()
}

// apiCopyList is WeKan's list copy: on another board into its list of the same
// title when there is one, else a new list; the cards copied with it.
func (s *Server) apiCopyList(w http.ResponseWriter, r *http.Request, u *User) {
	b, to, req := s.laneSource(w, r, u)
	if b == nil {
		return
	}
	l := s.listOf(w, r, b)
	if l == nil {
		return
	}
	ctx := r.Context()
	listID := ""
	if to.ID != b.ID {
		var existing List
		if s.db.Collection("lists").FindOne(ctx, bson.M{"boardId": to.ID, "title": l["title"], "archived": false}).Decode(&existing) == nil {
			listID = existing.ID
		}
	}
	if listID == "" {
		doc := bson.M{}
		for k, v := range l {
			doc[k] = v
		}
		delete(doc, "scrum")
		delete(doc, "scrumRevision")
		resetCopiedListSync(doc)
		listID = randomID()
		doc["_id"], doc["boardId"], doc["swimlaneId"], doc["createdAt"] = listID, to.ID, req.ToSwimlaneID, time.Now().UTC()
		if _, err := s.db.Collection("lists").InsertOne(ctx, doc); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	keepSwimlanes := to.ID == b.ID && req.ToSwimlaneID == ""
	firstSwimlane := s.firstSwimlane(ctx, to.ID)
	for _, c := range s.laneCards(ctx, bson.M{"listId": l["_id"]}) {
		sw := req.ToSwimlaneID
		if keepSwimlanes {
			sw, _ = c["swimlaneId"].(string)
		}
		if sw == "" {
			sw = firstSwimlane
		}
		if _, err := s.copyCardTo(r, u, c, b, to, sw, listID); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.reposition(ctx, "lists", listID, to.ID, req.Position)
	s.hub.publishFrom(to.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]string{"_id": listID})
}

func (s *Server) firstSwimlane(ctx context.Context, boardID string) string {
	var sw Swimlane
	_ = s.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": eq(boardID), "archived": false},
		options.FindOne().SetSort(bson.D{{Key: "sort", Value: 1}})).Decode(&sw)
	return sw.ID
}

// apiMoveList is WeKan's: on the same board a reposition (and a swimlane); to
// another board into its list of the same title or a new one, every card with it.
func (s *Server) apiMoveList(w http.ResponseWriter, r *http.Request, u *User) {
	b, to, req := s.listMoveSource(w, r, u)
	if b == nil {
		return
	}
	l := s.listOf(w, r, b)
	if l == nil {
		return
	}
	if s.refuseInList(r.Context(), b, docString(l, "_id"), u, "write", "rest:list-move") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if err := s.moveListTo(r.Context(), u, b, to, l, req); err != nil {
		apiError(w, err.status, err.msg)
		return
	}
	id, _ := l["_id"].(string)
	writeJSON(w, http.StatusOK, map[string]string{"_id": id})
}

// Cross-board list moves accept numeric strings and append for other positions.
func (s *Server) listMoveSource(w http.ResponseWriter, r *http.Request, u *User) (*Board, *Board, *laneRequest) {
	return s.parseLaneSource(w, r, u, true)
}

// laneError is a list move's failure, with the HTTP status that answers it.
type laneError struct {
	status int
	msg    string
}

// moveListTo moves list l of b to the board to - into its swimlane, at its
// position, with its title when given. On another board, the list joins the
// open list of the same title there, or becomes a new one, and its cards go
// with it. The caller has checked that the user may change both boards.
func (s *Server) moveListTo(ctx context.Context, u *User, b, to *Board, l bson.M, req *laneRequest) *laneError {
	id, _ := l["_id"].(string)
	title, _ := l["title"].(string)
	if t := strings.TrimSpace(req.Title); t != "" && len(t) <= 1000 {
		title = t
	}
	if to.ID == b.ID {
		set := bson.M{}
		if req.ToSwimlaneID != "" {
			set["swimlaneId"] = req.ToSwimlaneID
		}
		if title != l["title"] {
			set["title"] = title
		}
		if len(set) > 0 {
			_, _ = s.entityUpdateOne(ctx, u.ID, "list", bson.M{"_id": eq(id)}, bson.M{"$set": set})
		}
		s.reposition(ctx, "lists", id, b.ID, req.Position)
		s.hub.publish(b.ID, "board-changed")
		return nil
	}
	listID := ""
	var existing List
	if s.db.Collection("lists").FindOne(ctx, bson.M{"boardId": to.ID, "title": eq(title), "archived": false, "deletedAt": nil}).Decode(&existing) == nil {
		listID = existing.ID
	} else {
		if strings.TrimSpace(title) == "" {
			return &laneError{http.StatusBadRequest, "This list has no title, so it cannot be moved to another board. Give it a title first."}
		}
		listID = randomID()
		nl := bson.M{"_id": listID, "syncCredentialIncarnation": randomID(), "title": title, "boardId": to.ID, "type": l["type"], // inserted, not a filter
			"archived": false, "wipLimit": l["wipLimit"], "swimlaneId": req.ToSwimlaneID, "sort": l["sort"], "createdAt": time.Now().UTC()} // inserted, not a filter
		// The list's Scrum category goes with it; a list of the same title
		// there keeps its own (scrumCopy.js).
		for k, v := range copiedScrum(plain(l).(map[string]any), to.ID, nil) {
			nl[k] = v
		}
		if _, err := s.db.Collection("lists").InsertOne(ctx, nl); err != nil {
			return &laneError{http.StatusInternalServerError, err.Error()}
		}
	}
	sw := req.ToSwimlaneID
	if sw == "" {
		sw = s.firstSwimlane(ctx, to.ID)
	}
	for _, c := range s.laneCards(ctx, bson.M{"listId": eq(id), "boardId": b.ID}) {
		if err := s.moveCardTo(ctx, u, c, b, to, sw, listID); err != nil {
			return &laneError{http.StatusInternalServerError, err.Error()}
		}
	}
	if listID != id { // the list itself moved: what is left of it on the old board goes
		_, _ = s.db.Collection("lists").DeleteOne(ctx, bson.M{"_id": eq(id), "boardId": b.ID})
	}
	if req.Position != nil {
		if err := s.positionMovedList(ctx, to.ID, listID, *req.Position); err != nil {
			return &laneError{http.StatusInternalServerError, err.Error()}
		}
	}
	s.hub.publish(b.ID, "board-changed")
	s.hub.publish(to.ID, "board-changed")
	return nil
}

func (s *Server) positionMovedList(ctx context.Context, boardID, id string, position float64) error {
	lists := s.db.Collection("lists")
	scope := bson.M{"boardId": eq(boardID), "archived": false, "deletedAt": nil, "_id": bson.M{"$ne": queryText(id)}}
	cur, err := lists.Find(ctx, scope, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return err
	}
	var siblings []struct {
		ID   string   `bson:"_id"`
		Sort *float64 `bson:"sort"`
	}
	if err := cur.All(ctx, &siblings); err != nil {
		return err
	}
	index := int(math.Max(0, math.Min(float64(len(siblings)), math.Floor(position))))
	sorts := make([]float64, 0, len(siblings))
	valid := true
	for _, sibling := range siblings {
		if sibling.Sort == nil || math.IsNaN(*sibling.Sort) || math.IsInf(*sibling.Sort, 0) {
			valid = false
			break
		}
		sorts = append(sorts, *sibling.Sort)
	}
	sort := computeSortForIndex(sorts, index)
	if !valid || math.IsInf(sort, 0) || (index > 0 && sort <= sorts[index-1]) || (index < len(sorts) && sort >= sorts[index]) {
		sort = float64(index)
		for i, sibling := range siblings {
			rank := i
			if i >= index {
				rank++
			}
			if _, err := lists.UpdateOne(ctx, bson.M{"_id": sibling.ID, "boardId": eq(boardID), "archived": false,
				"deletedAt": nil, "sort": sibling.Sort}, bson.M{"$set": bson.M{"sort": rank}}); err != nil {
				return err
			}
		}
	}
	_, err = lists.UpdateOne(ctx, bson.M{"_id": eq(id), "boardId": eq(boardID), "archived": false, "deletedAt": nil},
		bson.M{"$set": bson.M{"sort": sort}})
	return err
}

func (s *Server) swimlaneTitlePage(w http.ResponseWriter, r *http.Request, u *User) {
	s.containerTitlePage(w, r, u, "swimlane", r.PostFormValue("lane"))
}

func (s *Server) listTitlePage(w http.ResponseWriter, r *http.Request, u *User) {
	s.containerTitlePage(w, r, u, "list", r.PostFormValue("list"))
}

func (s *Server) containerTitlePage(w http.ResponseWriter, r *http.Request, u *User, kind, id string) {
	ctx := r.Context()
	b, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !b.Writable(u, "write", nil) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	titles := creationTitles(r.PostFormValue("title"), false)
	title := ""
	if len(titles) != 0 {
		title = titles[0]
	}
	if !validID(id) {
		http.NotFound(w, r)
		return
	}
	if title == "" || strings.ContainsRune(title, 0) {
		http.Error(w, "Invalid title", http.StatusBadRequest)
		return
	}
	result, err := s.entityUpdateOne(ctx, u.ID, kind,
		bson.M{"_id": eq(id), "boardId": b.ID, "archived": bson.M{"$ne": true}, "deletedAt": nil, "type": bson.M{"$ne": "template-container"}},
		bson.M{"$set": bson.M{"title": title}})
	if err != nil {
		http.Error(w, "Could not update title", http.StatusInternalServerError)
		return
	}
	if result.MatchedCount == 0 {
		http.NotFound(w, r)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
}

func (s *Server) swimlaneColorPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !b.Writable(u, "write", nil) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	id, color := r.PostFormValue("lane"), r.PostFormValue("color")
	if r.PostFormValue("clear") == "1" {
		color = ""
	} else if !cardColors[color] && !hexColor.MatchString(color) {
		http.Error(w, "Invalid swimlane color", http.StatusBadRequest)
		return
	}
	if !validID(id) {
		http.NotFound(w, r)
		return
	}
	result, err := s.entityUpdateOne(r.Context(), u.ID, "swimlane",
		bson.M{"_id": eq(id), "boardId": b.ID, "archived": bson.M{"$ne": true}},
		bson.M{"$set": bson.M{"color": color}})
	if err != nil {
		http.Error(w, "Could not update swimlane color", http.StatusInternalServerError)
		return
	}
	if result.MatchedCount == 0 {
		http.NotFound(w, r)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
}

func (s *Server) swimlaneOf(w http.ResponseWriter, r *http.Request, b *Board) bson.M {
	id := r.PathValue("swimlane")
	var sw bson.M
	if !validID(id) || s.db.Collection("swimlanes").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&sw) != nil {
		apiError(w, http.StatusNotFound, "Swimlane not found")
		return nil
	}
	return sw
}

// swimlaneLists is the lists a swimlane shows: its own, and - the board's first
// swimlane - the lists of no swimlane.
func (s *Server) swimlaneLists(ctx context.Context, b *Board, swimlaneID string) []bson.M {
	filter := bson.M{"boardId": b.ID, "archived": false, "swimlaneId": eq(swimlaneID)}
	if s.firstSwimlane(ctx, b.ID) == swimlaneID {
		filter["swimlaneId"] = bson.M{"$in": bson.A{swimlaneID, "", nil}}
	}
	cur, err := s.db.Collection("lists").Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	lists := []bson.M{}
	if err == nil {
		_ = cur.All(ctx, &lists)
	}
	return lists
}

// apiCopySwimlane is WeKan's Swimlane.copy: a new swimlane at the end of the
// destination board, its lists recreated in it and their cards copied.
func (s *Server) apiCopySwimlane(w http.ResponseWriter, r *http.Request, u *User) {
	b, to, req := s.laneSource(w, r, u)
	if b == nil {
		return
	}
	sw := s.swimlaneOf(w, r, b)
	if sw == nil {
		return
	}
	ctx := r.Context()
	old, _ := sw["_id"].(string)
	n, _ := s.db.Collection("swimlanes").CountDocuments(ctx, bson.M{"boardId": to.ID, "archived": false})
	doc := bson.M{}
	for k, v := range sw {
		doc[k] = v
	}
	delete(doc, "scrum")
	delete(doc, "scrumRevision")
	id := randomID()
	doc["_id"], doc["boardId"], doc["sort"] = id, to.ID, float64(n)
	if t := strings.TrimSpace(req.Title); t != "" {
		doc["title"] = t
	}
	if _, err := s.db.Collection("swimlanes").InsertOne(ctx, doc); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	first := s.firstSwimlane(ctx, b.ID) == old
	for _, l := range s.swimlaneLists(ctx, b, old) {
		listID := randomID()
		if _, err := s.db.Collection("lists").InsertOne(ctx, bson.M{"_id": listID, "title": l["title"], "boardId": to.ID, "sort": l["sort"],
			"type": orDefault(str(l, "type"), "list"), "archived": false, "wipLimit": l["wipLimit"], "swimlaneId": id,
			"color": l["color"], "width": l["width"], "createdAt": time.Now().UTC(), "syncCredentialIncarnation": randomID()}); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		filter := bson.M{"listId": l["_id"], "swimlaneId": eq(old)}
		if first {
			filter["swimlaneId"] = bson.M{"$in": bson.A{old, "", nil}}
		}
		for _, c := range s.laneCards(ctx, filter) {
			if _, err := s.copyCardTo(r, u, c, b, to, id, listID); err != nil {
				apiError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
	}
	s.reposition(ctx, "swimlanes", id, to.ID, req.Position)
	s.hub.publishFrom(to.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]string{"_id": id})
}

// apiMoveSwimlane is WeKan's Swimlane.move: on another board, each list's
// cards of the swimlane go to that board's list of the same title, or a new
// one, and the swimlane itself moves.
func (s *Server) apiMoveSwimlane(w http.ResponseWriter, r *http.Request, u *User) {
	b, to, req := s.laneSource(w, r, u)
	if b == nil {
		return
	}
	sw := s.swimlaneOf(w, r, b)
	if sw == nil {
		return
	}
	for _, list := range s.swimlaneLists(r.Context(), b, docString(sw, "_id")) {
		if s.refuseInList(r.Context(), b, docString(list, "_id"), u, "write", "rest:swimlane-move") {
			apiError(w, http.StatusForbidden, "Forbidden")
			return
		}
	}
	if err := s.moveSwimlaneTo(r, u, b, to, sw, req); err != nil {
		apiError(w, err.status, err.msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"_id": docString(sw, "_id")})
}

// moveSwimlaneTo is Swimlane.move for the REST route and the moveSwimlane
// method: on another board each list goes to the list of the same title
// there - which keeps its own Scrum category - or a new one with the moved
// list's, and the swimlane's sprint and release are linked by name
// (movedScrumMetadata).
func (s *Server) moveSwimlaneTo(r *http.Request, u *User, b, to *Board, sw bson.M, req *laneRequest) *laneError {
	ctx := r.Context()
	id, _ := sw["_id"].(string)
	set := bson.M{}
	if t := strings.TrimSpace(req.Title); t != "" {
		set["title"] = t
	}
	if to.ID != b.ID {
		for _, l := range s.swimlaneLists(ctx, b, id) {
			title, _ := l["title"].(string)
			var existing List
			listID := ""
			if s.db.Collection("lists").FindOne(ctx, bson.M{"boardId": to.ID, "title": title, "archived": false}).Decode(&existing) == nil {
				listID = existing.ID
			} else {
				listID = randomID()
				nl := bson.M{"_id": listID, "syncCredentialIncarnation": randomID(), "title": title, "boardId": to.ID, "type": l["type"], // inserted, not a filter
					"archived": false, "wipLimit": l["wipLimit"], "swimlaneId": id, "sort": l["sort"], "createdAt": time.Now().UTC()}
				for k, v := range copiedScrum(plain(l).(map[string]any), to.ID, nil) {
					nl[k] = v
				}
				if _, err := s.db.Collection("lists").InsertOne(ctx, nl); err != nil {
					return &laneError{http.StatusInternalServerError, err.Error()}
				}
			}
			for _, c := range s.laneCards(ctx, bson.M{"listId": l["_id"], "swimlaneId": eq(id)}) {
				if err := s.moveCardTo(ctx, u, c, b, to, id, listID); err != nil {
					return &laneError{http.StatusInternalServerError, err.Error()}
				}
			}
		}
		n, _ := s.db.Collection("swimlanes").CountDocuments(ctx, bson.M{"boardId": to.ID, "archived": false})
		set["boardId"], set["sort"] = to.ID, float64(n)
		for k, v := range movedScrum(plain(sw).(map[string]any), to.ID, s.scrumPlanningPair(ctx, b.ID, to.ID)) {
			set[k] = v
		}
	}
	if len(set) > 0 {
		if _, err := s.entityUpdateOne(ctx, u.ID, "swimlane", bson.M{"_id": eq(id), "boardId": b.ID}, bson.M{"$set": set}); err != nil {
			return &laneError{http.StatusInternalServerError, err.Error()}
		}
	}
	if to.ID != b.ID {
		if err := s.ensureSwimlaneAfterMove(ctx, b.ID); err != nil {
			return &laneError{http.StatusInternalServerError, err.Error()}
		}
	}
	s.reposition(ctx, "swimlanes", id, to.ID, req.Position)
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	s.hub.publishFrom(to.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return nil
}

// A deterministic ID makes concurrent repairs converge, while archived and
// moved defaults keep their original documents.
func (s *Server) ensureSwimlaneAfterMove(ctx context.Context, boardID string) error {
	lanes := s.db.Collection("swimlanes")
	for index := 0; ; index++ {
		err := lanes.FindOne(ctx, bson.M{"boardId": eq(boardID), "archived": bson.M{"$ne": true}}).Err()
		if err == nil {
			return nil
		}
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return err
		}
		id := boardID + "-default"
		if index > 0 {
			id += "-" + strconv.Itoa(index)
		}
		now := time.Now().UTC()
		_, err = lanes.InsertOne(ctx, bson.M{"_id": id, "boardId": boardID, "title": "Default",
			"archived": false, "type": "swimlane", "sort": 0, "createdAt": now, "modifiedAt": now})
		if !mongo.IsDuplicateKeyError(err) {
			return err
		}
	}
}
