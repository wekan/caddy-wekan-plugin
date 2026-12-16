package web

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// A Kanboard project imported from the import page, as WeKan's
// KanboardCreator writes it: the lists in order with their WIP limit, the
// swimlanes, the tags and the category as labels, every card with its list,
// swimlane, colour, archived state, dates, checklist and comments, and the
// parent and dependency links between the import's own cards.
func TestImportKanboard(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	if !strings.Contains(getBody(t, c, w.srv.URL+"/import/kanboard"), `name="text"`) {
		t.Fatal("the Kanboard import page asks for its JSON")
	}
	raw, _ := os.ReadFile("testdata/import/kanboard-api.json")
	res, err := c.PostForm(w.srv.URL+"/import/kanboard", url.Values{"text": {string(raw)}})
	// The fixture has what Kanboard's parser leaves out: the page says so
	// first, as WeKan's does, and links the new board.
	if err != nil || res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(res.Header.Get("Location"), "/import/kanboard/report?board=") {
		t.Fatalf("the import reports what it left out: %v %d %s", err, res.StatusCode, res.Header.Get("Location"))
	}
	var b Board
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"title": "Plant"}).Decode(&b); err != nil {
		t.Fatal(err)
	}
	report := getBody(t, c, w.srv.URL+res.Header.Get("Location"))
	if !strings.Contains(report, "js-import-report") || !strings.Contains(report, "import-report-row") ||
		!strings.Contains(report, `href="/b/`+b.ID+`/`+b.Slug+`"`) {
		t.Errorf("the report and the board's link: %s", report)
	}
	// Negative: another user's report is never shown; theirs opens the board.
	w.seedUser(t, "eve", "pw")
	eve := w.client(t)
	body(t, w.signIn(t, eve, "eve", "pw"))
	if page := getBody(t, eve, w.srv.URL+res.Header.Get("Location")); strings.Contains(page, "import-report-row") {
		t.Error("negative: a user who did not import it sees the report")
	}
	if !b.AdminOf(ann.ID) {
		t.Error("the person importing is the board's admin")
	}
	labels := map[string]string{}
	for _, l := range b.Labels {
		labels[l.Name] = l.ID
	}
	for _, want := range []string{"urgent", "shop", "Hardware", "priority:2", "x"} {
		if labels[want] == "" {
			t.Errorf("the label %q", want)
		}
	}
	if len(b.Labels) != 5 {
		t.Errorf("only the tags' labels, not WeKan's six defaults: %d", len(b.Labels))
	}
	find := func(coll string, filter bson.M) []bson.M {
		cur, _ := w.db.Collection(coll).Find(ctx, filter)
		var out []bson.M
		_ = cur.All(ctx, &out)
		return out
	}
	lists := find("lists", bson.M{"boardId": b.ID})
	listID := map[string]string{}
	for _, l := range lists {
		listID[docString(l, "title")] = docString(l, "_id")
	}
	if len(lists) != 2 || listID["Backlog"] == "" || listID["Done"] == "" {
		t.Errorf("the columns as lists: %v", listID)
	}
	for _, l := range lists {
		if docString(l, "title") == "Backlog" {
			if intOf(nestedField(l, "wipLimit", "value")) != 3 || nestedField(l, "wipLimit", "enabled") != true {
				t.Errorf("Backlog's WIP limit is 3: %v", l["wipLimit"])
			}
		}
	}
	lanes := find("swimlanes", bson.M{"boardId": b.ID})
	laneID := map[string]string{}
	for _, l := range lanes {
		laneID[docString(l, "title")] = docString(l, "_id")
	}
	if len(lanes) != 2 || laneID["Ops"] == "" {
		t.Errorf("the swimlanes: %v", laneID)
	}
	cards := map[string]bson.M{}
	for _, cd := range find("cards", bson.M{"boardId": b.ID}) {
		cards[docString(cd, "title")] = cd
	}
	valves := cards["Order valves"]
	if valves == nil || docString(valves, "listId") != listID["Backlog"] || docString(valves, "swimlaneId") != laneID["Ops"] ||
		docString(valves, "color") != "crimson" || valves["archived"] != false || docString(valves, "requestedBy") != "Carl" {
		t.Fatalf("Order valves as it was: %v", valves)
	}
	if due, _ := valves["dueAt"].(bson.DateTime); !due.Time().Equal(time.Unix(1793520000, 0)) {
		t.Errorf("the due date from unix seconds: %v", valves["dueAt"])
	}
	if n, _ := plain(valves["spentTime"]).(float64); n != 1.5 {
		t.Errorf("the time spent: %v", valves["spentTime"])
	}
	untitled := cards["Imported task"]
	if untitled == nil || untitled["archived"] != true || untitled["archivedAt"] == nil || docString(untitled, "color") != "gray" || docString(untitled, "listId") != listID["Done"] {
		t.Errorf("an inactive task is an archived card, its untitled name WeKan's: %v", untitled)
	}
	// The fixture makes Order valves and Child each other's parent: WeKan's
	// planner refuses both links as a cycle, so neither card has a parent.
	child := cards["Child"]
	if child == nil || child["parentId"] != nil || valves["parentId"] != nil {
		t.Errorf("negative: a parent cycle links nothing: valves %v, child %v", valves["parentId"], child["parentId"])
	}
	deps, _ := valves["cardDependencies"].(bson.A)
	if len(deps) != 1 || docString(docMap(deps[0].(bson.D)), "cardId") != docString(untitled, "_id") || docString(docMap(deps[0].(bson.D)), "type") != "blocks" {
		t.Errorf("Order valves blocks the untitled task, once: %v", deps)
	}
	checklists := find("checklists", bson.M{"cardId": docString(valves, "_id")})
	items := find("checklistItems", bson.M{"cardId": docString(valves, "_id")})
	if len(checklists) != 1 || docString(checklists[0], "title") != "Subtasks" || len(items) != 2 {
		t.Errorf("the subtasks as a checklist of two: %d %d", len(checklists), len(items))
	}
	// WeKan's default people choice: each comment author is a placeholder
	// user keeping the name, unable to log in, an inactive member with no
	// rights - and "ann", taken by the person importing, is never the real
	// account: the task's owner (Kanboard user 4, named ann) is a person of
	// its own, keyed "4", and is ann-1, so the comment author "ann" is ann-2,
	// as in WeKan.
	comments := find("card_comments", bson.M{"cardId": docString(valves, "_id")})
	if len(comments) != 2 {
		t.Fatalf("the two comments: %v", comments)
	}
	// Which comment is which by its author, not by the order a scan returns
	// them in: an index on the comments (WeKan's, created at startup) changes
	// that order, and the order is not what the import promises.
	authors := map[string]bson.M{}
	for n := range comments {
		var a bson.M
		if err := w.db.Collection("users").FindOne(ctx, bson.M{"_id": docString(comments[n], "userId")}).Decode(&a); err != nil {
			t.Fatalf("comment %d's author: %v", n, err)
		}
		fullname, _ := nestedField(a, "profile", "fullname").(string)
		authors[fullname] = a
	}
	for n, want := range []struct{ fullname, username string }{{"ann", "ann-2"}, {"Bob", "Bob"}} {
		author := authors[want.fullname]
		if author == nil {
			t.Fatalf("a comment is by %s: %v", want.fullname, authors)
		}
		if author["_id"] == ann.ID || author["loginDisabled"] != true || docString(author, "username") != want.username ||
			nestedField(author, "profile", "fullname") != want.fullname || docString(author, "authenticationMethod") != "imported" {
			t.Errorf("comment %d is by a placeholder %s: %v", n, want.username, author)
		}
		if _, stored := author["isActive"]; stored {
			t.Errorf("negative: isActive is not in WeKan's users schema and is not stored: %v", author)
		}
		var member *Member
		for i := range b.Members {
			if b.Members[i].UserID == docString(author, "_id") {
				member = &b.Members[i]
			}
		}
		if member == nil || member.IsActive || member.IsAdmin {
			t.Errorf("the placeholder is an inactive member with no rights: %+v", member)
		}
	}
	if n := len(find("activities", bson.M{"boardId": b.ID, "activityType": "addComment"})); n != 2 {
		t.Errorf("each comment's activity: %d", n)
	}
	// "me": every person of the file is the person importing, and no
	// placeholder is made.
	users, _ := w.db.Collection("users").CountDocuments(ctx, bson.M{})
	if res, err := c.PostForm(w.srv.URL+"/import/kanboard", url.Values{"text": {string(raw)}, "membersMode": {"me"}}); err != nil || res.StatusCode != http.StatusSeeOther {
		t.Fatalf("the import as me: %v %d", err, res.StatusCode)
	}
	if after, _ := w.db.Collection("users").CountDocuments(ctx, bson.M{}); after != users {
		t.Errorf("negative: me makes no placeholder users: %d -> %d", users, after)
	}
	var mine Board
	opts := options.FindOne().SetSort(bson.D{{Key: "createdAt", Value: -1}})
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"title": "Plant"}, opts).Decode(&mine); err != nil || mine.ID == b.ID {
		t.Fatalf("the second board: %v", err)
	}
	for _, cm := range find("card_comments", bson.M{"boardId": mine.ID}) {
		if docString(cm, "userId") != ann.ID {
			t.Errorf("with me, the comments are by the person importing: %v", cm)
		}
	}
	// Negative: what is not the source's JSON makes no board.
	before, _ := w.db.Collection("boards").CountDocuments(ctx, bson.M{})
	for name, text := range map[string]string{"malformed": `{"tasks": [`, "not an object": `"tasks"`} {
		res, _ := c.PostForm(w.srv.URL+"/import/kanboard", url.Values{"text": {text}})
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("negative: %s JSON is refused: %d", name, res.StatusCode)
		}
	}
	if after, _ := w.db.Collection("boards").CountDocuments(ctx, bson.M{}); after != before {
		t.Errorf("negative: and no board is made: %d -> %d", before, after)
	}
	// Negative: signed out, nothing is imported.
	res, _ = w.client(t).PostForm(w.srv.URL+"/import/kanboard", url.Values{"text": {string(raw)}})
	if after, _ := w.db.Collection("boards").CountDocuments(ctx, bson.M{}); after != before || res.StatusCode == http.StatusSeeOther && strings.HasPrefix(res.Header.Get("Location"), "/b/") {
		t.Errorf("negative: a signed-out post imports nothing: %d", res.StatusCode)
	}
}

