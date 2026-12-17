package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

type repositoryTransport func(*http.Request) (*http.Response, error)

func (f repositoryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRepositoryPageTransport(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	for _, test := range []struct{ kind, origin, path string }{
		{"github", "https://api.github.com", "/repos/org/repo/issues?state=all&per_page=100&milestone=4&page=2"},
		{"gitlab", "https://gitlab.com", "/api/v4/projects/org%2Frepo/milestones/4/issues?per_page=100&page=2"},
		{"gitea", "https://gitea.com", "/api/v1/repos/org/repo/issues?state=all&type=issues&limit=100&page=2"},
		{"forgejo", "https://codeberg.org", "/api/v1/repos/org/repo/issues?state=all&type=issues&limit=100&page=2"},
	} {
		status, calls := 200, 0
		http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.String() != test.origin+test.path || r.Header.Get("Cookie") != "" {
				t.Fatal("unexpected target or cookie")
			}
			if test.kind == "gitlab" {
				if r.Header.Get("PRIVATE-TOKEN") != "fixture" {
					t.Fatal("missing gitlab header")
				}
			} else if r.Header.Get("Authorization") != "token fixture" {
				t.Fatal("missing authorization")
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://example.invalid/"}}, Body: io.NopCloser(strings.NewReader("[]"))}, nil
		})
		fetch := func(host string) error {
			_, err := fetchRepositoryPage(context.Background(), test.kind, host, "org/repo", "4", 2, "fixture", "")
			return err
		}
		if fetch(test.origin) != nil {
			t.Fatal(test.kind)
		}
		status = 302
		if fetch(test.origin) == nil || fetch("https://example.invalid") == nil || calls != 2 {
			t.Fatal("redirect or host change accepted")
		}
	}
}

func TestRepositoryProfileMatching(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	for _, kind := range []string{"github", "gitlab", "forgejo", "gitea"} {
		_, origin := publicProvider(kind)
		calls := 0
		http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if !strings.HasPrefix(r.URL.String(), origin+"/") || strings.Contains(r.URL.Path, "..") {
				t.Fatal("bad profile URL")
			}
			body := `{"id":7,"email":"user@example.org","public_email":"public@example.org"}`
			if strings.HasSuffix(r.URL.Path, "9") {
				body = `{"id":9,"bot":true,"email":"bot@example.org"}`
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		data := []byte(`[{"confidential":false,"assignees":[{"id":7,"login":"a7"},{"id":7,"login":"a7"},{"id":8,"login":"a8"},{"id":9,"login":"a9"}]},{"assignees":[],"confidential":false},{"syncAssigneeEmails":["fake"]}]`)
		got, err := repositoryProfiles(context.Background(), data, kind, origin, "fixture")
		email := "user@example.org"
		if kind == "gitlab" {
			email = "public@example.org"
		}
		if err != nil || calls != 3 || !strings.Contains(string(got), `"syncAssigneeEmails":["`+email+`","`+email+`","",""]`) || !strings.Contains(string(got), `"syncAssigneeEmails":[]`) || strings.Contains(string(got), "fake") {
			t.Fatal(kind, string(got), err)
		}
	}
}

func TestRepositoryCommentTransport(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	for _, test := range []struct{ kind, path string }{
		{"github", "/repos/org/repo/issues/41/comments?per_page=100&page=2"},
		{"gitlab", "/api/v4/projects/org%2Frepo/issues/41/notes?sort=asc&per_page=100&page=2"},
		{"forgejo", "/api/v1/repos/org/repo/issues/41/comments?limit=100&page=2"},
		{"gitea", "/api/v1/repos/org/repo/issues/41/comments?limit=100&page=2"},
	} {
		_, origin := publicProvider(test.kind)
		calls := 0
		http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.String() != origin+test.path {
				t.Fatal(r.URL)
			}
			if test.kind == "gitlab" {
				if r.Header.Get("PRIVATE-TOKEN") != "fixture" {
					t.Fatal("missing gitlab authentication")
				}
			} else if r.Header.Get("Authorization") != "token fixture" {
				t.Fatal("missing authentication")
			}
			body := `[{"id":1,"body":"public"},{"internal":true,"body":"hidden"},{"system":true,"body":"hidden"},{"confidential":true,"body":"hidden"}]`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		fetch := func(issue string) ([]byte, error) {
			return fetchRepositoryPage(context.Background(), test.kind, origin, "org/repo", "4", 2, "fixture", issue)
		}
		if _, err := fetch("../41"); err == nil || calls != 0 {
			t.Fatal("invalid issue accepted")
		}
		data, err := fetch("41")
		if err != nil || calls != 1 || !strings.Contains(string(data), "public") {
			t.Fatal(test.kind, err)
		}
		if test.kind == "gitlab" && (strings.Contains(string(data), "hidden") || strings.Count(string(data), `"internal":true`) != 3) {
			t.Fatal("restricted note exposed or pagination shortened")
		}
	}
}

func TestRepositoryFileRedirects(t *testing.T) {
	for _, tc := range []struct {
		kind, raw      string
		redirect, want bool
	}{
		{"github", "https://github.com/user-attachments/files/1/a.txt", false, true},
		{"github", "https://objects.githubusercontent.com/path?signature=x", true, true},
		{"github", "https://objects.githubusercontent.com/path?signature=x", false, false},
		{"github", "https://github.com/login", true, false},
		{"github", "https://github.com@127.0.0.1/user-attachments/files/a", true, false},
		{"github", "https://github.com/user-attachments/files/%2e%2e/login", true, false},
		{"gitlab", "https://gitlab.com/group/name/uploads/hash/a.txt", false, true},
		{"gitea", "https://gitea.com/attachments/abc", true, true},
		{"forgejo", "https://codeberg.org/attachments/abc", true, true},
		{"forgejo", "https://gitea.com/attachments/abc", true, false},
	} {
		u, err := url.Parse(tc.raw)
		if err != nil || repositoryAssetAllowed(tc.kind, u, tc.redirect) != tc.want {
			t.Errorf("unexpected destination decision for %s", tc.raw)
		}
	}
}

func TestRepositoryTickTick(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	data := `{"project":{"id":"Project_X","name":"Board"},"tasks":[]}`
	calls := 0
	http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://api.ticktick.com/open/v1/project/Project_X/data" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Fatal("unexpected TickTick request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	read := func(project string) error {
		_, err := fetchRepositoryPage(context.Background(), "ticktickapi", "https://api.ticktick.com", project, "", 1, "synthetic", "")
		return err
	}
	if read("Project_X/Lane") != nil || read("Project_X") != nil {
		t.Fatal("valid snapshot rejected")
	}
	data = `{"project":{"id":"elsewhere","name":"Board"},"tasks":[]}`
	if read("Project_X") == nil || read("Project_X/../other") == nil || calls != 3 {
		t.Fatal("invalid TickTick scope accepted")
	}
}

