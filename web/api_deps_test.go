package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestRESTDependencies(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	a, bt := login(t, w, "ann"), login(t, w, "bob")
	b := newRESTBoard(t, w, a, "Deps")
	var c2 struct {
		ID string `json:"_id"`
	}
	call(t, "POST", w.srv.URL+"/api/boards/"+b.ID+"/lists/"+b.List+"/cards", a, `{"title":"Beta","swimlaneId":"`+b.Swimlane+`"}`, &c2)
	base := w.srv.URL + "/api/boards/" + b.ID + "/cards/" + b.Card + "/dependencies"
	deps := func() []dependency {
		var raw bson.D
		_ = w.db.Collection("cards").FindOne(context.Background(), bson.M{"_id": b.Card}).Decode(&raw)
		return normalizeDependencies(docMap(raw)["cardDependencies"])
	}

	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	replay := func(action, key, wantError, wantReason string) {
		t.Helper()
		req, err := http.NewRequest("POST", w.srv.URL+"/_methods/changeHistory."+action, strings.NewReader(`["`+b.ID+`"]`))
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
				t.Fatalf("%s: expected %s, got %+v", action, wantError, reply)
			}
		} else if wantReason != "" {
			if reply.Error != "" || reply.Result[key] != false || reply.Result["reason"] != wantReason {
				t.Fatalf("%s: expected %s, got %+v", action, wantReason, reply)
			}
		} else if reply.Error != "" || reply.Result[key] != true {
			t.Fatalf("%s: %+v", action, reply)
		}
	}
	cards := w.db.Collection("cards")
	update := func(id string, fields bson.M) {
		t.Helper()
		if _, err := cards.UpdateOne(context.Background(), bson.M{"_id": eq(id)}, bson.M{"$set": fields}); err != nil {
			t.Fatal(err)
		}
	}
	if code := call(t, "POST", base, a, `{"cardId":"`+c2.ID+`","type":"blocks","color":"#2196f3","icon":"lock"}`, nil); code != 200 {
		t.Fatalf("add: %d", code)
	}
	if d := deps(); len(d) != 1 || d[0] != (dependency{c2.ID, "blocks", "#2196f3", "lock"}) {
		t.Fatalf("stored as WeKan stores it: %+v", d)
	}
	replay("undoLast", "undone", "", "")
	if d := deps(); len(d) != 0 {
		t.Fatalf("undo dependency addition: %+v", d)
	}
	update(c2.ID, bson.M{"archived": true})
	replay("redoLast", "redone", "", "not-applicable")
	if d := deps(); len(d) != 0 {
		t.Fatalf("archived target restored: %+v", d)
	}
	update(c2.ID, bson.M{"archived": false})
	replay("redoLast", "redone", "", "")
	if d := deps(); len(d) != 1 || d[0] != (dependency{c2.ID, "blocks", "#2196f3", "lock"}) {
		t.Fatalf("redo dependency addition: %+v", d)
	}
	var lines []map[string]any
	if code := call(t, "GET", w.srv.URL+"/api/boards/"+b.ID+"/dependencies", a, "", &lines); code != 200 || len(lines) != 1 ||
		lines[0]["from"] != b.Card || lines[0]["to"] != c2.ID || lines[0]["toTitle"] != "Beta" {
		t.Fatalf("the board's dependency lines: %d %v", code, lines)
	}
	call(t, "PUT", base+"/"+c2.ID, a, `{"color":"#ff0000","type":"is-blocked-by"}`, nil)
	call(t, "POST", base, a, `{"cardId":"`+c2.ID+`","type":"fixes"}`, nil)
	if d := deps(); len(d) != 1 || d[0].Type != "fixes" || d[0].Color != "#ff0000" {
		t.Fatalf("edited, and the same target again is updated in place: %+v", d)
	}
	laterEdge := dependency{c2.ID, "duplicates", "#abcdef", "link"}
	update(b.Card, bson.M{"cardDependencies": []dependency{laterEdge}})
	replay("undoLast", "undone", "history-conflict", "")
	if d := deps(); len(d) != 1 || d[0] != laterEdge {
		t.Fatalf("stale undo overwrote a newer edge: %+v", d)
	}
	update(b.Card, bson.M{"cardDependencies": []dependency{{c2.ID, "fixes", "#ff0000", "lock"}}})
	replay("undoLast", "undone", "", "")
	if d := deps(); len(d) != 1 || d[0] != (dependency{c2.ID, "is-blocked-by", "#ff0000", "lock"}) {
		t.Fatalf("undo dependency edit: %+v", d)
	}
	replay("redoLast", "redone", "", "")
	if d := deps(); len(d) != 1 || d[0] != (dependency{c2.ID, "fixes", "#ff0000", "lock"}) {
		t.Fatalf("redo dependency edit: %+v", d)
	}
	for _, bad := range []string{`{"cardId":"` + c2.ID + `","type":"not-a-type"}`, `{"cardId":"` + b.Card + `"}`, `{}`,
		`{"cardId":"` + c2.ID + `","color":"red;background:url(x)"}`, `{"cardId":"` + c2.ID + `","icon":"<b>"}`, `{"cardId":"nosuchcard12345"}`} {
		if code := call(t, "POST", base, a, bad, nil); code != 400 {
			t.Fatalf("negative: %s: %d", bad, code)
		}
	}
	if code := call(t, "PUT", base+"/"+c2.ID, a, `{"color":"#ff0000","type":"fixes"}`, nil); code != 200 {
		t.Fatalf("no-op edit: %d", code)
	}
	// A non-member, a read-only member: no; an assigned-only member: only between
	// cards assigned to them.
	if code := call(t, "POST", base, bt, `{"cardId":"`+c2.ID+`"}`, nil); code != 403 {
		t.Fatalf("negative: a non-member: %d", code)
	}
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true, IsReadOnly: true})
	if code := call(t, "DELETE", base+"/"+c2.ID, bt, "", nil); code != 403 {
		t.Fatalf("negative: a read-only member: %d", code)
	}
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true, IsNormalAssignedOnly: true})
	if code := call(t, "DELETE", base+"/"+c2.ID, bt, "", nil); code != 403 {
		t.Fatalf("negative: an assigned-only member on a card not assigned to them: %d", code)
	}
	_, _ = w.db.Collection("cards").UpdateOne(context.Background(), bson.M{"_id": b.Card}, bson.M{"$set": bson.M{"assignees": []string{bob.ID}}})
	if code := call(t, "DELETE", base+"/"+c2.ID, bt, "", nil); code != 200 || len(deps()) != 0 {
		t.Fatalf("an assigned-only member on their own card: %d", code)
	}
	decodeSnapshot := func(value any) []dependency {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var dependencies []dependency
		if err := json.Unmarshal(data, &dependencies); err != nil {
			t.Fatal(err)
		}
		return dependencies
	}
	counts := map[string]int{}
	var addedID string
	for _, row := range historyRows(t, w, b.ID) {
		if row["entityId"] != b.Card || row["group"] != "dependencies" || row["isCheckpoint"] == true {
			continue
		}
		kind := docString(row, "changeType")
		counts[kind]++
		previous, _ := row["previousContent"].(map[string]any)
		next, _ := row["newContent"].(map[string]any)
		before := decodeSnapshot(previous["value"])
		after := decodeSnapshot(next["value"])
		switch kind {
		case "added":
			addedID = docString(row, "_id")
			if len(before) != 0 || len(after) != 1 || after[0] != (dependency{c2.ID, "blocks", "#2196f3", "lock"}) {
				t.Errorf("added History: %v → %v", before, after)
			}
		case "removed":
			if len(before) != 1 || before[0] != (dependency{c2.ID, "fixes", "#ff0000", "lock"}) || len(after) != 0 {
				t.Errorf("removed History: %v → %v", before, after)
			}
		}
	}
	if len(counts) != 3 || counts["added"] != 1 || counts["edited"] != 2 || counts["removed"] != 1 {
		t.Errorf("dependency History changes: %v", counts)
	}
	response, _ := post(t, client, w.srv.URL+"/b/"+b.ID+"/history/restore", url.Values{"id": {addedID}})
	if response.StatusCode != http.StatusSeeOther {
		t.Fatalf("restore dependency History: %d", response.StatusCode)
	}
	if d := deps(); len(d) != 1 || d[0] != (dependency{c2.ID, "blocks", "#2196f3", "lock"}) {
		t.Fatalf("restored dependency History: %+v", d)
	}
	if code := call(t, "GET", base, "", "", nil); code != 401 {
		t.Fatalf("negative: no token: %d", code)
	}
}

