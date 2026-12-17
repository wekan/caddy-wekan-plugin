package web

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The same board WeKan's own formatters were given (testdata/external/
// collected.json; generate.mjs writes their output): Weddy's, byte for byte.
func TestExternalFormatsAreWeKans(t *testing.T) {
	raw, err := os.ReadFile("testdata/external/collected.json")
	if err != nil {
		t.Fatal(err)
	}
	var d extBoard
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	var collected struct {
		Items []struct{ DueComplete *bool }
	}
	if err := json.Unmarshal(raw, &collected); err != nil {
		t.Fatal(err)
	}
	for i, item := range collected.Items {
		d.Items[i].PortableDueComplete = item.DueComplete
	}
	formats := map[string]string{"markdown": formatMarkdownKanban(d, false), "opml": formatOpml(d, false), "todotxt": formatTodoTxt(d, false),
		"taskwarrior": formatTaskwarrior(d, false), "zenkit": string(formatZenkit(d)), "nullboard": formatNullboard(d, time.Now(), false),
		"obsidian": formatObsidianKanban(d, false), "orgmode": formatOrgMode(d, false), "kanri": string(formatKanri(d, time.Now(), false))}
	formats["mbox"] = formatMailbox(d)
	formats["enex"] = formatEvernote(d, time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC))
	formats["leo"], formats["meistertask"], formats["todoist"] = formatLeo(d, false), formatMeisterTaskCsv(d), formatTodoistCsv(d)
	formats["linear"], formats["clickup"], formats["pivotal"], formats["quire"] = formatLinearCsv(d), formatClickUpCsv(d), formatPivotalCsv(d), formatQuireCsv(d)
	formats["ticktick"] = formatTickTickCsv(d, time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC))
	formats["redmine"], formats["notion"] = formatRedmineCsv(d), formatNotionCsv(d)
	formats["azuredevops"], formats["mslists"] = formatAzureDevOpsCSV(d), formatMicrosoftListsCSV(d)
	var withRules struct {
		WorkflowRules []struct {
			Trigger, Action map[string]any
		} `json:"workflowRules"`
	}
	_ = json.Unmarshal(raw, &withRules)
	var rules []bson.M
	for _, r := range withRules.WorkflowRules {
		rules = append(rules, bson.M{"trigger": bson.M(r.Trigger), "action": bson.M(r.Action)})
	}
	formats["wrikeworkflow"] = string(jsJSON(formatWrikeWorkflow(d, rules), ""))
	formats["wrike"] = string(jsJSON(formatWrikeRows(d, rules), ""))
	formats["teamwork"] = string(jsJSON(formatTeamworkSheet(d), ""))
	formats["monday"] = string(jsJSON(formatMondaySheets(d), ""))
	formats["businessmap"] = string(jsJSON(formatBusinessmapSheets(d), ""))
	formats["vikunja"] = formatVikunja(d, time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC))
	formats["planner"] = string(jsJSON(formatPlannerRows(d, time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)), ""))
	formats["superproductivity"] = formatSuperProductivity(d, time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC).UnixMilli(), false)
	formats["tasksorg"] = string(jsJSON(formatTasksOrgBackup(d, time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC), false), ""))
	formats["focalboard"] = formatFocalboard(d, time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC).UnixMilli())
	for f, format := range apiFormatters {
		formats[f] = string(jsJSON(format(d), ""))
	}
	// The Jira export reads what collect() gives it alone: the time spent as
	// its time tracking (testdata/external/collected-jira.json).
	jiraRaw, err := os.ReadFile("testdata/external/collected-jira.json")
	if err != nil {
		t.Fatal(err)
	}
	var jd extBoard
	if err := json.Unmarshal(jiraRaw, &jd); err != nil {
		t.Fatal(err)
	}
	var jiraCollected struct {
		Items []struct{ DueComplete *bool }
	}
	if err := json.Unmarshal(jiraRaw, &jiraCollected); err != nil {
		t.Fatal(err)
	}
	for i, item := range jiraCollected.Items {
		jd.Items[i].PortableDueComplete = item.DueComplete
	}
	jira := formatJira(jd)
	formats["jira"] = string(jsJSON(jira, ""))
	formats["taiga"] = string(jsJSON(formatTaiga(d, time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)), ""))
	for format, got := range formats {
		want, err := os.ReadFile("testdata/external/" + format + ".golden")
		if err != nil {
			t.Fatal(err)
		}
		if format == "openproject" || format == "asana" || format == "jira" {
			// Compare the complete JSON document without depending on property order.
			var actual, expected any
			if json.Unmarshal([]byte(got), &actual) != nil || json.Unmarshal(want, &expected) != nil ||
				!reflect.DeepEqual(actual, expected) {
				t.Errorf("%s:\n%s\nWeKan's:\n%s", format, got, want)
			}
			continue
		}
		if format == "mbox" {
			// RFC 5322 message IDs use ASCII. Weddy percent-encodes the legacy fixture's emoji ID.
			want = []byte(strings.ReplaceAll(string(want), "cardB😀2@wekan.invalid", "cardB%F0%9F%98%802@wekan.invalid"))
		}
		if format == "leo" {
			// XML character references preserve body line endings through browser form submission.
			got = strings.NewReplacer("&#13;", "\r", "&#10;", "\n").Replace(got)
		}
		if got != string(want) {
			t.Errorf("%s:\n%s\nWeKan's:\n%s", format, got, want)
		}
	}
	// The Trello ZIP streams files and has a shared archive-content test.
	for f := range externalFormats {
		if f == "trellozip" {
			continue
		}
		if _, err := os.Stat("testdata/external/" + f + ".golden"); err != nil {
			t.Errorf("negative: %s has no WeKan output to be checked against", f)
		}
	}
}

// taskwarriorUuid of WeKan's, for ids beyond the fixture's.
func TestTaskwarriorUUID(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	for _, id := range []string{"", "x", "QWERTYqwerty123", "äöå", "𝄞𝄞"} {
		if u := taskwarriorUUID(id); !re.MatchString(u) || u != taskwarriorUUID(id) {
			t.Errorf("%q: %s is not a stable RFC 4122 v4 uuid", id, u)
		}
	}
	if taskwarriorUUID("a") == taskwarriorUUID("b") {
		t.Error("negative: two cards, two uuids")
	}
}

