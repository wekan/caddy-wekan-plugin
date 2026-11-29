package web

import (
	"context"
	"net/url"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"reflect"
	"strings"
	"testing"
)

func TestMicrosoftListsCSVImport(t *testing.T) {
	doc, err := importTextParsers["mslists"]("\ufeffTitle,Progress,Assigned to,Start date,Due date,Tags,Ready,Modified\r\n" +
		"\"Plan, review\",Doing,1;#Ann;#2;#Bob,04/05/2026,20/11/2026 15:14,Red;Blue,FALSE,ignored\r\n")
	if err != nil {
		t.Fatal(err)
	}
	tasks := jsGet(doc, "tasks").([]any)
	for field, want := range map[string]any{
		"title": "Plan, review", "column_name": "Doing", "owner_username": "Ann",
		"assignees": []any{"Bob"}, "tags": []any{"Red", "Blue"},
		"date_started": "2026-05-04T00:00:00.000Z", "date_due": "2026-11-20T15:14:00.000Z",
		"custom_fields": jsObject{{"Ready", false}},
	} {
		if got := jsGet(tasks[0], field); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %#v, want %#v", field, got, want)
		}
	}
	if len(jsGet(doc, "unsupported").([]any)) != 1 {
		t.Fatalf("expected one unsupported SharePoint column: %v", doc)
	}
	if _, err := parseMicrosoftListsCSV("Title\n\"unclosed"); err == nil {
		t.Fatal("malformed CSV was accepted")
	}
}

func TestMicrosoftListsCSVImportPage(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	path := w.srv.URL + "/import/mslists"
	res, page := get(t, client, path)
	if res.StatusCode != 200 || !strings.Contains(page, `accept=".csv,text/csv"`) {
		t.Fatalf("Microsoft Lists import page HTTP %d", res.StatusCode)
	}
	res, page = post(t, client, path, url.Values{"text": {"Title,Status,Ready\nImported card,Doing,TRUE"}, "membersMode": {"me"}})
	if location := res.Header.Get("Location"); res.StatusCode != 303 || !strings.HasPrefix(location, "/b/") {
		t.Fatalf("Microsoft Lists import HTTP %d, location %q", res.StatusCode, location)
	} else if board, html := get(t, client, w.srv.URL+location); board.StatusCode != 200 || !strings.Contains(html, "Imported card") {
		t.Fatalf("imported board HTTP %d or card missing", board.StatusCode)
	}
}

func TestAzureDevOpsCSVImport(t *testing.T) {
	text := "ID,Title 1,Title 2,State,Board Lane,Assigned To,Completed Work,Story Points,Area Path,Description\n" +
		"74,Epic,,Active,Delivery,,,,,\n" +
		"75,,Task,Active,Delivery,Ann <ann@example.invalid>,1.5,0,007,<p>Hello</p>\n"
	doc, err := parseAzureDevOpsCSV(text)
	if err != nil {
		t.Fatal(err)
	}
	task := jsGet(doc, "tasks").([]any)[1]
	for field, want := range map[string]any{
		"parent_ref": "74", "swimlane_name": "Delivery", "owner_username": "Ann", "spent_hours": 1.5,
		"description": "Hello", "custom_fields": jsObject{{"Story Points", float64(0)}, {"Area Path", "007"}},
	} {
		if got := jsGet(task, field); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %#v, want %#v", field, got, want)
		}
	}
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	path := w.srv.URL + "/import/azuredevops"
	if res, page := get(t, client, path); res.StatusCode != 200 || !strings.Contains(page, `accept=".csv,text/csv"`) {
		t.Fatalf("Azure DevOps import page HTTP %d", res.StatusCode)
	}
	res, _ := post(t, client, path, url.Values{"text": {text}, "membersMode": {"me"}})
	if location := res.Header.Get("Location"); res.StatusCode != 303 || !strings.HasPrefix(location, "/b/") {
		t.Fatalf("Azure DevOps import HTTP %d, location %q", res.StatusCode, location)
	}
}

func TestMicrosoftCSVImportLinks(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")

	for _, disabled := range []bool{false, true} {
		if _, err := w.db.Collection("settings").UpdateOne(context.Background(), bson.M{},
			bson.M{"$set": bson.M{"disableAllImport": disabled}}, options.UpdateOne().SetUpsert(true)); err != nil {
			t.Fatal(err)
		}
		res, page := get(t, client, w.srv.URL+"/")
		if res.StatusCode != 200 {
			t.Fatalf("all boards HTTP %d", res.StatusCode)
		}
		for _, path := range []string{"/import/azuredevops", "/import/mslists"} {
			if strings.Contains(page, `href="`+path+`"`) == disabled {
				t.Errorf("import disabled=%v: unexpected visibility for %s", disabled, path)
			}
		}
	}
}
