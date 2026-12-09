package web

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func (s *Server) cardTimerTarget(w http.ResponseWriter, r *http.Request, u *User, flag string) (*Board, *Card, bool) {
	b, c, _, ok := s.checklistTarget(w, r, u, false)
	if !ok {
		return nil, nil, false
	}
	ctx := r.Context()
	var board bson.M
	if c.Archived || c.Type == "cardType-linkedCard" || c.Type == "cardType-linkedBoard" ||
		!b.WritableIn(ctx, s, u, "write", c) ||
		s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(b.ID)}).Decode(&board) != nil ||
		!boardFlag(board, flag, true) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return nil, nil, false
	}
	return b, c, true
}

func (s *Server) cardFlowtimePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, ok := s.cardTimerTarget(w, r, u, "allowsFlowtime")
	if !ok {
		return
	}
	ctx := r.Context()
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
		total = cardTimerHours(before["spentTime"]) + max(now.Sub(started).Hours(), 0)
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
		s.recordCardTimerSpent(r, u, before, total)
	}
	s.backToCard(w, r, b, c)
}

func cardTimerHours(raw any) float64 {
	total := numberOf(raw)
	if legacy, ok := raw.(string); ok {
		total, _ = strconv.ParseFloat(strings.TrimSpace(legacy), 64)
	}
	if math.IsNaN(total) || math.IsInf(total, 0) || total < 0 {
		return 0
	}
	return total
}

func (s *Server) recordCardTimerSpent(r *http.Request, u *User, before bson.M, total float64) {
	old := plain(before).(map[string]any)
	after := plain(before).(map[string]any)
	after["spentTime"] = total
	s.recordFieldChanges(r.Context(), u.ID, "card", old, after, []string{"spentTime"})
}