// A text source - Markdown - through the import page: the text itself, as
// WeKan's check(board, String), not JSON.
func TestImportMarkdown(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	if page := getBody(t, c, w.srv.URL+"/import/markdown"); !strings.Contains(page, `name="text"`) || !strings.Contains(page, "js-import-without-mapping") {
		t.Fatal("the Markdown import page asks for its text")
	}
	res, err := c.PostForm(w.srv.URL+"/import/markdown", url.Values{"text": {"# Garden\n## To Do\n- [ ] Plant\n    in spring\n## Done\n- [x] Dig\n"}})
	if err != nil || res.StatusCode != http.StatusSeeOther {
		t.Fatalf("the import opens the new board: %v %d", err, res.StatusCode)
	}
	var b Board
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"title": "Garden"}).Decode(&b); err != nil {
		t.Fatal(err)
	}
	var plant bson.M
	if err := w.db.Collection("cards").FindOne(ctx, bson.M{"boardId": b.ID, "title": "Plant"}).Decode(&plant); err != nil || docString(plant, "description") != "in spring" {
		t.Errorf("the card with its description: %v %v", err, plant)
	}
	if n, _ := w.db.Collection("lists").CountDocuments(ctx, bson.M{"boardId": b.ID}); n != 2 {
		t.Errorf("two lists: %d", n)
	}
	if len(b.Labels) != 1 || b.Labels[0].Name != "done" {
		t.Errorf("the done card's label: %v", b.Labels)
	}
}

func TestImportJira(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	const payload = `{"board":{"name":"Jira migration"},"wekanScrumMapping":{"estimateFieldId":"customfield_10016","estimateUnit":"points"},"names":{"customfield_10020":"Rank","customfield_10022":"Sprint","customfield_10023":"Flag","customfield_10024":"Flag"},"issues":[{"key":"TEST-1","fields":{"summary":"Sample issue","customfield_10016":0,"customfield_10023":false,"customfield_10024":{"value":"Choice"},"customfield_10020":"0|abc:","customfield_10022":{"id":7,"name":"Future sprint","state":"future"},"status":{"name":"Doing","statusCategory":{"key":"indeterminate"}},"issuetype":{"name":"Bug"},"description":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Jira description"}]}]},"timetracking":{"timeSpentSeconds":0,"originalEstimateSeconds":7200},"timeestimate":0,"labels":["jira","UI"],"priority":{"name":"High"},"components":[{"name":"UI"},{"name":"Backend"}],"subtasks":[{"key":"SUB-1","fields":{"summary":"Done item","status":{"statusCategory":{"key":"done"}}}},{"fields":{"summary":"Open item"}}],"fixVersions":[{"id":"50","name":"Released","released":true,"releaseDate":"2026-10-10","description":"Notes"},{"id":"51","name":"Planned"},{"id":"50","name":"Duplicate"}],"comment":{"comments":[{"author":{"accountId":"jira-user","displayName":"Jira User"},"body":{"type":"paragraph","content":[{"type":"text","text":"First comment"}]},"created":"2026-10-10T12:30:00.000+0200"}]}}}]}`
	res, err := c.PostForm(w.srv.URL+"/import/jira", url.Values{"text": {payload}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(res.Header.Get("Location"), "/b/") {
		t.Fatalf("Jira import: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	var board Board
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"title": "Jira migration"}).Decode(&board); err != nil {
		t.Fatal(err)
	}
	labels := map[string]bool{}
	for _, label := range board.Labels {
		labels[label.Name] = true
	}
	for _, name := range []string{"UI", "Backend", "priority:High", "jira"} {
		if !labels[name] {
			t.Fatalf("missing Jira label %q: %v", name, labels)
		}
	}

	var card bson.M
	if err := w.db.Collection("cards").FindOne(ctx, bson.M{"boardId": board.ID}).Decode(&card); err != nil {
		t.Fatal(err)
	}
	if card["title"] != "[TEST-1] Sample issue" || card["description"] != "Jira description" || card["spentTime"] != float64(0) {
		t.Fatalf("Jira card: %v", card)
	}
	if got := asM(card["scrum"])["issueType"]; got != "Bug" {
		t.Fatalf("Jira issue type: %v", got)
	}
	if got, ok := toFloat(asM(card["scrum"])["backlogRank"]); !ok || got != 1 {
		t.Fatalf("Jira backlog rank: %v", asM(card["scrum"]))
	}

	var sprint bson.M
	if err := w.db.Collection("scrumSprints").FindOne(ctx, bson.M{"_id": asM(card["scrum"])["sprintId"], "boardId": board.ID}).Decode(&sprint); err != nil {
		t.Fatal(err)
	}
	if sprint["name"] != "Future sprint" || sprint["state"] != "planned" || asM(sprint["provenance"])["recordId"] != "7" {
		t.Fatalf("Jira sprint: %v", sprint)
	}

	first := strOf(asM(card["scrum"])["releaseId"])
	ids, _ := asM(card["scrum"])["releaseIds"].(bson.A)
	if len(ids) != 2 || ids[0] != first {
		t.Fatalf("Jira release links: %v", asM(card["scrum"]))
	}
	var release bson.M
	if err := w.db.Collection("scrumReleases").FindOne(ctx, bson.M{"_id": first, "boardId": board.ID}).Decode(&release); err != nil {
		t.Fatal(err)
	}
	if release["name"] != "Released" || release["notes"] != "Notes" || release["state"] != "released" ||
		asM(release["provenance"])["recordId"] != "50" ||
		release["releasedAt"] != bson.NewDateTimeFromTime(time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("Jira release: %v", release)
	}

	var list bson.M
	if err := w.db.Collection("lists").FindOne(ctx, bson.M{"boardId": board.ID}).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if got := asM(list["scrum"])["category"]; got != "doing" {
		t.Fatalf("Jira status category: %v", got)
	}
	definitions := fieldReader{boardID: board.ID, admin: true, defs: map[string]bson.M{}}
	for _, estimate := range jiraImportTimeEstimates {
		var field bson.M
		if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"boardIds": board.ID, "name": estimate.name}).Decode(&field); err != nil {
			t.Fatal(err)
		}
		definitions.defs[strOf(field["_id"])] = field
	}
	for name, expected := range map[string]any{"Flag": false, "Flag (2)": "Choice"} {
		var field bson.M
		if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"boardIds": board.ID, "name": name}).Decode(&field); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, assignment := range fieldValues(card) {
			if assignment["_id"] == field["_id"] && assignment["value"] == expected {
				found = true
			}
		}
		if !found {
			t.Fatalf("Jira custom field %s: %v", name, card["customFields"])
		}
	}

	var mapped bson.M
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"boardIds": board.ID,
		"settings.jiraEstimateFieldId": "customfield_10016"}).Decode(&mapped); err != nil {
		t.Fatal(err)
	}
	var savedBoard bson.M
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": board.ID}).Decode(&savedBoard); err != nil {
		t.Fatal(err)
	}
	scrumSettings := asM(savedBoard["scrum"])
	if scrumSettings["estimateCustomFieldId"] != mapped["_id"] || scrumSettings["estimateUnit"] != "points" ||
		scrumSettings["enabled"] != true {
		t.Fatalf("Jira estimate settings: %v", scrumSettings)
	}
	definitions.defs[strOf(mapped["_id"])] = mapped
	mapping := definitions.jiraEstimateMapping()
	if mapping == nil || jsGet(mapping.value(card), "customfield_10016") != float64(0) {
		t.Fatalf("Jira mapped zero: %v", card)
	}

	tracking := jsObject{}
	jiraTimeEstimates(card, definitions.jiraTimeEstimateIds(), &tracking)
	if jsGet(tracking, "originalEstimateSeconds") != float64(7200) ||
		jsGet(tracking, "remainingEstimateSeconds") != float64(0) {
		t.Fatalf("re-exported Jira time estimates: %v", tracking)
	}

	var checklist bson.M
	if err := w.db.Collection("checklists").FindOne(ctx, bson.M{"cardId": card["_id"]}).Decode(&checklist); err != nil {
		t.Fatal(err)
	}
	if checklist["title"] != "Subtasks" {
		t.Fatalf("Jira checklist: %v", checklist)
	}
	cursor, err := w.db.Collection("checklistItems").Find(ctx, bson.M{"checklistId": checklist["_id"]},
		options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	if err != nil {
		t.Fatal(err)
	}
	var items []bson.M
	if err := cursor.All(ctx, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0]["title"] != "[SUB-1] Done item" || items[0]["isFinished"] != true ||
		items[1]["title"] != "Open item" || items[1]["isFinished"] != false {
		t.Fatalf("Jira checklist items: %v", items)
	}

	var comment bson.M
	if err := w.db.Collection("card_comments").FindOne(ctx, bson.M{"cardId": card["_id"]}).Decode(&comment); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 10, 10, 30, 0, 0, time.UTC)
	if comment["text"] != "First comment" || comment["createdAt"] != bson.NewDateTimeFromTime(at) {
		t.Fatalf("Jira comment: %v", comment)
	}

	var author bson.M
	if err := w.db.Collection("users").FindOne(ctx, bson.M{"_id": comment["userId"]}).Decode(&author); err != nil {
		t.Fatal(err)
	}
	if author["authenticationMethod"] != "imported" || asM(author["profile"])["fullname"] != "Jira User" {
		t.Fatalf("Jira comment author: %v", author)
	}

	withChild := strings.TrimSuffix(strings.Replace(payload, `"key":"TEST-1"`, `"key":"TEST-1","id":10001`, 1), "]}") +
		`,{"key":"TEST-CHILD","fields":{"summary":"Child","parent":{"id":"10001"},"status":{"name":"Done","statusCategory":{"key":"done"}},"created":"2026-10-10T12:30:00.000+0200","updated":"2026-10-10T13:30:00.000+0200","resolutiondate":"2026-10-11T12:30:00.000+0200","duedate":"2026-10-12"}}]}`
	imported, err := c.PostForm(w.srv.URL+"/import/jira", url.Values{"text": {withChild}})
	if err != nil {
		t.Fatal(err)
	}
	defer imported.Body.Close()
	if imported.StatusCode != http.StatusSeeOther || !strings.HasPrefix(imported.Header.Get("Location"), "/b/") {
		t.Fatalf("Jira parent import: %d %s", imported.StatusCode, imported.Header.Get("Location"))
	}
	resultBoard := strings.Split(imported.Header.Get("Location"), "/")[2]
	var parent, child bson.M
	for title, row := range map[string]*bson.M{"[TEST-1] Sample issue": &parent, "[TEST-CHILD] Child": &child} {
		if err := w.db.Collection("cards").FindOne(ctx, bson.M{"boardId": resultBoard, "title": title}).Decode(row); err != nil {
			t.Fatal(err)
		}
	}
	if child["parentId"] != parent["_id"] {
		t.Fatalf("Jira parent link: %v", child)
	}

	if child["createdAt"] != bson.NewDateTimeFromTime(at) ||
		child["modifiedAt"] != bson.NewDateTimeFromTime(at.Add(time.Hour)) ||
		child["endAt"] != bson.NewDateTimeFromTime(at.AddDate(0, 0, 1)) ||
		child["dueAt"] != bson.NewDateTimeFromTime(time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)) ||
		child["dueComplete"] != true {
		t.Fatalf("Jira dates and completion: %v", child)
	}

	conflict := strings.TrimSuffix(payload, "]}") + `,{"key":"TEST-2","fields":{"summary":"Conflict","status":{"name":"Doing","statusCategory":{"key":"done"}}}}]}`
	rejected, err := c.PostForm(w.srv.URL+"/import/jira", url.Values{"text": {conflict}})
	if err != nil {
		t.Fatal(err)
	}
	defer rejected.Body.Close()
	if rejected.StatusCode != http.StatusBadRequest {
		t.Fatalf("conflicting Jira categories: %d", rejected.StatusCode)
	}

}

