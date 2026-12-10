package web

import (
	"net/http"
	"regexp"
	"strconv"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var cardHistoryLimit = regexp.MustCompile(`^[1-9][0-9]{0,2}$`)
var cardHistoryOffset = regexp.MustCompile(`^[0-9]{1,9}$`)

func (s *Server) apiCardFieldHistory(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	board, card := r.PathValue("board"), r.PathValue("card")
	reader := historyReader{s: s, ctx: ctx, u: u, boards: make(map[string]*historyBoardScope)}
	if !reader.readable(map[string]any{"boardId": board, "cardId": card}) {
		apiError(w, http.StatusForbidden, "Card history is outside your access")
		return
	}
	if err := s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(card), "boardId": eq(board), "deletedAt": nil}).Err(); err != nil {
		apiError(w, http.StatusNotFound, "Card not found")
		return
	}
	query := r.URL.Query()
	single := func(key, fallback string) string {
		values, exists := query[key]
		if !exists {
			return fallback
		}
		if len(values) != 1 {
			return ""
		}
		return values[0]
	}
	field, limitText, offsetText := single("field", "dueAt"), single("limit", "100"), single("offset", "0")
	limit, _ := strconv.Atoi(limitText)
	offset, _ := strconv.Atoi(offsetText)
	var dateField string
	switch field {
	case "dueAt":
		dateField = "dueAt"
	case "startAt":
		dateField = "startAt"
	case "endAt":
		dateField = "endAt"
	case "listId":
	default:
		apiError(w, http.StatusBadRequest, "Invalid history field, limit or offset")
		return
	}
	if !cardHistoryLimit.MatchString(limitText) || limit > 500 || !cardHistoryOffset.MatchString(offsetText) {
		apiError(w, http.StatusBadRequest, "Invalid history field, limit or offset")
		return
	}
	filter := bson.M{"boardId": eq(board), "entityType": "card", "entityId": eq(card), "group": "position"}
	if dateField != "" {
		filter["group"] = "dates"
		filter["$or"] = bson.A{bson.M{"previousContent.field": eq(dateField)}, bson.M{"newContent.field": eq(dateField)}}
	}
	cursor, err := s.db.Collection("changeHistory").Find(ctx, filter, options.Find().
		SetSort(bson.D{{Key: "createdAt", Value: -1}, {Key: "_id", Value: -1}}).
		SetProjection(bson.M{"createdAt": 1, "userId": 1, "previousContent": 1, "newContent": 1}))
	if err != nil {
		apiError(w, http.StatusInternalServerError, "Could not read card history")
		return
	}
	defer cursor.Close(ctx)
	rows := make([]map[string]any, 0)
	for len(rows) < limit && cursor.Next(ctx) {
		var row bson.M
		if err := cursor.Decode(&row); err != nil {
			apiError(w, http.StatusInternalServerError, "Could not read card history")
			return
		}
		before, _ := plain(row["previousContent"]).(map[string]any)
		after, _ := plain(row["newContent"]).(map[string]any)
		if field == "listId" {
			isForeign := func(content map[string]any) bool {
				id, _ := content["boardId"].(string)
				return id != "" && id != board
			}
			if isForeign(before) || isForeign(after) {
				continue
			}
		}
		serialize := func(content map[string]any) any {
			value := content["listId"]
			if field != "listId" {
				value, _ = historyValue(content)
			}
			switch v := value.(type) {
			case time.Time:
				return v.UTC().Format("2006-01-02T15:04:05.000Z")
			case string:
				return v
			default:
				return nil
			}
		}
		oldValue, newValue := serialize(before), serialize(after)
		if oldValue == newValue {
			continue
		}
		if offset > 0 {
			offset--
			continue
		}
		date := plain(row["createdAt"])
		if timestamp, ok := date.(time.Time); ok {
			date = timestamp.UTC().Format("2006-01-02T15:04:05.000Z")
		}
		rows = append(rows, map[string]any{"date": date, "userId": row["userId"], "oldValue": oldValue, "newValue": newValue})
	}
	if cursor.Err() != nil {
		apiError(w, http.StatusInternalServerError, "Could not read card history")
		return
	}
	writeJSON(w, http.StatusOK, rows)
}
