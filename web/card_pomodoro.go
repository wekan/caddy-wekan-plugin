package web

import (
	"net/http"
	"strconv"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type cardPomodoro struct {
	Started, Deadline time.Time
	Phase             string
	Count, Minutes    int
}

func pomodoroOf(raw bson.M) cardPomodoro {
	p := cardPomodoro{Minutes: intOf(raw["pomodoroWorkMinutes"]), Count: max(0, intOf(raw["pomodoroCount"]))}
	if p.Minutes < 1 || p.Minutes > 1440 {
		p.Minutes = 25
	}
	p.Phase, _ = raw["pomodoroPhase"].(string)
	start, ok := customFieldSummaryDate(raw["pomodoroStartAt"])
	if !ok || (p.Phase != "work" && p.Phase != "break") {
		p.Phase = ""
		return p
	}
	p.Started = start
	minutes := p.Minutes
	if p.Phase == "break" {
		minutes = 5
		if p.Count > 0 && p.Count%4 == 0 {
			minutes = 15
		}
	}
	p.Deadline = start.Add(time.Duration(minutes) * time.Minute)
	return p
}

func (p cardPomodoro) StartISO() string { return p.Started.UTC().Format(time.RFC3339Nano) }
func (p cardPomodoro) EndISO() string   { return p.Deadline.UTC().Format(time.RFC3339Nano) }

func (s *Server) cardPomodoroPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, ok := s.cardTimerTarget(w, r, u, "allowsPomodoro")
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
	p := pomodoroOf(before)
	now := time.Now().UTC()
	set := bson.M{}
	var elapsed float64
	switch r.PathValue("action") {
	case "start":
		if p.Phase != "" {
			s.backToCard(w, r, b, c)
			return
		}
		minutes, err := strconv.Atoi(r.FormValue("minutes"))
		if err != nil || minutes < 1 || minutes > 1440 {
			http.Error(w, "Invalid Pomodoro duration", http.StatusBadRequest)
			return
		}
		set = bson.M{"pomodoroStartAt": now, "pomodoroPhase": "work", "pomodoroWorkMinutes": minutes, "pomodoroUserId": u.ID}
	case "advance":
		// Refreshing or retrying an expired countdown must never advance a different interval.
		if p.Phase == "" || r.FormValue("started") != p.StartISO() || r.FormValue("phase") != p.Phase {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if now.Before(p.Deadline) {
			http.Error(w, "Pomodoro interval is still active", http.StatusConflict)
			return
		}
		if p.Phase == "work" {
			elapsed = float64(p.Minutes) / 60
			set = bson.M{"pomodoroStartAt": now, "pomodoroPhase": "break", "pomodoroCount": p.Count + 1}
		} else {
			set = bson.M{"pomodoroStartAt": nil, "pomodoroPhase": nil}
		}
	case "stop":
		if p.Phase == "" {
			s.backToCard(w, r, b, c)
			return
		}
		if p.Phase == "work" {
			elapsed = min(float64(p.Minutes)/60, max(0, now.Sub(p.Started).Hours()))
		}
		set = bson.M{"pomodoroStartAt": nil, "pomodoroPhase": nil, "pomodoroCount": 0, "pomodoroUserId": nil, "pomodoroWorkMinutes": 25}
	default:
		http.NotFound(w, r)
		return
	}
	for _, field := range []string{"pomodoroStartAt", "pomodoroPhase", "pomodoroCount", "pomodoroWorkMinutes"} {
		filter[field] = bson.M{"$eq": before[field]}
	}
	var total float64
	if elapsed > 0 {
		total = cardTimerHours(before["spentTime"]) + elapsed
		filter["spentTime"] = bson.M{"$eq": before["spentTime"]}
		set["spentTime"] = total
	}
	res, err := cards.UpdateOne(ctx, filter, bson.M{"$set": set})
	if err != nil {
		http.Error(w, "Could not save Pomodoro session", http.StatusInternalServerError)
		return
	}
	if res.MatchedCount == 0 {
		http.Error(w, "Pomodoro session changed", http.StatusConflict)
		return
	}
	if elapsed > 0 {
		s.recordCardTimerSpent(r, u, before, total)
	}
	if r.PathValue("action") == "advance" {
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.backToCard(w, r, b, c)
}
