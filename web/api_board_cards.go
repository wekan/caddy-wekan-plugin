package web

import (
	"net/http"
	"regexp"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var boardCardTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,3})?(Z|[+-][0-9]{2}:[0-9]{2})$`)

func (s *Server) apiBoardCards(w http.ResponseWriter, r *http.Request, u *User) {
	board := s.apiBoardFor(w, r, u, false)
	if board == nil {
		return
	}
	query := r.URL.Query()
	var since time.Time
	delta := query.Has("modifiedSince")
	if delta {
		value := query.Get("modifiedSince")
		var err error
		since, err = time.Parse(time.RFC3339Nano, value)
		if len(query["modifiedSince"]) != 1 || err != nil || !boardCardTimestamp.MatchString(value) {
			apiError(w, http.StatusBadRequest, "modifiedSince must be an ISO timestamp with a time zone")
			return
		}
	}
	ctx := r.Context()
	active := bson.M{"boardId": board.ID, "archived": false, "deletedAt": nil}
	filter := bson.M{"boardId": board.ID, "archived": false, "deletedAt": nil}
	recent := bson.M{"$gte": since}
	if delta {
		filter["$or"] = bson.A{bson.M{"modifiedAt": recent}, bson.M{"dateLastActivity": recent}, bson.M{"createdAt": recent}}
	}
	cards := s.db.Collection("cards")
	cur, err := cards.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var docs []bson.M
	if err := cur.All(ctx, &docs); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	items := make([]map[string]any, 0, len(docs))
	reader := s.fieldReaderFor(ctx, board, u)
	for _, doc := range docs {
		item := map[string]any{}
		for _, field := range []string{"_id", "title", "description", "boardId", "listId", "swimlaneId", "createdAt", "userId",
			"receivedAt", "startAt", "dueAt", "endAt", "assignees", "sort"} {
			if value, exists := doc[field]; exists {
				item[field] = plain(value)
			}
		}
		addCardSyncFields(reader, doc, item)
		items = append(items, item)
	}
	s.addCardRelatedCounts(r, board.ID, items)
	if !delta {
		writeConditionalJSON(w, r, items)
		return
	}

	var inactive []string
	err = cards.Distinct(ctx, "_id", bson.M{"boardId": board.ID, "$or": bson.A{
		bson.M{"deletedAt": recent}, bson.M{"archived": true, "archivedAt": recent},
	}}).Decode(&inactive)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var departures []string
	err = s.db.Collection("activities").Distinct(ctx, "cardId", bson.M{"createdAt": recent, "$or": bson.A{
		bson.M{"boardId": board.ID, "activityType": bson.M{"$in": bson.A{"archivedCard", "deleteCard"}}},
		bson.M{"oldBoardId": board.ID, "boardId": bson.M{"$ne": board.ID}, "activityType": bson.M{"$in": bson.A{"moveCardBoard", "moveCard"}}},
	}}).Decode(&departures)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	removed := append(make([]string, 0, len(inactive)+len(departures)), inactive...)
	removed = append(removed, departures...)
	if len(removed) != 0 {
		active["_id"] = bson.M{"$in": removed}
		var restored []string
		if err := cards.Distinct(ctx, "_id", active).Decode(&restored); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		stillPresent := make(map[string]bool, len(restored))
		for _, id := range restored {
			stillPresent[id] = true
		}
		for _, item := range items {
			if id, ok := item["_id"].(string); ok {
				stillPresent[id] = true
			}
		}
		removed = slices.DeleteFunc(removed, func(id string) bool { return id == "" || stillPresent[id] })
		slices.Sort(removed)
		removed = slices.Compact(removed)
	}
	writeConditionalJSON(w, r, map[string]any{"cards": items, "removedIds": removed})
}