func TestRepositoryMicrosoftToDo(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	calls := 0
	http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Scheme != "https" || r.URL.Host != "graph.microsoft.com" || r.Header.Get("Authorization") != "Bearer synthetic" || strings.Contains(r.URL.String(), "synthetic") {
			t.Fatal("unexpected Microsoft Graph request")
		}
		data := `{"id":"List_X==","displayName":"Tasks"}`
		if calls == 1 {
			if r.URL.Path != "/v1.0/me/todo/lists/List_X==" {
				t.Fatal(r.URL)
			}
		} else {
			if r.URL.Path != "/v1.0/me/todo/lists/List_X==/tasks" || r.URL.Query().Get("$skiptoken") != "a&b=2" || len(r.URL.Query()) != 1 {
				t.Fatal(r.URL)
			}
			data = `{"value":[]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	read := func(project string, page int, cursor string) error {
		_, err := fetchRepositoryPage(context.Background(), "mstodo", "https://graph.microsoft.com", project, "", page, "synthetic", cursor)
		return err
	}
	if read("List_X==", 1, "") != nil || read("List_X==", 2, "skiptoken:a&b=2") != nil || read("all", 1, "") == nil || read("List_X", 2, "https://other") == nil || read("List_X", 3, "") == nil || read("../other", 2, "") == nil || calls != 2 {
		t.Fatal("unexpected Microsoft To Do scope")
	}
}

func TestRepositoryGoogleTasks(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	calls := 0
	http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Scheme != "https" || r.URL.Host != "tasks.googleapis.com" || r.Header.Get("Authorization") != "Bearer synthetic" || strings.Contains(r.URL.String(), "synthetic") {
			t.Fatal("unexpected Google Tasks request")
		}
		data := `{"id":"List_X","title":"Tasks"}`
		if calls == 1 {
			if r.URL.Path != "/tasks/v1/users/@me/lists/List_X" {
				t.Fatal(r.URL)
			}
		} else {
			if r.URL.Path != "/tasks/v1/lists/List_X/tasks" || r.URL.Query().Get("pageToken") != "a&b=2" || r.URL.Query().Get("showHidden") != "true" || r.URL.Query().Get("showCompleted") != "true" {
				t.Fatal(r.URL)
			}
			data = `{"kind":"tasks#tasks"}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	read := func(project string, page int, cursor string) error {
		_, err := fetchRepositoryPage(context.Background(), "googletasks", "https://tasks.googleapis.com", project, "", page, "synthetic", cursor)
		return err
	}
	if read("List_X", 1, "") != nil || read("List_X", 2, "a&b=2") != nil || read("all", 1, "") == nil || read("List_X", 1, "offset") == nil || read("List_X", 3, "") == nil || read("../other", 2, "") == nil || calls != 2 {
		t.Fatal("unexpected Google Tasks scope")
	}
}

func TestRepositoryPlanner(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	calls := 0
	http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "graph.microsoft.com" || r.URL.Scheme != "https" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Fatal(r.URL)
		}
		var body string
		switch r.URL.RequestURI() {
		case "/v1.0/planner/plans/P/tasks?$skiptoken=a%26b":
			body = `{"value":[]}`
		case "/v1.0/planner/tasks/T":
			body = `{"id":"T","planId":"P","bucketId":"B","assignments":{"11111111-2222-3333-4444-555555555555":{}}}`
		case "/v1.0/users/11111111-2222-3333-4444-555555555555?$select=id,mail":
			body = `{"id":"11111111-2222-3333-4444-555555555555","mail":"member@example.org","phone":"private"}`
		case "/v1.0/planner/tasks/T/details":
			body = `{"id":"T","description":"Draft"}`
		default:
			t.Fatal(r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	read := func(project string, page int, cursor string, fields ...string) error {
		_, err := fetchRepositoryPage(context.Background(), "plannerapi", "https://graph.microsoft.com", project, "", page, "synthetic", cursor, fields...)
		return err
	}
	if read("P/B", 3, "skiptoken:a&b") != nil || read("P/B", 4, "T", "description") != nil || read("P/C", 4, "T", "description") == nil || read("P/B", 4, "T") == nil || read("P/B", 5, "") == nil || calls != 4 {
		t.Fatal("unexpected Planner scope")
	}
	const member = "T:11111111-2222-3333-4444-555555555555"
	data, err := fetchRepositoryPage(context.Background(), "plannerapi", "https://graph.microsoft.com", "P/B", "", 6, "synthetic", member, "plannerPeople")
	if err != nil || !strings.Contains(string(data), "member@example.org") || strings.Contains(string(data), "private") || read("P/B", 6, member) == nil || read("P/C", 6, member, "plannerPeople") == nil || read("P/B", 6, member[:len(member)-1]+"6", "plannerPeople") == nil || calls != 8 {
		t.Fatal("unexpected Planner member lookup")
	}
}

func TestRepositoryGoogleKeep(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	calls := 0
	http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://keep.googleapis.com/v1/notes?pageSize=100&pageToken=a%26b%3D2" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Fatal(r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"notes":[]}`))}, nil
	})
	read := func(project string, page int) error {
		_, err := fetchRepositoryPage(context.Background(), "googlekeep", "https://keep.googleapis.com", project, "", page, "synthetic", "a&b=2")
		return err
	}
	if read("all", 1) != nil || read("other", 1) == nil || read("all", 2) == nil || calls != 1 {
		t.Fatal("unexpected Keep scope")
	}
}

