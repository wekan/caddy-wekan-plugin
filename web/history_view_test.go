package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestHistoryView(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	w.seedUser(t, "eve", "pw")
	rb := newRESTBoard(t, w, login(t, w, "ann"), "Viewed")
	other := newRESTBoard(t, w, login(t, w, "eve"), "Other")
	var ann User
	_ = w.db.Collection("users").FindOne(ctx, bson.M{"username": "ann"}).Decode(&ann)
	var board Board
	_ = w.db.Collection("boards").FindOne(ctx, bson.M{"_id": rb.ID}).Decode(&board)
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": rb.Card}, bson.M{"$set": bson.M{"description": ""}})
	for i, description := range []string{"First text", "Second banana"} {
		if i > 0 {
			// BSON records creation times with millisecond precision.
			time.Sleep(time.Millisecond)
		}
		if err := w.s.updateRecorded(ctx, ann.ID, "card", rb.Card, bson.M{"$set": bson.M{"description": description}}); err != nil {
			t.Fatal(err)
		}
	}
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	page := w.srv.URL + "/b/" + rb.ID + "/history"
	_, html := get(t, c, page)
	if strings.Count(html, "js-history-row") != 2 || !strings.Contains(html, "Second banana") || !strings.Contains(html, "js-history-contributor") {
		t.Fatalf("the board's rows and its contributor")
	}
	rows := strings.Split(html, "js-history-row")
	if !strings.Contains(rows[1], "Second banana") {
		t.Error("newest first")
	}
	if _, h := get(t, c, page+"?q=banana"); strings.Count(h, "js-history-row") != 1 {
		t.Error("searched")
	}
	if _, h := get(t, c, page+"?card="+rb.Card); strings.Count(h, "js-history-row") != 2 {
		t.Error("the card's history")
	}
	if _, h := get(t, c, page+"?user="+ann.ID); strings.Count(h, "js-history-row") != 2 {
		t.Error("a contributor's changes")
	}
	var placement Card
	if err := w.db.Collection("cards").FindOne(ctx, bson.M{"_id": rb.Card}).Decode(&placement); err != nil {
		t.Fatal(err)
	}
	for scope, id := range map[string]string{"list": placement.ListID, "swimlane": placement.SwimlaneID} {
		res, h := get(t, c, page+"?"+scope+"="+id+"&q=banana")
		if id == "" || res.StatusCode != http.StatusOK || strings.Count(h, "js-history-row") != 1 ||
			!strings.Contains(h, `name="`+scope+`" value="`+id+`"`) {
			t.Errorf("filtered %s History: %d", scope, res.StatusCode)
		}
	}
	for scope, id := range map[string]string{"list": placement.ListID, "swimlane": placement.SwimlaneID} {
		if _, err := w.db.Collection("changeHistory").InsertOne(ctx, bson.M{
			"_id": "legacy-" + scope, "boardId": rb.ID, "entityType": scope, "entityId": id,
			"group": "title", "changeType": "edited", "userId": ann.ID,
			"newContent": bson.M{"field": "title", "value": "Legacy " + scope},
		}); err != nil {
			t.Fatal(err)
		}
		_, h := get(t, c, page+"?"+scope+"="+id+"&q=Legacy")
		if strings.Count(h, "js-history-row") != 1 || !strings.Contains(h, "Legacy "+scope) {
			t.Errorf("expected the legacy %s row in its own history", scope)
		}
	}
	if _, err := w.db.Collection("changeHistory").InsertOne(ctx, bson.M{
		"_id": "move-history", "boardId": rb.ID, "entityType": "card", "entityId": rb.Card, "cardId": rb.Card,
		"group": "position", "changeType": "moved", "userId": ann.ID,
		"newContent": bson.M{"listId": placement.ListID, "lastMoveReason": "Ready for review"},
	}); err != nil {
		t.Fatal(err)
	}
	list := w.s.findDoc(ctx, "lists", bson.M{"_id": eq(placement.ListID)})
	_, moved := get(t, c, page+"?card="+rb.Card+"&group=position")
	if title := docString(list, "title"); title == "" || !strings.Contains(moved, title+" — Ready for review") {
		t.Error("expected the list name and move reason")
	}
	if _, err := w.db.Collection("changeHistory").UpdateOne(ctx, bson.M{"_id": "move-history"},
		bson.M{"$set": bson.M{"newContent.boardId": other.ID}}); err != nil {
		t.Fatal(err)
	}
	_, moved = get(t, c, page+"?card="+rb.Card+"&group=position")
	if !strings.Contains(moved, placement.ListID+" — Ready for review") {
		t.Fatal("expected the saved destination ID for a move to another board")
	}
	for _, fixture := range []struct {
		field string
		value bson.M
	}{
		{"vote", bson.M{"question": "Ship <today>?", "positive": bson.A{"hidden-voter"}}},
		{"poker", bson.M{"estimation": 0, "three": bson.A{"hidden-voter"}}},
	} {
		if _, err := w.db.Collection("changeHistory").InsertOne(ctx, bson.M{
			"_id": fixture.field + "-history", "boardId": rb.ID, "entityType": "card", "entityId": rb.Card,
			"cardId": rb.Card, "group": "customFields", "changeType": "edited", "userId": ann.ID,
			"newContent": bson.M{"field": fixture.field, "value": fixture.value},
		}); err != nil {
			t.Fatal(err)
		}
	}
	_, voting := get(t, c, page+"?card="+rb.Card+"&group=customFields")
	if !strings.Contains(voting, "Ship &lt;today&gt;?") || !strings.Contains(voting, tr("en", "scrum-source-poker")) ||
		!strings.Contains(voting, `class="history-content">0</td>`) || strings.Contains(voting, "hidden-voter") {
		t.Fatalf("voting and Planning Poker summaries: %s", voting)
	}
	if _, err := w.db.Collection("changeHistory").DeleteMany(ctx,
		bson.M{"_id": bson.M{"$in": bson.A{"vote-history", "poker-history"}}}); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		field, group, label string
	}{
		{"requesters", "members", "requested-by"},
		{"assigners", "assignees", "assigned-by"},
	} {
		historyID := fixture.field + "-history"
		if _, err := w.db.Collection("changeHistory").InsertOne(ctx, bson.M{
			"_id": historyID, "boardId": rb.ID, "entityType": "card", "entityId": rb.Card,
			"cardId": rb.Card, "group": fixture.group, "changeType": "edited", "userId": ann.ID,
			"newContent": bson.M{"field": fixture.field, "value": bson.A{ann.ID, "missing-person"}},
		}); err != nil {
			t.Fatal(err)
		}
		_, h := get(t, c, page+"?card="+rb.Card+"&group="+fixture.group)
		if !strings.Contains(h, tr("en", fixture.label)) ||
			!strings.Contains(h, `class="history-content">ann, missing-person</td>`) {
			t.Errorf("%s History label or details missing", fixture.field)
		}
		if _, err := w.db.Collection("changeHistory").DeleteOne(ctx, bson.M{"_id": historyID}); err != nil {
			t.Fatal(err)
		}
	}
	// The menus lead there.
	if _, h := get(t, c, w.srv.URL+"/b/"+rb.ID+"/"+board.Slug+"/"+rb.Card); !strings.Contains(h, `href="/b/`+rb.ID+`/history"`) ||
		!strings.Contains(h, `href="/b/`+rb.ID+`/history?card=`+rb.Card+`"`) {
		t.Error("the board menu and the card menu link to History")
	}
	// Restore the older row from the page: its value is the description again.
	var first bson.M
	_ = w.db.Collection("changeHistory").FindOne(ctx, bson.M{"boardId": rb.ID, "newContent.value": "First text"}).Decode(&first)
	res, restoredBody := post(t, c, w.srv.URL+"/b/"+rb.ID+"/history/restore", url.Values{"id": {docString(first, "_id")}, "back": {"/b/" + rb.ID + "/history?list=" + placement.ListID + "&q=First+text&page=2&group=description&ignored=1"}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/b/"+rb.ID+"/history?group=description&list="+placement.ListID+"&page=2&q=First+text" {
		t.Fatalf("restore: %d %s", res.StatusCode, restoredBody)
	}
	var card bson.M
	_ = w.db.Collection("cards").FindOne(ctx, bson.M{"_id": rb.Card}).Decode(&card)
	if card["description"] != "First text" {
		t.Errorf("restored: %v", card["description"])
	}
	for _, field := range []string{"requesters", "assigners"} {
		cards := w.db.Collection("cards")
		filter := bson.M{"_id": rb.Card}
		clear := bson.M{"$set": bson.M{field: bson.A{}}}
		if _, err := cards.UpdateOne(ctx, filter, clear); err != nil {
			t.Fatal(err)
		}
		if err := w.s.updateRecorded(ctx, ann.ID, "card", rb.Card, bson.M{"$set": bson.M{field: bson.A{ann.ID}}}); err != nil {
			t.Fatal(err)
		}
		var change bson.M
		if err := w.db.Collection("changeHistory").FindOne(ctx, bson.M{
			"boardId": rb.ID, "entityId": rb.Card, "newContent.field": field,
		}).Decode(&change); err != nil {
			t.Fatal(err)
		}
		if _, err := cards.UpdateOne(ctx, filter, clear); err != nil {
			t.Fatal(err)
		}
		res, _ := post(t, c, page+"/restore", url.Values{"id": {docString(change, "_id")}})
		if res.StatusCode != http.StatusSeeOther {
			t.Fatalf("restore %s: %d", field, res.StatusCode)
		}
		if count, err := cards.CountDocuments(ctx, bson.M{"_id": rb.Card, field: ann.ID}); err != nil || count != 1 {
			t.Fatalf("restore %s: matching cards %d, error %v", field, count, err)
		}
	}
	// Negative: somebody not on the board, and a card of another board.
	ec := w.client(t)
	body(t, w.signIn(t, ec, "eve", "pw"))
	if res, h := get(t, ec, page); res.StatusCode != http.StatusNotFound || strings.Contains(h, "banana") {
		t.Errorf("negative: not on the board: %d", res.StatusCode)
	}
	if res, _ := get(t, c, page+"?card="+other.Card); res.StatusCode != http.StatusNotFound {
		t.Errorf("negative: another board's card: %d", res.StatusCode)
	}
	if res, _ := post(t, ec, w.srv.URL+"/b/"+rb.ID+"/history/restore", url.Values{"id": {docString(first, "_id")}}); res.StatusCode != http.StatusNotFound {
		t.Errorf("negative: restore from a board not seen: %d", res.StatusCode)
	}
}

