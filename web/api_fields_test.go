package web

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestRESTCustomFieldEditAndDropdownItems(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	a, bt := login(t, w, "ann"), login(t, w, "bob")
	b := newRESTBoard(t, w, a, "Fields")
	base := w.srv.URL + "/api/boards/" + b.ID + "/custom-fields"
	for _, settings := range []string{`{"jiraDateOnly":"true"}`, `{"openProjectLink":1}`, `{"openProjectFormattable":null}`, `{"jiraEstimateFieldId":"customfield_"}`, `{"jiraTimeField":"spent"}`} {
		if code := call(t, "POST", base, a, `{"name":"Rejected","type":"text","settings":`+settings+`}`, nil); code != 400 {
			t.Fatalf("invalid create flags %s: %d", settings, code)
		}
	}
	if code := call(t, "POST", base, a, `{"name":"Null settings","type":"text","settings":null}`, nil); code != 400 {
		t.Fatalf("explicit null settings: %d", code)
	}
	ctx := context.Background()
	var f struct {
		ID string `json:"_id"`
	}
	if code := call(t, "POST", base, a, `{"name":"Default settings","type":"text"}`, &f); code != 200 {
		t.Fatalf("omitted settings: %d", code)
	}
	var defaultField bson.M
	if err := w.db.Collection("customFields").FindOne(ctx, bson.M{"_id": f.ID}).Decode(&defaultField); err != nil {
		t.Fatal(err)
	}
	if settings, ok := defaultField["settings"].(bson.D); !ok || len(settings) != 0 {
		t.Fatalf("omitted settings should create an empty object: %v", defaultField)
	}
	call(t, "POST", w.srv.URL+"/api/boards/"+b.ID+"/custom-fields", a, `{"name":"Size","type":"dropdown","settings":{"$where":"1","ok":1}}`, &f)
	field := w.srv.URL + "/api/boards/" + b.ID + "/custom-fields/" + f.ID
	get := func() bson.M {
		var m bson.M
		_ = w.db.Collection("customFields").FindOne(ctx, bson.M{"_id": f.ID}).Decode(&m)
		return m
	}
	if s, _ := get()["settings"].(bson.D); len(s) != 1 || s[0].Key != "ok" {
		t.Fatalf("negative: settings never keep an operator: %v", get()["settings"])
	}
	if code := call(t, "PUT", field, a, `{"name":"Size2","showOnCard":true,"alwaysOnCard":"true"}`, nil); code != 200 {
		t.Fatalf("edit: %d", code)
	}
	if m := get(); m["name"] != "Size2" || m["showOnCard"] != true || m["alwaysOnCard"] != true {
		t.Fatalf("edited: %v", m)
	}
	for _, bad := range []string{`{"type":"html"}`, `{"name":""}`, `{"settings":"x"}`} {
		if code := call(t, "PUT", field, a, bad, nil); code != 400 {
			t.Fatalf("negative: %s: %d", bad, code)
		}
	}
	if code := call(t, "POST", field+"/dropdown-items", a, `{"items":["S","M",{"$ne":1},"L"]}`, nil); code != 200 {
		t.Fatalf("items: %d", code)
	}
	s := docMap(get()["settings"].(bson.D))
	items, _ := s["dropdownItems"].(bson.A)
	if len(items) != 3 {
		t.Fatalf("the names are added, anything else skipped: %v", items)
	}
	first := docMap(items[0].(bson.D))
	id := first["_id"].(string)
	call(t, "PUT", field+"/dropdown-items/"+id, a, `{"name":"Small"}`, nil)
	items = docMap(get()["settings"].(bson.D))["dropdownItems"].(bson.A)
	if docMap(items[0].(bson.D))["name"] != "Small" {
		t.Fatalf("renamed: %v", items)
	}
	call(t, "DELETE", field+"/dropdown-items/"+id, a, "", nil)
	if items = docMap(get()["settings"].(bson.D))["dropdownItems"].(bson.A); len(items) != 2 {
		t.Fatalf("deleted: %v", items)
	}
	if code := call(t, "PUT", field, a, `{"settings":{"jiraDateTime":true,"openProjectDerivedDate":false,"jiraEstimateFieldId":"customfield_123","openProjectCommentKey":"customComment2","openProjectScalarType":"DateTime"}}`, nil); code != 200 {
		t.Fatalf("valid import flags: %d", code)
	}
	for _, settings := range []string{`{"jiraDateTime":0}`, `{"openProjectDerivedDate":"false"}`, `{"openProjectDateOnly":null}`, `{"openProjectCommentKey":"customField01"}`, `{"openProjectChoiceBinding":false}`, `{"openProjectScalarType":"integer"}`, `{"openProjectEmptyChoiceResource":"users"}`} {
		if code := call(t, "PUT", field, a, `{"settings":`+settings+`}`, nil); code != 400 {
			t.Fatalf("invalid replacement flags %s: %d", settings, code)
		}
	}
	flags := docMap(get()["settings"].(bson.D))
	if flags["jiraDateTime"] != true || flags["openProjectDerivedDate"] != false {
		t.Fatalf("invalid settings changed stored import flags: %v", flags)
	}
	for _, item := range []string{
		`{"_id":"x","name":"X","openProjectHref":"/api/v3/users/01"}`,
		`{"_id":"x","name":"X","openProjectParentHref":"/api/v3/users/1"}`,
		`{"_id":"x","name":"X","openProjectWeight":"1e12345"}`,
		`{"_id":"x","name":"X","openProjectUnweighted":"false"}`,
		`{"_id":"x","name":"X","openProjectShort":null}`,
	} {
		settings := `{"dropdownItems":[` + item + `]}`
		if code := call(t, "PUT", field, a, `{"settings":`+settings+`}`, nil); code != 400 {
			t.Fatalf("invalid option metadata on update %s: %d", item, code)
		}
		if code := call(t, "POST", base, a, `{"name":"Rejected metadata","type":"dropdown","settings":`+settings+`}`, nil); code != 400 {
			t.Fatalf("invalid option metadata on create %s: %d", item, code)
		}
	}
	for _, settings := range []string{
		`{"jiraDateOnly":"true"}`,
		`{"openProjectCommentKey":"customField01"}`,
		`{"currencyCode":7}`,
		`{"stringtemplateFormat":"bad\u0000format"}`,
		`{"stringtemplateSeparator":null}`,
		`{"dropdownItems":[{"_id":"x","name":"X","openProjectWeight":"1e12345"}]}`,
	} {
		payload := `{"board":{"_format":"wekan-board-1.0.0","title":"Rejected metadata import","customFields":[{"_id":"import-field","name":"Field","type":"dropdown","settings":` + settings + `}]}}`
		if code := call(t, "POST", w.srv.URL+"/api/boards/import", a, payload, nil); code != 400 {
			t.Fatalf("invalid board import settings %s: %d", settings, code)
		}
		count, err := w.db.Collection("boards").CountDocuments(ctx, bson.M{"title": "Rejected metadata import"})
		if err != nil || count != 0 {
			t.Fatalf("invalid metadata left a board: count=%d, err=%v", count, err)
		}
	}
	for _, items := range []string{
		`null`, `{}`, `[null]`, `[{"_id":1,"name":"X"}]`,
		`[{"_id":"x","name":" "}]`, `[{"_id":"x","name":"X"},{"_id":"x","name":"Duplicate"}]`,
	} {
		settings := `{"dropdownItems":` + items + `}`
		if code := call(t, "PUT", field, a, `{"settings":`+settings+`}`, nil); code != 400 {
			t.Fatalf("invalid dropdown array on update %s: %d", items, code)
		}
		if code := call(t, "POST", base, a, `{"name":"Rejected options","type":"dropdown","settings":`+settings+`}`, nil); code != 400 {
			t.Fatalf("invalid dropdown array on create %s: %d", items, code)
		}
	}
	for _, test := range []struct {
		setting string
		length  int
		limit   int
	}{
		{setting: "jiraEstimateUnit", length: 78, limit: 80},
		{setting: "openProjectLabel", length: 498, limit: 500},
		{setting: "openProjectShort", length: 498, limit: 500},
	} {
		for _, extra := range []int{0, 1} {
			value := strings.Repeat("x", test.length+extra) + "😀"
			settings := fmt.Sprintf(`{"%s":%q}`, test.setting, value)
			if test.setting != "jiraEstimateUnit" {
				settings = `{"dropdownItems":[{"_id":"x","name":"X",` + settings[1:len(settings)-1] + `}]}`
			}
			want := 200
			if extra != 0 {
				want = 400
			}
			if code := call(t, "PUT", field, a, `{"settings":`+settings+`}`, nil); code != want {
				t.Fatalf("%s at %d UTF-16 units: got %d, want %d", test.setting, test.limit+extra, code, want)
			}
		}
	}
	scalarSettings := `{"currencyCode":"EUR","stringtemplateFormat":"%{card.title} 漢","stringtemplateSeparator":""}`
	if code := call(t, "PUT", field, a, `{"settings":`+scalarSettings+`}`, nil); code != 200 {
		t.Fatalf("valid string settings: %d", code)
	}
	for _, settings := range []string{
		`{"currencyCode":7}`,
		`{"stringtemplateFormat":"bad\u0000format"}`,
		`{"stringtemplateSeparator":null}`,
	} {
		if code := call(t, "PUT", field, a, `{"settings":`+settings+`}`, nil); code != 400 {
			t.Fatalf("invalid scalar settings on update %s: %d", settings, code)
		}
		if code := call(t, "POST", base, a, `{"name":"Rejected settings","type":"text","settings":`+settings+`}`, nil); code != 400 {
			t.Fatalf("invalid scalar settings on create %s: %d", settings, code)
		}
	}
	scalars := docMap(get()["settings"].(bson.D))
	if scalars["currencyCode"] != "EUR" || scalars["stringtemplateFormat"] != "%{card.title} 漢" ||
		scalars["stringtemplateSeparator"] != "" {
		t.Fatalf("invalid scalar requests changed stored settings: %v", scalars)
	}
	postForm := func(method, path string, fields url.Values) int {
		t.Helper()
		req, err := http.NewRequest(method, path, strings.NewReader(fields.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer "+a)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		return res.StatusCode
	}
	formSettings := `{"currencyCode":"CHF","stringtemplateSeparator":" / "}`
	if code := postForm("POST", base, url.Values{"name": {"Form field"}, "type": {"currency"}, "settings": {formSettings}}); code != 200 {
		t.Fatalf("form creation with settings: %d", code)
	}
	if code := postForm("PUT", field, url.Values{"settings": {formSettings}}); code != 200 {
		t.Fatalf("form update with settings: %d", code)
	}
	if settings := docMap(get()["settings"].(bson.D)); settings["currencyCode"] != "CHF" ||
		settings["stringtemplateSeparator"] != " / " {
		t.Fatalf("form settings were not stored: %v", settings)
	}
	for _, target := range []struct{ method, path string }{{"POST", base}, {"PUT", field}} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		fields := map[string]string{"settings": formSettings}
		if target.method == "POST" {
			fields["name"], fields["type"] = "Multipart field", "currency"
		}
		for key, value := range fields {
			if err := writer.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(target.method, target.path, &body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", writer.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+a)
		res, err := testClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("multipart %s: %d", target.method, res.StatusCode)
		}
	}
	repeated := url.Values{"name": {"Repeated settings"}, "type": {"currency"},
		"settings": {formSettings, `{"currencyCode":"USD"}`}}
	if code := postForm("POST", base, repeated); code != 400 {
		t.Fatalf("repeated settings on creation: %d", code)
	}
	if code := postForm("PUT", field, repeated); code != 400 {
		t.Fatalf("repeated settings on update: %d", code)
	}
	if settings := docMap(get()["settings"].(bson.D)); settings["currencyCode"] != "CHF" {
		t.Fatalf("ambiguous request changed stored settings: %v", settings)
	}
	if code := postForm("PUT", field, url.Values{"settings": {"null"}}); code != 400 {
		t.Fatalf("null form settings: %d", code)
	}
	if code := call(t, "PUT", field, a, `{"settings":"{}"}`, nil); code != 400 {
		t.Fatalf("string settings in a JSON body: %d", code)
	}
	const metadata = `{"settings":{"dropdownItems":[{"_id":"mapped","name":"Mapped","openProjectHref":"/api/v3/users/9","openProjectLabel":"Imported","openProjectWeight":"1.25","openProjectUnweighted":false}]}}`
	if code := call(t, "PUT", field, a, metadata, nil); code != 200 {
		t.Fatalf("replace dropdown metadata: %d", code)
	}
	ordered := bson.D{
		{Key: "openProjectHref", Value: "/api/v3/users/9"},
		{Key: "_id", Value: "mapped"},
		{Key: "name", Value: "Mapped"},
		{Key: "openProjectLabel", Value: "Imported"},
		{Key: "openProjectWeight", Value: "1.25"},
		{Key: "openProjectUnweighted", Value: false},
		{Key: "extra", Value: int64(9007199254740993)},
	}
	if _, err := w.db.Collection("customFields").UpdateOne(ctx, bson.M{"_id": f.ID},
		bson.M{"$set": bson.M{"settings.dropdownItems": bson.A{ordered}}}); err != nil {
		t.Fatal(err)
	}
	ordered = docMap(get()["settings"].(bson.D))["dropdownItems"].(bson.A)[0].(bson.D)
	if code := call(t, "PUT", field+"/dropdown-items/mapped", a, `{"name":"Renamed"}`, nil); code != 200 {
		t.Fatalf("rename mapped option: %d", code)
	}
	items = docMap(get()["settings"].(bson.D))["dropdownItems"].(bson.A)
	if len(items) != 1 {
		t.Fatalf("expected one replacement option: %v", items)
	}
	savedOption := items[0].(bson.D)
	for i := range ordered {
		if ordered[i].Key == "name" {
			ordered[i].Value = "Renamed"
		}
	}
	if !reflect.DeepEqual(savedOption, ordered) {
		t.Fatalf("rename changed field ordering or typed metadata: %v", savedOption)
	}
	mapped := docMap(savedOption)
	for key, expected := range map[string]any{
		"name": "Renamed", "openProjectHref": "/api/v3/users/9",
		"openProjectLabel": "Imported", "openProjectWeight": "1.25", "openProjectUnweighted": false,
	} {
		if mapped[key] != expected {
			t.Errorf("%s = %v, want %v", key, mapped[key], expected)
		}
	}
	exportURL := w.srv.URL + "/api/boards/" + b.ID + "/export?attachments=false"
	code, exported := getAPI(t, exportURL, a)
	if code != 200 {
		t.Fatalf("export dropdown metadata: %d %s", code, exported)
	}
	var imported struct {
		ID string `json:"_id"`
	}
	if code := call(t, "POST", w.srv.URL+"/api/boards/import", a, `{"board":`+string(exported)+`}`, &imported); code != 200 || imported.ID == "" {
		t.Fatalf("import dropdown metadata: %d, board %q", code, imported.ID)
	}
	var importedField bson.M
	err := w.db.Collection("customFields").FindOne(ctx, bson.M{"boardIds": imported.ID, "name": "Size2"}).Decode(&importedField)
	if err != nil || importedField["_id"] == f.ID {
		t.Fatalf("expected a remapped dropdown definition: %v, %v", importedField, err)
	}
	importedOptions := docMap(importedField["settings"].(bson.D))["dropdownItems"].(bson.A)
	if len(importedOptions) != 1 {
		t.Fatalf("expected one imported option: %v", importedOptions)
	}
	importedOption := docMap(importedOptions[0].(bson.D))
	for key, expected := range mapped {
		if key == "extra" {
			continue
		}
		if importedOption[key] != expected {
			t.Errorf("imported %s = %v, want %v", key, importedOption[key], expected)
		}
	}
	previous := items
	latest := append(append(bson.A(nil), previous...), bson.M{"_id": "concurrent", "name": "Newer option"})
	if _, err := w.db.Collection("customFields").UpdateOne(ctx, bson.M{"_id": f.ID},
		bson.M{"$set": bson.M{"settings.dropdownItems": latest}}); err != nil {
		t.Fatal(err)
	}
	stale := bson.A{bson.M{"_id": "mapped", "name": "Stale rename"}}
	if saved, err := w.s.saveDropdownOptions(ctx, f.ID, b.ID, previous, stale); err != nil || saved {
		t.Fatalf("stale rename saved=%v, err=%v", saved, err)
	}
	items = docMap(get()["settings"].(bson.D))["dropdownItems"].(bson.A)
	if len(items) != 2 || docMap(items[0].(bson.D))["name"] != "Renamed" ||
		docMap(items[1].(bson.D))["name"] != "Newer option" {
		t.Fatalf("stale rename changed the newer array: %v", items)
	}
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true, IsCommentOnly: true})
	if code := call(t, "PUT", field, bt, `{"name":"x"}`, nil); code != 403 {
		t.Fatalf("negative: a comment-only member: %d", code)
	}
	other := newRESTBoard(t, w, a, "Other")
	if code := call(t, "PUT", w.srv.URL+"/api/boards/"+other.ID+"/custom-fields/"+f.ID, a, `{"name":"x"}`, nil); code != 404 {
		t.Fatalf("negative: a field of another board: %d", code)
	}
}

// The negative test over the whole package: no update uses the positional $
// operator ("a.$"), which the embedded FerretDB does not have - an update with
// it changes nothing there, silently.
func TestNoPositionalOperator(t *testing.T) {
	positional := regexp.MustCompile(`"[A-Za-z][A-Za-z0-9_.]*\.\$(\.|")`)
	if !positional.MatchString(`"settings.dropdownItems.$"`) || positional.MatchString(`strings.ContainsAny(k, ".$")`) {
		t.Fatal("the scan misses the shape it guards, or takes what is not one")
	}
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, _ := os.ReadFile(f)
		for i, line := range strings.Split(string(src), "\n") {
			if positional.MatchString(line) {
				t.Errorf("%s:%d uses the positional $ operator: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}