func TestRepositoryAsana(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	calls := 0
	http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if strings.Contains(r.URL.Query().Get("opt_fields"), "assignee.email") != (calls == 2) {
			t.Fatal("unexpected Asana people selection")
		}
		if r.URL.Host != "app.asana.com" || r.URL.Scheme != "https" || r.URL.Path != "/api/1.0/projects/123/tasks" || r.URL.Query().Get("offset") != "a&limit=1" || r.URL.Query().Get("limit") != "100" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Fatal("unexpected Asana request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[],"next_page":null}`))}, nil
	})
	read := func(project string, page int) error {
		_, err := fetchRepositoryPage(context.Background(), "asana", "https://app.asana.com", project, "", page, "synthetic", "a&limit=1", "asanaPeople")
		return err
	}
	if _, err := fetchRepositoryPage(context.Background(), "asana", "https://app.asana.com", "123/456", "", 3, "synthetic", "a&limit=1"); err != nil {
		t.Fatal(err)
	}
	if read("123/456", 3) != nil || read("123/..", 3) == nil || read("123", 1) == nil || read("123", 2) == nil || read("123", 4) == nil || calls != 2 {
		t.Fatal("unexpected Asana scope")
	}
}

func TestRepositoryAsanaSubtasks(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	calls := 0
	http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/api/1.0/tasks/123/subtasks" || r.URL.Query().Get("offset") != "a&limit=1" || !strings.Contains(r.URL.Query().Get("opt_fields"), "parent.gid,num_subtasks") {
			t.Fatal("unexpected subtask request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[],"next_page":null}`))}, nil
	})
	read := func(parent string, fields ...string) error {
		_, err := fetchRepositoryPage(context.Background(), "asana", "https://app.asana.com", "123/456", "", 4, "synthetic", parent+":a&limit=1", fields...)
		return err
	}
	if read("123") == nil || read("../123", "subtasks") == nil || read("123", "subtasks") != nil || calls != 1 {
		t.Fatal("invalid subtask scope")
	}
}