func TestExportFormatRoutes(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	a, bt := login(t, w, "ann"), login(t, w, "bob")
	b := newRESTBoard(t, w, a, "Formats")
	get := func(path, token string) (int, string, string) {
		req, _ := http.NewRequest("GET", w.srv.URL+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Header.Get("Content-Type"), string(data)
	}
	if code, typ, body := get("/api/boards/"+b.ID+"/export/markdown", a); code != 200 || typ != "text/markdown; charset=utf-8" || !strings.Contains(body, "## L\n\n- [ ] C") {
		t.Errorf("markdown: %d %s %q", code, typ, body)
	}
	if code, _, body := get("/api/boards/"+b.ID+"/export/opml", a); code != 200 || !strings.Contains(body, `<outline text="C"`) {
		t.Errorf("opml: %d %q", code, body)
	}
	if code, _, body := get("/api/boards/"+b.ID+"/export/todotxt", a); code != 200 || !strings.Contains(body, "C list:L") {
		t.Errorf("todo.txt: %d %q", code, body)
	}
	ctx := context.Background()
	_, err := w.db.Collection("lists").InsertOne(ctx, bson.M{
		"_id": "empty-column", "boardId": b.ID, "title": "Empty column", "archived": false,
		"wipLimit": bson.M{"value": 3, "enabled": true, "soft": false},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.db.Collection("swimlanes").InsertOne(ctx, bson.M{
		"_id": "empty-lane", "boardId": b.ID, "title": "Empty lane", "archived": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	for scope, want := range map[string]string{
		"listId=empty-column":   `"columns":[{"title":"Empty column","task_limit":3}],"swimlanes":[],"tasks":[]`,
		"swimlaneId=empty-lane": `"columns":[],"swimlanes":[{"name":"Empty lane"}],"tasks":[]`,
	} {
		if code, _, body := get("/api/boards/"+b.ID+"/export/kanboard?"+scope, a); code != 200 || !strings.Contains(body, want) {
			t.Errorf("kanboard %s: %d %q", scope, code, body)
		}
	}
	// Every format Weddy offers answers as its file, and refuses a stranger.
	for f, ext := range externalFormats {
		code, typ, body := get("/api/boards/"+b.ID+"/export/"+f, a)
		// Read the board document from each format's archive.
		text := body
		if code == 200 {
			switch f {
			case "trellozip":
				text = string(mustUnzip(t, []byte(body), "board.json"))
			case "vikunja":
				text = string(mustUnzip(t, []byte(body), "data.json"))
			}
		}
		if code != 200 || typ != exportContentType(ext) || (ext[0] != "xlsx" && !strings.Contains(text, "C")) {
			t.Errorf("%s: %d %s %q", f, code, typ, body)
		}
		if code, _, _ := get("/api/boards/"+b.ID+"/export/"+f, bt); code != 403 {
			t.Errorf("negative: %s to a non-member: %d", f, code)
		}
	}
	if code, _, _ := get("/api/boards/"+b.ID+"/export/markdown", ""); code != 401 {
		t.Errorf("negative: no token: %d", code)
	}
	if code, _, _ := get("/api/boards/"+b.ID+"/export/markdown", bt); code != 403 {
		t.Errorf("negative: a non-member: %d", code)
	}
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true, IsNormalAssignedOnly: true})
	if code, _, _ := get("/api/boards/"+b.ID+"/export/opml", bt); code != 403 {
		t.Errorf("negative: assigned-only: %d", code)
	}
	_, _ = w.db.Collection("settings").UpdateOne(context.Background(), bson.M{}, bson.M{"$set": bson.M{"disableAllExport": true}})
	if code, _, _ := get("/api/boards/"+b.ID+"/export/todotxt", a); code != 403 {
		t.Errorf("negative: export off: %d", code)
	}
}

// The JSON formats through the route: the card's people by username, its
// comments with their authors, and Admin Panel's Anonymize export users over
// all of it.
func TestExportFormatsCarryPeopleAndComments(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	a := login(t, w, "ann")
	b := newRESTBoard(t, w, a, "People")
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": b.Card}, bson.M{"$set": bson.M{"members": bson.A{ann.ID}}})
	call(t, "POST", w.srv.URL+"/api/boards/"+b.ID+"/cards/"+b.Card+"/comments", a, `{"comment":"Ready, @ann"}`, nil)
	fetch := func(format string) string {
		req, _ := http.NewRequest("GET", w.srv.URL+"/api/boards/"+b.ID+"/export/"+format, nil)
		req.Header.Set("Authorization", "Bearer "+a)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d", format, res.StatusCode)
		}
		return string(data)
	}
	var zk zkBoard
	if err := json.Unmarshal([]byte(fetch("zenkit")), &zk); err != nil || len(zk.Items) != 1 {
		t.Fatalf("zenkit is one JSON document: %v", err)
	}
	if it := zk.Items[0]; len(it.Assignees) != 1 || it.Assignees[0] != "ann" || len(it.Comments) != 1 || it.Comments[0].Author != "ann" || it.ID != b.Card {
		t.Errorf("zenkit carries the people and the comments: %+v", it)
	}
	var tasks []twTask
	if err := json.Unmarshal([]byte(fetch("taskwarrior")), &tasks); err != nil || len(tasks) != 1 || tasks[0].UUID != taskwarriorUUID(b.Card) ||
		len(tasks[0].Annotations) != 1 || tasks[0].Annotations[0].Description != "ann: Ready, @ann" {
		t.Errorf("taskwarrior carries the comment as an annotation: %v %+v", err, tasks)
	}
	// Admin Panel -> Anonymize export users.
	_, _ = w.db.Collection("settings").UpdateOne(ctx, bson.M{}, bson.M{"$set": bson.M{"anonymizeExportUsers": true}}, options.UpdateOne().SetUpsert(true))
	for _, format := range []string{"zenkit", "taskwarrior"} {
		if body := fetch(format); strings.Contains(body, `"ann"`) || strings.Contains(body, "@ann") || strings.Contains(body, "ann:") {
			t.Errorf("negative: %s names nobody once Admin Panel says so: %s", format, body)
		}
	}
}

// The workbooks read back as the rows WeKan's formatters write: text as
// text, the Keys as numbers, the dates as date cells, the header bold.
func TestExportWorkbooks(t *testing.T) {
	raw, _ := os.ReadFile("testdata/external/collected.json")
	var d extBoard
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		rows  workbookRows
		write func(workbookRows) ([]byte, error)
		sheet string
	}{
		"wrike":    {formatWrikeRows(d, nil), wrikeWorkbook, "Tasks"},
		"teamwork": {formatTeamworkSheet(d), teamworkWorkbook, xlsxSheetName(d.Board.Title, "Tasks")},
		"planner":  {formatPlannerRows(d, time.Now()), plannerWorkbook, "Tasks"},
	} {
		data, err := c.write(c.rows)
		if err != nil {
			t.Fatal(err)
		}
		sheets, err := readXlsx(data)
		if err != nil || len(sheets) != 1 || sheets[0].Name != c.sheet {
			t.Fatalf("%s: one sheet named %q: %v %+v", name, c.sheet, err, sheets)
		}
		got := sheets[0].Rows
		if len(got) != len(c.rows.Rows) {
			t.Fatalf("%s: %d rows, not %d", name, len(got), len(c.rows.Rows))
		}
		for r, row := range c.rows.Rows {
			for k, cell := range row {
				want := cellText(cell)
				if dt, ok := cell.(jsDate); ok {
					want = time.Time(dt).Format("2006-01-02")
				}
				have := ""
				if k < len(got[r]) {
					have = got[r][k]
				}
				if !strings.HasPrefix(have, want) {
					t.Errorf("%s row %d col %d: %q, not %q", name, r+1, k+1, have, want)
				}
			}
		}
		// The header is bold: row 1, or Planner's "Task ID" row below its plan details.
		headerRow := 1
		for r, row := range c.rows.Rows {
			if len(row) > 1 && (row[0] == "Task ID" || row[1] == "Task Name") {
				headerRow = r + 1
			}
		}
		if !strings.Contains(string(mustUnzip(t, data, "xl/worksheets/sheet1.xml")), `<c r="A`+strconv.Itoa(headerRow)+`" s="1" t="inlineStr">`) {
			t.Errorf("%s: the header, row %d, is bold", name, headerRow)
		}
	}
	wb, _ := wrikeWorkbook(formatWrikeRows(d, nil))
	sheet := string(mustUnzip(t, wb, "xl/worksheets/sheet1.xml"))
	if !strings.Contains(sheet, `<c r="A2"><v>1</v></c>`) {
		t.Error("wrike: a Key is a number")
	}
	if !strings.Contains(sheet, ` s="2"><v>`) {
		t.Error("wrike: a date is a date cell")
	}
}

func mustUnzip(t *testing.T, data []byte, name string) []byte {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range z.File {
		if f.Name == name {
			rc, _ := f.Open()
			defer rc.Close()
			b, _ := io.ReadAll(rc)
			return b
		}
	}
	t.Fatalf("no %s", name)
	return nil
}

// Vikunja's export zip: data.json, filters.json and VERSION without a newline.
func TestVikunjaArchive(t *testing.T) {
	data := vikunjaArchive(`[{"id":1}]`)
	for name, want := range map[string]string{"data.json": `[{"id":1}]`, "filters.json": "[]", "VERSION": "v1.0.0"} {
		if got := string(mustUnzip(t, data, name)); got != want {
			t.Errorf("%s: %q, not %q", name, got, want)
		}
	}
}

// The board's Export pop-over offers every other-tool format Weddy writes,
// and nothing it does not.
func TestExportMenuOffersEveryFormat(t *testing.T) {
	offered := map[string]bool{}
	for _, x := range exportTools {
		if _, ok := externalFormats[x.Key]; !ok {
			t.Errorf("negative: the menu offers %s, which Weddy does not write", x.Key)
		}
		offered[x.Key] = true
	}
	for f := range externalFormats {
		if !offered[f] {
			t.Errorf("%s is written but not in the Export pop-over", f)
		}
	}
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	b := newRESTBoard(t, w, login(t, w, "ann"), "Menu")
	var bd Board
	_ = w.db.Collection("boards").FindOne(context.Background(), bson.M{"_id": b.ID}).Decode(&bd)
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	page := getBody(t, c, w.srv.URL+"/b/"+b.ID+"/"+bd.Slug)
	for f := range externalFormats {
		// With WeKan's link's fields query (exportScope.js exportUrl), its
		// commas escaped as html/template writes a query.
		if !strings.Contains(page, `href="/api/boards/`+b.ID+`/export/`+f+`?fields=`+strings.Join(exportFieldKeys, "%2c")+`"`) {
			t.Errorf("the page links %s with every section selected", f)
		}
	}
	// WeKan's "what to include": card details and a checkbox per section,
	// each on, labelled - and none that ?fields= would not take.
	if !strings.Contains(page, `js-export-card-details-toggle`) {
		t.Error("the pop-over has the card details checkbox")
	}
	for _, k := range exportFieldKeys[1:] {
		if !strings.Contains(page, `data-field="`+k+`" role="checkbox" aria-checked="true"`) {
			t.Errorf("the pop-over has the %s checkbox, on", k)
		}
	}
	// Three pop-overs carry the selection: the board's Export, and a
	// swimlane's, list's or card's Export and Import.
	if n := strings.Count(page, "js-export-field-toggle"); n != 3*(len(exportFieldKeys)-1) {
		t.Errorf("negative: %d section checkboxes, not %d", n, 3*(len(exportFieldKeys)-1))
	}
	for _, row := range exportFieldRows("en") {
		if row.Label == "" || !slices.Contains(exportFieldKeys, row.Field) {
			t.Errorf("negative: %+v is a section ?fields= takes, with a label", row)
		}
	}
}

// The Export pop-over's selection, as WeKan's collect() reads ?fields=: a
// section left out is not in the export, and a query naming no section WeKan
// knows is everything (parseExportFields).
func TestExportFieldsSelection(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	a := login(t, w, "ann")
	b := newRESTBoard(t, w, a, "Fields")
	due := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": b.Card}, bson.M{"$set": bson.M{"members": bson.A{ann.ID},
		"description": "Said once", "dueAt": due, "startAt": due, "parentId": "parentCard1"}})
	call(t, "POST", w.srv.URL+"/api/boards/"+b.ID+"/cards/"+b.Card+"/comments", a, `{"comment":"A remark"}`, nil)
	zenkit := func(fields string) zkItem {
		req, _ := http.NewRequest("GET", w.srv.URL+"/api/boards/"+b.ID+"/export/zenkit?fields="+fields, nil)
		req.Header.Set("Authorization", "Bearer "+a)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var zk zkBoard
		if err := json.NewDecoder(res.Body).Decode(&zk); err != nil || len(zk.Items) != 1 {
			t.Fatalf("fields=%s: one item: %v", fields, err)
		}
		return zk.Items[0]
	}
	all := "card-details,board-header,activities,labels,people,board-info,dates,description,custom-fields,checklists,subtasks,comments,attachments,voting,poker,stickers,locations,dependencies,sort,scrum"
	for _, q := range []string{all, "", "nothing-wekan-knows"} {
		if it := zenkit(q); it.Description != "Said once" || it.Due == "" || it.Start == "" || it.ParentID != "parentCard1" ||
			len(it.Assignees) != 1 || len(it.Comments) != 1 {
			t.Errorf("fields=%q is everything: %+v", q, it)
		}
	}
	if it := zenkit("labels"); it.Description != "" || it.Due != "" || it.Start != "" || it.CreatedAt != "" || it.ParentID != "" ||
		len(it.Assignees) != 0 || len(it.Comments) != 0 || it.Title == "" {
		t.Errorf("negative: fields=labels leaves out the description, dates, subtask parent, people and comments: %+v", it)
	}
	if it := zenkit("comments,people"); len(it.Comments) != 1 || it.Comments[0].Author != "ann" || len(it.Assignees) != 1 || it.Description != "" {
		t.Errorf("fields=comments,people: just those: %+v", it)
	}
}

func TestKanriGroupsUnlistedCardsAndOrdersGlobalTagsByColumn(t *testing.T) {
	var board extBoard
	board.Lists = []extNamed{{ID: "early", Title: "Early"}, {ID: "late", Title: "Late"}}
	board.Board.Labels = []Label{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}}
	board.Items = []extItem{
		{CardID: "first", ListID: "late", LabelIDs: []string{"b"}},
		{CardID: "second", ListID: "early", LabelIDs: []string{"a"}},
		{CardID: "unlisted-one"},
		{CardID: "unlisted-two"},
	}

	var result kanriBoard
	if err := json.Unmarshal(formatKanri(board, time.Unix(1000, 0), false), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Columns) != 3 || result.Columns[2].ID != "no-list" {
		t.Fatalf("expected one fallback column: %+v", result.Columns)
	}
	var ids []string
	for _, card := range result.Columns[2].Cards {
		ids = append(ids, card.ID)
	}
	if !slices.Equal(ids, []string{"unlisted-one", "unlisted-two"}) {
		t.Fatalf("unexpected fallback cards: %v", ids)
	}
	if len(result.GlobalTags) != 2 || result.GlobalTags[0].ID != "a" || result.GlobalTags[1].ID != "b" {
		t.Fatalf("unexpected global tag order: %+v", result.GlobalTags)
	}
}