func TestRESTCardStickersLocations(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	a := login(t, w, "ann")
	b := newRESTBoard(t, w, a, "Stickers")
	card := w.srv.URL + "/api/boards/" + b.ID + "/lists/" + b.List + "/cards/" + b.Card
	get := func() bson.M {
		var m bson.M
		_ = w.db.Collection("cards").FindOne(context.Background(), bson.M{"_id": b.Card}).Decode(&m)
		return m
	}
	call(t, "PUT", card, a, `{"dueComplete":true}`, nil)
	if get()["dueComplete"] != true {
		t.Fatal("dueComplete")
	}
	call(t, "PUT", card, a, `{"dueComplete":"false"}`, nil)
	if get()["dueComplete"] != false {
		t.Fatal(`dueComplete "false", as a form sends it`)
	}
	if code := call(t, "PUT", card, a, `{"stickers":[{"icon":"taco-cool","highlight":"round"}]}`, nil); code != 200 {
		t.Fatalf("stickers: %d", code)
	}
	if st, _ := get()["stickers"].(bson.A); len(st) != 1 {
		t.Fatalf("one sticker: %v", get()["stickers"])
	}
	if code := call(t, "PUT", card, a, `{"locations":"[{\"name\":\"HQ\",\"address\":\"Helsinki\",\"latitude\":\"60.17\",\"longitude\":24.94}]"}`, nil); code != 200 {
		t.Fatalf("locations as JSON text, as a form sends them: %d", code)
	}
	loc, _ := get()["locations"].(bson.A)
	if len(loc) != 1 {
		t.Fatalf("one location: %v", loc)
	}
	l, _ := loc[0].(bson.D)
	if m := docMap(l); m["name"] != "HQ" || m["latitude"] != 60.17 || m["longitude"] != 24.94 || m["_id"] == "" {
		t.Fatalf("a location has an _id and numeric coordinates: %v", m)
	}
	for _, bad := range []string{`{"stickers":[{"icon":"x","highlight":"blink"}]}`, `{"stickers":"not json"}`, `{"stickers":{"icon":"x"}}`,
		`{"locations":[{"name":"x","latitude":"north"}]}`, `{"locations":[{"_id":{"$ne":""}}]}`} {
		if code := call(t, "PUT", card, a, bad, nil); code != 400 {
			t.Fatalf("negative: %s: %d", bad, code)
		}
	}
}
