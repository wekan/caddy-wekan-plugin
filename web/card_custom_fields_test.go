package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The card details' custom fields: shown to whoever may change the card,
// in their order, an admin-only one only to a board admin; put on and taken
// off from the picker; each type's value saved as WeKan's editors save it -
// and refused for the wrong item, an admin-only field, a field not on the
// card or of another board, and a board without custom fields.
func TestCardDetailsCustomFields(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	ro := w.seedUser(t, "rob", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Fields")
	other, _ := w.s.CreateBoard(ctx, u, "Other")
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"members": bson.M{"$each": []any{
		bson.M{"userId": bob.ID, "isActive": true}, bson.M{"userId": ro.ID, "isActive": true, "isReadOnly": true}}}}})
	l, _ := w.s.AddList(ctx, b, "L")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "C")
	field := func(id, name, typ string, sort int, extra bson.M) {
		d := bson.M{"_id": id, "boardIds": bson.A{b.ID}, "name": name, "type": typ, "settings": bson.M{}, "sort": sort}
		for k, v := range extra {
			d[k] = v
		}
		_, _ = w.db.Collection("customFields").InsertOne(ctx, d)
	}
	field("ftext", "Notes", "text", 2, nil)
	field("fnum", "Points", "number", 1, nil)
	field("fbox", "Approved", "checkbox", 3, nil)
	field("fcur", "Budget", "currency", 4, bson.M{"settings": bson.M{"currencyCode": "EUR"}})
	field("fdate", "Deadline", "date", 5, nil)
	field("fdrop", "Size", "dropdown", 6, bson.M{"settings": bson.M{"dropdownItems": bson.A{bson.M{"_id": "small", "name": "Small"}, bson.M{"_id": "big", "name": "Big"}}}})
	field("fsecret", "Secret", "text", 7, bson.M{"adminOnly": true})
	_, _ = w.db.Collection("customFields").InsertOne(ctx, bson.M{"_id": "felse", "boardIds": bson.A{other.ID}, "name": "Elsewhere", "type": "text"})
	cardURL := w.srv.URL + "/b/" + b.ID + "/" + b.Slug + "/" + c.ID
	base := w.srv.URL + "/b/" + b.ID + "/cards/" + c.ID + "/custom-fields/"
	post := func(cl *http.Client, p string, v url.Values) int {
		r, err := cl.PostForm(base+p, v)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	value := func(id string) any {
		var d bson.M
		_ = w.db.Collection("cards").FindOne(ctx, bson.M{"_id": c.ID}).Decode(&d)
		if a, ok := d["customFields"].(bson.A); ok {
			for _, f := range a {
				if nestedField(f, "_id") == id {
					return nestedField(f, "value")
				}
			}
		}
		return "absent"
	}
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	for _, id := range []string{"ftext", "fnum", "fbox", "fcur", "fdate", "fdrop", "fsecret"} {
		if code := post(ann, id+"/toggle", nil); code != http.StatusSeeOther || value(id) != nil {
			t.Fatalf("%s put on: %d %v", id, code, value(id))
		}
	}
	for _, c := range []struct {
		id  string
		v   url.Values
		out any
	}{
		{"ftext", url.Values{"value": {"Hello"}}, "Hello"},
		{"fnum", url.Values{"value": {"3.5"}}, 3.5},
		{"fbox", url.Values{"value": {"true"}}, true},
		{"fcur", url.Values{"value": {"123,45"}}, 123.45},
		{"fdrop", url.Values{"value": {"big"}}, "big"},
		{"fsecret", url.Values{"value": {"Admin's"}}, "Admin's"},
	} {
		if code := post(ann, c.id, c.v); code != http.StatusSeeOther || value(c.id) != c.out {
			t.Errorf("%s: %d %v", c.id, code, value(c.id))
		}
	}
	if code := post(ann, "fdate", url.Values{"at": {"2099-12-31T17:00:00Z"}}); code != http.StatusSeeOther {
		t.Errorf("date: %d", code)
	}
	if d, ok := value("fdate").(time.Time); !ok || d.Year() != 2099 {
		if bd, ok := value("fdate").(bson.DateTime); !ok || bd.Time().Year() != 2099 {
			t.Errorf("date stored: %v", value("fdate"))
		}
	}
	if n, _ := w.db.Collection("activities").CountDocuments(ctx, bson.M{"cardId": c.ID, "activityType": "setCustomField"}); n < 6 {
		t.Errorf("setCustomField for each change: %d", n)
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsCustomFieldsOnMinicard": true}}); err != nil {
		t.Fatal(err)
	}
	boardURL := w.srv.URL + "/b/" + b.ID + "/" + b.Slug
	for _, state := range []struct{ value, label string }{{"true", "Yes"}, {"false", "No"}} {
		if code := post(ann, "fbox", url.Values{"value": {state.value}}); code != http.StatusSeeOther {
			t.Fatalf("update checkbox: %d", code)
		}
		_, page := get(t, ann, boardURL)
		if !strings.Contains(page, `role="img" aria-label="Approved: `+state.label+`"`) {
			t.Fatalf("missing accessible checkbox state %s", state.label)
		}
	}
	_, html := get(t, ann, cardURL)
	points, notes := strings.Index(html, ">Points<"), strings.Index(html, ">Notes<")
	if !strings.Contains(html, "card-details-group-custom-fields") || points < 0 || notes < points {
		t.Errorf("the section, in the fields' order: %d %d", points, notes)
	}
	for _, want := range []string{"123.45 EUR", "Big", "js-open-custom-fields-settings", `title="Deadline: `} {
		if !strings.Contains(html, want) {
			t.Errorf("shown: %s", want)
		}
	}
	for _, want := range []string{
		`data-edit-popup="edit-custom-field-0"`, `data-pop="edit-custom-field-0"`,
		`data-field-id="fnum"`, `name="showOnCard" checked`, `name="automaticallyOnCard"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("picker editor missing %s", want)
		}
	}
	if strings.Contains(html, `name="automaticallyOnCard" checked`) {
		t.Error("new-card setting should initially be unchecked")
	}
	if code, answer := methodCall(t, w, ann, "/customFields/update",
		`[{"_id":"fnum"},{"$set":{"name":"Project & points","automaticallyOnCard":true}}]`); code != http.StatusOK {
		t.Fatalf("editing from the picker: %d %v", code, answer)
	}
	_, edited := get(t, ann, cardURL)
	if !strings.Contains(edited, `value="Project &amp; points"`) ||
		!strings.Contains(edited, `name="automaticallyOnCard" checked`) || value("fnum") != 3.5 {
		t.Error("editor should render the saved definition and preserve the card value")
	}
	setKinds := func(kinds string) int {
		code, _ := methodCall(t, w, ann, "/customFields/update",
			`[{"_id":"fnum"},{"$set":{"cardKinds":`+kinds+`}}]`)
		return code
	}
	if code := setKinds(`["story","other"]`); code != http.StatusBadRequest {
		t.Errorf("invalid card kind accepted: %d", code)
	}
	if code := setKinds(`["story"]`); code != http.StatusOK {
		t.Fatalf("story restriction: %d", code)
	}
	_, scoped := get(t, ann, cardURL)
	if strings.Contains(scoped, `data-field="fnum"`) || strings.Contains(scoped, `/custom-fields/fnum/toggle"`) ||
		!strings.Contains(scoped, `data-card-kind="story" checked`) || value("fnum") != 3.5 {
		t.Error("ordinary card must hide the field value and toggle while keeping the definition editable")
	}
	if code := post(ann, "fnum", url.Values{"value": {"9"}}); code != http.StatusNotFound {
		t.Errorf("a nonmatching card cannot change a hidden value: %d", code)
	}
	field("fstory", "Story summary", "text", 8, bson.M{"cardKinds": bson.A{"story"}})
	setCardKind := func(cl *http.Client, kind string) int {
		r, err := cl.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/kind", url.Values{"kind": {kind}})
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	if !strings.Contains(scoped, `data-pop="card-kind"`) {
		t.Error("card actions must offer a kind picker")
	}
	if code := setCardKind(ann, "unknown"); code != http.StatusBadRequest {
		t.Errorf("unsupported card kind accepted: %d", code)
	}
	if code := setCardKind(ann, "story"); code != http.StatusSeeOther || value("fstory") != nil {
		t.Fatalf("Story must add its matching field: %d %v", code, value("fstory"))
	}
	if _, story := get(t, ann, cardURL); !strings.Contains(story, `data-field="fnum"`) || !strings.Contains(story, `class="badge card-kind-badge" title="Story" role="img" aria-label="Story"`) || value("fnum") != 3.5 {
		t.Error("story card must show the original field value")
	}
	if code := setCardKind(ann, "task"); code != http.StatusSeeOther {
		t.Fatalf("Task: %d", code)
	}
	if _, task := get(t, ann, cardURL); strings.Contains(task, `data-field="fnum"`) || !strings.Contains(task, `class="badge card-kind-badge" title="Task" role="img" aria-label="Task"`) || value("fnum") != 3.5 {
		t.Error("Task must hide the Story field and keep its value")
	}
	if code := setCardKind(ann, ""); code != http.StatusSeeOther {
		t.Fatalf("clear kind: %d", code)
	}
	if code := setKinds(`[]`); code != http.StatusOK {
		t.Fatalf("clearing the kind restriction: %d", code)
	}
	if _, ordinary := get(t, ann, cardURL); !strings.Contains(ordinary, `data-field="fnum"`) || strings.Contains(ordinary, `class="badge card-kind-badge"`) {
		t.Error("clearing restrictions must show the value on ordinary cards")
	}
	if code, answer := methodCall(t, w, ann, "/customFields/update",
		`[{"_id":"fnum"},{"$set":{"showSumAtTopOfList":true}}]`); code != http.StatusOK {
		t.Fatalf("enable numeric total: %d %v", code, answer)
	}
	blank, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "No numeric value")
	low, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "Low numeric value")
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": low.ID},
		bson.M{"$set": bson.M{"customFields": bson.A{bson.M{"_id": "fnum", "value": -2}}}})
	_, total := get(t, ann, cardURL)
	if !strings.Contains(total, `name="showSumAtTopOfList" checked`) || !strings.Contains(total, "∑ 1.5") || !strings.Contains(total, "(-2–3.5, 2/3)") {
		t.Error("picker must show the saved flag and the header must show the sum")
	}
	if code := setKinds(`["story"]`); code != http.StatusOK {
		t.Fatalf("scope total to Story: %d", code)
	}
	if _, total := get(t, ann, cardURL); !strings.Contains(total, "∑ 0") || strings.Contains(total, "(-2–3.5, 2/3)") {
		t.Error("total must ignore values on cards of another kind")
	}
	if code := setKinds(`[]`); code != http.StatusOK {
		t.Fatalf("clear kind restriction: %d", code)
	}
	setDateSummary := func(enabled string) {
		t.Helper()
		if code, answer := methodCall(t, w, ann, "/customFields/update",
			`[{"_id":"fdate"},{"$set":{"showSumAtTopOfList":`+enabled+`}}]`); code != http.StatusOK {
			t.Fatalf("switch date summary: %d %v", code, answer)
		}
	}
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": low.ID},
		bson.M{"$push": bson.M{"customFields": bson.M{"_id": "fdate", "value": "2099-01-03"}}})
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": blank.ID},
		bson.M{"$set": bson.M{"customFields": bson.A{bson.M{"_id": "fdate", "value": "unknown"}}}})
	setDateSummary("true")
	_, rangePage := get(t, ann, cardURL)
	rangeStart := strings.Index(rangePage, `title="Date range`)
	if rangeStart < 0 {
		t.Fatal("list must render a date-range badge")
	}
	rangeHTML := strings.SplitN(rangePage[rangeStart:], "</span>", 2)[0]
	for _, want := range []string{"(2/3)", `datetime="2099-01-03T00:00:00Z"`, `datetime="2099-12-31T17:00:00Z"`} {
		if !strings.Contains(rangeHTML, want) {
			t.Errorf("date range missing %s: %s", want, rangeHTML)
		}
	}
	setDateSummary("false")
	setCurrency := func(field, code string) int {
		t.Helper()
		status, _ := methodCall(t, w, ann, "/customFields/update",
			`[{"_id":"`+field+`"},{"$set":{"settings.currencyCode":"`+code+`"}}]`)
		return status
	}
	_, _ = w.db.Collection("customFields").UpdateOne(ctx, bson.M{"_id": "fcur"},
		bson.M{"$set": bson.M{"settings.extra": "keep"}})
	if setCurrency("fnum", "USD") != http.StatusBadRequest || setCurrency("fcur", "bogus") != http.StatusBadRequest {
		t.Error("currency code writes must validate the field type and the selected code")
	}
	if code := setCurrency("fcur", "JPY"); code != http.StatusOK {
		t.Fatalf("change currency: %d", code)
	}
	_, currencyPage := get(t, ann, cardURL)
	if !strings.Contains(currencyPage, `value="JPY" selected`) || !strings.Contains(currencyPage, "123.45 JPY") {
		t.Error("the currency picker and saved amount should show the new currency")
	}
	var currencyDefinition bson.M
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"_id": "fcur"}).Decode(&currencyDefinition); err != nil ||
		nestedField(currencyDefinition, "settings", "extra") != "keep" || value("fcur") != 123.45 {
		t.Errorf("currency change must preserve other settings and the amount: %v", err)
	}
	now := time.Now().UTC()
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{
		"flowStartAt": now, "flowInterruptions": 2, "pomodoroStartAt": now, "pomodoroPhase": "work", "pomodoroCount": 3,
	}})
	if _, page := get(t, ann, cardURL); strings.Contains(page, "badge minicard-flowtime") || strings.Contains(page, "badge minicard-pomodoro") {
		t.Error("timer badges should be disabled by default")
	}
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{
		"allowsFlowtimeOnMinicard": true, "allowsPomodoroOnMinicard": true,
	}})
	_, timerPage := get(t, ann, cardURL)
	if !strings.Contains(timerPage, "2 interruptions") || !strings.Contains(timerPage, "3 completed") {
		t.Error("active timers must show their counters")
	}
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$unset": bson.M{"flowStartAt": "", "pomodoroPhase": ""}})
	if _, page := get(t, ann, cardURL); strings.Contains(page, "badge minicard-flowtime") || strings.Contains(page, "badge minicard-pomodoro") {
		t.Error("stopped timers must hide their badges even with saved counts")
	}
	flow := func(action string) int {
		t.Helper()
		res, err := ann.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/flowtime/"+action, nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsFlowtime": false}})
	if code := flow("start"); code != http.StatusForbidden {
		t.Errorf("Flowtime must be enabled on this board: %d", code)
	}
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsFlowtime": true}})
	if code := flow("start"); code != http.StatusSeeOther {
		t.Fatalf("start Flowtime: %d", code)
	}
	if code := flow("interrupt"); code != http.StatusSeeOther {
		t.Fatalf("record interruption: %d", code)
	}
	if _, page := get(t, ann, cardURL); !strings.Contains(page, "1 interruptions") || !strings.Contains(page, "data-flow-start=") {
		t.Error("active Flowtime should display its elapsed clock and interruption count")
	}
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{
		"flowStartAt": time.Now().Add(-time.Hour), "spentTime": 2,
	}})
	for range 2 {
		if code := flow("stop"); code != http.StatusSeeOther {
			t.Fatalf("stop Flowtime: %d", code)
		}
	}
	var stopped bson.M
	_ = w.db.Collection("cards").FindOne(ctx, bson.M{"_id": c.ID}).Decode(&stopped)
	if hours := numberOf(stopped["spentTime"]); !(hours >= 3 && hours < 3.01) || stopped["flowStartAt"] != nil {
		t.Errorf("stopping must add elapsed time once and clear the session: %v", hours)
	}
	timeRows := 0
	for _, row := range historyRows(t, w, b.ID) {
		content, _ := row["newContent"].(map[string]any)
		if content["field"] == "spentTime" && row["cardId"] == c.ID {
			timeRows++
		}
	}
	if timeRows != 1 {
		t.Errorf("stopping must record one spent-time History row, got %d", timeRows)
	}
	// Negatives.
	if code := post(ann, "fdrop", url.Values{"value": {"huge"}}); code != http.StatusBadRequest || value("fdrop") != "big" {
		t.Errorf("negative: not one of the items: %d", code)
	}
	if code := post(ann, "fnum", url.Values{"value": {"many"}}); code != http.StatusBadRequest {
		t.Errorf("negative: not a number: %d", code)
	}
	if code := post(ann, "felse", url.Values{"value": {"x"}}); code != http.StatusNotFound {
		t.Errorf("negative: another board's field: %d", code)
	}
	bobc := w.client(t)
	body(t, w.signIn(t, bobc, "bob", "pw"))
	settings := func(cl *http.Client, setting string) int {
		code, _ := methodCall(t, w, cl, "/customFields/update", `[{"_id":"fnum"},{"$set":`+setting+`}]`)
		return code
	}
	if code := settings(bobc, `{"readOnly":true}`); code != http.StatusBadRequest {
		t.Fatalf("member changed access settings: %d", code)
	}
	if code := settings(ann, `{"readOnly":true}`); code != http.StatusOK {
		t.Fatalf("admin could not set read-only: %d", code)
	}
	_, memberPage := get(t, bobc, cardURL)
	if strings.Contains(memberPage, `/custom-fields/fnum/toggle"`) ||
		!strings.Contains(memberPage, "Project &amp; points") || !strings.Contains(memberPage, "3.5") {
		t.Error("read-only field should show its value without a picker toggle")
	}
	if code := post(bobc, "fnum", url.Values{"value": {"9"}}); code != http.StatusForbidden || value("fnum") != 3.5 {
		t.Errorf("member changed read-only field: %d", code)
	}
	if code := settings(ann, `{"adminOnly":true}`); code != http.StatusOK {
		t.Fatalf("admin could not restrict visibility: %d", code)
	}
	_, memberPage = get(t, bobc, cardURL)
	if strings.Contains(memberPage, "Project &amp; points") || strings.Contains(memberPage, "list-sum-badge") {
		t.Error("admin-only field or its total is visible to an ordinary member")
	}
	_, adminPage := get(t, ann, cardURL)
	if !strings.Contains(adminPage, `name="adminOnly" checked`) || !strings.Contains(adminPage, `name="readOnly" checked`) {
		t.Error("picker must reflect the saved access flags")
	}
	if code := settings(ann, `{"adminOnly":false,"readOnly":false}`); code != http.StatusOK {
		t.Fatalf("admin could not clear access flags: %d", code)
	}
	if _, err := w.db.Collection("lists").UpdateOne(ctx, bson.M{"_id": l.ID}, bson.M{"$set": bson.M{
		"roleExceptions": bson.M{"normal": bson.M{"write": false}},
	}}); err != nil {
		t.Fatal(err)
	}
	if code := post(bobc, "fcur/delete", nil); code != http.StatusForbidden {
		t.Errorf("a member cannot delete a field from a list that refuses writes: %d", code)
	}
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"_id": "fcur"}).Err(); err != nil {
		t.Fatalf("the refused delete must preserve the field: %v", err)
	}
	if _, err := w.db.Collection("lists").UpdateOne(ctx, bson.M{"_id": l.ID},
		bson.M{"$unset": bson.M{"roleExceptions": ""}}); err != nil {
		t.Fatal(err)
	}
	// Seen before the attempt below: a member who attempts an admin-only
	// field is signed out, as WeKan disables an account that tries a hole.
	if _, html := get(t, bobc, cardURL); strings.Contains(html, ">Secret<") || strings.Contains(html, `data-field-id="fsecret"`) || !strings.Contains(html, `data-field-id="ftext"`) {
		t.Error("negative: a member does not see an admin-only field")
	}
	if code := post(bobc, "fsecret", url.Values{"value": {"Bob's"}}); code != http.StatusForbidden || value("fsecret") != "Admin's" {
		t.Errorf("negative: a member sets no admin-only field: %d", code)
	}
	if n, _ := w.db.Collection("eventlog").CountDocuments(ctx, bson.M{"bleed": "AdminFieldBleed", "source": "cardDetails:customField"}); n != 1 {
		t.Errorf("the refusal in Admin Panel -> Problems: %d", n)
	}
	rob := w.client(t)
	body(t, w.signIn(t, rob, "rob", "pw"))
	if code := setCardKind(rob, "story"); code != http.StatusForbidden {
		t.Errorf("reader changed the kind: %d", code)
	}
	if _, html := get(t, rob, cardURL); strings.Contains(html, "card-details-group-custom-fields") {
		t.Error("negative: no custom fields section for a read-only member")
	}
	if code := post(rob, "ftext", url.Values{"value": {"Reader's"}}); code != http.StatusForbidden {
		t.Errorf("negative: a read-only member: %d", code)
	}
	if code := post(ann, "ftext/toggle", nil); code != http.StatusSeeOther || value("ftext") != "absent" {
		t.Errorf("taken off: %d", code)
	}
	if code := post(ann, "ftext", url.Values{"value": {"x"}}); code != http.StatusNotFound {
		t.Errorf("negative: a field not on the card: %d", code)
	}
	if code := post(rob, "fcur/delete", nil); code != http.StatusForbidden {
		t.Errorf("a read-only member cannot delete a field: %d", code)
	}
	if code := post(ann, "felse/delete", nil); code != http.StatusNotFound {
		t.Errorf("a field on another board cannot be deleted here: %d", code)
	}
	_, _ = w.db.Collection("customFields").UpdateOne(ctx, bson.M{"_id": "fcur"},
		bson.M{"$set": bson.M{"boardIds": bson.A{b.ID, other.ID}}})
	otherList, _ := w.s.AddList(ctx, other, "Other list")
	var otherLane Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": other.ID}).Decode(&otherLane)
	otherCard, _ := w.s.AddCard(ctx, other, u, otherList.ID, otherLane.ID, "Other card")
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": otherCard.ID},
		bson.M{"$set": bson.M{"customFields": bson.A{bson.M{"_id": "fcur", "value": 20}}}})
	if _, html := get(t, ann, cardURL); !strings.Contains(html, `data-delete-popup="delete-custom-field-`) ||
		!strings.Contains(html, `/custom-fields/fcur/delete"`) {
		t.Error("picker must render the confirmation form")
	}
	if code := post(ann, "fcur/delete", nil); code != http.StatusSeeOther || value("fcur") != "absent" {
		t.Fatalf("shared field should be removed from this board: %d", code)
	}
	var shared bson.M
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"_id": "fcur"}).Decode(&shared); err != nil {
		t.Fatal(err)
	}
	boards := stringsOf(shared["boardIds"])
	if len(boards) != 1 || boards[0] != other.ID {
		t.Errorf("shared definition must survive on the other board: %v", boards)
	}
	if n, err := w.db.Collection("cards").CountDocuments(ctx,
		bson.M{"_id": otherCard.ID, "customFields._id": "fcur"}); n != 1 || err != nil {
		t.Errorf("shared value must survive on the other board: %d %v", n, err)
	}
	if code := post(ann, "fbox/delete", nil); code != http.StatusSeeOther || value("fbox") != "absent" {
		t.Errorf("unshared field and its value should be deleted: %d", code)
	}
	if code := post(ann, "fbox/delete", nil); code != http.StatusNotFound {
		t.Errorf("a repeated deletion should find no definition: %d", code)
	}
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsCustomFields": false}})
	if code := post(ann, "fnum", url.Values{"value": {"1"}}); code != http.StatusForbidden {
		t.Errorf("negative: the board does not use custom fields: %d", code)
	}
}

