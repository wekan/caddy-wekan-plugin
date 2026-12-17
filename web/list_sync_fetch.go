package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The browser supplies a revision, page and optional issue number, never a URL or headers.
func (s *Server) methodRepositoryIssuePage(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	denied := &methodError{"not-authorized", "Repository preview unavailable"}
	id, err := stringArg(args, 0)
	rev, e := stringArg(args, 1)
	var page int
	if err != nil || e != nil || id == "" || rev == "" || (len(args) != 3 && len(args) != 4) || json.Unmarshal(args[2], &page) != nil || page < 1 || page > 10 {
		return nil, denied
	}
	ctx := r.Context()
	var list struct {
		Board    string `bson:"boardId"`
		Lifetime string `bson:"syncCredentialIncarnation"`
		Source   struct {
			Type     string   `bson:"type"`
			Origin   string   `bson:"url"`
			Project  string   `bson:"projectKey"`
			Filter   string   `bson:"filterId"`
			Fields   []string `bson:"fields"`
			Comments bool     `bson:"syncComments"`
			Private  bool     `bson:"credentialedRepository"`
		} `bson:"syncSource"`
	}
	scope := bson.M{"_id": eq(id), "syncRevision": eq(rev), "archived": bson.M{"$ne": true}, "deletedAt": nil}
	if s.db.Collection("lists").FindOne(ctx, scope).Decode(&list) != nil || !list.Source.Private || list.Lifetime == "" {
		return nil, denied
	}
	allowed := func() bool {
		b, err := s.boardFor(ctx, list.Board, u)
		return err == nil && !b.Archived && b.AdminOf(u.ID) && !assignedOnlyOn(b, u) && s.canAddCardIn(ctx, b, id, u)
	}
	if !allowed() {
		return nil, denied
	}
	src := list.Source
	var issue string
	if len(args) == 4 {
		if json.Unmarshal(args[3], &issue) != nil || issue == "" || (src.Type != "plannerapi" && src.Type != "googlekeep" && src.Type != "mstodo" && !taskHierarchy(src.Type) && (!src.Comments || !githubIssueNumber.MatchString(issue))) {
			return nil, denied
		}
	}
	var credential struct {
		Token string `bson:"token"`
	}
	selector := bson.M{"_id": eq(rev), "configurationId": eq(rev), "incarnation": eq(list.Lifetime), "listId": eq(id), "runAsUserId": eq(u.ID), "sourceKey": eq(repositoryKey(src.Type, src.Origin, src.Project))}
	if s.db.Collection("listSyncCredentials").FindOne(ctx, selector).Decode(&credential) != nil {
		return nil, denied
	}
	data, err := fetchRepositoryPage(ctx, src.Type, src.Origin, src.Project, src.Filter, page, credential.Token, issue, src.Fields...)
	if err != nil {
		return nil, &methodError{"sync-fetch-failed", "Repository request failed"}
	}
	if issue == "" && slices.Contains(src.Fields, "repositoryPeople") {
		data, err = repositoryProfiles(ctx, data, src.Type, src.Origin, credential.Token)
		if err != nil {
			return nil, denied
		}
	}
	selector["token"] = eq(credential.Token)
	if n, err := s.db.Collection("listSyncCredentials").CountDocuments(ctx, selector); err != nil || n != 1 {
		return nil, denied
	}
	scope["boardId"] = eq(list.Board)
	scope["syncCredentialIncarnation"] = eq(list.Lifetime)
	if n, err := s.db.Collection("lists").CountDocuments(ctx, scope); err != nil || n != 1 || !allowed() {
		return nil, denied
	}
	return data, nil
}