func TestRepositoryTodoist(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	calls := 0
	http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "api.todoist.com" || r.URL.Path != "/api/v1/tasks" || r.URL.Query().Get("cursor") != "a&section_id=X" || r.URL.Query().Get("section_id") != "B2" || r.URL.Query().Get("project_id") != "A1" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Fatal("unexpected Todoist request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"results":[],"next_cursor":null}`))}, nil
	})
	read := func(project string, page int) error {
		_, err := fetchRepositoryPage(context.Background(), "todoistapi", "https://api.todoist.com", project, "", page, "synthetic", "a&section_id=X")
		return err
	}
	if read("A1/B2", 3) != nil || read("A1/..", 3) == nil || read("A1", 1) == nil || read("A1", 4) == nil || calls != 1 {
		t.Fatal("unexpected Todoist scope")
	}
}

func TestRepositoryTodoistComments(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	calls := 0
	http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		body := `{"results":[],"next_cursor":null}`
		switch r.URL.Path {
		case "/api/v1/tasks/T1":
			body = `{"id":"T1","project_id":"P1","section_id":"S1"}`
		case "/api/v1/comments":
			if r.URL.Query().Get("task_id") != "T1" || r.URL.Query().Get("cursor") != "a&b" {
				t.Fatal("unexpected comment request")
			}
		default:
			t.Fatal("unexpected endpoint")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	read := func(project string, page int, fields ...string) error {
		_, err := fetchRepositoryPage(context.Background(), "todoistapi", "https://api.todoist.com", project, "", page, "synthetic", "T1:a&b", fields...)
		return err
	}
	if read("P1/S1", 6) == nil || read("P1/S1", 5, "comments") == nil || read("P1/S2", 6, "comments") == nil || read("P1/S1", 6, "comments") != nil || calls != 3 {
		t.Fatal("unexpected comment scope")
	}
}

func TestMicrosoftToDoDiscovery(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	calls := 0
	http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		target := "https://graph.microsoft.com/v1.0/me/todo/lists"
		data := `{"value":[{"id":"work=","displayName":"Work","private":true}],"@odata.nextLink":"` + target + `?$skip=1"}`
		if calls == 2 {
			target += "?$skip=1"
			data = `{"value":[{"id":"other"}]}`
		}
		if calls == 3 {
			data = `{"value":[],"@odata.nextLink":"https://other.invalid/lists"}`
		}
		if r.URL.String() != target || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Fatal("unexpected Graph target")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	req, _ := http.NewRequest("POST", "/", nil)
	lookup := func(cfg string) (any, error) {
		return (&Server{}).methodImportTaskLists(req, &User{}, []json.RawMessage{json.RawMessage(`"mstodo"`), json.RawMessage(cfg)})
	}
	if _, err := lookup(`{"token":"synthetic","url":"https://other.invalid"}`); err == nil {
		t.Fatal("accepted custom origin")
	}
	rows, err := lookup(`{"token":"synthetic"}`)
	raw, _ := json.Marshal(rows)
	if err != nil || string(raw) != `[{"id":"work=","name":"Work"},{"id":"other","name":"other"}]` {
		t.Fatal(string(raw), err)
	}
	if _, err := lookup(`{"token":"synthetic"}`); err == nil || calls != 3 {
		t.Fatal("foreign continuation")
	}
}

func TestGoogleTaskListDiscovery(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	req, _ := http.NewRequest("POST", "/", nil)
	for _, tc := range []struct {
		second string
		ok     bool
	}{
		{`{"items":[{"id":"other"}]}`, true},
		{`{"items":[{"id":"work"}]}`, false},
		{`{"items":[],"nextPageToken":"a&b"}`, false},
		{`{"kind":"tasks#tasks","items":[]}`, false},
	} {
		calls := 0
		http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			target := "https://tasks.googleapis.com/tasks/v1/users/@me/lists?maxResults=100"
			data := `{"items":[{"id":"work","title":" Work ","private":true}],"nextPageToken":"a&b"}`
			if calls == 2 {
				target += "&pageToken=a%26b"
				data = tc.second
			}
			if calls > 2 || r.URL.String() != target || r.Header.Get("Authorization") != "Bearer synthetic" {
				t.Fatal("unexpected Google Tasks request")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
		})
		rows, err := (&Server{}).methodImportTaskLists(req, &User{}, []json.RawMessage{json.RawMessage(`"googletasks"`), json.RawMessage(`{"token":"synthetic"}`)})
		raw, _ := json.Marshal(rows)
		if calls != 2 || (err == nil) != tc.ok || (tc.ok && string(raw) != `[{"id":"work","name":"Work"},{"id":"other","name":"other"}]`) {
			t.Fatal(string(raw), err)
		}
	}
}