func TestTaigaMilestones(t *testing.T) {
	var board extBoard
	board.Sprints = []map[string]any{
		{"_id": "omit", "name": "Undated"},
		{"_id": "first", "name": "Sprint", "state": "closed",
			"provenance":   map[string]any{"system": "taiga", "recordId": "original-sprint"},
			"plannedStart": time.Date(2024, 2, 15, 0, 0, 0, 0, time.UTC),
			"plannedEnd":   time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC)},
		{"_id": "second", "name": "Sprint", "state": "planned",
			"plannedStart": time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC),
			"plannedEnd":   time.Date(2024, 3, 14, 0, 0, 0, 0, time.UTC)},
	}
	board.Releases = []map[string]any{{"_id": "a", "name": "Same"}, {"_id": "b", "name": "Same"}, {"_id": "c", "name": "Cancelled", "state": "cancelled"}}
	board.Items = []extItem{
		{CardID: "story", Title: "Story", SprintID: "second"},
		{CardID: "task", Title: "Task", ParentCardID: "story", SprintID: "first"},
		{CardID: "issue", Title: "Issue", SwimlaneTitle: "Issues", SprintID: "first"},
		{CardID: "other", Title: "Other", SprintID: "omit"},
	}
	for i := range board.Items {
		board.Items[i].MilestoneReleaseIDs = []string{"b", "c", "a"}
	}
	dump := formatTaiga(board, time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC))
	data, err := json.Marshal(dump)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Backlog    bool `json:"is_backlog_activated"`
		Milestones []struct {
			Name, Slug string
			Closed     bool
			Start      string `json:"estimated_start"`
			End        string `json:"estimated_finish"`
		}
		Stories []struct{ Milestone *string } `json:"user_stories"`
		Tasks   []struct{ Milestone string }
		Issues  []struct{ Milestone string }
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	for _, key := range []string{"user_stories", "tasks", "issues"} {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}

		if err := json.Unmarshal(fields[key], &rows); err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			got, _ := json.Marshal(row["wekan_releases"])
			if string(got) != `[{"id":"b","name":"Same"},{"id":"a","name":"Same"}]` {
				t.Fatalf("%s releases: %s", key, got)
			}
		}
	}
	if !saved.Backlog || len(saved.Milestones) != 2 {
		t.Fatalf("expected two milestones and backlog enabled: %+v", saved)
	}
	if first := saved.Milestones[0]; first.Name != "Sprint" || first.Slug != "original-sprint" || !first.Closed || first.Start != "2024-02-15" || first.End != "2024-02-29" {
		t.Fatalf("closed milestone: %+v", first)
	}
	if second := saved.Milestones[1]; second.Name != "Sprint (2)" || second.Slug != "sprint-2" || second.Closed {
		t.Fatalf("planned milestone: %+v", second)
	}
	if saved.Stories[0].Milestone == nil || *saved.Stories[0].Milestone != "Sprint (2)" ||
		saved.Stories[1].Milestone != nil || saved.Tasks[0].Milestone != "Sprint (2)" || saved.Issues[0].Milestone != "Sprint" {
		t.Fatalf("milestone references: %+v", saved)
	}
}

func TestJiraExportDependencyRoundTrip(t *testing.T) {
	board := extBoard{Items: []extItem{
		{CardID: "a", Dependencies: []extDependency{
			{CardID: "b", Type: "is-blocked-by"},
			{CardID: "b", Type: "duplicates"},
			{CardID: "c", Type: "duplicates"},
			{CardID: "d", Type: "is-fixed-by"},
			{CardID: "outside", Type: "blocks"},
		}},
		{CardID: "b", Dependencies: []extDependency{{CardID: "a", Type: "blocks"}}},
		{CardID: "c"},
		{CardID: "d"},
	}}
	encoded := jsJSON(formatJira(board), "")
	if bytes.Contains(encoded, []byte("outside")) {
		t.Fatalf("export references an issue outside the export: %s", encoded)
	}
	source, err := decodeJS(encoded)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	losses, _ := jsGet(parsed, "unsupported").([]any)
	if len(losses) != 1 || jsGet(losses[0], "path") != "/issues/0/fields/issuelinks/1" {
		t.Fatalf("expected the additional Jira link to be reported once: %v", losses)
	}
	plan := planImportedLinks(importTasks(parsed))
	want := []importDepLink{{Index: 0, Deps: []importDep{
		{Target: 1, Type: "is-blocked-by"},
		{Target: 2, Type: "duplicates"},
		{Target: 3, Type: "is-fixed-by"},
	}}}
	if !reflect.DeepEqual(plan.Dependencies, want) {
		t.Fatalf("round-trip Jira links: %#v", plan.Dependencies)
	}
}