var plannerMemberID = regexp.MustCompile(`(?i)^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

func fetchRepositoryPage(ctx context.Context, kind, origin, project, filter string, page int, token, issue string, fields ...string) (json.RawMessage, error) {
	invalid := &methodError{"sync-fetch-failed", "Invalid repository response"}
	_, expected := publicProvider(kind)
	if origin != expected || token == "" || strings.ContainsAny(token, "\x00\r\n") || (filter != "" && !githubMilestone.MatchString(filter)) {
		return nil, invalid
	}
	for _, part := range strings.Split(project, "/") {
		if part == "." || part == ".." {
			return nil, invalid
		}
	}
	var path string
	header, auth := "Authorization", "token "+token
	switch kind {
	case "plannerapi":
		if !tickTickTarget.MatchString(project) || filter != "" || len(issue) > 4096 {
			return nil, invalid
		}
		plan, bucket, _ := strings.Cut(project, "/")
		path = "/v1.0/planner/plans/" + plan
		read := func(path string) (json.RawMessage, map[string]any, error) {
			body, err := repositoryGet(ctx, origin+path, "Authorization", "Bearer "+token)
			var row map[string]any
			if err != nil || len(body) > 4<<20 || json.Unmarshal(body, &row) != nil || row == nil {
				return nil, nil, invalid
			}
			return body, row, nil
		}
		expectedID := plan
		switch page {
		case 1, 5:
			if issue != "" {
				return nil, invalid
			}
			if page == 5 {
				if !slices.Contains(fields, "labels") {
					return nil, invalid
				}
				path += "/details"
			}
		case 2, 3:
			expectedID = ""
			if page == 2 {
				path += "/buckets"
			} else {
				path += "/tasks"
			}
			if issue != "" {
				key, value, ok := strings.Cut(issue, ":")
				if !ok || value == "" || (key != "skiptoken" && key != "skip") {
					return nil, invalid
				}
				path += "?$" + key + "=" + url.QueryEscape(value)
			}
		case 4, 6:
			member := ""
			if page == 6 {
				issue, member, _ = strings.Cut(issue, ":")
				if !plannerMemberID.MatchString(member) || !slices.Contains(fields, "plannerPeople") {
					return nil, invalid
				}
			}
			if !tickTickID.MatchString(issue) || (page == 4 && !slices.Contains(fields, "description")) {
				return nil, invalid
			}
			path = "/v1.0/planner/tasks/" + issue
			_, task, err := read(path)
			if err != nil || task["id"] != issue || task["planId"] != plan || (bucket != "" && task["bucketId"] != bucket) {
				return nil, invalid
			}
			if page == 6 {
				assignments, _ := task["assignments"].(map[string]any)
				if _, ok := assignments[member].(map[string]any); !ok {
					return nil, invalid
				}
				_, profile, err := read("/v1.0/users/" + member + "?$select=id,mail")
				id, _ := profile["id"].(string)
				mail, _ := profile["mail"].(string)
				if err != nil || !strings.EqualFold(id, member) {
					mail = ""
				}
				return json.Marshal(map[string]string{"id": member, "mail": mail})
			}
			expectedID = issue
			path += "/details"
		default:
			return nil, invalid
		}
		body, row, err := read(path)
		if err != nil || (expectedID != "" && row["id"] != expectedID) {
			return nil, invalid
		}
		return body, nil
	case "googlekeep":
		if project != "all" || filter != "" || page != 1 || len(issue) > 4096 {
			return nil, invalid
		}
		path = "/v1/notes?pageSize=100"
		if issue != "" {
			path += "&pageToken=" + url.QueryEscape(issue)
		}
		body, err := repositoryGet(ctx, origin+path, "Authorization", "Bearer "+token)
		var response map[string]any
		if err != nil || len(body) > 4<<20 || json.Unmarshal(body, &response) != nil || response == nil {
			return nil, invalid
		}
		return body, nil
	case "mstodo":
		if !msTaskID.MatchString(project) || project == "all" || filter != "" || len(issue) > 4096 {
			return nil, invalid
		}
		path = "/v1.0/me/todo/lists/" + strings.ReplaceAll(project, "=", "%3D")
		switch page {
		case 1:
			if issue != "" {
				return nil, invalid
			}
		case 2:
			path += "/tasks"
			if issue != "" {
				key, value, ok := strings.Cut(issue, ":")
				if !ok || value == "" || (key != "skiptoken" && key != "skip") {
					return nil, invalid
				}
				path += "?$" + key + "=" + url.QueryEscape(value)
			}
		default:
			return nil, invalid
		}
		body, err := repositoryGet(ctx, origin+path, "Authorization", "Bearer "+token)
		var response map[string]any
		if err != nil || len(body) > 4<<20 || json.Unmarshal(body, &response) != nil || response == nil || (page == 1 && response["id"] != project) {
			return nil, invalid
		}
		return body, nil
	case "googletasks":
		if !googleTaskID.MatchString(project) || project == "all" || filter != "" || len(issue) > 4096 {
			return nil, invalid
		}
		switch page {
		case 1:
			if issue != "" {
				return nil, invalid
			}
			path = "/tasks/v1/users/@me/lists/" + project
		case 2:
			path = "/tasks/v1/lists/" + project + "/tasks?maxResults=100&showCompleted=true&showHidden=true"
			if issue != "" {
				path += "&pageToken=" + url.QueryEscape(issue)
			}
		default:
			return nil, invalid
		}
		body, err := repositoryGet(ctx, origin+path, "Authorization", "Bearer "+token)
		var response map[string]any
		if err != nil || len(body) > 4<<20 || json.Unmarshal(body, &response) != nil || response == nil || (page == 1 && response["id"] != project) {
			return nil, invalid
		}
		return body, nil
	case "todoistapi":
		if !todoistTarget.MatchString(project) || filter != "" || len(issue) > 4225 {
			return nil, invalid
		}
		id, section, _ := strings.Cut(project, "/")
		path = "/api/v1/"
		switch page {
		case 1:
			if issue != "" {
				return nil, invalid
			}
			path += "projects/" + id
		case 2:
			path += "sections?limit=200&project_id=" + id
		case 3:
			path += "tasks?limit=200&project_id=" + id
			if section != "" {
				path += "&section_id=" + section
			}
		case 4:
			if !slices.Contains(fields, "todoistPeople") {
				return nil, invalid
			}
			path += "projects/" + id + "/collaborators?limit=200"
		case 5:
			if section != "" || !slices.Contains(fields, "comments") {
				return nil, invalid
			}
			path += "comments?limit=200&project_id=" + id
		case 6:
			task, cursor, ok := strings.Cut(issue, ":")
			if !ok || !todoistID.MatchString(task) || !slices.Contains(fields, "comments") {
				return nil, invalid
			}
			data, err := repositoryGet(ctx, origin+path+"tasks/"+task, "Authorization", "Bearer "+token)
			var scope struct {
				ID      string `json:"id"`
				Project string `json:"project_id"`
				Section string `json:"section_id"`
				Deleted bool   `json:"is_deleted"`
			}
			if err != nil || json.Unmarshal(data, &scope) != nil || scope.ID != task || scope.Project != id || scope.Deleted || (section != "" && scope.Section != section) {
				return nil, invalid
			}
			path += "comments?limit=200&task_id=" + task
			issue = cursor
		default:
			return nil, invalid
		}
		if len(issue) > 4096 {
			return nil, invalid
		}
		if issue != "" {
			path += "&cursor=" + url.QueryEscape(issue)
		}
		body, err := repositoryGet(ctx, origin+path, "Authorization", "Bearer "+token)
		if err != nil || !json.Valid(body) {
			return nil, invalid
		}
		return body, nil
	case "asana":
		// Select a fixed collection. A cursor is opaque data, never a URL.
		if !asanaTarget.MatchString(project) || filter != "" || len(issue) > 4129 {
			return nil, invalid
		}
		id, section, _ := strings.Cut(project, "/")
		path = "/api/1.0/projects/" + id
		switch page {
		case 1:
			if issue != "" {
				return nil, invalid
			}
			path += "?opt_fields=name"
		case 2:
			if section == "" {
				return nil, invalid
			}
			path += "/sections?limit=100&opt_fields=name"
		case 3, 4:
			if page == 4 {
				parent, offset, ok := strings.Cut(issue, ":")
				if !ok || !asanaID.MatchString(parent) || !slices.Contains(fields, "subtasks") {
					return nil, invalid
				}
				path = "/api/1.0/tasks/" + parent + "/subtasks"
				issue = offset
			} else {
				path += "/tasks"
			}
			if len(issue) > 4096 {
				return nil, invalid
			}
			path += "?limit=100&opt_fields=name,completed,notes,memberships.project.gid,memberships.section.gid,start_on,start_at,due_on,due_at"
			if slices.Contains(fields, "subtasks") {
				path += ",parent.gid,num_subtasks"
			}
			if slices.Contains(fields, "asanaPeople") {
				path += ",assignee.email"
			}
		default:
			return nil, invalid
		}
		if issue != "" {
			path += "&offset=" + url.QueryEscape(issue)
		}
		body, err := repositoryGet(ctx, origin+path, "Authorization", "Bearer "+token)
		var envelope struct{ Data json.RawMessage }
		if err != nil || json.Unmarshal(body, &envelope) != nil || len(envelope.Data) == 0 {
			return nil, invalid
		}
		return body, nil
	case "ticktickapi":
		if !tickTickTarget.MatchString(project) || filter != "" || issue != "" || page != 1 {
			return nil, invalid
		}
		id, _, _ := strings.Cut(project, "/")
		body, err := repositoryGet(ctx, origin+"/open/v1/project/"+id+"/data", "Authorization", "Bearer "+token)
		var snapshot struct {
			Project struct{ ID, Name string }
			Tasks   []json.RawMessage
		}
		if err != nil || len(body) > 4<<20 || json.Unmarshal(body, &snapshot) != nil || snapshot.Project.ID != id || strings.TrimSpace(snapshot.Project.Name) == "" || snapshot.Tasks == nil || len(snapshot.Tasks) > 20000 {
			return nil, invalid
		}
		return body, nil
	case "github":
		if !githubSyncTarget.MatchString(project) || strings.Count(project, "/") != 1 {
			return nil, invalid
		}
		path = "/repos/" + project + "/issues?state=all&per_page=100"
		if filter != "" {
			path += "&milestone=" + filter
		}
	case "gitlab":
		if !gitlabSyncTarget.MatchString(project) || strings.Contains(project, "@") {
			return nil, invalid
		}
		path = "/api/v4/projects/" + url.PathEscape(project)
		if filter != "" {
			path += "/milestones/" + filter
		}
		path += "/issues?per_page=100"
		header, auth = "PRIVATE-TOKEN", token
	case "forgejo", "gitea":
		if !forgeSyncTarget.MatchString(project) || strings.Contains(project, "@") || strings.Count(project, "/") != 1 {
			return nil, invalid
		}
		path = "/api/v1/repos/" + project + "/issues?state=all&type=issues&limit=100"
	default:
		return nil, invalid
	}
	if issue != "" {
		if !githubIssueNumber.MatchString(issue) {
			return nil, invalid
		}
		switch kind {
		case "github":
			path = "/repos/" + project + "/issues/" + issue + "/comments?per_page=100"
		case "gitlab":
			path = "/api/v4/projects/" + url.PathEscape(project) + "/issues/" + issue + "/notes?sort=asc&per_page=100"
		default:
			path = "/api/v1/repos/" + project + "/issues/" + issue + "/comments?limit=100"
		}
	}
	body, err := repositoryGet(ctx, origin+path+"&page="+strconv.Itoa(page), header, auth)
	var rows []json.RawMessage
	if err != nil || len(body) > 4<<20 || json.Unmarshal(body, &rows) != nil || rows == nil || len(rows) > 100 {
		return nil, invalid
	}
	if issue != "" && kind == "gitlab" {
		// Preserve page length while withholding restricted and system notes.
		for i, row := range rows {
			var note struct{ Internal, Confidential, System bool }
			if json.Unmarshal(row, &note) != nil {
				return nil, invalid
			}
			if note.Internal || note.Confidential || note.System {
				rows[i] = json.RawMessage(`{"internal":true}`)
			}
		}
		return json.Marshal(rows)
	}
	return body, nil
}

func repositoryGet(ctx context.Context, target, header, auth string) ([]byte, error) {
	invalid := &methodError{"sync-fetch-failed", "Invalid repository response"}
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return nil, invalid
	}
	req.Header.Set(header, auth)
	req.Header.Set("User-Agent", "WeKan")
	client := http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, invalid
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, invalid
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20+1))
	if err != nil || len(body) > 4<<20 {
		return nil, invalid
	}
	return body, nil
}

var repositoryLogin = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,99}$`)