// createCustomFieldPopup from the card's picker: a field of the board by
// whoever may change it, with WeKan's createCustomField activity; refused
// for a read-only member, an unknown type and an empty name.
func TestCreateCustomFieldFromCard(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	ro := w.seedUser(t, "rob", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Create")
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"members": bson.M{"userId": ro.ID, "isActive": true, "isReadOnly": true}}})
	path := w.srv.URL + "/b/" + b.ID + "/custom-fields"
	post := func(cl *http.Client, v url.Values) int {
		r, err := cl.PostForm(path, v)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	if code := post(ann, url.Values{"name": {" Points "}, "type": {"number"}}); code != http.StatusSeeOther {
		t.Fatalf("created: %d", code)
	}
	var f bson.M
	if w.db.Collection("customFields").FindOne(ctx, bson.M{"name": "Points", "boardIds": b.ID, "type": "number"}).Decode(&f) != nil || f["showOnCard"] != true {
		t.Fatalf("the field: %v", f)
	}
	if n, _ := w.db.Collection("activities").CountDocuments(ctx, bson.M{"activityType": "createCustomField", "customFieldId": f["_id"]}); n != 1 {
		t.Error("createCustomField")
	}
	for _, bad := range []url.Values{{"name": {"X"}, "type": {"script"}}, {"name": {"  "}, "type": {"text"}}} {
		if code := post(ann, bad); code != http.StatusBadRequest {
			t.Errorf("negative: %v: %d", bad, code)
		}
	}
	rob := w.client(t)
	body(t, w.signIn(t, rob, "rob", "pw"))
	if code := post(rob, url.Values{"name": {"Reader's"}, "type": {"text"}}); code != http.StatusForbidden {
		t.Errorf("negative: a read-only member: %d", code)
	}
}