func TestJiraExportCustomFieldsAndPlanning(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	admin, reader := login(t, w, "ann"), login(t, w, "bob")
	board := newRESTBoard(t, w, admin, "Jira fields")
	setMember(t, w, board.ID, Member{UserID: bob.ID, IsActive: true})
	ctx := context.Background()
	id := randomID()
	if _, err := w.db.Collection("customFields").InsertOne(ctx, bson.M{
		"_id": id, "name": "Budget", "type": "number", "boardIds": bson.A{board.ID}, "adminOnly": true,
		"settings": bson.M{"jiraEstimateFieldId": "customfield_90001", "jiraEstimateUnit": "hours"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"customFields": bson.A{bson.M{"_id": id, "value": 0}}}}); err != nil {
		t.Fatal(err)
	}
	releaseID := randomID()
	releaseDate := time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)
	if _, err := w.db.Collection("scrumReleases").InsertOne(ctx, bson.M{
		"_id": releaseID, "boardId": board.ID, "name": "Version 1", "state": "released", "plannedEnd": releaseDate,
		"provenance": bson.M{"system": "jira", "recordId": "10050"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"scrum": bson.M{"releaseIds": bson.A{releaseID}, "issueType": "Bug"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("lists").UpdateOne(ctx, bson.M{"_id": board.List},
		bson.M{"$set": bson.M{"scrum": bson.M{"category": "doing"}}}); err != nil {
		t.Fatal(err)
	}
	type jiraDoc struct {
		WekanScrumMapping map[string]any
		Schema            map[string]map[string]string
		Names             map[string]string
		Issues            []struct{ Fields map[string]any }
	}
	download := func(token, fields string, status int) jiraDoc {
		t.Helper()
		req, err := http.NewRequest("GET", w.srv.URL+"/api/boards/"+board.ID+"/export/jira?fields="+fields, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("fields=%s: status %d, want %d", fields, res.StatusCode, status)
		}
		var doc jiraDoc
		if status == 200 {
			if err := json.NewDecoder(res.Body).Decode(&doc); err != nil || len(doc.Issues) != 1 {
				t.Fatalf("decode Jira export: %v, %+v", err, doc)
			}
		}
		return doc
	}
	selected := download(admin, "custom-fields", 200)
	const key = "customfield_90001"
	if selected.Names[key] != "Budget" || selected.Issues[0].Fields[key] != float64(0) {
		t.Fatalf("named numeric field: %+v", selected)
	}
	omitted := download(admin, "description", 200)
	if _, exists := omitted.Issues[0].Fields[key]; exists || len(omitted.Names) != 0 {
		t.Fatalf("unselected field: %+v", omitted)
	}
	planning := download(admin, "scrum", 200).Issues[0].Fields
	wantStatus := map[string]any{"name": "L", "statusCategory": map[string]any{"key": "indeterminate"}}
	wantReleases := []any{map[string]any{"id": "10050", "name": "Version 1", "released": true, "releaseDate": "2026-10-10"}}
	if !reflect.DeepEqual(planning["status"], wantStatus) || !reflect.DeepEqual(planning["fixVersions"], wantReleases) ||
		!reflect.DeepEqual(planning["issuetype"], map[string]any{"name": "Bug"}) {
		t.Fatalf("Jira planning: %+v", planning)
	}
	for _, field := range []string{"fixVersions", "issuetype"} {
		if _, exists := omitted.Issues[0].Fields[field]; exists {
			t.Fatalf("unselected planning field %s: %+v", field, omitted)
		}
	}
	if len(selected.WekanScrumMapping) != 0 || len(omitted.Schema) != 0 {
		t.Fatal("the estimate mapping requires both Scrum and custom fields")
	}
	both := download(admin, "scrum,custom-fields", 200)
	if both.WekanScrumMapping["estimateFieldId"] != key || both.WekanScrumMapping["estimateUnit"] != "hours" ||
		both.Schema[key]["type"] != "number" || both.Issues[0].Fields[key] != float64(0) ||
		both.Names[key] != "Budget" || len(both.Names) != 1 {
		t.Fatalf("estimate mapping must preserve zero and reserve the Jira ID: %+v", both)
	}
	for _, kind := range []string{"original", "remaining"} {
		if _, err := w.db.Collection("customFields").InsertOne(ctx, bson.M{
			"_id": kind, "name": kind, "type": "number", "boardIds": bson.A{board.ID},
			"settings": bson.M{"jiraTimeField": kind},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card}, bson.M{"$set": bson.M{
		"spentTime": 1.5, "endAt": releaseDate, "modifiedAt": releaseDate, "customFields": bson.A{bson.M{"_id": id, "value": 0},
			bson.M{"_id": "original", "value": 2}, bson.M{"_id": "remaining", "value": 0}},
	}}); err != nil {
		t.Fatal(err)
	}
	for selection, expected := range map[string]map[string]any{
		"dates":         {"timeSpentSeconds": float64(5400)},
		"custom-fields": {"originalEstimateSeconds": float64(7200), "remainingEstimateSeconds": float64(0)},
		"description":   nil,
	} {
		doc := download(admin, selection, 200)
		fields := doc.Issues[0].Fields
		if selection == "custom-fields" && len(doc.Names) != 1 {
			t.Errorf("Jira time fields duplicated in names: %v", doc.Names)
		}
		if selection == "dates" && fields["resolutiondate"] != "2026-10-10T00:00:00.000Z" {
			t.Errorf("Jira resolution date: %v", fields["resolutiondate"])
		}
		if selection != "dates" && fields["resolutiondate"] != nil {
			t.Errorf("unselected Jira resolution date: %v", fields["resolutiondate"])
		}
		if selection == "dates" && fields["updated"] != "2026-10-10T00:00:00.000Z" ||
			selection != "dates" && fields["updated"] != nil {
			t.Errorf("Jira updated date for %s: %v", selection, fields["updated"])
		}
		actual := fields["timetracking"]
		if expected == nil && actual == nil {
			continue
		}
		if !reflect.DeepEqual(actual, expected) {
			t.Errorf("%s timetracking: got %v, want %v", selection, actual, expected)
		}
	}

	var user bson.M
	if err := w.db.Collection("users").FindOne(ctx, bson.M{"username": "ann"}).Decode(&user); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("users").UpdateOne(ctx, bson.M{"_id": user["_id"]},
		bson.M{"$set": bson.M{"profile.fullname": "Jira Reviewer"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("card_comments").InsertOne(ctx, bson.M{
		"_id": randomID(), "boardId": board.ID, "cardId": board.Card, "userId": user["_id"], "text": "Review",
	}); err != nil {
		t.Fatal(err)
	}
	for _, selection := range []string{"comments,people", "comments"} {
		doc := download(admin, selection, 200)
		comments := doc.Issues[0].Fields["comment"].(map[string]any)["comments"].([]any)
		author := comments[0].(map[string]any)["author"]
		var expected any
		if selection == "comments,people" {
			expected = map[string]any{"name": "ann", "displayName": "Jira Reviewer"}
		}
		if !reflect.DeepEqual(author, expected) {
			t.Errorf("Jira comment author with %s: %v", selection, author)
		}
	}

	sprintID := randomID()
	if _, err := w.db.Collection("scrumSprints").InsertOne(ctx, bson.M{
		"_id": sprintID, "boardId": board.ID, "name": "Sprint 7", "state": "planned",
		"plannedStart": releaseDate, "goal": "Ship version 1",
		"provenance": bson.M{"system": "jira", "recordId": "7"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"scrum.sprintId": sprintID, "scrum.backlogRank": 0}}); err != nil {
		t.Fatal(err)
	}
	const sprintKey, rankKey = "customfield_90002", "customfield_90003"
	sprintExport := download(admin, "scrum,custom-fields", 200)
	wantSprint := []any{map[string]any{
		"id": "7", "name": "Sprint 7", "state": "future",
		"startDate": "2026-10-10T00:00:00.000Z", "goal": "Ship version 1",
	}}
	if sprintExport.Names[rankKey] != "Rank" || sprintExport.Issues[0].Fields[rankKey] != "0|000001:" ||
		sprintExport.Names[sprintKey] != "Sprint" ||
		sprintExport.Schema[sprintKey]["custom"] != "com.pyxis.greenhopper.jira:gh-sprint" ||
		!reflect.DeepEqual(sprintExport.Issues[0].Fields[sprintKey], wantSprint) ||
		sprintExport.Issues[0].Fields[key] != float64(0) {
		t.Fatalf("Jira sprint field and estimate: %+v", sprintExport)
	}
	encoded, err := json.Marshal(map[string]any{
		"schema": sprintExport.Schema, "names": sprintExport.Names,
		"wekanScrumMapping": sprintExport.WekanScrumMapping,
		"issues":            []any{map[string]any{"fields": sprintExport.Issues[0].Fields}},
	})
	if err != nil {
		t.Fatal(err)
	}
	source, err := decodeJS(encoded)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	if jsGet(importTasks(parsed)[0], "jira_sprint") != "7" || jsGet(importTasks(parsed)[0], "jira_backlog_rank") != 1 {
		t.Fatalf("Jira export did not round-trip its sprint assignment: %v", parsed)
	}
	if doc := download(admin, "custom-fields", 200); doc.Issues[0].Fields[sprintKey] != nil || doc.Names[sprintKey] != "" || doc.Issues[0].Fields[rankKey] != nil {
		t.Fatalf("unselected Jira sprint: %+v", doc)
	}

	download(reader, "custom-fields", 403)
}

func TestTaigaCustomAttributes(t *testing.T) {
	mappedPoints := 0.0
	board := extBoard{Items: []extItem{
		{CardID: "story", Title: "Story", TaigaStoryPoints: &mappedPoints, CustomFields: jsObject{{"Estimate", int32(0)}, {"Ready", false}, {"Story points", int32(7)}, {"Blocked", "Legacy reason"}}},
		{CardID: "task", Title: "Task", ParentCardID: "story", Blocked: true, BlockedReason: "Native reason", CustomFields: jsObject{{"Estimate", "unknown"}, {"Task status", "Waiting"}, {"Iocaine", true}}},
	}}
	dump := formatTaiga(board, time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC))
	story := jsGet(dump, "user_stories").([]any)[0]
	task := jsGet(dump, "tasks").([]any)[0]
	if jsGet(story, "is_blocked") != true || jsGet(story, "blocked_note") != "Legacy reason" ||
		jsGet(task, "is_blocked") != true || jsGet(task, "blocked_note") != "Native reason" {
		t.Fatalf("blocked stories or tasks: %v, %v", story, task)
	}
	if jsGet(task, "status") != "Waiting" || jsGet(task, "is_iocaine") != true {
		t.Fatalf("task metadata: %v", task)
	}
	values := jsGet(story, "custom_attributes_values")
	if jsGet(values, "Estimate") != int32(0) || jsGet(values, "Ready") != false {
		t.Fatalf("story attributes: %v", values)
	}
	roles := jsGet(story, "role_points").([]any)
	scale := jsGet(dump, "points").([]any)
	if jsGet(roles[0], "points") != "0" || len(scale) != 2 || jsGet(scale[1], "value") != float64(0) {
		t.Fatalf("story points: %v, scale: %v", roles, scale)
	}
	storyDefs := jsGet(dump, "userstorycustomattributes").([]any)
	taskDefs := jsGet(dump, "taskcustomattributes").([]any)
	if len(storyDefs) != 2 || jsGet(storyDefs[0], "type") != "number" ||
		jsGet(storyDefs[1], "type") != "checkbox" || len(taskDefs) != 1 ||
		jsGet(taskDefs[0], "type") != "text" {
		t.Fatalf("story definitions: %v, task definitions: %v", storyDefs, taskDefs)
	}
}

func TestTaigaUnknownMilestone(t *testing.T) {
	dump := jsObject{{"user_stories", []any{jsObject{
		{"ref", float64(1)}, {"subject", "Story"}, {"milestone", "Missing sprint"},
	}}}}
	parsed, err := parseTaiga(dump)
	if err != nil {
		t.Fatal(err)
	}
	for _, loss := range jsGet(parsed, "unsupported").([]any) {
		if jsGet(loss, "path") == "/user_stories/0/milestone" {
			return
		}
	}
	t.Fatalf("missing milestone was not reported: %v", parsed)
}

func TestFocalboardAndObsidianExportCustomFields(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	admin, reader := login(t, w, "ann"), login(t, w, "bob")
	board := newRESTBoard(t, w, admin, "Focalboard fields")
	setMember(t, w, board.ID, Member{UserID: bob.ID, IsActive: true})
	ctx := context.Background()
	budget, ready := randomID(), randomID()
	if _, err := w.db.Collection("customFields").InsertMany(ctx, []bson.M{
		{"_id": budget, "name": "Budget", "type": "number", "boardIds": bson.A{board.ID}},
		{"_id": ready, "name": "Ready", "type": "checkbox", "boardIds": bson.A{board.ID}, "adminOnly": true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"customFields": bson.A{bson.M{"_id": budget, "value": 0}, bson.M{"_id": ready, "value": false}}}}); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"focalboard", "obsidian"} {
		for _, tc := range []struct {
			token, fields string
			status        int
			want          jsObject
		}{
			{admin, "custom-fields", 200, jsObject{{"Budget", "0"}, {"Ready", "false"}}},
			{reader, "custom-fields", 403, nil},
			{admin, "description", 200, nil},
		} {
			req, err := http.NewRequest("GET", w.srv.URL+"/api/boards/"+board.ID+"/export/"+format+"?fields="+tc.fields, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tc.token)
			res, err := testClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || res.StatusCode != tc.status {
				t.Fatalf("%s export HTTP %d: %s (%v)", format, res.StatusCode, raw, err)
			}
			if tc.status != 200 {
				continue
			}
			doc, err := importTextParsers[format](string(raw))
			if err != nil {
				t.Fatal(err)
			}
			tasks, ok := jsGet(doc, "tasks").([]any)
			if !ok || len(tasks) != 1 {
				t.Fatalf("expected one re-importable card: %v", doc)
			}
			got, _ := jsGet(tasks[0], "custom_fields").(jsObject)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("fields=%s: re-imported fields %v, want %v", tc.fields, got, tc.want)
			}
			if tc.fields == "description" && (strings.Contains(string(raw), "Ready") || strings.Contains(string(raw), "Budget")) {
				t.Fatal("unselected field definition leaked")
			}
		}
	}
}

func TestVikunjaExportCustomFields(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	admin := login(t, w, "ann")
	board := newRESTBoard(t, w, admin, "Vikunja fields")
	ctx := context.Background()
	var values bson.A
	for _, field := range []struct {
		name, kind string
		value      any
	}{
		{"Done", "checkbox", true},
		{"Percent Done", "number", 125},
		{"Priority", "text", "  Important "},
	} {
		id := randomID()
		if _, err := w.db.Collection("customFields").InsertOne(ctx, bson.M{
			"_id": id, "name": field.name, "type": field.kind, "boardIds": bson.A{board.ID},
		}); err != nil {
			t.Fatal(err)
		}
		values = append(values, bson.M{"_id": id, "value": field.value})
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"customFields": values}}); err != nil {
		t.Fatal(err)
	}
	type task struct {
		Done     bool    `json:"done"`
		Priority int     `json:"priority"`
		Progress float64 `json:"percent_done"`
	}
	for fields, want := range map[string]task{"custom-fields": {true, 3, 1}, "description": {}} {
		req, err := http.NewRequest("GET", w.srv.URL+"/api/boards/"+board.ID+"/export/vikunja?fields="+fields, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+admin)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("Vikunja export HTTP %d: %s (%v)", res.StatusCode, raw, err)
		}
		var projects []struct {
			Tasks []task `json:"tasks"`
		}
		if err := json.Unmarshal(mustUnzip(t, raw, "data.json"), &projects); err != nil {
			t.Fatal(err)
		}
		if len(projects) != 1 || !slices.Equal(projects[0].Tasks, []task{want}) {
			t.Fatalf("fields=%s: exported projects %+v, want task %+v", fields, projects, want)
		}
	}
}

func TestObsidianExportPriorityAndMultilineField(t *testing.T) {
	d := extBoard{Items: []extItem{{
		ListTitle: "To do", Title: "Card",
		CustomFields: jsObject{{"Priority", "High"}, {"Note", "First\r\n## Second"}},
	}}}
	raw := formatObsidianKanban(d, false)
	if !strings.Contains(raw, "- [ ] Card ⏫\n    Note:: First ## Second\n") ||
		strings.Contains(raw, "Priority::") {
		t.Fatalf("unexpected priority or field layout: %s", raw)
	}
}

func TestTasksOrgAndSuperProductivityExportCustomFields(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	admin := login(t, w, "ann")
	board := newRESTBoard(t, w, admin, "Tasks.org fields")
	ctx := context.Background()
	var values bson.A
	for _, field := range []struct {
		name, kind string
		value      any
	}{
		{"Priority", "text", "High"},
		{"Estimate (hours)", "number", 1.25},
		{"Time estimate (hours)", "number", 0.5},
	} {
		id := randomID()
		if _, err := w.db.Collection("customFields").InsertOne(ctx, bson.M{
			"_id": id, "name": field.name, "type": field.kind, "boardIds": bson.A{board.ID},
		}); err != nil {
			t.Fatal(err)
		}
		values = append(values, bson.M{"_id": id, "value": field.value})
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"customFields": values}}); err != nil {
		t.Fatal(err)
	}
	for _, fields := range []string{"custom-fields", "description"} {
		var backup struct {
			Data struct {
				Tasks []struct{ Task map[string]any }
			}
		}
		path := w.srv.URL + "/api/boards/" + board.ID + "/export/tasksorg?fields=" + fields
		if status := call(t, "GET", path, admin, "", &backup); status != 200 || len(backup.Data.Tasks) != 1 {
			t.Fatalf("fields=%s: HTTP %d, backup %+v", fields, status, backup)
		}
		var productivity struct {
			Data struct {
				Task struct {
					Entities map[string]map[string]any
				}
			}
		}
		path = w.srv.URL + "/api/boards/" + board.ID + "/export/superproductivity?fields=" + fields
		if status := call(t, "GET", path, admin, "", &productivity); status != 200 || len(productivity.Data.Task.Entities) != 1 {
			t.Fatalf("fields=%s: Super Productivity HTTP %d, backup %+v", fields, status, productivity)
		}
		for _, task := range productivity.Data.Task.Entities {
			if fields == "custom-fields" {
				if task["priority"] != float64(3) || task["timeEstimate"] != float64(1800000) {
					t.Fatalf("Super Productivity custom fields mapped incorrectly: %v", task)
				}
			} else if task["priority"] != nil || task["timeEstimate"] != float64(0) {
				t.Fatalf("Super Productivity exported unselected fields: %v", task)
			}
		}
		task := backup.Data.Tasks[0].Task
		if fields == "custom-fields" {
			if task["priority"] != float64(0) || task["estimatedSeconds"] != float64(4500) {
				t.Fatalf("custom fields mapped incorrectly: %v", task)
			}
		} else if task["priority"] != nil || task["estimatedSeconds"] != nil {
			t.Fatalf("unselected fields were exported: %v", task)
		}
	}
}