// Replace inline profile data with verified addresses only. An unresolved
// assignment stays in the array so it cannot be mistaken for an unassignment.
func repositoryProfiles(ctx context.Context, data json.RawMessage, kind, origin, token string) (json.RawMessage, error) {
	var issues []map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	if err := decoder.Decode(&issues); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cache := map[string]string{}
	for _, issue := range issues {
		delete(issue, "syncAssigneeEmails")
		people, ok := issue["assignees"].([]any)
		if !ok || len(people) > 100 || issue["pull_request"] != nil || issue["state"] == "closed" || (kind == "gitlab" && issue["confidential"] != false) {
			continue
		}
		emails := make([]string, len(people))
		for i, value := range people {
			person, _ := value.(map[string]any)
			id, _ := person["id"].(json.Number)
			if !githubIssueNumber.MatchString(id.String()) {
				continue
			}
			path, header, auth := "/user/"+id.String(), "Authorization", "token "+token
			if kind == "gitlab" {
				path, header, auth = "/api/v4/users/"+id.String(), "PRIVATE-TOKEN", token
			}
			if kind == "forgejo" || kind == "gitea" {
				login, _ := person["login"].(string)
				if !repositoryLogin.MatchString(login) {
					continue
				}
				path = "/api/v1/users/" + login
			}
			key := path + "#" + id.String()
			if email, found := cache[key]; found {
				emails[i] = email
				continue
			}
			if len(cache) >= 100 || ctx.Err() != nil {
				continue
			}
			cache[key] = ""
			body, err := repositoryGet(ctx, origin+path, header, auth)
			var profile struct {
				ID      int64  `json:"id"`
				Email   string `json:"email"`
				Public  string `json:"public_email"`
				Type    string `json:"type"`
				Bot     bool   `json:"bot"`
				Active  *bool  `json:"active"`
				Blocked bool   `json:"prohibit_login"`
			}
			if err != nil || json.Unmarshal(body, &profile) != nil || strconv.FormatInt(profile.ID, 10) != id.String() || profile.Bot || profile.Type == "Bot" || profile.Blocked || (profile.Active != nil && !*profile.Active) {
				continue
			}
			email := profile.Email
			if kind == "gitlab" {
				email = profile.Public
			}
			if len(email) <= 320 {
				cache[key] = email
				emails[i] = email
			}
		}
		issue["syncAssigneeEmails"] = emails
	}
	return json.Marshal(issues)
}