// A multi-select's items and a string template's items, as WeKan's editors
// save them, a string template shown through its format; and the member's
// own layout of the fields (toggleCustomFieldsGrid).
func TestCardCustomFieldsMultiAndTemplate(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	w.seedUser(t, "bob", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "More")
	l, _ := w.s.AddList(ctx, b, "L")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "Card one")
	_, _ = w.db.Collection("customFields").InsertMany(ctx, []any{
		bson.M{"_id": "fmulti", "boardIds": bson.A{b.ID}, "name": "Tags", "type": "dropdownMultiSelect",
			"settings": bson.M{"dropdownItems": bson.A{bson.M{"_id": "red", "name": "Red"}, bson.M{"_id": "blue", "name": "Blue", "openProjectHref": "/api/v3/users/9", "openProjectWeight": "1.25", "extra": int64(9007199254740993)}}}},
		bson.M{"_id": "ftpl", "boardIds": bson.A{b.ID}, "name": "Links", "type": "stringtemplate",
			"settings": bson.M{"stringtemplateFormat": "[%{value}]", "stringtemplateSeparator": " + "}},
	})
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{"customFields": bson.A{
		bson.M{"_id": "fmulti", "value": nil}, bson.M{"_id": "ftpl", "value": nil}}}})
	base := w.srv.URL + "/b/" + b.ID + "/cards/" + c.ID + "/custom-fields/"
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	post := func(p string, v url.Values) int {
		r, err := ann.PostForm(base+p, v)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	value := func(id string) any {
		var d bson.M
		_ = w.db.Collection("cards").FindOne(ctx, bson.M{"_id": c.ID}).Decode(&d)
		for _, f := range d["customFields"].(bson.A) {
			if nestedField(f, "_id") == id {
				return nestedField(f, "value")
			}
		}
		return "absent"
	}
	if code := post("fmulti", url.Values{"value": {"", "blue", "red", "blue"}}); code != http.StatusSeeOther {
		t.Fatalf("multi: %d", code)
	}
	if got, ok := value("fmulti").(bson.A); !ok || len(got) != 2 || got[0] != "blue" || got[1] != "red" {
		t.Errorf("the items ticked, once each: %v", value("fmulti"))
	}
	if code := post("ftpl", url.Values{"value": {"one", "  ", "two", ""}}); code != http.StatusSeeOther {
		t.Fatalf("template: %d", code)
	}
	if got, ok := value("ftpl").(bson.A); !ok || len(got) != 2 || got[1] != "two" {
		t.Errorf("the items written, blanks dropped: %v", value("ftpl"))
	}
	_, html := get(t, ann, w.srv.URL+"/b/"+b.ID+"/"+b.Slug+"/"+c.ID)
	for _, want := range []string{"Blue, Red", "[one] &#43; [two]", "custom-fields-grid", "toggleCustomFieldsGridButton"} {
		if !strings.Contains(html, want) {
			t.Errorf("shown: %s", want)
		}
	}
	if !strings.Contains(html, `data-template-setting="stringtemplateFormat" value="[%{value}]"`) ||
		!strings.Contains(html, `data-template-setting="stringtemplateSeparator"`) {
		t.Error("string template definition should render editable settings")
	}
	updateTemplate := func(id, options string) int {
		t.Helper()
		status, _ := methodCall(t, w, ann, "/customFields/update",
			`[{"_id":"`+id+`"},{"$set":`+options+`}]`)
		return status
	}
	if updateTemplate("fmulti", `{"settings.stringtemplateFormat":"%{value}"}`) != http.StatusBadRequest {
		t.Error("format must only be editable on string-template fields")
	}
	if code := updateTemplate("ftpl", `{"settings.stringtemplateFormat":"%{card.title}: %{value}","settings.stringtemplateSeparator":" / "}`); code != http.StatusOK {
		t.Fatalf("update template settings: %d", code)
	}
	_, updated := get(t, ann, w.srv.URL+"/b/"+b.ID+"/"+b.Slug+"/"+c.ID)
	if !strings.Contains(updated, "Card one: one / Card one: two") {
		t.Error("updated format and separator should be applied to the saved items")
	}
	if got, ok := value("ftpl").(bson.A); !ok || len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Errorf("editing the template must preserve the items: %v", value("ftpl"))
	}
	// Negatives: an item the field does not have; nothing ticked clears it.
	if code := post("fmulti", url.Values{"value": {"green"}}); code != http.StatusBadRequest {
		t.Errorf("negative: not one of the items: %d", code)
	}
	if code := post("fmulti", url.Values{"value": {""}}); code != http.StatusSeeOther || value("fmulti") != nil {
		t.Errorf("nothing ticked: %v", value("fmulti"))
	}
	if code := post("fmulti", url.Values{"value": {"blue"}}); code != http.StatusSeeOther {
		t.Fatalf("restore selected option for rename: %d", code)
	}
	if !strings.Contains(updated, `data-option-id="blue" value="Blue"`) {
		t.Error("dropdown editor must render the original option ID and name")
	}
	updateOptions := func(previous string) int {
		t.Helper()
		status, _ := methodCall(t, w, ann, "/customFields/update",
			`[{"_id":"fmulti"},{"$set":{"settings.dropdownItems":{"previous":`+previous+
				`,"items":[{"id":"","name":"Green"},{"id":"blue","name":"Azure"}]}}}]`)
		return status
	}
	var before bson.M
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"_id": "fmulti"}).Decode(&before); err != nil {
		t.Fatal(err)
	}
	expected := nestedField(before, "settings", "dropdownItems").(bson.A)[1].(bson.D)
	for i := range expected {
		if expected[i].Key == "name" {
			expected[i].Value = "Azure"
		}
	}
	previous := `[{"id":"red","name":"Red"},{"id":"blue","name":"Blue"}]`
	if code := updateOptions(previous); code != http.StatusOK {
		t.Fatalf("update options: %d", code)
	}
	if code := updateOptions(previous); code != http.StatusBadRequest {
		t.Errorf("stale edit should be refused: %d", code)
	}
	_, renamed := get(t, ann, w.srv.URL+"/b/"+b.ID+"/"+b.Slug+"/"+c.ID)
	if !strings.Contains(renamed, `data-option-id="blue" value="Azure"`) ||
		!strings.Contains(renamed, `value="Green"`) || strings.Contains(renamed, `data-option-id="red"`) {
		t.Error("option editor must show the rename, addition, and removal")
	}
	var definition bson.M
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"_id": "fmulti"}).Decode(&definition); err != nil {
		t.Fatal(err)
	}
	options, _ := nestedField(definition, "settings", "dropdownItems").(bson.A)
	if len(options) != 2 {
		t.Fatalf("expected renamed and new options: %v", options)
	}
	if first := asM(options[0]); first["name"] != "Green" || first["_id"] == "red" || first["_id"] == "blue" {
		t.Fatalf("new option should appear first with a fresh ID: %v", first)
	}
	if !reflect.DeepEqual(options[1], expected) {
		t.Fatalf("card editor changed option field order or typed metadata: %v", options[1])
	}
	option := asM(options[1])
	if option["_id"] != "blue" || option["name"] != "Azure" {
		t.Fatalf("renamed option should appear second with its original ID: %v", option)
	}
	if option["openProjectHref"] != "/api/v3/users/9" || option["openProjectWeight"] != "1.25" {
		t.Errorf("card editor lost option metadata: %v", option)
	}
	if got, ok := value("fmulti").(bson.A); !ok || len(got) != 1 || got[0] != "blue" {
		t.Errorf("existing selection must keep its option ID: %v", value("fmulti"))
	}
	apiToken := login(t, w, "ann")
	code, rawExport := getAPI(t, w.srv.URL+"/api/boards/"+b.ID+"/export?attachments=false", apiToken)
	if code != http.StatusOK {
		t.Fatalf("export edited dropdown: %d %s", code, rawExport)
	}
	var exported struct {
		CustomFields []struct {
			ID       string `json:"_id"`
			Settings struct {
				Items []map[string]any `json:"dropdownItems"`
			} `json:"settings"`
		} `json:"customFields"`
	}
	if err := json.Unmarshal([]byte(rawExport), &exported); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, field := range exported.CustomFields {
		if field.ID != "fmulti" {
			continue
		}
		found = true
		items := field.Settings.Items
		if len(items) != 2 || items[0]["_id"] != asM(options[0])["_id"] ||
			items[1]["_id"] != "blue" || items[1]["name"] != "Azure" ||
			items[1]["openProjectHref"] != option["openProjectHref"] ||
			items[1]["openProjectWeight"] != option["openProjectWeight"] {
			t.Fatalf("export changed the edited dropdown choices: %v", items)
		}
	}
	if !found {
		t.Fatal("board export omitted the edited dropdown definition")
	}
	var imported struct {
		ID string `json:"_id"`
	}
	if code := call(t, "POST", w.srv.URL+"/api/boards/import", apiToken,
		`{"board":`+rawExport+`}`, &imported); code != http.StatusOK || imported.ID == "" || imported.ID == b.ID {
		t.Fatalf("reimport edited dropdown: %d, board %q", code, imported.ID)
	}
	var importedField bson.M
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"boardIds": imported.ID, "name": "Tags"}).Decode(&importedField); err != nil {
		t.Fatal(err)
	}
	if importedField["_id"] == "fmulti" {
		t.Fatal("reimport did not remap the edited dropdown definition ID")
	}
	importedOptions, _ := nestedField(importedField, "settings", "dropdownItems").(bson.A)
	if len(importedOptions) != 2 || asM(importedOptions[0])["_id"] != asM(options[0])["_id"] {
		t.Fatalf("reimport changed the first dropdown choice: %v", importedOptions)
	}
	retained := asM(importedOptions[1])
	for _, key := range []string{"_id", "name", "openProjectHref", "openProjectWeight"} {
		if retained[key] != option[key] {
			t.Fatalf("reimport changed %s on the retained choice: %v", key, retained)
		}
	}
	var importedCard bson.M
	if err := w.db.Collection("cards").FindOne(ctx, bson.M{"boardId": imported.ID, "title": "Card one"}).Decode(&importedCard); err != nil {
		t.Fatal(err)
	}
	if importedCard["_id"] == c.ID {
		t.Fatal("reimport did not remap the card ID")
	}
	importedValues, _ := importedCard["customFields"].(bson.A)
	selected := false
	for _, raw := range importedValues {
		field := asM(raw)
		if field["_id"] != importedField["_id"] {
			continue
		}
		selected = true
		if !reflect.DeepEqual(field["value"], bson.A{"blue"}) {
			t.Fatalf("reimport changed the selected option: %v", field)
		}
	}
	if !selected {
		t.Fatalf("reimport omitted the remapped dropdown assignment: %v", importedValues)
	}
	previous = fmt.Sprintf(`[{"id":%q,"name":"Green"},{"id":"blue","name":"Azure"}]`, asM(options[0])["_id"])
	if code, answer := methodCall(t, w, ann, "/customFields/update",
		`[{"_id":"fmulti"},{"$set":{"settings.dropdownItems":{"previous":`+previous+`,"items":[]}}}]`); code != http.StatusOK {
		t.Fatalf("clear options: %d %v", code, answer)
	}
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"_id": "fmulti"}).Decode(&definition); err != nil {
		t.Fatal(err)
	}
	if cleared, ok := nestedField(definition, "settings", "dropdownItems").(bson.A); !ok || len(cleared) != 0 {
		t.Fatalf("expected an explicit empty options array: %v", definition)
	}
	if code, answer := methodCall(t, w, ann, "/customFields/update",
		`[{"_id":"fmulti"},{"$set":{"settings.dropdownItems":{"previous":[],"items":[{"id":"","name":"After clear"}]}}}]`); code != http.StatusOK {
		t.Fatalf("add an option after clearing: %d %v", code, answer)
	}
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"_id": "fmulti"}).Decode(&definition); err != nil {
		t.Fatal(err)
	}
	if rebuilt, ok := nestedField(definition, "settings", "dropdownItems").(bson.A); !ok || len(rebuilt) != 1 ||
		asM(rebuilt[0])["name"] != "After clear" {
		t.Fatalf("expected the new option after clearing: %v", definition)
	}
	_, _ = w.db.Collection("customFields").InsertOne(ctx,
		bson.M{"_id": "fempty", "boardIds": bson.A{b.ID}, "name": "Initial option", "type": "dropdown"})
	if code, answer := methodCall(t, w, ann, "/customFields/update",
		`[{"_id":"fempty"},{"$set":{"settings.dropdownItems":{"previous":[],"items":[{"id":"","name":"First"}]}}}]`); code != http.StatusOK {
		t.Errorf("add the first option to a field without settings: %d %v", code, answer)
	}
	// The layout: one per row after the toggle, for this member only.
	req, _ := http.NewRequest("POST", w.srv.URL+"/_methods/toggleCustomFieldsGrid", strings.NewReader(`[]`))
	req.Header.Set("Content-Type", "application/json")
	if res, err := ann.Do(req); err != nil || res.StatusCode != 200 {
		t.Fatal("toggleCustomFieldsGrid")
	}
	if _, html := get(t, ann, w.srv.URL+"/b/"+b.ID+"/"+b.Slug+"/"+c.ID); !strings.Contains(html, "custom-fields-one-per-row") {
		t.Error("one per row after the toggle")
	}
}