func TestPlannerExportCustomFields(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Planner fields")
	ctx := context.Background()
	var values bson.A
	for name, value := range map[string]string{"Progress": "Completed", "Priority": "Urgent", "Completed By": "Ann"} {
		id := randomID()
		if _, err := w.db.Collection("customFields").InsertOne(ctx, bson.M{
			"_id": id, "name": name, "type": "text", "boardIds": bson.A{board.ID},
		}); err != nil {
			t.Fatal(err)
		}
		values = append(values, bson.M{"_id": id, "value": value})
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"customFields": values, "dueAt": time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}

	for fields, want := range map[string][4]string{
		"custom-fields,dates": {"Completed", "Urgent", "false", "Ann"},
		"dates":               {"Not started", "Medium", "true", ""},
	} {
		req, err := http.NewRequest("GET", w.srv.URL+"/api/boards/"+board.ID+"/export/planner?fields="+fields, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("Planner export HTTP %d: %v", res.StatusCode, err)
		}
		sheets, err := readXlsxValues(raw)
		if err != nil || len(sheets) != 1 || len(sheets[0].Rows) != 6 {
			t.Fatalf("Planner workbook: %+v, %v", sheets, err)
		}
		row := sheets[0].Rows[5]
		for i, column := range []int{3, 4, 10, 12} {
			var got any
			if column < len(row) {
				got = row[column]
			}
			if got == nil {
				got = ""
			}
			if got != want[i] {
				t.Errorf("fields=%s: column %s = %v, want %q", fields, plannerColumns[column], got, want[i])
			}
		}
	}
}

func TestTeamworkExportCustomFields(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Teamwork fields")
	ctx := context.Background()
	var values bson.A
	for _, field := range []struct {
		name, kind string
		value      any
	}{
		{"Priority", "text", "High"},
		{"Estimated time (hours)", "number", 1.25},
		{"Complete", "checkbox", true},
	} {
		id := randomID()
		if _, err := w.db.Collection("customFields").InsertOne(ctx, bson.M{
			"_id": id, "name": field.name, "type": field.kind, "boardIds": bson.A{board.ID},
		}); err != nil {
			t.Fatal(err)
		}
		values = append(values, bson.M{"_id": id, "value": field.value})
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"customFields": values}}); err != nil {
		t.Fatal(err)
	}
	for fields, want := range map[string][3]string{
		"custom-fields": {"high", "01:15", "Complete"},
		"description":   {"", "", "Active"},
	} {
		req, err := http.NewRequest("GET", w.srv.URL+"/api/boards/"+board.ID+"/export/teamwork?fields="+fields, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("Teamwork export HTTP %d: %v", res.StatusCode, err)
		}
		sheets, err := readXlsxValues(raw)
		if err != nil || len(sheets) != 1 || len(sheets[0].Rows) != 2 || len(sheets[0].Rows[1]) < 10 {
			t.Fatalf("Teamwork workbook: %+v, %v", sheets, err)
		}
		row := sheets[0].Rows[1]
		for i, column := range []int{6, 7, 9} {
			if cdOr(row[column]) != want[i] {
				t.Errorf("fields=%s: column %s = %v, want %q", fields, teamworkColumns[column], row[column], want[i])
			}
		}
	}
}

func TestMondayExportCustomColumns(t *testing.T) {
	board := extBoard{Items: []extItem{
		{Title: "First", CustomFields: jsObject{{"Priority", "High"}, {"Budget", int32(0)}, {"Status", "ignored"}}},
		{Title: "Second", CustomFields: jsObject{{"Ready", false}}},
	}}
	raw, err := sheetsWorkbook(formatMondaySheets(board))
	if err != nil {
		t.Fatal(err)
	}
	sheets, err := readXlsxValues(raw)
	if err != nil {
		t.Fatal(err)
	}
	rows := sheets[0].Rows
	if !reflect.DeepEqual(rows[0], toAny(append(append([]string(nil), mondayColumns...), "Budget", "Ready"))) {
		t.Fatalf("unexpected columns: %v", rows[0])
	}
	if rows[1][7] != "High" || rows[1][10] != float64(0) || rows[2][11] != false {
		t.Fatalf("priority and typed field values lost: %v", rows)
	}
}

func TestBusinessmapExportCustomColumns(t *testing.T) {
	board := extBoard{Items: []extItem{
		{CardID: "local-parent", Title: "Parent", CustomFields: jsObject{{"Card ID", int32(73)}, {"Size", int32(0)}}},
		{CardID: "local-child", ParentCardID: "local-parent", Title: "Child", CustomFields: jsObject{{"Priority", "Urgent"}, {"Ready", false}}},
	}}
	raw, err := sheetsWorkbook(formatBusinessmapSheets(board))
	if err != nil {
		t.Fatal(err)
	}
	sheets, err := readXlsxValues(raw)
	if err != nil {
		t.Fatal(err)
	}
	rows := sheets[0].Rows
	columns := map[any]int{}
	for i, column := range rows[0] {
		columns[column] = i
	}
	for _, tc := range []struct {
		row    int
		column string
		want   any
	}{
		{1, "Card ID", float64(73)}, {1, "Size", float64(0)}, {2, "Parent", float64(73)},
		{2, "Priority", "critical"}, {2, "Ready", false},
	} {
		if col, ok := columns[tc.column]; !ok || col >= len(rows[tc.row]) || rows[tc.row][col] != tc.want {
			t.Errorf("column %s: want %v in row %d, workbook %v", tc.column, tc.want, tc.row, rows)
		}
	}
}

func TestWrikeExportCustomColumns(t *testing.T) {
	board := extBoard{Items: []extItem{
		{Title: "Card", SwimlaneTitle: "Folder", CustomFields: jsObject{
			{"priority", " urgent "}, {"Duration", "2d"}, {"Budget", int32(0)}, {"Ready", false},
		}},
	}}
	workbook := formatWrikeRows(board, nil)
	if len(workbook.Rows) != 3 {
		t.Fatalf("expected header, folder and card: %v", workbook.Rows)
	}
	columns := workbook.Rows[0]
	for name, want := range map[string]any{"Priority": "High", "Duration": "2d", "Budget": int32(0), "Ready": false} {
		col := slices.Index(columns, any(name))
		if col < 0 || workbook.Rows[2][col] != want || workbook.Rows[1][col] != "" {
			t.Errorf("column %s: card should contain %v, folder should be empty: %v", name, want, workbook.Rows)
		}
	}
}

func TestMicrosoftCSVExportCustomFields(t *testing.T) {
	board := extBoard{Items: []extItem{{
		Title: "Build, test", ListTitle: "Backlog", Labels: []string{"Bug", "Release; one"},
		Owner: "ann", Assignees: []string{"bob"}, Description: "Check <scope>",
		CustomFields: jsObject{{"Story Points", int32(0)}, {"Ready?", false}, {"Status", "ignored"}},
	}}}
	for name, tc := range map[string]struct{ got, want string }{
		"Azure DevOps": {formatAzureDevOpsCSV(board),
			"\ufeffID,Work Item Type,Title,Assigned To,State,Tags,Description,Story Points\r\n" +
				",Bug,\"Build, test\",ann,,Release one; Backlog,<p>Check &lt;scope&gt;</p>,0\r\n"},
		"Microsoft Lists": {formatMicrosoftListsCSV(board),
			"\ufeffTitle,Status,Assigned to,Start date,Due date,Tags,Description,Story Points,Ready\r\n" +
				"\"Build, test\",Backlog,ann; bob,,,Bug; Release  one,Check <scope>,0,FALSE\r\n"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: got %q, want %q", name, tc.got, tc.want)
		}
	}
}

func TestKanboardExportNativeTaskFields(t *testing.T) {
	d := extBoard{Items: []extItem{
		{Color: "gray", SpentTime: 1.25, Recurrence: "weekly",
			CustomFields: jsObject{{"Time estimate (hours)", "2.5"}, {"Score", int32(3)}, {"Reference", "REF-7"}}},
		{EndAt: "2026-11-10", Recurrence: "daily",
			CustomFields: jsObject{{"Time estimate (hours)", "invalid"}, {"Score", -1}}},
	}}
	var out struct{ Tasks []map[string]any }
	if err := json.Unmarshal(jsJSON(formatKanboard(d), ""), &out); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{"time_spent": 1.25, "color_id": "grey", "recurrence_status": 1.0,
		"recurrence_trigger": 0.0, "recurrence_factor": 7.0, "recurrence_timeframe": 0.0,
		"time_estimated": 2.5, "score": 3.0, "reference": "REF-7"} {
		if out.Tasks[0][key] != want {
			t.Errorf("%s = %v, want %v", key, out.Tasks[0][key], want)
		}
		if _, ok := out.Tasks[1][key]; ok {
			t.Errorf("completed task unexpectedly has %s", key)
		}
	}
}

func TestOpenProjectExportBlockedWithoutReason(t *testing.T) {
	d := extBoard{Items: []extItem{
		{CardID: "blocked", Blocked: true},
		{CardID: "clear", BlockedReason: "stale reason"},
	}}
	raw := jsJSON(formatOpenProject(d), "")
	if bytes.Count(raw, []byte(`"wekanBlocked":true`)) != 1 || bytes.Contains(raw, []byte(`"wekanBlockedReason"`)) {
		t.Fatalf("want one blocked card with no reason: %s", raw)
	}
}

func TestOpenProjectChecklistDueDatesFollowDatesSelection(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Project")
	ctx := context.Background()
	if _, err := w.db.Collection("checklists").InsertOne(ctx, bson.M{"_id": "cl", "cardId": board.Card, "title": "Review"}); err != nil {
		t.Fatal(err)
	}
	due := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if _, err := w.db.Collection("checklistItems").InsertOne(ctx, bson.M{"_id": "item", "checklistId": "cl", "title": "Approve", "dueAt": due}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ fields, due string }{
		{"checklists,dates", "2026-12-10T12:00:00.000Z"}, {"checklists", ""},
	} {
		var result struct {
			Embedded struct {
				Elements []struct{ WekanChecklists []extChecklist }
			} `json:"_embedded"`
		}
		call(t, "GET", w.srv.URL+"/api/boards/"+board.ID+"/export/openproject?fields="+tc.fields, token, "", &result)
		if len(result.Embedded.Elements) != 1 {
			t.Fatalf("fields %q: work packages = %+v", tc.fields, result.Embedded.Elements)
		}
		checks := result.Embedded.Elements[0].WekanChecklists
		if len(checks) != 1 || len(checks[0].Items) != 1 || checks[0].Items[0].Due != tc.due {
			t.Fatalf("fields %q: checklists = %+v", tc.fields, checks)
		}
	}
}

