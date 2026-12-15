package web

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"testing"
	"time"
)

func TestCardForecast(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	start := now.Add(-10 * day)
	cards := []forecastCardInput{
		{created: start, end: start.Add(2 * day)},
		{created: start, archived: true, archivedAt: start.Add(5 * day)},
		{created: start, start: start.Add(day), complete: true, modified: start.Add(4 * day)},
		{created: start, end: start.Add(-day)},
		{created: start.Add(-200 * day), end: start.Add(-190 * day)},
		{created: start},
	}
	want := []float64{float64((2 * day).Milliseconds()), float64((5 * day).Milliseconds()), float64((3 * day).Milliseconds())}
	if got := cardCycleTimes(cards, now); !slices.Equal(got, want) {
		t.Fatalf("cycle times: %v, want %v", got, want)
	}
	samples := make([]float64, 10)
	for i := range samples {
		samples[i] = float64((time.Duration(i+1) * day).Milliseconds())
	}
	start = now.Add(-4 * day)
	result, ok := forecastForCard(forecastCardInput{created: start}, samples, now)
	if !ok || !result.p50.Equal(start.Add(7*day)) || !result.p85.Equal(start.Add(9*day)) {
		t.Fatalf("forecast = %+v, enough = %v", result, ok)
	}
	if _, ok := forecastForCard(forecastCardInput{created: now.Add(-7 * day)}, samples, now); ok {
		t.Fatal("forecast appeared with fewer than five eligible samples")
	}
	if _, ok := forecastForCard(forecastCardInput{created: start, complete: true}, samples, now); ok {
		t.Fatal("forecast appeared for a completed card")
	}
}

func TestMinicardForecast(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Forecast")
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	now := time.Now().UTC()
	cards := w.db.Collection("cards")
	if _, err := cards.UpdateOne(ctx, bson.M{"_id": b.Card}, bson.M{"$set": bson.M{"startAt": now.Add(-time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		_, err := cards.InsertOne(ctx, bson.M{"_id": fmt.Sprintf("forecastSample%d", i), "boardId": b.ID, "archived": true, "archivedAt": now, "createdAt": now.Add(-time.Duration(i) * 24 * time.Hour), "modifiedAt": now, "assignees": bson.A{ann.ID}})
		if err != nil {
			t.Fatal(err)
		}
	}
	restricted := w.seedUser(t, "restricted", "pw")
	scopedBoard := &Board{ID: b.ID, Members: []Member{{UserID: restricted.ID, IsActive: true, IsReadAssignedOnly: true}}}
	if got := w.s.forecastSamples(ctx, scopedBoard, restricted, now); len(got) != 0 {
		t.Fatal("assigned-only member counted completed cards assigned to someone else")
	}
	if _, err := cards.UpdateOne(ctx, bson.M{"_id": "forecastSample5"}, bson.M{"$set": bson.M{"assignees": bson.A{restricted.ID}}}); err != nil {
		t.Fatal(err)
	}
	if got := w.s.forecastSamples(ctx, scopedBoard, restricted, now); len(got) != 1 {
		t.Fatalf("assigned-only member got %d samples, want one", len(got))
	}
	page := func() string {
		t.Helper()
		_, html := get(t, client, w.srv.URL+"/b/"+b.ID+"/forecast")
		return html
	}
	details := func() string {
		t.Helper()
		_, html := get(t, client, w.srv.URL+"/b/"+b.ID+"/forecast/"+b.Card)
		return html
	}
	if html := details(); !strings.Contains(html, "js-card-forecast") || !strings.Contains(html, "50 % by ") {
		t.Fatal("opened card is missing the forecast date")
	}
	boards := w.db.Collection("boards")
	if _, err := boards.UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsForecastOnCard": false}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(details(), "js-card-forecast") {
		t.Fatal("opened card shows a disabled forecast")
	}
	if _, err := boards.UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$unset": bson.M{"allowsForecastOnCard": ""}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(page(), "js-minicard-forecast") {
		t.Fatal("forecast appeared before enabling Show on Minicard")
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsForecastOnMinicard": true}}); err != nil {
		t.Fatal(err)
	}
	if html := page(); !strings.Contains(html, `js-minicard-forecast" role="img" aria-label="50 % by `) {
		t.Fatal("forecast badge or tooltip is missing")
	}
	if _, err := cards.DeleteOne(ctx, bson.M{"_id": "forecastSample5"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(page(), "js-minicard-forecast") {
		t.Fatal("forecast appeared with four samples")
	}
	if html := details(); !strings.Contains(html, "js-card-forecast") || !strings.Contains(html, "Not enough finished cards to forecast") {
		t.Fatal("opened card is missing the insufficient history message")
	}

}
