package web

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func partKeys(parts []minicardPart) string {
	var out []string
	for _, p := range parts {
		out = append(out, p.Key)
	}
	return strings.Join(out, " ")
}

// The minicard's parts in the Minicard pane's order: its sections', its
// rows', none of a hidden section; the opened card's order is not it.
func TestMinicardParts(t *testing.T) {
	if got := partKeys(minicardParts(bson.M{})); !strings.HasPrefix(got, "cardKind scrum issueType dates spentTime flowtime pomodoro labels stickers location customFields assignee members creator requestedBy assignedBy checklists") {
		t.Fatalf("WeKan's default: %s", got)
	}
	got := partKeys(minicardParts(bson.M{"minicardSettingsSectionOrder": bson.A{"members"}, "minicardFieldOrder": bson.A{"members", "assignee"},
		"cardSettingsSectionOrder": bson.A{"date"}, "cardSettingsHiddenOnMinicard": bson.A{"scrum"}}))
	if !strings.HasPrefix(got, "members assignee creator requestedBy assignedBy dates") || strings.Contains(got, "scrum") || strings.Contains(got, "cardKind") {
		t.Fatalf("the Minicard pane's order, Scrum hidden: %s", got)
	}
}

func TestMinicardFollowsTheMinicardPane(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	rb := newRESTBoard(t, w, login(t, w, "ann"), "Mini")
	due := time.Now().Add(24 * time.Hour)
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": rb.Card}, bson.M{"$set": bson.M{"dueAt": due, "members": bson.A{ann.ID}, "assignees": bson.A{ann.ID}}})
	ac := w.client(t)
	body(t, w.signIn(t, ac, "ann", "pw"))
	order := func() string {
		_, html := get(t, ac, w.srv.URL+"/b/"+rb.ID+"/mini")
		at := map[string]int{"dates": strings.Index(html, `<div class="dates">`), "assignees": strings.Index(html, `minicard-assignees`), "members": strings.Index(html, `minicard-members`)}
		for k, v := range at {
			if v < 0 {
				t.Fatalf("the minicard draws its %s", k)
			}
		}
		keys := []string{"dates", "assignees", "members"}
		for i := 0; i < len(keys); i++ {
			for j := i + 1; j < len(keys); j++ {
				if at[keys[j]] < at[keys[i]] {
					keys[i], keys[j] = keys[j], keys[i]
				}
			}
		}
		return strings.Join(keys, " ")
	}
	if got := order(); got != "dates assignees members" {
		t.Fatalf("the default: %s", got)
	}
	if _, out := methodCall(t, w, ac, "/boards/update", `[{"_id":"`+rb.ID+`"},{"$set":{"minicardSettingsSectionOrder":["members"],"minicardFieldOrder":["members","assignee"]}}]`); out["error"] != nil {
		t.Fatalf("the board admin orders the minicard: %v", out)
	}
	if got := order(); got != "members assignees dates" {
		t.Fatalf("the Minicard pane's order: %s", got)
	}
}

func TestMinicardDateFlags(t *testing.T) {
	date := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	card := &Card{ReceivedAt: &date, StartAt: &date, DueAt: &date, EndAt: &date}
	board := bson.M{"allowsReceivedDate": false, "allowsStartDate": false, "allowsDueDate": true,
		"allowsStartDateOnMinicard": true, "allowsDueDateOnMinicard": false}
	got := minicardDatesOf(board, card, "", nil, cardForecast{})
	if len(got) != 2 || got[0].Kind != "start" || got[1].Kind != "end" {
		t.Fatalf("expected the explicit start and default end dates, got %+v", got)
	}
}

func TestMinicardAtRisk(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Risk")
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	update := func(collection, id string, fields bson.M) {
		t.Helper()
		if _, err := w.db.Collection(collection).UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": fields}); err != nil {
			t.Fatal(err)
		}
	}
	page := func() string {
		t.Helper()
		_, html := get(t, client, w.srv.URL+"/b/"+b.ID+"/risk")
		return html
	}
	details := func() string {
		t.Helper()
		_, html := get(t, client, w.srv.URL+"/b/"+b.ID+"/risk/"+b.Card)
		return html
	}
	const later = "riskLaterList"
	if _, err := w.db.Collection("lists").InsertOne(ctx, bson.M{"_id": later, "boardId": b.ID, "sort": 100, "archived": false}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := w.db.Collection("activities").InsertOne(ctx, bson.M{"_id": randomID(), "boardId": b.ID, "cardId": b.Card,
			"listId": b.List, "oldListId": later, "activityType": "moveCard", "createdAt": time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	update("cards", b.Card, bson.M{"dueAt": time.Now().Add(-time.Hour)})
	if html := page(); !strings.Contains(html, `js-minicard-at-risk" role="img" aria-label="At risk: overdue" title="overdue"`) {
		t.Fatalf("overdue card badge: class=%v tooltip=%v due=%v risk source=%+v order=%v",
			strings.Contains(html, "js-minicard-at-risk"), strings.Contains(html, "overdue"), strings.Contains(html, "minicard-date-due"),
			w.s.riskCards(ctx, bson.A{b.Card}), sideFieldOrder(bson.M{}, "minicard"))
	}
	if html := details(); !strings.Contains(html, "js-card-at-risk") || !strings.Contains(html, "moved back 2 times") {
		t.Fatal("opened card is missing the backward-move reason")
	}
	update("boards", b.ID, bson.M{"allowsAtRiskOnCard": false})
	if strings.Contains(details(), "js-card-at-risk") {
		t.Fatal("opened card shows the disabled At Risk row")
	}
	update("cards", b.Card, bson.M{"dueComplete": true})
	if strings.Contains(page(), "js-minicard-at-risk") {
		t.Fatal("completed card shows the At Risk badge")
	}
	update("cards", b.Card, bson.M{"dueComplete": false})
	update("boards", b.ID, bson.M{"allowsAtRiskOnMinicard": false})
	if strings.Contains(page(), "js-minicard-at-risk") {
		t.Fatal("card shows an At Risk badge disabled by the board")
	}
}