func TestOpenProjectExportDateSelection(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Project")
	ctx := context.Background()
	type workPackage struct {
		WekanDueComplete *bool
		WekanRecurrence  string
		WekanReminderAt  string
		WekanCardKind    string
		WekanSplitDone   *bool
	}
	fetch := func(selection string) workPackage {
		t.Helper()
		var result struct {
			Embedded struct {
				Elements []workPackage
			} `json:"_embedded"`
		}
		call(t, "GET", w.srv.URL+"/api/boards/"+board.ID+"/export/openproject?fields="+selection, token, "", &result)
		if len(result.Embedded.Elements) != 1 {
			t.Fatalf("expected one work package: %+v", result)
		}
		return result.Embedded.Elements[0]
	}
	reminder := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	for _, completed := range []bool{false, true} {
		if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card}, bson.M{"$set": bson.M{"dueComplete": completed, "recurrenceInterval": "weekly", "reminderAt": reminder, "cardKind": "story", "splitDone": completed}}); err != nil {
			t.Fatal(err)
		}
		got := fetch("dates")
		if got.WekanDueComplete == nil || *got.WekanDueComplete != completed || got.WekanRecurrence != "weekly" || got.WekanReminderAt != "2026-12-02T08:00:00.000Z" || got.WekanCardKind != "story" {
			t.Fatalf("selected dates should include reminder and completion %t, got %+v", completed, got)
		}
		if (completed && (got.WekanSplitDone == nil || !*got.WekanSplitDone)) || (!completed && got.WekanSplitDone != nil) {
			t.Fatalf("split completion %t exported as %+v", completed, got)
		}
		if got := fetch("description"); got.WekanDueComplete != nil || got.WekanRecurrence != "" || got.WekanReminderAt != "" {
			t.Fatalf("unselected dates present: %+v", got)
		}
	}
}

func TestOpenProjectExportDescriptionSelection(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Project")
	ctx := context.Background()
	const description = "Plan with @ann"
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": board.ID}, bson.M{"$set": bson.M{"description": description}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card}, bson.M{"$set": bson.M{
		"flow": bson.M{"blocked": true, "blockedReason": "Waiting for @ann"},
	}}); err != nil {
		t.Fatal(err)
	}
	fetch := func(selection string) map[string]string {
		t.Helper()
		var result struct {
			Description map[string]string
			Embedded    struct {
				Elements []struct {
					WekanBlocked       bool
					WekanBlockedReason string
				}
			} `json:"_embedded"`
		}
		call(t, "GET", w.srv.URL+"/api/boards/"+board.ID+"/export/openproject"+selection, token, "", &result)
		if len(result.Embedded.Elements) != 1 || !result.Embedded.Elements[0].WekanBlocked {
			t.Fatalf("missing blocked work package: %+v", result)
		}
		if result.Description != nil {
			result.Description["blockedReason"] = result.Embedded.Elements[0].WekanBlockedReason
		}
		return result.Description
	}
	if got := fetch("?fields=description")["raw"]; got != description {
		t.Fatalf("selected description = %q", got)
	}
	if got := fetch("?fields=board-header"); got != nil {
		t.Fatalf("unselected description present: %v", got)
	}
	if _, err := w.db.Collection("settings").UpdateOne(ctx, bson.M{}, bson.M{"$set": bson.M{"anonymizeExportUsers": true}}, options.UpdateOne().SetUpsert(true)); err != nil {
		t.Fatal(err)
	}
	if got := fetch(""); !strings.HasPrefix(got["raw"], "Plan with @user") || !strings.HasPrefix(got["blockedReason"], "Waiting for @user") {
		t.Fatalf("project or blocked reason mention was not anonymized: %v", got)
	}
}

func TestOpenProjectExportWatchers(t *testing.T) {
	w := newTestWeKan(t)
	ann := w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Project")
	ctx := context.Background()
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card}, bson.M{"$set": bson.M{"watchers": bson.A{ann.ID, ann.ID}}}); err != nil {
		t.Fatal(err)
	}
	for _, fields := range []string{"people", "description"} {
		var result json.RawMessage
		call(t, "GET", w.srv.URL+"/api/boards/"+board.ID+"/export/openproject?fields="+fields, token, "", &result)
		if fields == "people" {
			if !bytes.Contains(result, []byte(`"watchers":{"elements":[{"login":"ann"}]}`)) {
				t.Fatalf("expected one watcher: %s", result)
			}
		} else if bytes.Contains(result, []byte(`"watchers"`)) {
			t.Fatalf("unselected watchers present: %s", result)
		}
	}
}

func TestOpenProjectExportBoardTitle(t *testing.T) {
	var d extBoard
	d.Board.Title = "Project & planning"
	raw := jsJSON(formatOpenProject(d), "")
	if !bytes.Contains(raw, []byte(`"_links":{"self":{"title":"Project & planning"}}`)) {
		t.Fatalf("missing OpenProject project title: %s", raw)
	}
	d.Board.Title = ""
	if raw := jsJSON(formatOpenProject(d), ""); bytes.Contains(raw, []byte(`"_links"`)) {
		t.Fatalf("untitled export has a self link: %s", raw)
	}
}

func TestOpenProjectExportLocalParentMarker(t *testing.T) {
	d := extBoard{Items: []extItem{
		{CardID: "parent"},
		{CardID: "child", ParentCardID: "parent"},
		{CardID: "orphan", ParentCardID: "unexported"},
	}}
	raw := jsJSON(formatOpenProject(d), "")
	var exported struct {
		Embedded struct {
			Elements []map[string]json.RawMessage
		} `json:"_embedded"`
	}
	if err := json.Unmarshal(raw, &exported); err != nil {
		t.Fatal(err)
	}
	for i, entry := range exported.Embedded.Elements {
		marker, exists := entry["wekanSourceParent"]
		if i == 1 {
			if string(marker) != "null" || !bytes.Contains(entry["_links"], []byte(`"parent":{"href":"/api/v3/work_packages/1"}`)) {
				t.Fatalf("local parent must carry its link and a null source marker: %s", raw)
			}
		} else if exists || bytes.Contains(entry["_links"], []byte(`"parent":`)) {
			t.Fatalf("card without an exported parent has parent metadata: %s", raw)
		}
	}
}

func TestOpenProjectExportLabelCollections(t *testing.T) {
	d := extBoard{Items: []extItem{{CardID: "card", Labels: []string{
		"OpenProject category: Platform", "OpenProject category: Platform",
		"OpenProject label: Release", "OpenProject label: Release",
		"observed-in:2.0", "observed-in:2.0",
		"version:Target", "version:Target",
	}}}}
	raw := jsJSON(formatOpenProject(d), "")
	if !bytes.Contains(raw, []byte(`"targetVersions":[{"title":"Target"}]`)) {
		t.Fatalf("want one target version: %s", raw)
	}
	if !bytes.Contains(raw, []byte(`"observedInVersions":[{"title":"2.0"}]`)) {
		t.Fatalf("want one observed version: %s", raw)
	}
	if !bytes.Contains(raw, []byte(`"labels":[{"title":"Release"}]`)) {
		t.Fatalf("want one work package label link: %s", raw)
	}
	if !bytes.Contains(raw, []byte(`"categories":[{"title":"Platform"}],"category":{"title":"Platform"}`)) {
		t.Fatalf("want one category and its legacy link: %s", raw)
	}
	d.Items[0].Labels = append(d.Items[0].Labels, "OpenProject category: Delivery")
	raw = jsJSON(formatOpenProject(d), "")
	if !bytes.Contains(raw, []byte(`"categories":[{"title":"Platform"},{"title":"Delivery"}]`)) ||
		bytes.Contains(raw, []byte(`"category":`)) {
		t.Fatalf("want both categories in order: %s", raw)
	}
}

func TestOpenProjectExportSingleLabelLinks(t *testing.T) {
	for _, tc := range []struct {
		labels []string
		want   bool
	}{
		{[]string{"priority: High", "priority:High", "priority: "}, true},
		{[]string{"priority:High", "priority:Low"}, false},
		{[]string{"Priority:High", "priority: "}, false},
	} {
		labels := append(tc.labels, "OpenProject phase: Delivery", "OpenProject phase: Delivery")
		d := extBoard{Items: []extItem{{CardID: "card", Labels: labels}}}
		raw := jsJSON(formatOpenProject(d), "")
		if !bytes.Contains(raw, []byte(`"projectPhase":{"title":"Delivery"}`)) {
			t.Fatalf("missing project phase: %s", raw)
		}
		if got := bytes.Contains(raw, []byte(`"priority":{"title":"High"}`)); got != tc.want {
			t.Errorf("labels %q: priority link present = %t, want %t", tc.labels, got, tc.want)
		}
	}
}

func TestOpenProjectSpentTimePrecision(t *testing.T) {
	d := extBoard{Items: []extItem{{CardID: "card", SpentTime: 1.12506}}}
	raw := jsJSON(formatOpenProject(d), "")
	if !bytes.Contains(raw, []byte(`"spentTime":"PT1.1251H"`)) {
		t.Fatalf("want OpenProject elapsed time rounded to four places: %s", raw)
	}
}

func TestOpenProjectExportPlanningAndFields(t *testing.T) {
	rank := 3.0
	d := extBoard{
		Lists: []extNamed{
			{Title: "Empty list", Color: "#994466", WipLimit: &extWipLimit{Value: 7.5, Soft: true}},
			{Title: "Review", WipLimit: &extWipLimit{Value: 1e20, Enabled: true}},
			{Title: "Archived", Archived: true},
		},
		Swimlanes: []extNamed{{Title: "Delivery"}, {Title: "Empty lane", Color: "#245789"}, {Title: "Archived", Archived: true}},
		Sprints: []map[string]any{
			{"_id": "cancelled", "state": "cancelled"},
			{"_id": "sprint", "state": "active", "name": "Delivery", "goal": "Ship"},
		},
		Releases: []map[string]any{{"_id": "release", "state": "released", "name": "1.0"},
			{"_id": "next", "state": "planned", "name": "2.0", "provenance": map[string]any{"system": "openproject", "openProjectVersionLocked": true, "openProjectVersionSharing": "tree"}}},
		Items: []extItem{
			{CardID: "a", ModifiedAt: "2026-12-01T10:00:00.000Z", EndAt: "2026-12-02T10:00:00.000Z", ReceivedAt: "2026-12-01T10:00:00.000Z", DueComplete: true, Color: "#245789", SwimlaneTitle: "Delivery", Labels: []string{"Ready"}, LabelIDs: []string{"ready"}, SprintID: "sprint", ReleaseID: "release", BacklogRank: &rank,
				OpenProjectReleaseIDs: []string{"release", "missing", "next"},
				CustomFields:          jsObject{{"Ready", false}, {"Points", 0}},
				Checklists:            []extChecklist{{Title: "Review", Items: []extChecklistItem{{Title: "Done", Done: true, Assignee: "reviewer", Due: "2026-12-10T12:00:00.000Z"}}}},

				Dependencies: []extDependency{{CardID: "b", Type: "is-blocked-by"}}},
			{CardID: "b", SprintID: "cancelled"},
		},
	}
	d.Board.Labels = []Label{{ID: "ready", Name: "Ready", Color: "#994466"}, {ID: "unused", Name: "Unused", Color: "#012345"}}
	raw := string(jsJSON(formatOpenProject(d), ""))
	for _, want := range []string{
		`"schemas":[{"customField1":{"name":"Ready"},"customField2":{"name":"Points"}}]`,
		`"versions":[{"_type":"Version","id":1,"name":"1.0","status":"closed"}`,
		`"sprints":[{"_type":"Sprint","id":1,"name":"Delivery","description":{"raw":"Ship"}`,
		`"position":1,"wekanSourceBacklogPosition":3,"customField1":false,"customField2":0`,
		`"updatedAt":"2026-12-01T10:00:00.000Z","wekanEndAt":"2026-12-02T10:00:00.000Z","wekanReceivedAt":"2026-12-01T10:00:00.000Z","wekanCardColor":"#245789","wekanSwimlane":"Delivery","wekanDueComplete":true`,
		`"name":"2.0","status":"locked","sharing":"tree"`,
		`"wekanSwimlanes":["Delivery","Empty lane"]`,
		`"wekanLists":["Empty list","Review"]`,
		`"wekanLabels":["Ready"],"wekanLabelColors":[{"name":"Ready","color":"#994466"}]`,
		`"wekanBoardLabels":[{"name":"Ready","color":"#994466"},{"name":"Unused","color":"#012345"}]`,
		`"wekanChecklists":[{"title":"Review","items":[{"assignee":"reviewer","due":"2026-12-10T12:00:00.000Z","title":"Done","done":true}]}]`,
		`"wekanListLimits":[{"title":"Empty list","value":7.5,"enabled":false,"soft":true}]`,
		`"wekanListColors":[{"title":"Empty list","color":"#994466"}]`,
		`"wekanSwimlaneColors":[{"title":"Empty lane","color":"#245789"}]`,
		`"version":{"href":"/api/v3/versions/1","title":"1.0"}`,
		`"targetVersions":[{"href":"/api/v3/versions/1","title":"1.0"},{"href":"/api/v3/versions/2","title":"2.0"}]`,
		`"sprint":{"href":"/api/v3/sprints/1","title":"Delivery"}`,
		`"from":{"href":"/api/v3/work_packages/1"},"to":{"href":"/api/v3/work_packages/2"}`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("missing %s in %s", want, raw)
		}
	}
	if strings.Contains(raw, "cancelled") || strings.Count(raw, `"sprint":`) != 1 {
		t.Errorf("cancelled sprint was exported: %s", raw)
	}
}