// Only the signed-in user's supplied token is used for discovery.
// Never accept a caller's origin or follow an arbitrary continuation URL.
func (s *Server) methodImportTaskLists(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	invalid := &methodError{"invalid-sync-source", "Invalid task list request"}
	var provider string
	var cfg map[string]string
	if len(args) != 2 || json.Unmarshal(args[0], &provider) != nil || (!taskProvider(provider) || provider == "googlekeep") || json.Unmarshal(args[1], &cfg) != nil || len(cfg) != 1 {
		return nil, invalid
	}
	token := cfg["token"]
	if strings.TrimSpace(token) == "" || len(token) > 16384 || strings.ContainsAny(token, "\x00\r\n") {
		return nil, invalid
	}
	if provider == "asana" || provider == "ticktickapi" || provider == "todoistapi" {
		return discoverProjects(r.Context(), provider, token)
	}
	endpoint := "https://graph.microsoft.com/v1.0/me/todo/lists"
	if provider == "plannerapi" {
		endpoint = "https://graph.microsoft.com/v1.0/me/planner/plans"
	}
	target := endpoint
	const googleEndpoint = "https://tasks.googleapis.com/tasks/v1/users/@me/lists?maxResults=100"
	if provider == "googletasks" {
		target = googleEndpoint
	}
	seen := map[string]bool{}
	ids := map[string]bool{}
	result := []map[string]string{}
	failed := &methodError{"sync-fetch-failed", "Task list lookup failed"}
	for page := 0; page < 10; page++ {
		if seen[target] {
			return nil, failed
		}
		seen[target] = true
		body, err := repositoryGet(r.Context(), target, "Authorization", "Bearer "+token)
		if provider == "googletasks" {
			var data struct {
				Kind  string `json:"kind"`
				Items []struct {
					ID    string `json:"id"`
					Title string `json:"title"`
				} `json:"items"`
				Next string `json:"nextPageToken"`
			}
			if err != nil || json.Unmarshal(body, &data) != nil || (data.Kind != "" && data.Kind != "tasks#taskLists") || (data.Items == nil && data.Kind == "") || len(data.Items)+len(result) > 2000 || len(data.Next) > 4096 {
				return nil, failed
			}
			for _, item := range data.Items {
				if !googleTaskID.MatchString(item.ID) || item.ID == "all" || ids[item.ID] {
					return nil, failed
				}
				ids[item.ID] = true
				result = append(result, map[string]string{"id": item.ID, "name": orDefault(strings.TrimSpace(item.Title), item.ID)})
			}
			if data.Next == "" {
				return result, nil
			}
			target = googleEndpoint + "&pageToken=" + url.QueryEscape(data.Next)
			continue
		}
		var data struct {
			Lists []struct {
				ID    string `json:"id"`
				Name  string `json:"displayName"`
				Title string `json:"title"`
			} `json:"value"`
			Next string `json:"@odata.nextLink"`
		}
		if err != nil || json.Unmarshal(body, &data) != nil || data.Lists == nil || len(data.Lists)+len(result) > 2000 {
			return nil, failed
		}
		for _, list := range data.Lists {
			if provider == "plannerapi" {
				list.Name = strings.TrimSpace(list.Title)
				if !tickTickID.MatchString(list.ID) || list.Name == "" {
					return nil, failed
				}
			} else if !msTaskID.MatchString(list.ID) || list.ID == "all" {
				return nil, failed
			}
			if ids[list.ID] {
				return nil, failed
			}
			ids[list.ID] = true
			result = append(result, map[string]string{"id": list.ID, "name": orDefault(list.Name, list.ID)})
		}
		if data.Next == "" {
			return result, nil
		}
		if !strings.HasPrefix(data.Next, endpoint+"?") || len(data.Next) > 4096 || strings.ContainsAny(data.Next, "#\r\n") {
			return nil, failed
		}
		target = data.Next
	}
	return nil, failed
}

