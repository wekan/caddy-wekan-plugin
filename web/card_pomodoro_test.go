package web

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestCardPomodoroPhases(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Timer")
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	path := w.srv.URL + "/b/" + b.ID + "/cards/" + b.Card + "/pomodoro/"
	post := func(action string, form url.Values) int {
		t.Helper()
		response, err := client.PostForm(path+action, form)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	cards := w.db.Collection("cards")
	filter := bson.M{"_id": b.Card}
	card := func() bson.M {
		t.Helper()
		var result bson.M
		if err := cards.FindOne(ctx, filter).Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	set := func(values bson.M) {
		t.Helper()
		if _, err := cards.UpdateOne(ctx, filter, bson.M{"$set": values}); err != nil {
			t.Fatal(err)
		}
	}
	advance := func(p cardPomodoro) int {
		return post("advance", url.Values{"phase": {p.Phase}, "started": {p.StartISO()}})
	}
	if code := post("start", url.Values{"minutes": {"10"}}); code != http.StatusSeeOther {
		t.Fatalf("start: %d", code)
	}
	if code := advance(pomodoroOf(card())); code != http.StatusConflict {
		t.Fatalf("an unexpired work interval advanced: %d", code)
	}
	set(bson.M{"pomodoroStartAt": time.Now().Add(-11 * time.Minute), "pomodoroCount": 3, "spentTime": 2})
	work := pomodoroOf(card())
	if code := advance(work); code != http.StatusNoContent {
		t.Fatalf("complete work: %d", code)
	}
	if code := advance(work); code != http.StatusNoContent {
		t.Fatalf("stale work transition should do nothing: %d", code)
	}
	raw := card()
	pause := pomodoroOf(raw)
	if pause.Phase != "break" || pause.Count != 4 || pause.Deadline.Sub(pause.Started) != 15*time.Minute ||
		math.Abs(numberOf(raw["spentTime"])-(2+10.0/60)) > 1e-10 {
		t.Fatalf("fourth work interval must add time once and start a long break: %+v", pause)
	}
	_, page := get(t, client, w.srv.URL+"/b/"+b.ID+"/timer/"+b.Card)
	if !strings.Contains(page, "data-pomodoro-end=") || !strings.Contains(page, "4 completed") {
		t.Error("active Pomodoro should render its countdown and completed count")
	}
	set(bson.M{"pomodoroStartAt": time.Now().Add(-16 * time.Minute)})
	if code := advance(pomodoroOf(card())); code != http.StatusNoContent || pomodoroOf(card()).Count != 4 {
		t.Errorf("ending a break must retain the count: %d", code)
	}
	if code := post("start", url.Values{"minutes": {"10"}}); code != http.StatusSeeOther {
		t.Fatalf("start again: %d", code)
	}
	set(bson.M{"pomodoroStartAt": time.Now().Add(-3 * time.Minute)})
	if code := post("stop", nil); code != http.StatusSeeOther {
		t.Fatalf("stop: %d", code)
	}
	raw = card()
	p := pomodoroOf(raw)
	if p.Phase != "" || p.Count != 0 || p.Minutes != 25 || math.Abs(numberOf(raw["spentTime"])-(2+13.0/60)) > 0.001 {
		t.Errorf("stop should credit partial work and reset the timer: %+v, %v", p, raw["spentTime"])
	}
	timeRows := 0
	for _, row := range historyRows(t, w, b.ID) {
		content, _ := row["newContent"].(map[string]any)
		if row["cardId"] == b.Card && content["field"] == "spentTime" {
			timeRows++
		}
	}
	if timeRows != 2 {
		t.Errorf("expected one History row per timed work change, got %d", timeRows)
	}
}