func TestLinearPlanningExportAndReimport(t *testing.T) {
	d := extBoard{
		Sprints: []map[string]any{
			{"_id": "cancelled", "state": "cancelled", "name": "Cancelled"},
			{"_id": "sprint", "name": "Cycle with, comma", "plannedStart": time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), "plannedEnd": time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)},
		},
		Releases: []map[string]any{{"_id": "release", "name": "Ship"}},
		Items: []extItem{
			{CardID: "first", Title: "First", SwimlaneTitle: "Ops", SprintID: "sprint", ReleaseID: "release"},
			{CardID: "second", Title: "Second", SprintID: "cancelled"},
		},
	}
	doc, err := parseLinearCsv(formatLinearCsv(d))
	if err != nil {
		t.Fatal(err)
	}
	sprints, _ := jsGet(doc, "linear_sprints").([]any)
	releases, _ := jsGet(doc, "linear_releases").([]any)
	tasks, _ := jsGet(doc, "tasks").([]any)
	if len(sprints) != 1 || len(releases) != 1 || len(tasks) != 2 {
		t.Fatalf("reimported planning: %v", doc)
	}
	if jsGet(sprints[0], "recordId") != "Ops#1" || jsGet(sprints[0], "name") != "Cycle with, comma" ||
		jsGet(sprints[0], "plannedEnd") != "2026-11-20T00:00:00.000Z" ||
		jsGet(tasks[0], "linear_cycle") != "Ops#1" || jsGet(tasks[0], "linear_milestone") != "release" ||
		jsGet(tasks[1], "linear_cycle") != nil {
		t.Fatalf("reimported planning: %v", doc)
	}
}

func TestPivotalPlanningExportAndReimport(t *testing.T) {
	d := extBoard{
		Sprints: []map[string]any{
			{"_id": "cancelled", "state": "cancelled"},
			{"_id": "current", "state": "planned", "plannedEnd": time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)},
		},
		Items: []extItem{
			{Title: "Assigned", SprintID: "current", MilestoneReleaseIDs: []string{"b", "c", "a"}, CustomFields: jsObject{{"Story points", int32(0)}}},
			{Title: "Excluded", SprintID: "cancelled"},
		},
	}
	d.Releases = []map[string]any{{"_id": "a", "name": "First"}, {"_id": "b", "name": "Beta, two"}, {"_id": "c", "name": "Cancelled", "state": "cancelled"}}
	doc, err := parsePivotalCsv(formatPivotalCsv(d))
	if err != nil {
		t.Fatal(err)
	}
	releases, _ := jsGet(doc, "pivotal_releases").([]any)
	if len(releases) != 2 || jsGet(releases[0], "name") != "Beta, two" || jsGet(releases[1], "name") != "First" {
		t.Fatalf("releases: %v", releases)
	}
	sprints, _ := jsGet(doc, "pivotal_sprints").([]any)
	tasks, _ := jsGet(doc, "tasks").([]any)
	if len(sprints) != 1 || len(tasks) != 2 ||
		jsGet(sprints[0], "plannedEnd") != "2026-11-20T00:00:00.000Z" ||
		jsGet(tasks[0], "pivotal_iteration") != "1" || jsGet(tasks[1], "pivotal_iteration") != nil ||
		jsGet(jsGet(tasks[0], "custom_fields"), "Story points") != float64(0) {
		t.Fatalf("reimported planning: %v", doc)
	}
}