// Asana enumerates workspaces before projects. Queue only validated workspace
// IDs and rebuild each page URL from its cursor, ignoring supplied links.
func discoverProjects(ctx context.Context, provider, token string) (any, error) {
	failed := &methodError{"sync-fetch-failed", "Project lookup failed"}
	_, origin := publicProvider(provider)
	const workspaces = "/api/1.0/workspaces?limit=100"
	var paths []string
	switch provider {
	case "asana":
		paths = []string{workspaces}
	case "ticktickapi":
		paths = []string{"/open/v1/project"}
	case "todoistapi":
		paths = []string{"/api/v1/projects?limit=200"}
	default:
		return nil, failed
	}
	type project struct {
		ID       string `json:"id"`
		GID      string `json:"gid"`
		Name     string `json:"name"`
		Closed   bool   `json:"closed"`
		Archived bool   `json:"is_archived"`
		Deleted  bool   `json:"is_deleted"`
	}
	result := []map[string]string{}
	ids := map[string]bool{}
	seen := map[string]bool{}
	pages := 0
	for len(paths) > 0 {
		path := paths[0]
		paths = paths[1:]
		target := path
		for {
			pages++
			if pages > 32 || seen[target] {
				return nil, failed
			}
			seen[target] = true
			body, err := repositoryGet(ctx, origin+target, "Authorization", "Bearer "+token)
			if err != nil {
				return nil, failed
			}
			var items []project
			var next string
			switch provider {
			case "ticktickapi":
				if json.Unmarshal(body, &items) != nil {
					return nil, failed
				}
			case "todoistapi":
				var page struct {
					Results []project       `json:"results"`
					Next    json.RawMessage `json:"next_cursor"`
				}
				if json.Unmarshal(body, &page) != nil {
					return nil, failed
				}
				items = page.Results
				if string(page.Next) != "null" {
					var cursor string
					if json.Unmarshal(page.Next, &cursor) != nil || cursor == "" || len(cursor) > 4096 {
						return nil, failed
					}
					next = path + "&cursor=" + url.QueryEscape(cursor)
				}
			case "asana":
				var page struct {
					Data []project       `json:"data"`
					Next json.RawMessage `json:"next_page"`
				}
				if json.Unmarshal(body, &page) != nil {
					return nil, failed
				}
				items = page.Data
				if string(page.Next) != "null" {
					var cursor struct {
						Offset string `json:"offset"`
					}
					if json.Unmarshal(page.Next, &cursor) != nil || cursor.Offset == "" || len(cursor.Offset) > 4096 {
						return nil, failed
					}
					next = path + "&offset=" + url.QueryEscape(cursor.Offset)
				}
			}
			if items == nil || len(items)+len(ids) > 2000 {
				return nil, failed
			}
			for _, item := range items {
				id := item.ID
				if provider == "asana" {
					id = item.GID
				}
				if (provider == "ticktickapi" && !tickTickID.MatchString(id)) || (provider != "ticktickapi" && !taskID(provider, id)) {
					return nil, failed
				}
				key := id
				if path == workspaces {
					key = "workspace:" + id
				}
				if ids[key] {
					return nil, failed
				}
				ids[key] = true
				if path == workspaces {
					paths = append(paths, "/api/1.0/projects?workspace="+id+"&archived=false&limit=100")
					continue
				}
				name := strings.TrimSpace(item.Name)
				if provider == "ticktickapi" && name == "" {
					return nil, failed
				}
				if (provider == "ticktickapi" && item.Closed) || (provider == "todoistapi" && (item.Archived || item.Deleted)) {
					continue
				}
				result = append(result, map[string]string{"id": id, "name": orDefault(name, id)})
			}
			if next == "" {
				break
			}
			target = next
		}
	}
	return result, nil
}
