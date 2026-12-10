package web

import (
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestGlobalSearchPagination(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	token := login(t, w, "ann")
	for boardIndex, size := range []int{50, 2} {
		board := newRESTBoard(t, w, token, fmt.Sprintf("Board %d", boardIndex))
		if _, err := w.db.Collection("boards").UpdateOne(t.Context(), bson.M{"_id": board.ID},
			bson.M{"$set": bson.M{"permission": "public"}}); err != nil {
			t.Fatal(err)
		}
		for i := range size {
			id := fmt.Sprintf("search-%d-%02d", boardIndex, i)
			if _, err := w.db.Collection("cards").InsertOne(t.Context(), bson.M{
				"_id": id, "boardId": board.ID, "listId": board.List, "swimlaneId": board.Swimlane,
				"title": "Needle " + id, "archived": false, "sort": i,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	base := w.srv.URL + "/global-search?q=Needle"
	res, first := get(t, client, base)
	if res.StatusCode != 200 || strings.Count(first, "result-card-wrapper") != 50 || !strings.Contains(first, "js-next-page") {
		t.Fatalf("first page must contain 50 results and a next link, got HTTP %d", res.StatusCode)
	}
	res, second := get(t, client, base+"&page=2")
	if res.StatusCode != 200 || strings.Count(second, "result-card-wrapper") != 2 || !strings.Contains(second, "js-prev-page") || strings.Contains(second, "js-next-page") {
		t.Fatalf("second page must contain 2 results and a previous link, got HTTP %d", res.StatusCode)
	}
	limited := base + "+limit%3A51"
	res, first = get(t, client, limited)
	if res.StatusCode != 200 || strings.Count(first, "result-card-wrapper") != 51 ||
		!strings.Contains(first, `name="q" value="Needle limit:51"`) || !strings.Contains(first, "js-next-page") {
		t.Fatalf("the page size should apply across boards and be retained for navigation, got HTTP %d", res.StatusCode)
	}
	res, second = get(t, client, limited+"&page=2")
	if res.StatusCode != 200 || strings.Count(second, "result-card-wrapper") != 1 || strings.Contains(second, "js-next-page") {
		t.Fatalf("the final page should contain only the remaining result, got HTTP %d", res.StatusCode)
	}
	now := time.Now()
	for _, dated := range []struct {
		id  string
		due time.Time
	}{
		{"search-0-00", now},
		{"search-0-01", now.Add(time.Hour)},
		{"search-1-00", now.Add(2 * time.Hour)},
	} {
		if _, err := w.db.Collection("cards").UpdateOne(t.Context(), bson.M{"_id": dated.id},
			bson.M{"$set": bson.M{"dueAt": dated.due}}); err != nil {
			t.Fatal(err)
		}
	}
	sorted := base + "+sort%3A-due+limit%3A2"
	res, first = get(t, client, sorted)
	earliest, latest := strings.Index(first, "Needle search-0-01"), strings.Index(first, "Needle search-1-00")
	if res.StatusCode != 200 || latest < 0 || earliest < latest || strings.Count(first, "result-card-wrapper") != 2 {
		t.Fatalf("the newest due dates should be first across boards, got HTTP %d", res.StatusCode)
	}
	res, second = get(t, client, sorted+"&page=2")
	if res.StatusCode != 200 || !strings.Contains(second, "Needle search-0-00") ||
		strings.Contains(second, "Needle search-1-00") || strings.Contains(second, "Needle search-0-01") {
		t.Fatalf("the second sorted page should pick up after the first page, got HTTP %d", res.StatusCode)
	}
	w.seedUser(t, "rob", "pw")
	outsider := w.client(t)
	w.signIn(t, outsider, "rob", "pw")
	for _, search := range []string{base, sorted} {
		res, outside := get(t, outsider, search)
		if res.StatusCode != 200 || strings.Contains(outside, "result-card-wrapper") {
			t.Fatalf("global search must exclude public boards the caller has not joined, got HTTP %d", res.StatusCode)
		}
	}
}

func TestGlobalSearchMove(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	board := newRESTBoard(t, w, login(t, w, "ann"), "Search moves")
	list, err := w.s.AddList(t.Context(), &Board{ID: board.ID}, "Done")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("cards").UpdateOne(t.Context(), bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"title": "Needle & pin"}}); err != nil {
		t.Fatal(err)
	}
	search := w.srv.URL + "/global-search?q=Needle+%26+pin"
	res, html := get(t, client, search)
	if res.StatusCode != 200 || !strings.Contains(html, "js-search-move-card") ||
		!strings.Contains(html, fmt.Sprintf(`<option value="%s" selected`, board.List)) {
		t.Fatalf("the result should show its current list, got HTTP %d (selector present: %t)", res.StatusCode, strings.Contains(html, "js-search-move-card"))
	}
	res, err = client.PostForm(w.srv.URL+"/b/"+board.ID+"/cards/"+board.Card+"/move-to",
		url.Values{"boardId": {board.ID}, "listId": {list.ID}, "swimlaneId": {board.Swimlane}, "returnSearch": {"1"}, "q": {"Needle & pin"}, "page": {"1"}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 303 || res.Header.Get("Location") != "/global-search?page=1&q=Needle+%26+pin" {
		t.Fatalf("move should return to the same search, got HTTP %d to %q", res.StatusCode, res.Header.Get("Location"))
	}
	res, html = get(t, client, search)
	if res.StatusCode != 200 || !strings.Contains(html, fmt.Sprintf(`<option value="%s" selected`, list.ID)) {
		t.Fatalf("the result should remain in the search with its new list, got HTTP %d", res.StatusCode)
	}
	reader := w.seedUser(t, "rob", "pw")
	if _, err := w.db.Collection("boards").UpdateOne(t.Context(), bson.M{"_id": board.ID}, bson.M{"$push": bson.M{"members": bson.M{"userId": reader.ID, "isActive": true, "isReadOnly": true}}}); err != nil {
		t.Fatal(err)
	}
	readOnly := w.client(t)
	w.signIn(t, readOnly, "rob", "pw")
	res, html = get(t, readOnly, search)
	if res.StatusCode != 200 || !strings.Contains(html, "result-card-wrapper") || strings.Contains(html, "js-search-move-card") {
		t.Fatalf("a read-only member should see the card without a list selector, got HTTP %d", res.StatusCode)
	}
}

func TestGlobalSearchQueryGroups(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	query := parseGlobalSearch(`note tituluschartae:"Alpha [card]" title:Beta debitum:praeteritum`+"\u2003creatum:week", "la", now)
	if query.text != "note" || len(query.filters) != 3 {
		t.Fatalf("plain text and three operator groups expected, got %#v", query)
	}
	or := query.filters[0].(bson.M)["$or"].(bson.A)
	if len(or) != 2 || or[0].(bson.M)["title"] != (bson.Regex{Pattern: `Alpha \[card\]`, Options: "i"}) {
		t.Fatalf("title aliases should share one group and escape punctuation, got %#v", or)
	}
	if due := query.filters[1].(bson.M)["dueAt"].(bson.M)["$lt"]; due != now {
		t.Fatalf("overdue cutoff must be now, got %v", due)
	}
	weekEnd := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	if created := query.filters[2].(bson.M)["createdAt"].(bson.M)["$lt"]; created != weekEnd {
		t.Fatalf("week cutoff must be Monday at midnight, got %v", created)
	}
}

func TestGlobalSearchPageSize(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		query string
		text  string
		size  int64
	}{
		{"Needle raja:2", "Needle", 2},
		{"raja:2 limit:3", "", 3},
		{"limit:0", "limit:0", 0},
		{"limit:9999", "", 500},
	} {
		query := parseGlobalSearch(tc.query, "fi", now)
		if query.text != tc.text || query.pageSize != tc.size {
			t.Errorf("%q: got text %q and page size %d, want %q and %d", tc.query, query.text, query.pageSize, tc.text, tc.size)
		}
	}
}

func TestGlobalSearchLocalizedSort(t *testing.T) {
	query := parseGlobalSearch("Needle lajittele:-erääntyy", "fi", time.Now())
	if query.text != "Needle" || len(query.sort) != 2 || query.sort[0] != (bson.E{Key: "dueAt", Value: -1}) ||
		query.sort[1] != (bson.E{Key: "_id", Value: 1}) {
		t.Fatalf("localized descending sort should preserve the search text and break ties by ID, got %#v", query)
	}
}

func TestGlobalSearchLabels(t *testing.T) {
	w := newTestWeKan(t)
	owner := w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	token := login(t, w, "ann")
	updates := func(collection, id string, values bson.M) {
		t.Helper()
		if _, err := w.db.Collection(collection).UpdateOne(t.Context(), bson.M{"_id": id},
			bson.M{"$set": values}); err != nil {
			t.Fatal(err)
		}
	}
	updates("users", owner.ID, bson.M{"profile.language": "fi"})
	for _, fixture := range []struct {
		title, label, color string
	}{
		{"Candidate card", "Release [candidate]", "blue"},
		{"Ready card", "Ready", "green"},
		{"Other card", "Different label", "red"},
	} {
		board := newRESTBoard(t, w, token, fixture.title+" board")
		updates("boards", board.ID, bson.M{"labels": []Label{{ID: "shared-label", Name: fixture.label, Color: fixture.color}}})
		updates("cards", board.Card, bson.M{"title": fixture.title, "labelIds": bson.A{"shared-label"}})
	}
	for _, tc := range []struct {
		query   string
		matches []string
	}{
		{`nimilappu:"[candidate]"`, []string{"Candidate card"}},
		{`#GREEN label:blue`, []string{"Candidate card", "Ready card"}},
		{`#[candidate] title:Ready`, nil},
	} {
		res, html := get(t, client, w.srv.URL+"/global-search?q="+url.QueryEscape(tc.query))
		if res.StatusCode != 200 || strings.Count(html, "result-card-wrapper") != len(tc.matches) {
			t.Errorf("%q: expected %d results, got HTTP %d and %d results", tc.query, len(tc.matches), res.StatusCode, strings.Count(html, "result-card-wrapper"))
			continue
		}
		for _, title := range tc.matches {
			if !strings.Contains(html, title) {
				t.Errorf("%q: missing %q", tc.query, title)
			}
		}
	}
}

func TestGlobalSearchPeople(t *testing.T) {
	w := newTestWeKan(t)
	owner := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	matchingPrefix := w.seedUser(t, "bobby", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "People search")
	if _, err := w.db.Collection("users").UpdateOne(t.Context(), bson.M{"_id": owner.ID},
		bson.M{"$set": bson.M{"profile.language": "fi"}}); err != nil {
		t.Fatal(err)
	}
	for i, card := range []bson.M{
		{"title": "Member card", "members": bson.A{bob.ID}, "userId": owner.ID},
		{"title": "Assigned card", "assignees": bson.A{bob.ID}, "userId": owner.ID},
		{"title": "Created card", "userId": bob.ID},
		{"title": "Other card", "members": bson.A{matchingPrefix.ID}, "userId": owner.ID},
	} {
		card["_id"] = fmt.Sprintf("people-%d", i)
		card["boardId"], card["listId"], card["swimlaneId"], card["archived"] = b.ID, b.List, b.Swimlane, false
		if _, err := w.db.Collection("cards").InsertOne(t.Context(), card); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"@BoB", []string{"Member card", "Assigned card"}},
		{"jäsen:bob", []string{"Member card"}},
		{"assignee:BOB creator:me", []string{"Assigned card"}},
		{"luoja:bob", []string{"Created card"}},
		{"member:missing member:bob", []string{"Member card"}},
		{"user:bo", nil},
	} {
		res, html := get(t, client, w.srv.URL+"/global-search?q="+url.QueryEscape(tc.query))
		if res.StatusCode != 200 || strings.Count(html, "result-card-wrapper") != len(tc.want) {
			t.Errorf("%q: expected %d results, got HTTP %d and %d results", tc.query, len(tc.want), res.StatusCode, strings.Count(html, "result-card-wrapper"))
			continue
		}
		for _, title := range tc.want {
			if !strings.Contains(html, title) {
				t.Errorf("%q: missing %q", tc.query, title)
			}
		}
	}
}

func TestGlobalSearchComments(t *testing.T) {
	w := newTestWeKan(t)
	owner := w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Comment search")
	other := newRESTBoard(t, w, token, "Other board")
	update := func(collection, id string, values bson.M) {
		t.Helper()
		if _, err := w.db.Collection(collection).UpdateOne(t.Context(), bson.M{"_id": id},
			bson.M{"$set": values}); err != nil {
			t.Fatal(err)
		}
	}
	update("users", owner.ID, bson.M{"profile.language": "fi"})
	update("cards", board.Card, bson.M{"title": "Expected card"})
	update("cards", other.Card, bson.M{"title": "Unrelated card", "description": "Review [today]"})
	for _, comment := range []bson.M{
		{"_id": "comment-legacy", "cardId": board.Card, "text": "Review [today]"},
		{"_id": "comment-other", "cardId": other.Card, "boardId": other.ID, "text": "Review later"},
		{"_id": "comment-wrong-board", "cardId": other.Card, "boardId": board.ID, "text": "Review [today]"},
	} {
		if _, err := w.db.Collection("card_comments").InsertOne(t.Context(), comment); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{`kommentti:"Review [today]"`, 1},
		{`kommentti:"Review [today]" comment:"Review later"`, 2},
		{`comment:"Review [today]" title:Unrelated`, 0},
	} {
		res, html := get(t, client, w.srv.URL+"/global-search?q="+url.QueryEscape(tc.query))
		if res.StatusCode != 200 || strings.Count(html, "result-card-wrapper") != tc.want ||
			(tc.want == 1 && !strings.Contains(html, "Expected card")) {
			t.Errorf("%q: expected %d results, got HTTP %d and %d results", tc.query, tc.want, res.StatusCode, strings.Count(html, "result-card-wrapper"))
		}
	}
}

func TestGlobalSearchChecklists(t *testing.T) {
	w := newTestWeKan(t)
	owner := w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	board := newRESTBoard(t, w, login(t, w, "ann"), "Checklist search")
	if _, err := w.db.Collection("users").UpdateOne(t.Context(), bson.M{"_id": owner.ID},
		bson.M{"$set": bson.M{"profile.language": "fi"}}); err != nil {
		t.Fatal(err)
	}
	for _, doc := range []struct {
		collection string
		row        bson.M
	}{
		{"cards", bson.M{"_id": "another-card", "boardId": board.ID, "listId": board.List, "swimlaneId": board.Swimlane, "title": "Another card", "archived": false}},
		{"checklists", bson.M{"_id": "release-list", "cardId": board.Card, "boardId": board.ID, "title": "Release gates"}},
		{"checklistItems", bson.M{"_id": "review-item", "cardId": board.Card, "checklistId": "release-list", "title": "Review [today]"}},
		{"checklistItems", bson.M{"_id": "orphan-item", "cardId": board.Card, "checklistId": "missing", "title": "Orphan check"}},
		{"checklistItems", bson.M{"_id": "wrong-card-item", "cardId": "another-card", "checklistId": "release-list", "title": "Wrong card"}},
	} {
		if _, err := w.db.Collection(doc.collection).InsertOne(t.Context(), doc.row); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{`tarkistuslista:"Review [today]"`, 1},
		{`checklist:"Release gates" checklist-text:"Review [today]"`, 1},
		{`checklist:"Orphan check"`, 0},
		{`checklist:"Wrong card"`, 0},
	} {
		res, html := get(t, client, w.srv.URL+"/global-search?q="+url.QueryEscape(tc.query))
		if res.StatusCode != 200 || strings.Count(html, "result-card-wrapper") != tc.want {
			t.Errorf("%q: expected %d results, got HTTP %d and %d results", tc.query, tc.want, res.StatusCode, strings.Count(html, "result-card-wrapper"))
		}
	}
}

func TestGlobalSearchAttachments(t *testing.T) {
	w := newTestWeKan(t)
	owner := w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Attachments search")
	other := newRESTBoard(t, w, token, "Other board")
	if _, err := w.db.Collection("users").UpdateOne(t.Context(), bson.M{"_id": owner.ID},
		bson.M{"$set": bson.M{"profile.language": "fi"}}); err != nil {
		t.Fatal(err)
	}
	for i, attachment := range []bson.M{
		{"name": "Release notes [review].pdf", "meta": bson.M{"boardId": board.ID, "cardId": board.Card}},
		{"name": "Release notes [review].pdf", "meta": bson.M{"boardId": other.ID, "cardId": other.Card}, "deletedAt": time.Now()},
		{"name": "Release notes [review].pdf", "meta": bson.M{"boardId": board.ID, "cardId": other.Card}},
	} {
		attachment["_id"] = fmt.Sprintf("search-attachment-%d", i)
		if _, err := w.db.Collection("attachments").InsertOne(t.Context(), attachment); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{`liitetiedosto:"[review].pdf"`, `attachment-text:"release notes"`} {
		res, html := get(t, client, w.srv.URL+"/global-search?q="+url.QueryEscape(query))
		if res.StatusCode != 200 || strings.Count(html, "result-card-wrapper") != 1 || !strings.Contains(html, "Attachments search") {
			t.Errorf("%q: expected only the card with a live attachment, got HTTP %d and %d results", query, res.StatusCode, strings.Count(html, "result-card-wrapper"))
		}
	}
}

func TestGlobalSearchPresence(t *testing.T) {
	w := newTestWeKan(t)
	owner := w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Presence search")
	if _, err := w.db.Collection("users").UpdateOne(t.Context(), bson.M{"_id": owner.ID},
		bson.M{"$set": bson.M{"profile.language": "fi"}}); err != nil {
		t.Fatal(err)
	}
	for i, card := range []bson.M{
		{"title": "Field sample with values", "description": "Notes", "dueAt": time.Now(), "startAt": time.Now(),
			"endAt": time.Now(), "members": bson.A{owner.ID}, "assignees": bson.A{owner.ID}},
		{"title": "Field sample without values", "description": " \t ", "dueAt": "not a date", "members": bson.A{}},
	} {
		card["_id"] = fmt.Sprintf("presence-%d", i)
		card["boardId"], card["listId"], card["swimlaneId"], card["archived"] = b.ID, b.List, b.Swimlane, false
		if _, err := w.db.Collection("cards").InsertOne(t.Context(), card); err != nil {
			t.Fatal(err)
		}
	}
	for _, doc := range []struct {
		collection string
		row        bson.M
	}{
		{"checklists", bson.M{"_id": "presence-checklist", "cardId": "presence-0", "boardId": b.ID}},
		{"attachments", bson.M{"_id": "presence-live", "meta": bson.M{"boardId": b.ID, "cardId": "presence-0"}}},
		{"attachments", bson.M{"_id": "presence-deleted", "meta": bson.M{"boardId": b.ID, "cardId": "presence-1"}, "deletedAt": time.Now()}},
	} {
		if _, err := w.db.Collection(doc.collection).InsertOne(t.Context(), doc.row); err != nil {
			t.Fatal(err)
		}
	}
	for _, field := range []string{"description", "start", "due", "end", "attachment", "checklist", "member", "assignee"} {
		for _, tc := range []struct{ prefix, want string }{{"has:", "Field sample with values"}, {"has:-", "Field sample without values"}} {
			query := "Field sample " + tc.prefix + field
			res, html := get(t, client, w.srv.URL+"/global-search?q="+url.QueryEscape(query))
			if res.StatusCode != 200 || strings.Count(html, "result-card-wrapper") != 1 || !strings.Contains(html, tc.want) {
				t.Errorf("%q: expected %q, got HTTP %d and %d results", query, tc.want, res.StatusCode, strings.Count(html, "result-card-wrapper"))
			}
		}
	}
	query := "Field sample " + tr("fi", "operator-has") + ":-" + tr("fi", "predicate-due") + " has:attachment"
	res, html := get(t, client, w.srv.URL+"/global-search?q="+url.QueryEscape(query))
	if res.StatusCode != 200 || strings.Count(html, "result-card-wrapper") != 2 {
		t.Errorf("repeated has filters should match either condition, got HTTP %d and %d results", res.StatusCode, strings.Count(html, "result-card-wrapper"))
	}
}

func TestGlobalSearchStatus(t *testing.T) {
	w := newTestWeKan(t)
	owner := w.seedUser(t, "ann", "pw")
	other := w.seedUser(t, "rob", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Status board")
	archive := newRESTBoard(t, w, token, "Archived board")
	foreign := newRESTBoard(t, w, login(t, w, other.Username), "Public archived board")
	update := func(collection, id string, values bson.M) {
		t.Helper()
		if _, err := w.db.Collection(collection).UpdateOne(t.Context(), bson.M{"_id": id},
			bson.M{"$set": values}); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(collection string, row bson.M) {
		t.Helper()
		if _, err := w.db.Collection(collection).InsertOne(t.Context(), row); err != nil {
			t.Fatal(err)
		}
	}
	update("users", owner.ID, bson.M{"profile.language": "fi"})
	update("boards", archive.ID, bson.M{"archived": true})
	update("boards", foreign.ID, bson.M{"archived": true, "permission": "public"})
	update("cards", board.Card, bson.M{"title": "Sample ended", "endAt": time.Now()})
	update("cards", archive.Card, bson.M{"title": "Sample archived board"})
	update("cards", foreign.Card, bson.M{"title": "Sample hidden board"})
	insert("lists", bson.M{"_id": "status-list", "boardId": board.ID, "archived": true})
	insert("swimlanes", bson.M{"_id": "status-lane", "boardId": board.ID, "archived": true})
	for i, card := range []bson.M{
		{"title": "Sample archived card", "archived": true},
		{"title": "Sample archived list", "listId": "status-list"},
		{"title": "Sample archived lane", "swimlaneId": "status-lane"},
		{"title": "Sample deleted card", "deletedAt": time.Now(), "archived": true},
		{"title": "Sample open"},
	} {
		card["_id"], card["boardId"] = fmt.Sprintf("status-%d", i), board.ID
		insert("cards", card)
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"Sample", []string{"Sample ended", "Sample open"}},
		{"Sample " + tr("fi", "operator-status") + ":" + tr("fi", "predicate-archived"),
			[]string{"Sample archived board", "Sample archived card", "Sample archived list", "Sample archived lane"}},
		{"Sample status:all status:ended", []string{"Sample ended"}},
		{"Sample status:open", []string{"Sample open"}},
		{"Sample status:all status:public", nil},
		{"Sample status:all status:private", []string{"Sample ended", "Sample open", "Sample archived board",
			"Sample archived card", "Sample archived list", "Sample archived lane"}},
	} {
		res, html := get(t, client, w.srv.URL+"/global-search?q="+url.QueryEscape(tc.query))
		if res.StatusCode != 200 || strings.Count(html, "result-card-wrapper") != len(tc.want) {
			t.Errorf("%q: expected %d results, got HTTP %d and %d results", tc.query, len(tc.want), res.StatusCode, strings.Count(html, "result-card-wrapper"))
			continue
		}
		for _, title := range tc.want {
			if !strings.Contains(html, title) {
				t.Errorf("%q: missing %q", tc.query, title)
			}
		}
	}
	update("boards", board.ID, bson.M{"permission": "public"})
	res, html := get(t, client, w.srv.URL+"/global-search?q=Sample+status%3Apublic")
	if res.StatusCode != 200 || strings.Count(html, "result-card-wrapper") != 2 || !strings.Contains(html, "Sample open") {
		t.Errorf("public status should show open and ended cards on a joined public board, got HTTP %d", res.StatusCode)
	}
}

func TestGlobalSearchBoardGroups(t *testing.T) {
	w := newTestWeKan(t)
	owner := w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	token := login(t, w, "ann")
	update := func(collection, id string, values bson.M) {
		t.Helper()
		if _, err := w.db.Collection(collection).UpdateOne(t.Context(), bson.M{"_id": id},
			bson.M{"$set": values}); err != nil {
			t.Fatal(err)
		}
	}
	update("users", owner.ID, bson.M{"profile.language": "fi"})
	if _, err := w.db.Collection("org").InsertOne(t.Context(), bson.M{"_id": "org-one", "orgShortName": "ops", "orgDisplayName": "Operations North"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("team").InsertOne(t.Context(), bson.M{"_id": "team-one", "teamShortName": "delivery", "teamDisplayName": "Core delivery"}); err != nil {
		t.Fatal(err)
	}
	for i, title := range []string{"Active result", "Inactive result", "Other team result"} {
		b := newRESTBoard(t, w, token, title+" board")
		update("cards", b.Card, bson.M{"title": title})
		team := "team-one"
		if i == 2 {
			team = "team-other"
		}
		update("boards", b.ID, bson.M{
			"orgs":  []boardOrg{{OrgID: "org-one", OrgDisplayName: "Operations link", IsActive: i != 1}},
			"teams": []boardTeam{{TeamID: team, TeamDisplayName: "Delivery link", IsActive: i != 1}},
		})
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{`organisaatio:OPS tiimi:"Core delivery"`, []string{"Active result"}},
		{`org:"Operations link" team:team-other`, []string{"Other team result"}},
		{`org:org-one`, []string{"Active result", "Other team result"}},
		{`org:"Operations"`, nil},
	} {
		res, html := get(t, client, w.srv.URL+"/global-search?q="+url.QueryEscape(tc.query))
		if res.StatusCode != 200 || strings.Count(html, "result-card-wrapper") != len(tc.want) {
			t.Errorf("%q: expected %d results, got HTTP %d and %d results", tc.query, len(tc.want), res.StatusCode, strings.Count(html, "result-card-wrapper"))
			continue
		}
		for _, title := range tc.want {
			if !strings.Contains(html, title) {
				t.Errorf("%q: missing %q", tc.query, title)
			}
		}
	}
}

func TestGlobalSearchDiagnostics(t *testing.T) {
	w := newTestWeKan(t)
	owner := w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	if _, err := w.db.Collection("users").UpdateOne(t.Context(), bson.M{"_id": owner.ID},
		bson.M{"$set": bson.M{"profile.language": "fi"}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode                 string
		selector, projection bool
	}{
		{"virheenjäljitys:valitsin", true, false},
		{"debug:projection", false, true},
		{"debug:all", true, true},
		{"debug:unsupported", false, false},
	} {
		query := "Needle title:alpha status:all sort:-due limit:3 " + tc.mode
		res, body := get(t, client, w.srv.URL+"/global-search?page=2&q="+url.QueryEscape(query))
		_, section, visible := strings.Cut(body, `class="global-search-debug"`)
		if res.StatusCode != 200 || visible != (tc.selector || tc.projection) {
			t.Fatalf("%q: unexpected diagnostic visibility %t and HTTP %d", tc.mode, visible, res.StatusCode)
		}
		if !visible {
			continue
		}
		_, encoded, _ := strings.Cut(section, "<pre>")
		encoded, _, _ = strings.Cut(encoded, "</pre>")
		var info map[string]any
		if err := json.Unmarshal([]byte(html.UnescapeString(encoded)), &info); err != nil {
			t.Fatal(err)
		}
		if tc.selector {
			filters, ok := info["filters"].([]any)
			if !ok || len(filters) != 2 || filters[0] != "title:alpha" || filters[1] != "status:all" ||
				info["text"] != "Needle" || info["includeArchive"] != true || info["sort"] != "dueAt descending" {
				t.Errorf("%q: unexpected parsed selector details %#v", tc.mode, info)
			}
		} else if _, exists := info["filters"]; exists {
			t.Errorf("%q: projection diagnostics should omit filter details", tc.mode)
		}
		if tc.projection {
			if _, ok := info["fields"].([]any); !ok || info["page"] != float64(2) || info["limit"] != float64(3) {
				t.Errorf("%q: unexpected page and projection details %#v", tc.mode, info)
			}
		} else if _, exists := info["fields"]; exists {
			t.Errorf("%q: selector diagnostics should omit projection details", tc.mode)
		}
	}
}