func TestTaigaExportConfiguredScrumEstimate(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Taiga estimate")
	ctx := context.Background()
	id := randomID()
	if _, err := w.db.Collection("customFields").InsertOne(ctx, bson.M{
		"_id": id, "name": "Delivery effort", "type": "number", "boardIds": bson.A{board.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": board.ID},
		bson.M{"$set": bson.M{"scrum": bson.M{"estimateSource": "customField", "estimateUnit": "points", "estimateCustomFieldId": id}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"customFields": bson.A{bson.M{"_id": id, "value": 3}}}}); err != nil {
		t.Fatal(err)
	}
	for fields, expected := range map[string]string{"scrum,custom-fields": "3", "scrum": "?", "custom-fields": "?"} {
		req, err := http.NewRequest("GET", w.srv.URL+"/api/boards/"+board.ID+"/export/taiga?fields="+fields, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Stories []struct {
				RolePoints []struct{ Points string } `json:"role_points"`
			} `json:"user_stories"`
		}
		err = json.NewDecoder(res.Body).Decode(&doc)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || len(doc.Stories) != 1 ||
			len(doc.Stories[0].RolePoints) != 1 || doc.Stories[0].RolePoints[0].Points != expected {
			t.Fatalf("selection %s: status %d, story points %v, decode %v", fields, res.StatusCode, doc, err)
		}
	}
}

func TestGitLabTimeStatsRoundTrip(t *testing.T) {
	d := extBoard{Items: []extItem{
		{Title: "Tracked", SpentTime: 1.25, CustomFields: jsObject{{"Time estimate (hours)", int32(2)}}},
		{Title: "Unknown", CustomFields: jsObject{{"Time estimate (hours)", "not a number"}}},
	}}
	raw := jsJSON(formatGitlab(d), "")
	if !bytes.Contains(raw, []byte(`"time_stats":{"total_time_spent":4500,"time_estimate":7200}`)) ||
		bytes.Count(raw, []byte(`"time_stats"`)) != 1 {
		t.Fatalf("time stats: %s", raw)
	}
	decoded, err := decodeJS(raw)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseGitlab(decoded)
	if err != nil {
		t.Fatal(err)
	}
	task := importTasks(doc)[0]
	if jsGet(task, "spent_hours") != 1.25 || jsGet(jsGet(task, "custom_fields"), "Time estimate (hours)") != 2.0 {
		t.Fatalf("imported time stats: %v", task)
	}
}

func TestGitHubLikeExportTimeEstimateSelection(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Issue export estimate")
	ctx := context.Background()
	id := randomID()
	if _, err := w.db.Collection("customFields").InsertOne(ctx, bson.M{
		"_id": id, "name": "Time estimate (hours)", "type": "number", "boardIds": bson.A{board.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card}, bson.M{
		"$set": bson.M{"customFields": bson.A{bson.M{"_id": id, "value": 2.5}}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"github", "gitea", "forgejo"} {
		for fields, want := range map[string]any{"custom-fields": float64(9000), "dates": nil} {
			req, err := http.NewRequest("GET", w.srv.URL+"/api/boards/"+board.ID+"/export/"+format+"?fields="+fields, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			res, err := testClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var issues []map[string]any
			err = json.NewDecoder(res.Body).Decode(&issues)
			res.Body.Close()
			if res.StatusCode != 200 || err != nil || len(issues) != 1 || issues[0]["time_estimate"] != want {
				t.Fatalf("%s export with %s: status %d, issues %v, decode %v", format, fields, res.StatusCode, issues, err)
			}
		}
	}
}

func TestOpenProjectNativeEstimateRoundTrip(t *testing.T) {
	d := extBoard{Items: []extItem{
		{CardID: "first", CustomFields: jsObject{{"Estimated time (hours)", 1.25}, {"Progress (%)", int32(50)}, {"Story points", int32(0)}}},
		{CardID: "second", CustomFields: jsObject{{"Estimated time (hours)", -1}, {"Progress (%)", 101}, {"Story points", "unset"}}},
	}}
	raw := jsJSON(formatOpenProject(d), "")
	if !bytes.Contains(raw, []byte(`"estimatedTime":"PT4500S","percentageDone":50,"storyPoints":0`)) ||
		bytes.Count(raw, []byte(`"storyPoints"`)) != 1 || bytes.Count(raw, []byte(`"percentageDone"`)) != 1 ||
		bytes.Count(raw, []byte(`"estimatedTime"`)) != 1 {
		t.Fatalf("native estimate fields: %s", raw)
	}
	source, err := decodeJS(raw)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseOpenProject(source)
	if err != nil {
		t.Fatal(err)
	}
	fields := jsGet(importTasks(doc)[0], "custom_fields")
	if jsGet(fields, "Estimated time (hours)") != 1.25 || jsGet(fields, "Progress (%)") != 50.0 ||
		jsGet(fields, "Story points") != 0.0 || jsGet(doc, "openproject_story_points") != true {
		t.Fatalf("reimported native estimate fields: %v", doc)
	}
}

func TestJiraClosedSprintExportRoundTrip(t *testing.T) {
	started := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	d := extBoard{
		Sprints: []map[string]any{
			{"_id": "old", "name": "Closed", "state": "closed", "plannedStart": started.AddDate(0, 0, -1),
				"startedAt": started, "completedAt": started.AddDate(0, 0, 14)},
			{"_id": "new", "name": "Planned", "state": "planned"},
		},
		Items: []extItem{{CardID: "a", Title: "Retained", SprintID: "new", JiraPastSprintIDs: []string{"old", "old", "outside", "new"}}},
	}
	source, err := decodeJS(jsJSON(formatJira(d), ""))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	history, _ := jsGet(doc, "jira_closed_sprints").([]jiraClosedSprint)
	task := importTasks(doc)[0]
	if len(history) != 1 || !history[0].started.Equal(started) || len(history[0].members) != 1 ||
		jsGet(task, "jira_sprint") == nil || jsGet(task, "jira_sprint") == history[0].id {
		t.Fatalf("closed and current sprint assignments: %v", doc)
	}
}

func TestJiraExportArchivedCardsAreOptIn(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Jira archive")
	ctx := context.Background()
	if _, err := w.db.Collection("lists").UpdateOne(ctx, bson.M{"_id": board.List},
		bson.M{"$set": bson.M{"archived": true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"archived": true}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		count int
	}{{"", 0}, {"?archived=true", 1}} {
		var result struct {
			Issues []struct{ WekanArchived bool }
		}
		call(t, "GET", w.srv.URL+"/api/boards/"+board.ID+"/export/jira"+tc.query, token, "", &result)
		if len(result.Issues) != tc.count || (tc.count == 1 && !result.Issues[0].WekanArchived) {
			t.Fatalf("Jira archive selection %q: %+v", tc.query, result.Issues)
		}
	}
	req, err := http.NewRequest("GET", w.srv.URL+"/api/boards/"+board.ID+"/export/jira?archived=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := testClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw := body(t, res)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("Jira export status %d: %s", res.StatusCode, raw)
	}
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	_, page := get(t, client, w.srv.URL+"/b/"+board.ID+"/jira-archive")
	if !strings.Contains(page, "/export/jira?archived=true") {
		t.Fatal("board export menu is missing the Jira archive option")
	}
	res, err = client.PostForm(w.srv.URL+"/import/jira", url.Values{"text": {raw}})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("Jira import status %d", res.StatusCode)
	}
	var imported bson.M
	if err := w.db.Collection("cards").FindOne(ctx, bson.M{"boardId": bson.M{"$ne": board.ID}, "title": "C"}).Decode(&imported); err != nil {
		t.Fatal(err)
	}
	list := w.s.findDoc(ctx, "lists", bson.M{"_id": imported["listId"], "boardId": imported["boardId"]})
	if imported["archived"] != true || list["title"] != "L" {
		t.Fatalf("Jira archive round trip: card %v, list %v", imported, list)
	}

}

func TestJiraExportLabelColorsFollowLabelsSelection(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Jira labels")
	if _, err := w.db.Collection("boards").UpdateOne(context.Background(), bson.M{"_id": board.ID},
		bson.M{"$set": bson.M{"labels": []Label{{ID: "unused", Name: "Unused", Color: "#012345"}}}}); err != nil {
		t.Fatal(err)
	}
	for _, selection := range []string{"labels", "description"} {
		var exported struct {
			LabelColors []Label `json:"wekanLabelColors"`
		}
		call(t, "GET", w.srv.URL+"/api/boards/"+board.ID+"/export/jira?fields="+selection, token, "", &exported)
		if selection == "labels" {
			if len(exported.LabelColors) != 1 || exported.LabelColors[0].Name != "Unused" || exported.LabelColors[0].Color != "#012345" {
				t.Fatalf("selected label colors: %+v", exported.LabelColors)
			}
		} else if exported.LabelColors != nil {
			t.Fatalf("unselected label colors: %+v", exported.LabelColors)
		}
	}
}

func TestJiraExportWatchersFollowPeopleSelection(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	watcher := w.seedUser(t, "watcher", "pw")
	token := login(t, w, "ann")
	board := newRESTBoard(t, w, token, "Jira watchers")
	setMember(t, w, board.ID, Member{UserID: watcher.ID, IsActive: true})
	if _, err := w.db.Collection("cards").UpdateOne(context.Background(), bson.M{"_id": board.Card},
		bson.M{"$set": bson.M{"watchers": bson.A{watcher.ID, watcher.ID, "missing"}}}); err != nil {
		t.Fatal(err)
	}
	for _, selection := range []string{"people", "dates"} {
		req, err := http.NewRequest("GET", w.srv.URL+"/api/boards/"+board.ID+"/export/jira?fields="+selection, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		source, err := decodeJS([]byte(body(t, res)))
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("export status %d, decode: %v", res.StatusCode, err)
		}
		doc, err := parseJira(source)
		if err != nil {
			t.Fatal(err)
		}
		watchers, _ := jsGet(importTasks(doc)[0], "watchers").([]any)
		if selection == "people" && !reflect.DeepEqual(watchers, []any{"watcher"}) ||
			selection == "dates" && len(watchers) != 0 {
			t.Fatalf("selection %s: watchers %v", selection, watchers)
		}
	}
}

func TestJiraInvalidPortableChecklistFallsBackToSubtasks(t *testing.T) {
	source, err := decodeJS([]byte(`{"issues":[{"key":"DEMO-1","wekanChecklists":[null,{"title":"Missing items"}],
		"fields":{"summary":"Plan","subtasks":[{"fields":{"summary":"Review","status":{"statusCategory":{"key":"done"}}}}]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	checklists := importedChecklists(jsGet(importTasks(doc)[0], "checklists"), true)
	if len(checklists) != 1 || len(checklists[0].Items) != 1 || checklists[0].Items[0].Title != "Review" || !checklists[0].Items[0].IsFinished {
		t.Fatalf("Jira subtask fallback: %+v", checklists)
	}
}

func TestJiraPortableTitlesKeepIssueReferences(t *testing.T) {
	source, err := decodeJS([]byte(`{"wekanTextFormat":"markdown","issues":[
		{"key":"WEKAN-1","fields":{"summary":"Original title"}},
		{"key":"DEMO-2","fields":{"summary":"External title","parent":{"key":"WEKAN-1"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	tasks := importTasks(doc)
	if jsGet(tasks[0], "title") != "Original title" || jsGet(tasks[0], "externalId") != "WEKAN-1" ||
		jsGet(tasks[1], "title") != "[DEMO-2] External title" || jsGet(tasks[1], "parent_ref") != jsGet(tasks[0], "ref") {
		t.Fatalf("Jira titles and issue keys: %v", tasks)
	}
}

func TestJiraPortableListName(t *testing.T) {
	for _, tc := range []struct{ format, want string }{
		{"markdown", "Original list"}, {"", "Status name"},
	} {
		source, err := decodeJS([]byte(`{"wekanTextFormat":"` + tc.format + `","issues":[{"key":"DEMO-1",
			"wekanListName":"Original list","fields":{"summary":"Plan","status":{"name":"Status name",
			"statusCategory":{"key":"done"}}}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		doc, err := parseJira(source)
		if err != nil {
			t.Fatal(err)
		}
		columns := jsGet(doc, "columns").([]any)
		if len(columns) != 1 || jsGet(columns[0], "title") != tc.want ||
			jsGet(columns[0], "jira_category") != "done" || jsGet(importTasks(doc)[0], "column_name") != tc.want {
			t.Fatalf("format %q: imported columns or placement = %v", tc.format, doc)
		}
	}
}

func TestJiraWatcherSources(t *testing.T) {
	for _, raw := range []string{
		`{"watchers":[{"key":"reviewer"},{"key":"reviewer"}]}`,
		`{"watchers":{"watchers":[{"displayName":"reviewer"}]}}`,
		`{"fields":{"watches":{"watchers":[{"name":"reviewer"}]}}}`,
	} {
		issue, err := decodeJS([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := jiraWatcherKeys(issue, jsGet(issue, "fields")); !reflect.DeepEqual(got, []any{"reviewer"}) {
			t.Errorf("%s: watchers = %v", raw, got)
		}
	}
}

func TestJiraVotesAndAffectedVersionsRoundTrip(t *testing.T) {
	incomplete := false
	d := extBoard{Items: []extItem{
		{CardID: "a", CardKind: "story", SplitDone: true, JiraStatusCategory: "done", PortableDueComplete: &incomplete, StartAt: "2026-12-02T08:00:00.000Z", Recurrence: "weekly", Watchers: []string{"reviewer"}, Checklists: []extChecklist{{Title: "Review", Items: []extChecklistItem{{Title: "Done", Done: true}}}, {Title: "Empty", Items: []extChecklistItem{}}}, Color: "#245789", SwimlaneTitle: "Delivery", Blocked: true, BlockedReason: "Waiting for review", Labels: []string{"affects:1.0", "Bug"}, CustomFields: jsObject{{"Jira votes", int32(3)}}},
		{CardID: "b", CustomFields: jsObject{{"Jira votes", "not a count"}}},
	}}
	d.Board.Labels = []Label{{Name: "Bug", Color: "#994466"}}
	raw := jsJSON(formatJira(d), "")
	if !bytes.Contains(raw, []byte(`"votes":{"votes":3}`)) ||
		!bytes.Contains(raw, []byte(`"labels":["Bug"],"versions":[{"name":"1.0"}]`)) {
		t.Fatalf("native Jira fields: %s", raw)
	}
	source, err := decodeJS(raw)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	labels, _ := jsGet(parsed, "jira_board_labels").([]any)
	if len(labels) != 1 || jsGet(labels[0], "name") != "Bug" || jsGet(labels[0], "color") != "#994466" {
		t.Fatalf("reimported label colors: %v", labels)
	}
	tasks := importTasks(parsed)
	if jsGet(tasks[0], "card_kind") != "story" || jsGet(tasks[0], "splitDone") != true || jsGet(tasks[0], "color") != "#245789" || jsGet(tasks[0], "swimlane_name") != "Delivery" {
		t.Fatalf("reimported card kind, split completion or color: %v", tasks[0])
	}
	if date, ok := importedDate(jsGet(tasks[0], "date_started")); !ok || jsDate(date) != jsDate(time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)) || jsGet(tasks[0], "recurrence_interval") != "weekly" {
		t.Fatalf("reimported portable dates: %v", tasks[0])
	}
	checklists := importedChecklists(jsGet(tasks[0], "checklists"), jsGet(tasks[0], "keep_empty_checklists") == true)
	if len(checklists) != 2 || checklists[0].Title != "Review" || len(checklists[0].Items) != 1 || !checklists[0].Items[0].IsFinished ||
		checklists[1].Title != "Empty" || len(checklists[1].Items) != 0 {
		t.Fatalf("reimported checklists: %v", checklists)
	}
	if !reflect.DeepEqual(jsGet(tasks[0], "watchers"), []any{"reviewer"}) {
		t.Fatalf("reimported watchers: %v", tasks[0])
	}
	if jsGet(tasks[0], "due_complete") != false {
		t.Fatalf("explicit incomplete date should override Jira Done status: %v", tasks[0])
	}
	if jsGet(tasks[0], "blocked") != true || jsGet(tasks[0], "blocked_reason") != "Waiting for review" || jsGet(tasks[1], "blocked") != nil {
		t.Fatalf("reimported blocked state: %v", tasks)
	}
	if jsGet(jsGet(tasks[0], "custom_fields"), "Jira votes") != 3.0 ||
		!reflect.DeepEqual(jsGet(tasks[0], "tags"), []any{"Bug", "affects:1.0"}) ||
		jsGet(jsGet(tasks[1], "custom_fields"), "Jira votes (2)") != "not a count" {
		t.Fatalf("reimported votes or version labels: %v", tasks)
	}
}

func TestJiraExportStandardPriorityLabels(t *testing.T) {
	d := extBoard{Items: []extItem{
		{CardID: "a", Labels: []string{"priority:High", "Bug"}},
		{CardID: "b", Labels: []string{"priority:Low", "priority:High"}},
		{CardID: "c", Labels: []string{"priority:Custom"}},
	}}
	raw := jsJSON(formatJira(d), "")
	if bytes.Count(raw, []byte(`"priority":`)) != 2 ||
		!bytes.Contains(raw, []byte(`"priority":{"name":"High"},"labels":["Bug"]`)) ||
		!bytes.Contains(raw, []byte(`"priority":{"name":"Custom"},"labels":[]`)) {
		t.Fatalf("native Jira priorities: %s", raw)
	}
	source, err := decodeJS(raw)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJira(source)
	if err != nil {
		t.Fatal(err)
	}
	if got := jsGet(importTasks(doc)[0], "tags"); !reflect.DeepEqual(got, []any{"Bug", "priority:High"}) {
		t.Fatalf("reimported labels = %v", got)
	}
}