func TestTaskProjectDiscovery(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	req, _ := http.NewRequest("POST", "/", nil)
	for _, tc := range []struct {
		provider       string
		paths, answers []string
		id             string
	}{
		{"plannerapi", []string{"/v1.0/me/planner/plans", "/v1.0/me/planner/plans?$skip=1"}, []string{`{"value":[],"@odata.nextLink":"https://graph.microsoft.com/v1.0/me/planner/plans?$skip=1"}`, `{"value":[{"id":"P_X","title":"Work"}]}`}, "P_X"},
		{"ticktickapi", []string{"/open/v1/project"}, []string{`[{"id":"P_X","name":"Work"},{"id":"old","name":"Old","closed":true}]`}, "P_X"},
		{"todoistapi", []string{"/api/v1/projects?limit=200", "/api/v1/projects?limit=200&cursor=a%26b"}, []string{`{"results":[{"id":"old","is_archived":true}],"next_cursor":"a&b"}`, `{"results":[{"id":"P1","name":"Work"}],"next_cursor":null}`}, "P1"},
		{"asana", []string{"/api/1.0/workspaces?limit=100", "/api/1.0/projects?workspace=12&archived=false&limit=100", "/api/1.0/projects?workspace=12&archived=false&limit=100&offset=a%26b"}, []string{`{"data":[{"gid":"12"}],"next_page":null}`, `{"data":[],"next_page":{"offset":"a&b","uri":"https://other.invalid"}}`, `{"data":[{"gid":"12","name":"Work"}],"next_page":null}`}, "12"},
		{"asana", []string{"/api/1.0/workspaces?limit=100"}, []string{`{"data":[{"gid":"../x"}],"next_page":null}`}, ""},
		{"ticktickapi", []string{"/open/v1/project"}, []string{`[{"id":"x","name":"Work"},{"id":"x","name":"Other"}]`}, ""},
		{"todoistapi", []string{"/api/v1/projects?limit=200"}, []string{`{"results":[]}`}, ""},
		{"plannerapi", []string{"/v1.0/me/planner/plans"}, []string{`{"value":[],"@odata.nextLink":"https://graph.microsoft.com/v1.0/me/todo/lists?$skip=1"}`}, ""},
	} {
		calls := 0
		_, origin := publicProvider(tc.provider)
		http.DefaultTransport = repositoryTransport(func(r *http.Request) (*http.Response, error) {
			if calls >= len(tc.paths) || r.URL.String() != origin+tc.paths[calls] || r.Header.Get("Authorization") != "Bearer synthetic" {
				t.Fatal(tc.provider, r.URL)
			}
			calls++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.answers[calls-1]))}, nil
		})
		provider, _ := json.Marshal(tc.provider)
		rows, err := (&Server{}).methodImportTaskLists(req, &User{}, []json.RawMessage{provider, json.RawMessage(`{"token":"synthetic"}`)})
		raw, _ := json.Marshal(rows)
		if calls != len(tc.paths) || (err == nil) != (tc.id != "") || (tc.id != "" && string(raw) != `[{"id":"`+tc.id+`","name":"Work"}]`) {
			t.Fatal(tc.provider, string(raw), err)
		}
	}
}