// Member Settings' History: one's own changes on the boards one sees now.
func TestMemberHistoryView(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	w.seedUser(t, "eve", "pw")
	mine := newRESTBoard(t, w, login(t, w, "ann"), "Mine")
	left := newRESTBoard(t, w, login(t, w, "eve"), "Left")
	var ann User
	_ = w.db.Collection("users").FindOne(ctx, bson.M{"username": "ann"}).Decode(&ann)
	setMember(t, w, left.ID, Member{UserID: ann.ID, IsActive: true})
	_ = w.s.updateRecorded(ctx, ann.ID, "card", mine.Card, bson.M{"$set": bson.M{"title": "MINE-EDIT"}})
	_ = w.s.updateRecorded(ctx, ann.ID, "card", left.Card, bson.M{"$set": bson.M{"title": "LEFT-EDIT"}})
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	if _, h := get(t, c, w.srv.URL+"/profile"); !strings.Contains(h, `href="/profile/history"`) {
		t.Error("the profile links to History")
	}
	_, h := get(t, c, w.srv.URL+"/profile/history")
	if !strings.Contains(h, "MINE-EDIT") || !strings.Contains(h, "LEFT-EDIT") || strings.Contains(h, "js-history-contributor") {
		t.Fatal("both boards' changes, and no contributor list")
	}
	_, h = get(t, c, w.srv.URL+"/profile/history?q=MINE&user=other&list=ignored")
	if !strings.Contains(h, `name="back" value="/profile/history?q=MINE"`) ||
		strings.Contains(h, `name="user"`) || strings.Contains(h, `name="list"`) {
		t.Error("member History forms should carry only the active search and page")
	}
	// Negative: once off a board, its changes are not shown.
	setMember(t, w, left.ID, Member{UserID: ann.ID, IsActive: false})
	if _, h := get(t, c, w.srv.URL+"/profile/history"); strings.Contains(h, "LEFT-EDIT") || !strings.Contains(h, "MINE-EDIT") {
		t.Error("negative: a board left is not shown")
	}
	// Restore from it.
	var row bson.M
	_ = w.db.Collection("changeHistory").FindOne(ctx, bson.M{"boardId": mine.ID, "newContent.value": "MINE-EDIT"}).Decode(&row)
	_ = w.s.updateRecorded(ctx, ann.ID, "card", mine.Card, bson.M{"$set": bson.M{"title": "Later"}})
	back := "/profile/history?q=MINE&page=2&group=title&user=other&list=ignored"
	want := "/profile/history?group=title&page=2&q=MINE"
	res, _ := post(t, c, w.srv.URL+"/profile/history/restore",
		url.Values{"id": {docString(row, "_id")}, "back": {back}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != want {
		t.Fatalf("restore: %d, location %q", res.StatusCode, res.Header.Get("Location"))
	}
	var card bson.M
	_ = w.db.Collection("cards").FindOne(ctx, bson.M{"_id": mine.Card}).Decode(&card)
	if card["title"] != "MINE-EDIT" {
		t.Errorf("restored: %v", card["title"])
	}
}

func TestHistoryViewCardFields(t *testing.T) {
	for _, tc := range []struct {
		field, group, label, summary string
		value                        any
	}{
		{"color", "title", "card-settings-card-color", "punainen", "red"},
		{"color", "title", "card-settings-card-color", "#decade", "#decade"},
		{"dueComplete", "dates", "due-complete", "Kyllä", true},
		{"dueComplete", "dates", "due-complete", "Ei", false},
		{"dueComplete", "dates", "due-complete", "—", nil},
		{"receivedAt", "dates", "card-received", "—", nil},
		{"startAt", "dates", "card-start", "—", nil},
		{"dueAt", "dates", "card-due", "—", nil},
		{"endAt", "dates", "card-end", "—", nil},
		{"spentTime", "dates", "spent-time-hours", "0", float64(0)},
		{"spentTime", "dates", "spent-time-hours", "2", int32(2)},
		{"spentTime", "dates", "spent-time-hours", "1.5", float64(1.5)},
		{"isOvertime", "dates", "overtime", "Kyllä", true},
		{"isOvertime", "dates", "overtime", "Ei", false},
		{"archived", "lifecycle", "archived", "Kyllä", true},
		{"archived", "lifecycle", "archived", "Ei", false},
		{"title", "title", "title", "red", "red"},
	} {
		for _, version := range []string{"newContent", "previousContent"} {
			row := map[string]any{"entityType": "card", "group": tc.group,
				version: map[string]any{"field": tc.field, "value": tc.value}}
			content := historyViewContent(row)
			if got := historyViewLabel("fi", row, content); got != tr("fi", tc.label) {
				t.Errorf("%s %s %v label = %q, want %q", version, tc.field, tc.value, got, tr("fi", tc.label))
			}
			if got := historySummary("fi", "", row, content); got != tc.summary {
				t.Errorf("%s %s %v summary = %q, want %q", version, tc.field, tc.value, got, tc.summary)
			}
		}
	}
}

func TestHistoryViewContainerColors(t *testing.T) {
	for _, entity := range []string{"list", "swimlane"} {
		content := map[string]any{"field": "color", "value": "red"}
		row := map[string]any{"entityType": entity, "group": "title", "newContent": content}
		if got, want := historyViewLabel("fi", row, content), tr("fi", entity); got != want {
			t.Errorf("%s label = %q, want %q", entity, got, want)
		}
		if got := historySummary("fi", "", row, content); got != "punainen" {
			t.Errorf("%s color = %q, want punainen", entity, got)
		}
	}
}

func TestHistoryViewChecklistSettings(t *testing.T) {
	for _, tc := range []struct {
		entity, field, label string
	}{
		{"checklist", "hideCheckedChecklistItems", "Piilota ruksatut tarkistuslistan kohdat"},
		{"checklist", "hideAllChecklistItems", "Piilota kaikki tarkistuslistan kohdat"},
		{"checklistItem", "isFinished", "Valmistunut"},
	} {
		row := map[string]any{"entityType": tc.entity, "group": "checklists"}
		content := map[string]any{"field": tc.field, "value": false}
		if got := historyViewLabel("fi", row, content); got != tc.label {
			t.Errorf("%s label = %q, want %q", tc.field, got, tc.label)
		}
		if got := historySummary("fi", "", row, content); got != "Ei" {
			t.Errorf("%s value = %q, want Ei", tc.field, got)
		}
	}
}

func TestHistoryViewWipLimit(t *testing.T) {
	row := map[string]any{"entityType": "list", "group": "title"}
	content := map[string]any{"field": "wipLimit", "value": map[string]any{
		"value": int32(3), "enabled": true, "soft": false,
	}}
	if got := historyViewLabel("en", row, content); got != "Edit WIP Limit" {
		t.Errorf("WIP label = %q", got)
	}
	if got := historySummary("en", "", row, content); got != "3 · Enable WIP Limit: Yes · Soft WIP Limit: No" {
		t.Errorf("WIP summary = %q", got)
	}
}

func TestHistoryViewMoveReason(t *testing.T) {
	row := map[string]any{"entityType": "card", "group": "position"}
	content := map[string]any{"listId": "destination", "lastMoveReason": "Ready for review"}
	if got := historySummary("en", "", row, content); got != "destination — Ready for review" {
		t.Errorf("move summary = %q", got)
	}
	content["lastMoveReason"] = ""
	if got := historySummary("en", "", row, content); got != "destination" {
		t.Errorf("move summary without reason = %q", got)
	}
}

func TestHistoryViewCompoundRuleSummary(t *testing.T) {
	previous := map[string]any{
		"rule":          map[string]any{"title": "Send updates"},
		"trigger":       map[string]any{"desc": "Card moved"},
		"extraTriggers": []any{map[string]any{"activityType": "cardCreated"}},
		"action":        map[string]any{"desc": "Add label"},
		"extraActions":  []any{map[string]any{"actionType": "sendEmail"}},
	}
	current := map[string]any{"rule": nil}
	row := map[string]any{"entityType": "rule", "previousContent": previous, "newContent": current}
	want := "Send updates — Card moved — cardCreated — Add label — sendEmail — " + tr("en", "history-change-removed")
	if got := historySummary("en", "", row, current); got != want {
		t.Fatalf("compound rule summary = %q, want %q", got, want)
	}
}

func TestHistoryViewRemovedScrumRecordSummary(t *testing.T) {
	previous := map[string]any{"records": []any{
		map[string]any{"type": "release", "id": "shared", "document": map[string]any{"name": "First release"}},
		map[string]any{"type": "sprint", "id": "shared", "document": map[string]any{"name": "First sprint"}},
	}}
	current := map[string]any{"records": []any{
		map[string]any{"type": "sprint", "id": "shared", "document": nil},
		map[string]any{"type": "event", "id": "missing", "document": nil},
	}}
	row := map[string]any{"entityType": "scrum", "previousContent": previous, "newContent": current}
	removed := tr("en", "history-change-removed")
	want := "First sprint — " + removed + "; missing — " + removed
	if got := historySummary("en", "", row, current); got != want {
		t.Fatalf("removed Scrum records = %q, want %q", got, want)
	}
}

func TestHistoryViewChecklistTextSummary(t *testing.T) {
	content := map[string]any{"field": "checklistItemsAsText", "value": []any{
		map[string]any{"title": "Checked", "value": map[string]any{"isFinished": true}},
		map[string]any{"title": "Unchecked", "value": map[string]any{"isFinished": false}},
		map[string]any{"title": "New", "lifecycle": true, "value": map[string]any{"title": "New"}},
		map[string]any{"title": "Gone", "lifecycle": true, "value": nil},
	}}
	row := map[string]any{"entityType": "checklist", "group": "checklists", "newContent": content}
	want := "[x] Checked, [ ] Unchecked, " + tr("en", "added") + " New, " + tr("en", "history-change-removed") + " Gone"
	if got := historySummary("en", "", row, content); got != want {
		t.Fatalf("checklist text summary = %q, want %q", got, want)
	}
}

func TestHistoryViewDependencySummary(t *testing.T) {
	entries := []any{
		map[string]any{"cardId": "visible", "type": "blocks"},
		map[string]any{"cardId": "unknown", "type": "is-blocked-by"},
		"legacy",
	}
	titleOf := func(id string) string {
		if id == "visible" {
			return "Visible card"
		}
		return id
	}
	if got := historyDependencySummary("en", entries, titleOf); got != "Blocks: Visible card; Is blocked by: unknown; legacy" {
		t.Fatalf("dependency summary = %q", got)
	}
	if got := historyDependencySummary("en", nil, titleOf); got != "—" {
		t.Fatalf("cleared dependency summary = %q", got)
	}
}

func TestHistoryViewDocumentSummary(t *testing.T) {
	for _, tc := range []struct {
		content map[string]any
		want    string
	}{
		{map[string]any{"description": "Previous description"}, "Previous description"},
		{map[string]any{"document": map[string]any{"description": "Previous description"}}, "Previous description"},
		{map[string]any{"document": map[string]any{"text": "Deleted comment", "description": "Metadata"}}, "Deleted comment"},
		{map[string]any{"deleted": true, "document": map[string]any{"name": "Removed file.txt"}}, "Removed file.txt"},
		{map[string]any{"deleted": true}, tr("en", "history-change-removed")},
	} {
		row := map[string]any{"entityType": "card", "previousContent": tc.content}
		if got := historySummary("en", "", row, historyViewContent(row)); got != tc.want {
			t.Errorf("document summary = %q, want %q", got, tc.want)
		}
	}
}

func TestHistoryViewLifecycleFilter(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	board := newRESTBoard(t, w, login(t, w, "ann"), "History")
	ctx := context.Background()
	var ann User
	if err := w.db.Collection("users").FindOne(ctx, bson.M{"username": "ann"}).Decode(&ann); err != nil {
		t.Fatal(err)
	}
	deletedAt := time.Date(2026, 11, 27, 21, 30, 0, 0, time.UTC)
	for _, entry := range []struct {
		group, field string
		value        any
	}{
		{"description", "description", "Other history"},
		{"lifecycle", "deletedAt", deletedAt},
	} {
		if _, err := w.db.Collection("changeHistory").InsertOne(ctx, bson.M{
			"_id": entry.field, "boardId": board.ID, "userId": ann.ID, "group": entry.group,
			"entityType": "card", "entityId": board.Card, "cardId": board.Card, "changeType": "edited",
			"newContent": bson.M{"field": entry.field, "value": entry.value},
		}); err != nil {
			t.Fatal(err)
		}
	}
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	_, html := get(t, c, w.srv.URL+"/b/"+board.ID+"/history?group=lifecycle")
	if strings.Count(html, "js-history-row") != 1 || !strings.Contains(html, "2026-11-27 21:30") || strings.Contains(html, "Other history") ||
		!strings.Contains(html, `value="lifecycle" selected`) {
		t.Fatal("expected only the lifecycle row")
	}
	if _, err := w.db.Collection("changeHistory").InsertOne(ctx, bson.M{
		"_id": "document-removal", "boardId": board.ID, "userId": ann.ID, "group": "lifecycle",
		"entityType": "attachment", "entityId": "removed-file", "cardId": board.Card, "changeType": "removed",
		"previousContent": bson.M{"deleted": true, "document": bson.M{"name": "Notes <draft>.txt"}},
	}); err != nil {
		t.Fatal(err)
	}
	_, attachment := get(t, c, w.srv.URL+"/b/"+board.ID+"/history?group=lifecycle&q=Notes")
	if strings.Count(attachment, "js-history-row") != 1 || !strings.Contains(attachment, "Notes &lt;draft&gt;.txt") {
		t.Fatal("expected escaped attachment filename in History")
	}
	_, _ = w.db.Collection("changeHistory").DeleteOne(ctx, bson.M{"_id": "document-removal"})
	for i := range 25 {
		if _, err := w.db.Collection("changeHistory").InsertOne(ctx, bson.M{
			"_id": fmt.Sprintf("description-%d", i), "boardId": board.ID, "userId": ann.ID,
			"group": "description", "entityType": "card", "entityId": board.Card, "cardId": board.Card,
			"changeType": "edited", "newContent": bson.M{"field": "description", "value": "Other history"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	_, html = get(t, c, w.srv.URL+"/b/"+board.ID+"/history?group=description&page=2")
	if strings.Count(html, "js-history-row") != 1 || !strings.Contains(html, "2 / 2") ||
		!strings.Contains(html, `name="back" value="/b/`+board.ID+`/history?group=description&amp;page=2"`) {
		t.Fatal("expected the restore form to return to the second page of the same group")
	}

}

func TestHistoryViewIncompleteDates(t *testing.T) {
	for _, tc := range []struct{ entity, group, field string }{
		{"card", "dates", "receivedAt"}, {"card", "dates", "startAt"}, {"card", "dates", "dueAt"}, {"card", "dates", "endAt"},
		{"list", "lifecycle", "deletedAt"}, {"swimlane", "lifecycle", "deletedAt"}, {"card", "lifecycle", "deletedAt"},
		{"checklist", "checklists", "dueAt"}, {"checklistItem", "checklists", "dueAt"},
		{"card", "customFields", "vote.end"}, {"card", "customFields", "poker.end"},
	} {
		known := map[string]any{"field": tc.field, "value": int64(1795815000000), "isDate": true}
		empty := map[string]any{"field": tc.field, "value": nil}
		const date = "2026-11-27 21:30"
		for _, change := range []struct {
			kind          string
			before, after any
			want          string
		}{
			{"added", nil, known, "— → " + date}, {"removed", known, nil, date + " → —"},
			{"edited", nil, known, date}, {"edited", known, nil, date},
			{"edited", empty, known, "— → " + date}, {"edited", known, empty, date + " → —"},
			{"edited", map[string]any{"field": "other", "value": nil}, known, date},
			{"edited", map[string]any{"field": tc.field}, known, date},
		} {
			row := map[string]any{"entityType": tc.entity, "group": tc.group, "changeType": change.kind, "previousContent": change.before, "newContent": change.after}
			if got := historySummary("en", "", row, historyViewContent(row)); got != change.want {
				t.Errorf("%s %s %s: got %q want %q", tc.entity, tc.field, change.kind, got, change.want)
			}
		}
	}
}

func TestHistoryViewIntegerDate(t *testing.T) {
	row := map[string]any{"entityType": "card", "group": "dates"}
	content := map[string]any{"field": "dueAt", "value": int64(1795815000000), "isDate": true}
	if got := historySummary("en", "", row, content); got != "2026-11-27 21:30" {
		t.Errorf("integer date summary = %q", got)
	}
	value, ok := historyValue(content)
	if date, isDate := value.(time.Time); !ok || !isDate || date.UnixMilli() != 1795815000000 {
		t.Fatalf("integer date replay = %v, %v", value, ok)
	}
	for _, malformed := range []any{"1795815000000", 1.5, int64(8640000000000001)} {
		content["value"] = malformed
		if _, ok := historyValue(content); ok || historySummary("en", "", row, content) != "" {
			t.Errorf("invalid date %v should not be used", malformed)
		}
	}
}

func TestHistoryShowsBoardLabelAndMemberNames(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	member := w.seedUser(t, "active-member", "pw")
	outsider := w.seedUser(t, "outside-user", "pw")
	board := newRESTBoard(t, w, login(t, w, "ann"), "History board")
	setMember(t, w, board.ID, Member{UserID: member.ID, IsActive: true})
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": board.ID}, bson.M{
		"$set": bson.M{"labels": []Label{{ID: "history-label", Name: "Review <now>"}}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		field, group, want string
		values             bson.A
	}{
		{"labelIds", "labels", "Review &lt;now&gt;, missing-label", bson.A{"history-label", "missing-label"}},
		{"members", "members", "active-member, " + outsider.ID, bson.A{member.ID, outsider.ID}},
		{"assignees", "assignees", "active-member", bson.A{member.ID}},
	} {
		if _, err := w.db.Collection("changeHistory").InsertOne(ctx, bson.M{
			"_id": randomID(), "boardId": board.ID, "entityType": "card", "entityId": board.Card,
			"cardId": board.Card, "userId": ann.ID, "group": item.group, "changeType": "edited",
			"newContent": bson.M{"field": item.field, "value": item.values},
		}); err != nil {
			t.Fatal(err)
		}
		c := w.client(t)
		body(t, w.signIn(t, c, "ann", "pw"))
		address := w.srv.URL + "/b/" + board.ID + "/history?group=" + item.group
		res, html := get(t, c, address)
		if res.StatusCode != http.StatusOK || !strings.Contains(html, item.want) || strings.Contains(html, "outside-user") {
			t.Fatalf("%s: expected %q and board-scoped names, got %d: %s", item.group, item.want, res.StatusCode, html)
		}
	}
}

func TestHistoryViewPokerTransitions(t *testing.T) {
	estimated := map[string]any{"field": "poker", "value": map[string]any{"question": true, "estimation": 0}}
	cleared := map[string]any{"field": "poker", "value": map[string]any{"question": true}}
	for _, tc := range []struct {
		kind          string
		before, after any
		want          string
	}{
		{"edited", estimated, cleared, "0 → —"},
		{"edited", cleared, estimated, "— → 0"},
		{"added", nil, estimated, "— → 0"},
		{"removed", estimated, nil, "0 → —"},
		{"edited", estimated, nil, "0"},
	} {
		row := map[string]any{"entityType": "card", "changeType": tc.kind, "previousContent": tc.before, "newContent": tc.after}
		content := historyViewContent(row)
		if got := historySummary("en", "", row, content); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
		if got := historyViewLabel("en", row, content); got != tr("en", "scrum-source-poker") {
			t.Errorf("unexpected label %q", got)
		}
	}
}

func TestHistoryViewVotingSummary(t *testing.T) {
	row := map[string]any{"entityType": "card", "group": "customFields"}
	for _, tc := range []struct {
		field, label, want string
		value              any
	}{
		{"vote", "vote-question", "Ship this?", map[string]any{"question": "Ship this?", "positive": []any{"voter"}}},
		{"vote", "vote-question", "—", map[string]any{"negative": []any{"voter"}}},
		{"poker", "scrum-source-poker", "0", map[string]any{"estimation": int32(0)}},
		{"poker", "scrum-source-poker", "3.5", map[string]any{"estimation": 3.5}},
		{"poker", "scrum-source-poker", "—", map[string]any{"estimation": "3", "three": []any{"voter"}}},
	} {
		content := map[string]any{"field": tc.field, "value": tc.value}
		if got := historyViewLabel("en", row, content); got != tr("en", tc.label) {
			t.Errorf("%s label: %q", tc.field, got)
		}
		if got := historySummary("en", "", row, content); got != tc.want {
			t.Errorf("%s summary: got %q, want %q", tc.field, got, tc.want)
		}
	}
}

func TestCardPeoplePickerHistory(t *testing.T) {
	for _, role := range []struct{ name, setting string }{
		{"requester", "allowsRequestedBy"}, {"assigner", "allowsAssignedBy"},
	} {
		t.Run(role.name, func(t *testing.T) { testCardPeoplePickerHistory(t, role.name, role.setting) })
	}
}

func testCardPeoplePickerHistory(t *testing.T, role, setting string) {
	w := newTestWeKan(t)
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	board := newRESTBoard(t, w, login(t, w, "ann"), "Requester board")
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	endpoint := w.srv.URL + "/b/" + board.ID + "/cards/" + board.Card + "/people"
	change := func(field, id string, want int) {
		t.Helper()
		res, _ := post(t, client, endpoint, url.Values{"field": {field}, "value": {id}})
		if res.StatusCode != want {
			t.Fatalf("%s: got %d, want %d", field, res.StatusCode, want)
		}
	}
	arrayField := role + "s"
	cards := w.db.Collection("cards")
	cardFilter := bson.M{"_id": eq(board.Card)}
	replay := func(method, key, wantError string) {
		t.Helper()
		req, err := http.NewRequest("POST", w.srv.URL+"/_methods/changeHistory."+method, strings.NewReader(fmt.Sprintf("[%q]", board.ID)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var reply struct {
			Result map[string]any
			Error  string
		}
		if err := json.Unmarshal([]byte(body(t, res)), &reply); err != nil {
			t.Fatal(err)
		}
		if wantError != "" {
			if reply.Error != wantError {
				t.Fatalf("%s: expected %s, got %+v", method, wantError, reply)
			}
		} else if reply.Error != "" || reply.Result[key] != true {
			t.Fatalf("%s: %+v", method, reply)
		}
	}
	countPeople := func(id string, want int64) {
		t.Helper()
		count, err := cards.CountDocuments(ctx, bson.M{"_id": eq(board.Card), arrayField: id})
		if err != nil || count != want {
			t.Fatalf("%s: got %d cards, want %d (%v)", role, count, want, err)
		}
	}
	change(role+"-add", bob.ID, http.StatusBadRequest)
	change(role+"-add", ann.ID, http.StatusSeeOther)
	change(role+"-add", ann.ID, http.StatusSeeOther)
	replay("undoLast", "undone", "")
	countPeople(ann.ID, 0)
	replay("redoLast", "redone", "")
	countPeople(ann.ID, 1)
	var live Board
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(board.ID)}).Decode(&live); err != nil {
		t.Fatal(err)
	}
	cardPage := w.srv.URL + "/b/" + board.ID + "/" + live.Slug + "/" + board.Card
	res, page := get(t, client, cardPage)
	if res.StatusCode != http.StatusOK || !strings.Contains(page, `class="card-`+role+`">ann</span>`) ||
		!strings.Contains(page, "js-remove-card-"+role) {
		t.Fatal("selected requester missing from Weddy's card people section")
	}
	change(role+"-remove", ann.ID, http.StatusSeeOther)
	change(role+"-remove", ann.ID, http.StatusSeeOther)
	_, page = get(t, client, cardPage)
	if strings.Contains(page, `class="card-`+role+`">ann</span>`) || !strings.Contains(page, "js-add-card-"+role) {
		t.Fatal("removed requester missing from the picker choices")
	}
	filter := bson.M{"entityId": eq(board.Card), "newContent.field": arrayField, "isCheckpoint": bson.M{"$ne": true}}
	history := w.db.Collection("changeHistory")
	if count, err := history.CountDocuments(ctx, filter); err != nil || count != 2 {
		t.Fatalf("want two requester changes, got %d (%v)", count, err)
	}
	for kind, expected := range map[string]int{"added": 1, "removed": 0} {
		var row bson.M
		if err := history.FindOne(ctx, bson.M{"entityId": eq(board.Card), "newContent.field": role + "s", "changeType": kind}).Decode(&row); err != nil {
			t.Fatal(err)
		}
		doc := plain(row).(map[string]any)
		for key, size := range map[string]int{"previousContent": 1 - expected, "newContent": expected} {
			snapshot, _ := doc[key].(map[string]any)
			value, _ := snapshot["value"].([]any)
			if len(value) != size || (size != 0 && value[0] != ann.ID) {
				t.Fatalf("%s %s snapshot: %v", kind, key, value)
			}
		}
	}
	if _, err := cards.UpdateOne(ctx, cardFilter, bson.M{"$set": bson.M{arrayField: bson.A{bob.ID}}}); err != nil {
		t.Fatal(err)
	}
	replay("undoLast", "undone", "history-conflict")
	countPeople(bob.ID, 1)
	if _, err := cards.UpdateOne(ctx, cardFilter, bson.M{"$set": bson.M{arrayField: bson.A{}}}); err != nil {
		t.Fatal(err)
	}
	replay("undoLast", "undone", "")
	countPeople(ann.ID, 1)
	replay("redoLast", "redone", "")
	countPeople(ann.ID, 0)
	wrapper := newRESTBoard(t, w, login(t, w, "ann"), "Linked requester board")
	if _, err := cards.UpdateOne(ctx, bson.M{"_id": eq(wrapper.Card)},
		bson.M{"$set": bson.M{"type": "cardType-linkedCard", "linkedId": board.Card}}); err != nil {
		t.Fatal(err)
	}
	endpoint = w.srv.URL + "/b/" + wrapper.ID + "/cards/" + wrapper.Card + "/people"
	change(role+"-add", ann.ID, http.StatusSeeOther)
	for id, want := range map[string]int64{board.Card: 1, wrapper.Card: 0} {
		count, err := cards.CountDocuments(ctx, bson.M{"_id": eq(id), role + "s": ann.ID})
		if err != nil || count != want {
			t.Fatalf("linked edit card %s: got %d, want %d (%v)", id, count, want, err)
		}
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": eq(board.ID)},
		bson.M{"$set": bson.M{setting: false}}); err != nil {
		t.Fatal(err)
	}
	change(role+"-remove", ann.ID, http.StatusForbidden)
	replay("undoLast", "undone", "not-authorized")
	countPeople(ann.ID, 1)
}

func TestHistoryViewMissingScalarSnapshots(t *testing.T) {
	for _, tc := range []struct {
		entity, field string
		value         any
		label         string
	}{
		{"card", "title", "Review", "Review"},
		{"list", "title", "Review", "Review"},
		{"swimlane", "title", "Review", "Review"},
		{"checklist", "title", "Review", "Review"},
		{"checklistItem", "title", "Review", "Review"},
		{"attachment", "name", "Review", "Review"},
		{"checklistItem", "sort", int32(0), "0"},
		{"checklistItem", "isFinished", false, "Ei"},
		{"checklist", "hideCheckedChecklistItems", true, "Kyllä"},
		{"list", "archived", false, "Ei"},
		{"swimlane", "archived", true, "Kyllä"},
		{"checklist", "resetInterval", "daily", tr("fi", "checklist-reset-interval-daily")},
	} {
		known := map[string]any{"field": tc.field, "value": tc.value}
		empty := map[string]any{"field": tc.field, "value": nil}
		for _, change := range []struct {
			kind          string
			before, after any
			want          string
		}{
			{"removed", known, nil, tc.label + " → —"},
			{"added", nil, known, "— → " + tc.label},
			{"edited", nil, known, tc.label},
			{"edited", known, nil, tc.label},
			{"edited", known, empty, tc.label + " → —"},
			{"edited", empty, known, "— → " + tc.label},
		} {
			row := map[string]any{"entityType": tc.entity, "changeType": change.kind, "previousContent": change.before, "newContent": change.after}
			if got := historySummary("fi", "", row, historyViewContent(row)); got != change.want {
				t.Errorf("%s %s: got %q want %q", tc.field, change.kind, got, change.want)
			}
		}
	}
}

func TestHistoryViewListChanges(t *testing.T) {
	known := map[string]any{"field": "members", "value": []any{"alice"}}
	empty := map[string]any{"field": "members", "value": []any{}}
	display := func(entries []any) string { return historyNamedValues(entries, func(id string) string { return id }) }
	for _, tc := range []struct {
		kind          string
		before, after any
		want          string
	}{
		{"added", nil, known, "— → alice"},
		{"removed", known, nil, "alice → —"},
		{"edited", nil, known, "alice"},
		{"edited", known, nil, "alice"},
		{"edited", empty, known, "— → alice"},
		{"edited", known, empty, "alice → —"},
		{"edited", known, known, "alice"},
		{"edited", map[string]any{"field": "labels", "value": []any{}}, known, "alice"},
	} {
		row := map[string]any{"changeType": tc.kind, "previousContent": tc.before, "newContent": tc.after}
		if got := historyListChange(row, historyViewContent(row), display); got != tc.want {
			t.Errorf("%v: got %q want %q", row, got, tc.want)
		}
	}
}

func TestHistoryViewReferenceScope(t *testing.T) {
	known := map[string]any{"field": "coverId", "value": "image"}
	resolve := func(snapshot map[string]any) string {
		if snapshot == nil {
			return "—"
		}
		if snapshot["field"] != "coverId" || snapshot["value"] != "image" {
			t.Fatalf("unexpected lookup: %v", snapshot)
		}
		return "cover.png"
	}
	for _, tc := range []struct {
		kind          string
		before, after any
		want          string
	}{
		{"added", nil, known, "— → cover.png"},
		{"removed", known, nil, "cover.png → —"},
		{"edited", known, nil, "cover.png"},
		{"edited", nil, known, "cover.png"},
		{"edited", map[string]any{"field": "other", "value": "image"}, known, "cover.png"},
		{"edited", map[string]any{"field": "coverId"}, known, "cover.png"},
	} {
		row := map[string]any{"changeType": tc.kind, "previousContent": tc.before, "newContent": tc.after}
		if got := historyReferenceSummary(row, known, resolve); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.kind, got, tc.want)
		}
	}
}

func TestHistoryViewReorderSummary(t *testing.T) {
	before := map[string]any{"listId": "list", "sort": int32(0)}
	for _, tc := range []struct {
		after map[string]any
		want  string
	}{
		{map[string]any{"listId": "list", "sort": 1.5}, "0 → 1.5"},
		{map[string]any{"listId": "list", "sort": 0}, ""},
		{map[string]any{"listId": "list", "sort": "3"}, ""},
		{map[string]any{"listId": "list"}, ""},
		{map[string]any{"listId": "list", "sort": 2, "swimlaneId": "other"}, ""},
		{map[string]any{"listId": "other", "sort": 2}, ""},
		{map[string]any{"listId": "list", "boardId": "other", "sort": 2}, ""},
	} {
		if got := historyReorderSummary(before, tc.after); got != tc.want {
			t.Errorf("%v: got %q want %q", tc.after, got, tc.want)
		}
	}
}
