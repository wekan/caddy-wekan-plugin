package web

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestMinicardRisk(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	for _, test := range []struct {
		name  string
		input minicardRiskInput
		want  []minicardRiskReason
	}{
		{name: "overdue", input: minicardRiskInput{due: now.Add(-time.Millisecond)}, want: []minicardRiskReason{{key: "at-risk-reason-overdue"}}},
		{name: "complete", input: minicardRiskInput{due: now.Add(-day), complete: true}},
		{name: "blocked alone", input: minicardRiskInput{openBlockers: []string{"One"}}},
		{name: "blocked and idle", input: minicardRiskInput{middleList: true, lastActivity: now.Add(-14 * day), openBlockers: []string{"One", "Two"}},
			want: []minicardRiskReason{{"at-risk-reason-blocked", "One, Two"}, {"at-risk-reason-idle", "14"}}},
		{name: "blocked and due soon", input: minicardRiskInput{due: now.Add(2 * day), checklistDone: 1, checklistTotal: 3, openBlockers: []string{"One"}},
			want: []minicardRiskReason{{key: "at-risk-reason-due-soon"}, {"at-risk-reason-blocked", "One"}}},
		{name: "half done", input: minicardRiskInput{due: now, checklistDone: 1, checklistTotal: 2, openBlockers: []string{"One"}}},
		{name: "idle on last list", input: minicardRiskInput{lastActivity: now.Add(-14 * day), openBlockers: []string{"One"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.input.now = now
			if got := minicardRisk(test.input); !slices.Equal(got, test.want) {
				t.Fatalf("reasons = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestMinicardRiskAccessibleLabel(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	board := newRESTBoard(t, w, login(t, w, "ann"), "Risk")
	if _, err := w.db.Collection("cards").UpdateOne(context.Background(), bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"dueAt": time.Now().Add(-time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	_, html := get(t, client, w.srv.URL+"/b/"+board.ID+"/risk")
	if !strings.Contains(html, `js-minicard-at-risk" role="img" aria-label="At risk: overdue" title="overdue"`) {
		t.Fatal("expected the accessible overdue badge")
	}
}