func TestJiraImportEpicAndInvalidParent(t *testing.T) {
	input, err := decodeJS([]byte(`{"names":{"customfield_10014":"Epic Link"},"issues":[
		{"key":"EPIC-1","fields":{"summary":"Epic"}},
		{"key":"TASK-1","fields":{"summary":"Child","customfield_10014":"EPIC-1"}},
		{"key":"TASK-2","fields":{"summary":"Missing parent","parent":{"key":"MISSING"},"customfield_10014":"EPIC-1"}},
		{"key":"TASK-3","fields":{"summary":"Self","parent":{"key":"TASK-3"}}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(input)
	if err != nil {
		t.Fatal(err)
	}
	links := planImportedLinks(importTasks(doc))
	if len(links.Parents) != 1 || links.Parents[0].Index != 1 || links.Parents[0].Parent != 0 || len(links.Unsupported) != 1 {
		t.Fatalf("Jira hierarchy: %+v", links)
	}
	losses, _ := jsGet(doc, "unsupported").([]any)
	if len(losses) != 1 || !strings.Contains(strOf(jsGet(losses[0], "reason")), "MISSING") {
		t.Fatalf("Jira missing parent: %v", losses)
	}
}

func TestJiraImportRankOrder(t *testing.T) {
	input, err := decodeJS([]byte(`{"names":{"customfield_10021":"Rank"},"schema":{
		"customfield_10020":{"custom":"com.pyxis.greenhopper.jira:gh-lexo-rank"}},"issues":[
		{"fields":{"customfield_10020":"0|b:","customfield_10021":"0|a:"}},
		{"fields":{"customfield_10020":"0|a:","customfield_10021":"0|b:"}},
		{"fields":{"customfield_10020":"0|a:"}},
		{"fields":{"customfield_10021":"0|a:"}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(input)
	if err != nil {
		t.Fatal(err)
	}
	tasks := importTasks(doc)
	for i, expected := range []any{3, 1, 2, nil} {
		if actual := jsGet(tasks[i], "jira_backlog_rank"); actual != expected {
			t.Errorf("issue %d: rank %v, want %v", i, actual, expected)
		}
	}
}

func TestJiraImportLegacySprint(t *testing.T) {
	input, err := decodeJS([]byte(`{"schema":{"customfield_10022":{"custom":"com.pyxis.greenhopper.jira:gh-sprint"}},
		"issues":[{"fields":{"customfield_10022":[
			{"id":7,"name":"Future","state":"future"},
			"Sprint@1[id=8,state=ACTIVE,name=Active, sprint,startDate=2026-10-10]",
			{"id":9,"name":"Closed","state":"closed"}]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(input)
	if err != nil {
		t.Fatal(err)
	}
	sprints, _ := jsGet(doc, "jira_sprints").([]any)
	losses, _ := jsGet(doc, "unsupported").([]any)
	if len(sprints) != 2 || jsGet(sprints[1], "name") != "Active, sprint" || len(losses) != 3 ||
		jsGet(losses[1], "reason") != "multiple Jira sprint assignments; kept sprint 8" ||
		jsGet(importTasks(doc)[0], "jira_sprint") != "8" {
		t.Fatalf("Jira sprint import: %v", doc)
	}
}

func TestJiraImportEstimateDiscovery(t *testing.T) {
	input, err := decodeJS([]byte(`{"schema":{"customfield_10016":{"type":"number","custom":"com.pyxis.greenhopper.jira:jsw-story-points"}},"issues":[{"fields":{"customfield_10016":null}},{"fields":{}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(input)
	if err != nil {
		t.Fatal(err)
	}
	if mapping := jsGet(doc, "jira_estimate_mapping"); jsGet(mapping, "key") != "customfield_10016" ||
		jsGet(mapping, "unit") != "points" {
		t.Fatalf("discovered estimate: %v", mapping)
	}
	tasks := importTasks(doc)
	if value, present := jsLookup(tasks[0], "jira_estimate"); !present || value != nil {
		t.Fatalf("explicit null estimate: %v", tasks[0])
	}
	if _, present := jsLookup(tasks[1], "jira_estimate"); present {
		t.Fatalf("absent estimate: %v", tasks[1])
	}
}

func TestJiraImportAttachmentReport(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	res, err := c.PostForm(w.srv.URL+"/import/jira", url.Values{"text": {
		`{"issues":[{"key":"J-1","fields":{"summary":"File","attachment":[{"filename":"spec.pdf","content":"https://example.test/file"}]}}]}`,
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	location := res.Header.Get("Location")
	if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(location, "/import/jira/report?board=") {
		t.Fatalf("Jira attachment report: %d %s", res.StatusCode, location)
	}
	report := getBody(t, c, w.srv.URL+location)
	if !strings.Contains(report, "spec.pdf") || !strings.Contains(report, "give the Jira address") {
		t.Fatalf("missing Jira attachment explanation: %s", report)
	}
}

func TestJiraImportCommentPageOffset(t *testing.T) {
	input, err := decodeJS([]byte(`{"issues":[{"fields":{"summary":"Issue","comment":{"startAt":10,
		"comments":[{"body":"Available comment"}]}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(input)
	if err != nil {
		t.Fatal(err)
	}
	losses, _ := jsGet(doc, "unsupported").([]any)
	comments, _ := jsGet(importTasks(doc)[0], "comments").([]any)
	if len(losses) != 1 || len(comments) != 1 || jsGet(comments[0], "text") != "Available comment" {
		t.Fatalf("Jira comment page: %v", doc)
	}
}

func TestOpenProjectScalarImport(t *testing.T) {
	input, err := decodeJS([]byte(`{"_embedded":{"schemas":[{
		"customField1":{"name":"Launch","type":"Date"},
		"customField2":{"name":"Enabled","type":"Boolean"},
		"customField3":{"name":"Estimate","type":"Integer"},
		"customField4":{"name":"Documentation","type":"Link"},
		"customField5":{"name":"Notes","type":"Formattable"}}]},
		"elements":[{"id":7,"customField1":"2026-12-01","customField2":false,
			"customField3":1.5,"customField4":"https://name:password@example.invalid",
			"customField5":{"raw":"Plain notes"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseOpenProject(input)
	if err != nil {
		t.Fatal(err)
	}
	tasks := importTasks(doc)
	metadata := jsGet(tasks[0], "openProjectScalarSelections")
	launch := jsGet(metadata, "Launch")
	if jsGet(launch, "key") != "customField1" || jsGet(launch, "value") != "2026-12-01" || jsGet(launch, "localType") != "date" {
		t.Fatalf("date selection metadata: %v", launch)
	}
	losses, _ := jsGet(doc, "unsupported").([]any)
	if len(losses) != 2 || jsGet(losses[0], "path") != "/elements/0/customField3" || jsGet(losses[1], "path") != "/elements/0/customField4" {
		t.Fatalf("invalid scalar values should be reported: %v", losses)
	}
	fields := importedFieldDefinitions(tasks, doc)
	values := importedCustomFieldValues(tasks[0], fields.Fields)
	want := []importFieldValue{{"Launch", jsDate(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))}, {"Enabled", false}, {"Notes", "Plain notes"}}
	if !reflect.DeepEqual(values, want) {
		t.Fatalf("stored scalar values: %+v, want %+v", values, want)
	}
}

func TestOpenProjectImportStatusIDs(t *testing.T) {
	elements := []any{
		jsObject{{"_links", jsObject{{"status", jsObject{{"title", "Ready"}, {"href", "/api/v3/statuses/1"}}}}}},
		jsObject{{"_links", jsObject{{"status", jsObject{{"title", "Ready"}, {"href", "/api/v3/statuses/1/"}}}}}},
		jsObject{{"_links", jsObject{{"status", jsObject{{"title", "Review"}, {"href", "/api/v3/statuses/2"}}}}}},
		jsObject{{"_links", jsObject{{"status", jsObject{{"title", "Review"}, {"href", "/api/v3/statuses/3"}}}}}},
		jsObject{{"_links", jsObject{{"status", jsObject{{"title", "Done"}, {"href", "/api/v3/statuses/2"}}}}}},
		jsObject{{"_links", jsObject{{"status", jsObject{{"title", "Pending"}, {"href", "/api/v3/statuses/4"}}}}}},
		jsObject{{"_links", jsObject{{"status", jsObject{{"title", "Pending"}}}}}},
	}
	doc, err := parseOpenProject(jsObject{{"elements", elements}})
	if err != nil {
		t.Fatal(err)
	}
	if got := jsGet(doc, "importStatusIds"); !reflect.DeepEqual(got, jsObject{{"Ready", "1"}}) {
		t.Fatalf("status hints = %v, want only Ready", got)
	}
	doc, err = parseOpenProject(jsObject{{"elements", elements}, {"wekanLists", []any{"Ready"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := jsLookup(doc, "importStatusIds"); exists {
		t.Fatal("an export with explicit WeKan lists must not infer status hints")
	}
}

func TestOpenProjectChoicesWithoutCatalog(t *testing.T) {
	input, err := decodeJS([]byte(`{"_embedded":{"schemas":[{"customField1":{"name":"Activities","type":"[]CustomOption"},
		"customField2":{"name":"Stage","type":"CustomOption"}}]},
		"elements":[{"id":7,"_links":{
			"customField1":[{"href":"/api/v3/custom_options/1","title":"Review"},
				{"href":"/api/v3/custom_options/1","title":"Review"},
				{"href":"/api/v3/custom_options/2","title":"Review"},
				{"href":"/api/v3/versions/3","title":"Wrong resource"}],
			"customField2":{"href":"/api/v3/custom_options/8","title":"Ready"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseOpenProject(input)
	if err != nil {
		t.Fatal(err)
	}
	tasks := importTasks(doc)
	values := jsGet(tasks[0], "custom_fields")
	if !reflect.DeepEqual(jsGet(values, "Activities"), []any{"Review", "Review"}) || jsGet(values, "Stage") != "Ready" {
		t.Fatalf("displayed choice values: %v", values)
	}
	hints := jsGet(tasks[0], "openProjectHierarchySelections")
	if jsGet(hints, "Activities") != nil || !reflect.DeepEqual(jsGet(hints, "Stage"), []any{"/api/v3/custom_options/8"}) {
		t.Fatalf("only complete source selections should have a hint: %v", hints)
	}
	plan := importedFieldDefinitions(tasks, doc)
	if len(plan.Fields) != 2 || plan.Fields[0].Type != "dropdownMultiSelect" || plan.Fields[1].Type != "dropdown" {
		t.Fatalf("planned choices: %+v", plan.Fields)
	}
	options := plan.Fields[0].OpenProjectOptions
	if len(options) != 2 || options[0].Name != "Review" || options[1].Name != "Review" {
		t.Fatalf("planned multi-select options: %+v", options)
	}
	got := importedCustomFieldValues(tasks[0], plan.Fields)
	want := []importFieldValue{{"Activities", []any{"1", "2"}}, {"Stage", "8"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("selection = %+v, want %+v", got, want)
	}
}

func TestOpenProjectSourceMetadata(t *testing.T) {
	input, err := decodeJS([]byte(`{"elements":[
		{"id":7,"createdAt":"2026-12-01T10:00:00+01:00","wekanCardColor":"#0D9488","wekanDueComplete":false,"spentTime":"PT1H30M",
			"wekanEndAt":"2026-12-01T10:00:00+01:00","wekanReminderAt":"2026-12-01T10:00:00,1Z","_links":{
			"attachments":{"href":"/api/v3/work_packages/7/attachments"},
			"author":{"href":"/api/v3/users/2"},
			"priority":{"title":"High","href":"/api/v3/priorities/3"},
			"status":{"href":"/api/v3/statuses/4"},
			"type":{"href":"/api/v3/types/5"}}},
		{"id":8,"createdAt":"2026-02-30T10:00:00Z","wekanCardColor":"invalid","_links":{
			"attachments":{"href":"/api/v3/work_packages/7/attachments"},
			"author":{"href":"/api/v3/groups/2"}}},
		{"id":9,"wekanSourceWorkPackage":"/api/v3/work_packages/37",
			"wekanSourceAttachments":"/api/v3/work_packages/37/attachments"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseOpenProject(input)
	if err != nil {
		t.Fatal(err)
	}
	tasks := importTasks(doc)
	if len(tasks) != 3 {
		t.Fatalf("got %d tasks, want 3", len(tasks))
	}
	if jsGet(tasks[0], "color") != "#0d9488" || jsGet(tasks[0], "dueComplete") != false ||
		jsGet(tasks[0], "spentTime") != 1.5 || !reflect.DeepEqual(jsGet(tasks[0], "openProjectPriorityLabels"), []any{"priority:High"}) {
		t.Errorf("parsed card fields: %v", tasks[0])
	}
	if _, present := jsLookup(tasks[1], "color"); present {
		t.Error("invalid card color was retained")
	}
	matching := jsGet(tasks[0], "custom_fields")
	for field, want := range map[string]string{
		"OpenProject source attachments path": "/api/v3/work_packages/7/attachments",
		"OpenProject source author path":      "/api/v3/users/2",
		"OpenProject work package priority":   "High",
		"OpenProject source priority path":    "/api/v3/priorities/3",
		"OpenProject source status path":      "/api/v3/statuses/4",
		"OpenProject source type path":        "/api/v3/types/5",
		"OpenProject source creation time":    "2026-12-01T10:00:00+01:00",
	} {
		if got := jsGet(matching, field); got != want {
			t.Errorf("%s = %v, want %s", field, got, want)
		}
	}
	invalid := jsGet(tasks[1], "custom_fields")
	for _, field := range []string{"OpenProject source attachments path", "OpenProject source author path", "OpenProject source creation time"} {
		if got := jsGet(invalid, field); got != nil {
			t.Errorf("invalid %s was retained: %v", field, got)
		}
	}
	portable := jsGet(tasks[2], "custom_fields")
	if got := jsGet(portable, "OpenProject source attachments path"); got != "/api/v3/work_packages/37/attachments" {
		t.Errorf("portable attachments path = %v", got)
	}
	if got := jsGet(tasks[0], "date_end"); got != "2026-12-01T10:00:00+01:00" {
		t.Errorf("portable end timestamp = %v", got)
	}
	if _, exists := jsLookup(tasks[0], "date_reminder"); exists {
		t.Error("invalid portable reminder timestamp was retained")
	}
	pruneOpenProjectTasks(&doc, []string{"description"})
	if _, exists := jsLookup(importTasks(doc)[0], "date_end"); exists {
		t.Error("end timestamp was retained when dates were excluded")
	}

}

func TestOpenProjectDurationRange(t *testing.T) {
	for _, raw := range []string{"P1DT", "PT" + strings.Repeat("9", 310) + "H", "P1" + strings.Repeat("0", 305) + "D"} {
		if _, ok := isoDurationHours(raw, 10000); ok {
			t.Errorf("accepted invalid OpenProject duration %q", raw)
		}
	}
}

func TestImportOpenProjectPlanning(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	const payload = `{"description":{"raw":"Plan & review"},"wekanBoardLabels":[{"name":"Unused","color":"#012345"}],"wekanListLimits":[{"title":"Empty list","value":7.5,"enabled":false,"soft":true},{"title":"Review","value":1e20,"enabled":true,"soft":true}],"wekanListColors":[{"title":"Empty list","color":"#994466"},{"title":"Review","cardsUseListColor":false}],"wekanLists":["Empty list","Review"],"wekanSwimlaneColors":[{"title":"Empty lane","color":"#245789"}],"wekanSwimlanes":["Empty lane","Delivery"],"_links":{"self":{"title":"OpenProject planning"}},"_embedded":{
	  "versions":[{"id":3,"name":"Release","status":"closed","endDate":"2026-11-20"},{"id":6,"name":"Unassigned version","status":"open","startDate":"2026-12-01","endDate":"2026-12-10"},{"id":5,"name":"Next","status":"closed"}],
	  "sprints":{"elements":[{"id":2,"name":"Current","startDate":"2026-12-01","finishDate":"2026-12-10","description":{"raw":"Goal"},"_links":{"status":{"href":"urn:openproject-org:api:v3:sprints:status:active"}}},{"id":7,"name":"Unassigned sprint","startDate":"2026-12-01","finishDate":"2026-12-10","_links":{"status":{"href":"urn:openproject-org:api:v3:sprints:status:in_planning"}}}]},
	  "elements":[{"id":1,"subject":"Later","wekanRecurrence":"yearly","position":5,"wekanSourceBacklogPosition":null,"wekanSourceParent":null,"_links":{"parent":{"href":"/api/v3/work_packages/2"},"version":{"href":"/api/v3/versions/3"},"targetVersions":[]}},{"id":2,"subject":"Earlier","wekanListName":"Review","wekanSwimlane":"Delivery","updatedAt":"2026-12-01T11:00:00+01:00","dueDate":"2026-12-10","wekanCardColor":"#245789","wekanLabels":["Ready","OpenProject phase: Delivery","priority:High"],"wekanLabelColors":[{"name":"Ready","color":"#994466"}],"wekanChecklists":[{"title":"Review","items":[{"title":"Done","done":true,"assignee":"Checklist reviewer","due":"2026-12-10T12:00:00Z"},{"title":"Pending","done":false}]},{"title":"Empty checklist","items":[]}],"wekanCardKind":"story","wekanSplitDone":true,"wekanBlocked":true,"wekanBlockedReason":"Waiting for review","wekanDueComplete":true,"wekanRecurrence":"weekly","wekanEndAt":"2026-12-02T10:00:00Z","wekanReceivedAt":"2026-12-01T10:00:00Z","wekanReminderAt":"2026-12-02T09:00:00+01:00","_embedded":{"relations":[{"type":"duplicates","_links":{"from":{"href":"/api/v3/work_packages/2"},"to":{"href":"/api/v3/work_packages/1"}}}],"watchers":{"elements":[{"login":"External watcher"},{"name":"External watcher"}]},"targetVersions":{"elements":[{"id":4,"name":"Next","status":"locked","sharing":"tree"}]}},"wekanSourceBacklogPosition":0.5,"spentTime":"PT1H30M0.36S","storyPoints":0,
	    "_links":{"projectPhase":{"title":"Delivery"},"priority":{"title":"High"},"observedInVersions":[{"href":"/api/v3/versions/3"}],"labels":[{"title":"Release"},{"title":"Release"}],"categories":[{"title":"Platform"},{"title":"Platform"}],"category":{"title":"Ignored alias"},"version":{"href":"/api/v3/versions/4"},"targetVersions":[{"title":"Release"},{"title":"Next"},{"href":"/api/v3/versions/3"}],"sprint":{"href":"/api/v3/sprints/2"}}}]}}`
	res, err := c.PostForm(w.srv.URL+"/import/openproject", url.Values{"text": {payload}, "membersMode": {"me"}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("import status = %d", res.StatusCode)
	}
	var board, card, sprint, release bson.M
	for _, row := range []struct {
		collection string
		filter     bson.M
		dst        *bson.M
	}{
		{"boards", bson.M{"title": "OpenProject planning"}, &board},
		{"cards", bson.M{"title": "Earlier"}, &card},
		{"scrumSprints", bson.M{"name": "Current"}, &sprint},
		{"scrumReleases", bson.M{"name": "Release"}, &release},
	} {
		if err := w.db.Collection(row.collection).FindOne(ctx, row.filter).Decode(row.dst); err != nil {
			t.Fatal(err)
		}
	}
	if board["description"] != "Plan & review" {
		t.Fatalf("board description: %v", board["description"])
	}
	if got := isoDate(card["modifiedAt"]); got != "2026-12-01T10:00:00.000Z" {
		t.Fatalf("card modification timestamp: %s", got)
	}
	if got := isoDate(card["receivedAt"]); got != "2026-12-01T10:00:00.000Z" {
		t.Fatalf("card received timestamp: %s", got)
	}
	if got := isoDate(card["reminderAt"]); got != "2026-12-02T08:00:00.000Z" {
		t.Fatalf("card reminder timestamp: %s", got)
	}
	if card["dueComplete"] != true || isoDate(card["endAt"]) != "2026-12-02T10:00:00.000Z" {
		t.Fatalf("card completion fields: %v / %v", card["dueComplete"], card["endAt"])
	}
	if watchers := stringsOf(card["watchers"]); len(watchers) != 1 || watchers[0] != ann.ID {
		t.Fatalf("OpenProject watcher should map to the importer once: %v", watchers)
	}
	if card["recurrenceInterval"] != "weekly" {
		t.Fatalf("card recurrence: %v", card["recurrenceInterval"])
	}
	var phaseID string
	for _, label := range board["labels"].(bson.A) {
		if row := asM(label); row["name"] == "OpenProject phase: Delivery" {
			phaseID = strOf(row["_id"])
		}
	}
	if phaseID == "" || !slices.Contains(stringsOf(card["labelIds"]), phaseID) {
		t.Fatalf("phase label is missing from the imported card: %v", card["labelIds"])
	}
	if category := asM(board["labels"].(bson.A)[6]); category["name"] != "OpenProject category: Platform" ||
		!slices.Contains(stringsOf(card["labelIds"]), strOf(category["_id"])) {
		t.Fatalf("category link was not imported: %v", category)
	}
	if label := asM(board["labels"].(bson.A)[5]); label["name"] != "OpenProject label: Release" ||
		!slices.Contains(stringsOf(card["labelIds"]), strOf(label["_id"])) {
		t.Fatalf("work package label link was not imported: %v", label)
	}
	if observed := asM(board["labels"].(bson.A)[4]); observed["name"] != "observed-in:Release" ||
		!slices.Contains(stringsOf(card["labelIds"]), strOf(observed["_id"])) {
		t.Fatalf("observed version link was not imported: %v", observed)
	}
	if priority := asM(board["labels"].(bson.A)[3]); priority["name"] != "priority:High" ||
		!slices.Contains(stringsOf(card["labelIds"]), strOf(priority["_id"])) {
		t.Fatalf("priority link was not imported: %v", priority)
	}
	if flow := asM(card["flow"]); flow["blocked"] != true || flow["blockedReason"] != "Waiting for review" {
		t.Fatalf("blocked state: %v", flow)
	}
	if card["cardKind"] != "story" || card["splitDone"] != true {
		t.Fatalf("card kind or split completion: %v", card)
	}
	if card["color"] != "#245789" {
		t.Fatalf("card color: %v", card["color"])
	}
	if err := w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": board["_id"], "title": "Empty lane", "color": "#245789"}).Err(); err != nil {
		t.Fatalf("standalone swimlane: %v", err)
	}
	if err := w.db.Collection("checklists").FindOne(ctx, bson.M{"cardId": card["_id"], "title": "Empty checklist"}).Err(); err != nil {
		t.Fatalf("empty checklist: %v", err)
	}
	labels, _ := board["labels"].(bson.A)
	if len(labels) != 7 || asM(labels[0])["name"] != "Unused" || asM(labels[0])["color"] != "#012345" ||
		asM(labels[1])["name"] != "Ready" || asM(labels[1])["color"] != "#994466" {
		t.Fatalf("board labels: %v", labels)
	}
	if ids := stringsOf(card["labelIds"]); len(ids) != 6 || !slices.Contains(ids, strOf(asM(labels[1])["_id"])) {
		t.Fatalf("card labels: %v", ids)
	}
	var checklist bson.M
	if err := w.db.Collection("checklists").FindOne(ctx, bson.M{"cardId": card["_id"], "title": "Review"}).Decode(&checklist); err != nil {
		t.Fatal(err)
	}
	for index, title := range []string{"Done", "Pending"} {
		var item bson.M
		if err := w.db.Collection("checklistItems").FindOne(ctx, bson.M{"checklistId": checklist["_id"], "title": title}).Decode(&item); err != nil {
			t.Fatal(err)
		}
		if index == 0 && item["assigneeId"] != card["userId"] {
			t.Fatalf("checklist item assignee: %v", item)
		}
		if index == 0 && isoDate(item["dueAt"]) != "2026-12-10T12:00:00.000Z" {
			t.Fatalf("checklist due date: %v", item)
		}
		sort, _ := toFloat(item["sort"])
		if item["isFinished"] != (index == 0) || sort != float64(index) {
			t.Fatalf("checklist item %s: %v", title, item)
		}
	}
	var emptyList bson.M
	if err := w.db.Collection("lists").FindOne(ctx, bson.M{"boardId": board["_id"], "title": "Empty list", "color": "#994466"}).Decode(&emptyList); err != nil {
		t.Fatalf("standalone list: %v", err)
	}
	limit := asM(emptyList["wipLimit"])
	if limit["value"] != float64(7.5) || limit["enabled"] != false || limit["soft"] != true {
		t.Fatalf("standalone list limit: %v", limit)
	}
	var reviewList bson.M
	if err := w.db.Collection("lists").FindOne(ctx, bson.M{"_id": card["listId"], "title": "Review"}).Decode(&reviewList); err != nil {
		t.Fatalf("card list: %v", err)
	}
	if reviewList["wipLimit"] != nil {
		t.Fatalf("out-of-range WIP limit was imported: %v", reviewList["wipLimit"])
	}
	if reviewList["cardsUseListColor"] != false {
		t.Fatalf("explicit color inheritance setting was lost: %v", reviewList["cardsUseListColor"])
	}
	var lane bson.M
	if err := w.db.Collection("swimlanes").FindOne(ctx, bson.M{"_id": card["swimlaneId"], "boardId": board["_id"]}).Decode(&lane); err != nil || lane["title"] != "Delivery" {
		t.Fatalf("card swimlane: %v / %v", lane, err)
	}
	planning := asM(card["scrum"])
	rank, _ := toFloat(planning["backlogRank"])
	if planning["sprintId"] != sprint["_id"] || planning["releaseId"] != release["_id"] || rank != 0.5 || card["spentTime"] != 1.5001 {
		t.Fatalf("card planning/time: %v / %v", planning, card["spentTime"])
	}
	for collection, name := range map[string]string{"scrumSprints": "Unassigned sprint", "scrumReleases": "Unassigned version"} {
		var record bson.M
		if err := w.db.Collection(collection).FindOne(ctx, bson.M{"boardId": board["_id"], "name": name}).Decode(&record); err != nil {
			t.Fatalf("standalone %s: %v", collection, err)
		}
		if isoDate(record["plannedStart"]) != "2026-12-01T00:00:00.000Z" ||
			isoDate(record["plannedEnd"]) != "2026-12-10T00:00:00.000Z" {
			t.Fatalf("standalone %s dates: %v", collection, record)
		}

	}
	var unsupported bson.M
	if err := w.db.Collection("cards").FindOne(ctx, bson.M{"boardId": board["_id"], "title": "Later"}).Decode(&unsupported); err != nil {
		t.Fatal(err)
	}
	if _, exists := unsupported["recurrenceInterval"]; exists {
		t.Fatalf("unsupported recurrence persisted: %v", unsupported["recurrenceInterval"])
	}
	var next, later bson.M
	if err := w.db.Collection("scrumReleases").FindOne(ctx, bson.M{"name": "Next"}).Decode(&next); err != nil {
		t.Fatal(err)
	}
	if ids := cardReleaseIds(planning); len(ids) != 2 || ids[0] != release["_id"] || ids[1] != next["_id"] || next["state"] != "planned" {
		t.Fatalf("ordered target versions: %v", ids)
	}
	if err := w.db.Collection("cards").FindOne(ctx, bson.M{"title": "Later"}).Decode(&later); err != nil {
		t.Fatal(err)
	}
	if _, exists := asM(later["scrum"])["backlogRank"]; exists {
		t.Fatalf("explicit null source rank should leave the card unranked: %v", later["scrum"])
	}
	if later["parentId"] != card["_id"] {
		t.Fatalf("local parent should point to the imported card: %v", later["parentId"])
	}
	dependencies, ok := card["cardDependencies"].(bson.A)
	if !ok || len(dependencies) != 1 {
		t.Fatalf("want one duplicate relation: %v", card["cardDependencies"])
	}
	dependency := asM(dependencies[0])
	if dependency["type"] != "duplicates" || dependency["cardId"] != later["_id"] {
		t.Fatalf("duplicate relation direction: %v", dependency)
	}
	provenance := asM(next["provenance"])
	if provenance["openProjectVersionLocked"] != true || provenance["openProjectVersionSharing"] != "tree" {
		t.Fatalf("OpenProject version metadata: %v", provenance)
	}
	if ids := cardReleaseIds(later["scrum"]); len(ids) != 0 {
		t.Fatalf("explicit empty target versions: %v", ids)
	}
	if sprint["state"] != "planned" || sprint["goal"] != "Goal" || release["state"] != "released" ||
		release["releasedAt"] != nil || release["plannedEnd"] == nil || asM(board["scrum"])["enabled"] != true {
		t.Fatalf("planning records: %v / %v / %v", sprint, release, board["scrum"])
	}
	var estimate bson.M
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"boardIds": board["_id"], "name": "Story points"}).Decode(&estimate); err != nil {
		t.Fatal(err)
	}
	settings := asM(board["scrum"])
	if estimate["type"] != "number" || settings["estimateSource"] != "customField" ||
		settings["estimateCustomFieldId"] != estimate["_id"] || settings["estimateUnit"] != "points" {
		t.Fatalf("story points estimate: %v / %v", estimate, settings)
	}
	values, _ := card["customFields"].(bson.A)
	foundZero := false
	for _, value := range values {
		field := asM(value)
		if field["_id"] == estimate["_id"] && field["value"] == float64(0) {
			foundZero = true
		}
	}
	if !foundZero {
		t.Fatalf("zero story points: %v", values)
	}

	exportURL := w.srv.URL + "/api/boards/" + strOf(board["_id"]) + "/export/"
	resp, raw := get(t, c, exportURL+"gitlab?fields=scrum")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GitLab export status %d: %s", resp.StatusCode, raw)
	}
	var issues []map[string]any
	if err := json.Unmarshal([]byte(raw), &issues); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, issue := range issues {
		if issue["title"] != "Earlier" {
			continue
		}
		found = true
		if asM(issue["iteration"])["title"] != "Current" || asM(issue["milestone"])["title"] != "Release" {
			t.Fatalf("GitLab planning assignment: %v", issue)
		}
	}
	if !found {
		t.Fatal("GitLab export omitted the assigned card")
	}

	resp, raw = get(t, c, exportURL+"linear?fields=scrum")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Linear export status %d: %s", resp.StatusCode, raw)
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(raw, "\ufeff"))).ReadAll()
	if err != nil || len(rows) < 2 {
		t.Fatalf("Linear export: %v / %v", rows, err)
	}
	headers := map[string]int{}
	for i, field := range rows[0] {
		headers[field] = i
	}
	for _, field := range []string{"Title", "Cycle Name", "Project Milestone"} {
		if _, ok := headers[field]; !ok {
			t.Fatalf("Linear export missing %q in %v", field, rows[0])
		}
	}
	found = false
	for _, row := range rows[1:] {
		if row[headers["Title"]] != "Earlier" {
			continue
		}
		found = true
		if row[headers["Cycle Name"]] != "Current" || row[headers["Project Milestone"]] != "Release" {
			t.Fatalf("Linear planning assignment: %v", row)
		}
	}
	if !found {
		t.Fatal("Linear export omitted the assigned card")
	}

	resp, raw = get(t, c, exportURL+"pivotal?fields=scrum")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Pivotal Tracker export status %d: %s", resp.StatusCode, raw)
	}
	rows, err = csv.NewReader(strings.NewReader(strings.TrimPrefix(raw, "\ufeff"))).ReadAll()
	if err != nil || len(rows) < 2 {
		t.Fatalf("Pivotal Tracker export: %v / %v", rows, err)
	}
	for _, row := range rows[1:] {
		story := make(map[string]string, len(rows[0]))
		for i, field := range rows[0] {
			story[field] = row[i]
		}
		if story["Title"] != "Earlier" {
			continue
		}
		if story["Iteration"] == "" || story["Iteration Start"] != "Dec 1, 2026" || story["Iteration End"] != "Dec 10, 2026" {
			t.Fatalf("Pivotal Tracker sprint: %v", story)
		}
		return
	}
	t.Fatal("Pivotal Tracker export omitted the assigned card")
}

func TestImportGitLabPlanning(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	const payload = `[
		{"title":"First","iteration":{"id":7,"state":2,"start_date":"2026-11-01","due_date":"2026-11-14"},"milestone":{"id":4,"title":"Release","state":"closed"}},
		{"title":"Second","iteration":{"id":7,"state":2},"milestone":{"id":4,"title":"Release","state":"closed"}},
		{"title":"Third","iteration":{"id":8,"title":"Finished","state":3}}
	]`
	res, err := c.PostForm(w.srv.URL+"/import/gitlab", url.Values{"text": {payload}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("import status = %d", res.StatusCode)
	}
	var sprint, release bson.M
	if err := w.db.Collection("scrumSprints").FindOne(ctx, bson.M{"name": "2026-11-01 – 2026-11-14"}).Decode(&sprint); err != nil {
		t.Fatal(err)
	}
	if err := w.db.Collection("scrumReleases").FindOne(ctx, bson.M{"name": "Release"}).Decode(&release); err != nil {
		t.Fatal(err)
	}
	if sprint["state"] != "planned" || release["state"] != "released" || release["releasedAt"] != nil {
		t.Fatalf("imported sprint/release: %v / %v", sprint, release)
	}
	for _, title := range []string{"First", "Second", "Third"} {
		var card bson.M
		if err := w.db.Collection("cards").FindOne(ctx, bson.M{"title": title}).Decode(&card); err != nil {
			t.Fatal(err)
		}
		planning := asM(card["scrum"])
		if title == "Third" {
			if len(planning) != 0 {
				t.Fatalf("closed iteration was attached: %v", planning)
			}
		} else if planning["sprintId"] != sprint["_id"] || planning["releaseId"] != release["_id"] {
			t.Fatalf("%s planning = %v", title, planning)
		}
	}
	parsed, err := decodeJS([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseGitlab(parsed)
	if err != nil {
		t.Fatal(err)
	}
	losses, _ := jsGet(doc, "gitlab_planning_losses").([]any)
	if len(losses) != 3 {
		t.Fatalf("planning losses = %v", losses)
	}
}

func TestImportAsanaMilestoneRelease(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	const payload = `{"data":[
	  {"gid":"1","name":"Direct blocker"},
	  {"gid":"2","name":"Reverse blocker","dependents":[{"gid":"3"}]},
	  {"gid":"3","name":"Ship","resource_subtype":"milestone","completed":true,
	   "completed_at":"2026-11-18T08:00:00Z","due_on":"2026-11-20",
	   "dependencies":[{"gid":"1"},{"gid":"absent"}]},
	  {"gid":"4","name":"Later","resource_subtype":"milestone","dependencies":[{"gid":"1"}]}
	]}`
	res, err := c.PostForm(w.srv.URL+"/import/asana", url.Values{"text": {payload}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("import status = %d", res.StatusCode)
	}
	var release bson.M
	if err := w.db.Collection("scrumReleases").FindOne(ctx, bson.M{"name": "Ship"}).Decode(&release); err != nil {
		t.Fatal(err)
	}
	if release["state"] != "released" || isoDate(release["releasedAt"]) != "2026-11-18T08:00:00.000Z" ||
		isoDate(release["plannedEnd"]) != "2026-11-20T00:00:00.000Z" || asM(release["provenance"])["system"] != "asana" {
		t.Fatalf("release = %v", release)
	}
	for _, name := range []string{"Ship", "Direct blocker", "Reverse blocker"} {
		var card bson.M
		if err := w.db.Collection("cards").FindOne(ctx, bson.M{"title": name}).Decode(&card); err != nil {
			t.Fatal(err)
		}
		if asM(card["scrum"])["releaseId"] != release["_id"] {
			t.Fatalf("%s planning = %v", name, card["scrum"])
		}
	}
	source, err := decodeJS([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseAsana(source)
	if err != nil {
		t.Fatal(err)
	}
	losses, _ := jsGet(doc, "asana_planning_losses").([]any)
	if len(losses) != 1 {
		t.Fatalf("planning losses = %v", losses)
	}
}

func TestImportPivotalIterationPlanning(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	const stories = "Title,Current State,Iteration,Iteration Start,Iteration End,Estimate\n" +
		",started,99,,,\n" +
		"Accepted neighbor,accepted,7,11/01/2026,11/14/2026,3\n" +
		"Current story,started,7,,,0\n" +
		"Finished story,accepted,8,,,2\n"
	res, err := c.PostForm(w.srv.URL+"/import/pivotal", url.Values{"text": {stories}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("import status = %d", res.StatusCode)
	}
	var sprint, board, estimate bson.M
	if err := w.db.Collection("scrumSprints").FindOne(ctx, bson.M{"name": "Iteration 7"}).Decode(&sprint); err != nil {
		t.Fatal(err)
	}
	if sprint["state"] != "planned" || isoDate(sprint["plannedEnd"]) != "2026-11-14T00:00:00.000Z" {
		t.Fatalf("sprint = %v", sprint)
	}
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"_id": sprint["boardId"]}).Decode(&board); err != nil {
		t.Fatal(err)
	}
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"boardIds": board["_id"], "name": "Story points"}).Decode(&estimate); err != nil {
		t.Fatal(err)
	}
	if settings := asM(board["scrum"]); settings["estimateCustomFieldId"] != estimate["_id"] || settings["estimateUnit"] != "points" {
		t.Fatalf("settings = %v", settings)
	}
	for _, title := range []string{"Accepted neighbor", "Current story", "Finished story"} {
		var card bson.M
		if err := w.db.Collection("cards").FindOne(ctx, bson.M{"title": title}).Decode(&card); err != nil {
			t.Fatal(err)
		}
		var want any
		if title != "Finished story" {
			want = sprint["_id"]
		}
		if asM(card["scrum"])["sprintId"] != want {
			t.Fatalf("%s planning = %v", title, card["scrum"])
		}
	}
}

func TestImportLinearPlanning(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	const csv = "Title,Status,Team,Cycle Number,Cycle Name,Cycle Start,Cycle End,Completed,Project Milestone ID,Project Milestone\n" +
		"One,Started,A,7,Current,2026-11-01,2026-11-14,,m1,Ship\n" +
		"Two,Started,B,7,Other,,,,m1,Ship\n" +
		"Three,Done,A,8,Finished,,,2026-11-14,,\n"
	res, err := c.PostForm(w.srv.URL+"/import/linear", url.Values{"text": {csv}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("import status = %d", res.StatusCode)
	}
	var release bson.M
	if err := w.db.Collection("scrumReleases").FindOne(ctx, bson.M{"name": "Ship"}).Decode(&release); err != nil {
		t.Fatal(err)
	}
	if release["state"] != "planned" {
		t.Fatalf("release = %v", release)
	}
	for title, sprintName := range map[string]string{"One": "Current", "Two": "Other", "Three": ""} {
		var card, sprint bson.M
		if err := w.db.Collection("cards").FindOne(ctx, bson.M{"title": title}).Decode(&card); err != nil {
			t.Fatal(err)
		}
		planning := asM(card["scrum"])
		if sprintName == "" {
			if len(planning) != 0 {
				t.Fatalf("finished cycle card planning = %v", planning)
			}
			continue
		}
		if err := w.db.Collection("scrumSprints").FindOne(ctx, bson.M{"name": sprintName}).Decode(&sprint); err != nil {
			t.Fatal(err)
		}
		if planning["sprintId"] != sprint["_id"] || planning["releaseId"] != release["_id"] ||
			(title == "One" && isoDate(sprint["plannedEnd"]) != "2026-11-14T00:00:00.000Z") {
			t.Fatalf("%s planning = %v / %v", title, planning, sprint)
		}
	}
}

func TestImportTaigaScrumEstimate(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	const payload = `{"name":"Taiga points","points":[{"name":"zero","value":0},{"name":"large","value":8}],
		"roles":[{"name":"developer"},{"name":"observer","computable":false}],
		"user_stories":[{"ref":1,"subject":"Estimated","role_points":[{"role":"developer","points":"zero"},{"role":"observer","points":"large"}]}]}`
	res, err := c.PostForm(w.srv.URL+"/import/taiga", url.Values{"text": {payload}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("import status = %d", res.StatusCode)
	}
	var board, estimate, card bson.M
	if err := w.db.Collection("boards").FindOne(ctx, bson.M{"title": "Taiga points"}).Decode(&board); err != nil {
		t.Fatal(err)
	}
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"boardIds": board["_id"], "name": "Story points"}).Decode(&estimate); err != nil {
		t.Fatal(err)
	}
	if err := w.db.Collection("cards").FindOne(ctx, bson.M{"boardId": board["_id"], "title": "Estimated"}).Decode(&card); err != nil {
		t.Fatal(err)
	}
	settings := asM(board["scrum"])
	if estimate["type"] != "number" || settings["estimateCustomFieldId"] != estimate["_id"] || settings["estimateUnit"] != "points" {
		t.Fatalf("estimate: %v / %v", estimate, settings)
	}
	values, _ := card["customFields"].(bson.A)
	if len(values) != 1 || asM(values[0])["value"] != float64(0) {
		t.Fatalf("story points = %v", values)
	}
}

func TestImportJiraWorklogs(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	const payload = `{"issues":[{"key":"LOG-1","fields":{"summary":"Logged",
		"timetracking":{"timeSpentSeconds":7200},
		"worklog":{"total":2,"worklogs":[{"timeSpentSeconds":1800,"started":"2026-11-10T10:00:00+0200",
		"author":{"displayName":"Former user"},"comment":"*note*"}]}}}]}`
	res, err := client.PostForm(w.srv.URL+"/import/jira", url.Values{"text": {payload}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("import status = %d", res.StatusCode)
	}
	var card bson.M
	if err := w.db.Collection("cards").FindOne(ctx, bson.M{"title": "[LOG-1] Logged"}).Decode(&card); err != nil {
		t.Fatal(err)
	}
	if card["spentTime"] != 2.0 {
		t.Fatalf("spent time = %v", card["spentTime"])
	}
	for source, want := range map[string]float64{"manual": 0.5, "legacy": 1.5} {
		var row bson.M
		if err := w.db.Collection("timeEntries").FindOne(ctx, bson.M{"cardId": card["_id"], "source": source}).Decode(&row); err != nil {
			t.Fatal(err)
		}
		if row["hours"] != want || row["boardId"] != card["boardId"] ||
			(source == "manual" && (row["date"] != "2026-11-10" || row["note"] != "Former user: **note**")) {
			t.Fatalf("%s worklog = %v", source, row)
		}
	}
	token := login(t, w, "ann")
	for selection, wantNote := range map[string]string{"dates": "", "dates,comments": "Former user: **note**"} {
		request, err := http.NewRequest("GET", w.srv.URL+"/api/boards/"+strOf(card["boardId"])+"/export/jira?fields="+selection, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := testClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		raw := body(t, response)
		source, err := decodeJS([]byte(raw))
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("export status = %d, decode error = %v", response.StatusCode, err)
		}
		imported, err := parseJira(source)
		if err != nil {
			t.Fatal(err)
		}
		task := importTasks(imported)[0]
		logs, _ := jsGet(task, "jira_worklogs").([]jiraWorklog)
		if jsGet(task, "spentTime") != 2.0 || len(logs) != 1 || logs[0].hours != 0.5 ||
			logs[0].day != "2026-11-10" || logs[0].note != wantNote {
			t.Fatalf("reimport with %s: %v", selection, task)
		}
	}

}

func TestJiraImportClosedSprintSnapshots(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	const payload = `{"names":{"customfield_10000":"Sprint"},"issues":[
		{"key":"H-2","fields":{"summary":"Added later","status":{"name":"Doing","statusCategory":{"key":"indeterminate"}},
		"customfield_10000":[{"id":7,"name":"Historical","state":"closed"}]},
		"changelog":{"histories":[{"created":"2026-11-05T12:00:00+0200","items":[{"field":"Sprint","from":null}]}]}},
		{"key":"H-1","fields":{"summary":"Committed","status":{"name":"Done","statusCategory":{"key":"done"}},
		"customfield_10000":[{"id":7,"name":"Historical","state":"closed","startDate":"2026-11-01T02:00:00+0200","endDate":"2026-11-15T02:00:00+0200","completeDate":"unavailable"}]},
		"changelog":{"histories":[{"created":"2026-11-10T12:00:00+0200","items":[{"field":"status","fromString":"Former status"}]}]}}
	]}`
	res, err := client.PostForm(w.srv.URL+"/import/jira", url.Values{"text": {payload}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(res.Header.Get("Location"), "/import/jira/report?") {
		t.Fatalf("import status = %d, location = %q", res.StatusCode, res.Header.Get("Location"))
	}
	sprint := w.s.findDoc(ctx, "scrumSprints", bson.M{"name": "Historical"})
	if sprint["state"] != "closed" || isoDate(sprint["startedAt"]) != "2026-11-01T00:00:00.000Z" ||
		isoDate(sprint["completedAt"]) != "2026-11-15T00:00:00.000Z" {
		t.Fatalf("closed sprint = %v", sprint)
	}
	start, err := w.s.scrumSnapshotRows(ctx, sprint, "startSnapshot")
	if err != nil || len(start) != 1 || start[0]["done"] != false {
		t.Fatalf("start = %v, err = %v", start, err)
	}
	historical := w.s.findDoc(ctx, "lists", bson.M{"_id": start[0]["listId"]})
	if historical["title"] != "Former status" || historical["archived"] != true ||
		strOf(historical["syncCredentialIncarnation"]) == "" {
		t.Fatalf("historical list missing its status or List Sync identity: %v", historical)
	}
	close, err := w.s.scrumSnapshotRows(ctx, sprint, "closeSnapshot")
	if err != nil || len(close) != 2 || close[0]["done"] != false || close[1]["done"] != true {
		t.Fatalf("close = %v, err = %v", close, err)
	}
	for _, key := range []string{"startSnapshot", "closeSnapshot"} {
		if asM(sprint[key])["partial"] != true {
			t.Fatalf("%s was not marked partial: %v", key, sprint)
		}
	}
	card := w.s.findDoc(ctx, "cards", bson.M{"title": "[H-1] Committed"})
	if ids := stringsOf(asM(card["scrum"])["pastSprintIds"]); len(ids) != 1 || ids[0] != sprint["_id"] {
		t.Fatalf("past sprint links = %v", ids)
	}
}

func TestJiraImportMapsWorklogOnlyAuthor(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	user := w.seedUser(t, "ann", "pw")
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	const payload = `{"issues":[{"key":"LOG-1","wekanChecklists":[{"title":"Review","items":[{"title":"Approve","due":"2026-12-10T12:00:00Z","assignee":"checklist-author"}]}],"fields":{"summary":"Mapped",
		"worklog":{"worklogs":[{"timeSpentSeconds":3600,
		"author":{"accountId":" jira-author ","displayName":"Remote Author"},"comment":"note"}]}}}]}`
	res, err := client.PostForm(w.srv.URL+"/import/jira", url.Values{"text": {payload}, "membersMode": {"me"}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("import status = %d", res.StatusCode)
	}
	var item bson.M
	if err := w.db.Collection("checklistItems").FindOne(ctx, bson.M{"title": "Approve"}).Decode(&item); err != nil {
		t.Fatal(err)
	}
	if item["assigneeId"] != user.ID || isoDate(item["dueAt"]) != "2026-12-10T12:00:00.000Z" {
		t.Fatalf("checklist item mapping = %v", item)
	}
	var entry bson.M
	if err := w.db.Collection("timeEntries").FindOne(ctx, bson.M{"source": "manual"}).Decode(&entry); err != nil {
		t.Fatal(err)
	}
	if entry["userId"] != user.ID || entry["note"] != "note" {
		t.Fatalf("worklog author mapping = %v", entry)
	}
	source, err := decodeJS([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	people := importPeople(importTasks(doc))
	if len(people) != 2 || !slices.ContainsFunc(people, func(person importPerson) bool {
		return person.key == "jira-author" && person.name == "Remote Author"
	}) {
		t.Fatalf("mapping candidates = %v", people)
	}
}
