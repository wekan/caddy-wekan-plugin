package web

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func (s *Server) cardFlowtimePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, _, ok := s.checklistTarget(w, r, u, false)
	if !ok {
		return
	}
	ctx := r.Context()
	var board bson.M
	if c.Archived || c.Type == "cardType-linkedCard" || c.Type == "cardType-linkedBoard" ||
		!b.WritableIn(ctx, s, u, "write", c) ||
		s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(b.ID)}).Decode(&board) != nil ||
		!boardFlag(board, "allowsFlowtime", true) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	cards := s.db.Collection("cards")
	filter := bson.M{"_id": eq(c.ID), "boardId": b.ID, "archived": bson.M{"$ne": true}, "deletedAt": nil}
	var before bson.M
	if cards.FindOne(ctx, filter).Decode(&before) != nil {
		http.NotFound(w, r)
		return
	}
	started, active := customFieldSummaryDate(before["flowStartAt"])
	filter["flowStartAt"] = bson.M{"$eq": before["flowStartAt"]}
	now := time.Now().UTC()
	set := bson.M{}
	update := bson.M{"$set": set}
	var total float64
	switch r.PathValue("action") {
	case "start":
		if active {
			s.backToCard(w, r, b, c)
			return
		}
		set["flowStartAt"], set["flowInterruptions"], set["flowUserId"] = now, 0, u.ID
	case "interrupt":
		if !active {
			s.backToCard(w, r, b, c)
			return
		}
		filter["flowInterruptions"] = bson.M{"$eq": before["flowInterruptions"]}
		set["flowInterruptions"] = intOf(before["flowInterruptions"]) + 1
	case "stop":
		if !active {
			s.backToCard(w, r, b, c)
			return
		}
		total = numberOf(before["spentTime"])
		if legacy, ok := before["spentTime"].(string); ok {
			total, _ = strconv.ParseFloat(strings.TrimSpace(legacy), 64)
		}
		if math.IsNaN(total) || math.IsInf(total, 0) || total < 0 {
			total = 0
		}
		total += max(now.Sub(started).Hours(), 0)
		filter["spentTime"] = bson.M{"$eq": before["spentTime"]}
		set["flowStartAt"], set["flowInterruptions"], set["flowUserId"], set["spentTime"] = nil, 0, nil, total
	default:
		http.NotFound(w, r)
		return
	}
	res, err := cards.UpdateOne(ctx, filter, update)
	if err != nil {
		http.Error(w, "Could not save Flowtime session", http.StatusInternalServerError)
		return
	}
	if res.MatchedCount == 0 {
		http.Error(w, "Flowtime session changed", http.StatusConflict)
		return
	}
	if r.PathValue("action") == "stop" {
		old := plain(before).(map[string]any)
		after := plain(before).(map[string]any)
		after["spentTime"] = total
		s.recordFieldChanges(ctx, u.ID, "card", old, after, []string{"spentTime"})
	}
	s.backToCard(w, r, b, c)
}
