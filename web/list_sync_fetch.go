package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The browser supplies a revision and a page number, never a URL or headers.
func (s *Server) methodRepositoryIssuePage(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	denied := &methodError{"not-authorized", "Repository preview unavailable"}
	id, err := stringArg(args, 0)
	rev, e := stringArg(args, 1)
	var page int
	if err != nil || e != nil || id == "" || rev == "" || len(args) != 3 || json.Unmarshal(args[2], &page) != nil || page < 1 || page > 10 {
		return nil, denied
	}
	ctx := r.Context()
	var list struct {
		Board    string `bson:"boardId"`
		Lifetime string `bson:"syncCredentialIncarnation"`
		Source   struct {
			Type    string `bson:"type"`
			Origin  string `bson:"url"`
			Project string `bson:"projectKey"`
			Filter  string `bson:"filterId"`
			Private bool   `bson:"credentialedRepository"`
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
	var credential struct {
		Token string `bson:"token"`
	}
	selector := bson.M{"_id": eq(rev), "configurationId": eq(rev), "incarnation": eq(list.Lifetime), "listId": eq(id), "runAsUserId": eq(u.ID), "sourceKey": eq(repositoryKey(src.Type, src.Origin, src.Project))}
	if s.db.Collection("listSyncCredentials").FindOne(ctx, selector).Decode(&credential) != nil {
		return nil, denied
	}
	data, err := fetchRepositoryPage(ctx, src.Type, src.Origin, src.Project, src.Filter, page, credential.Token)
	if err != nil {
		return nil, &methodError{"sync-fetch-failed", "Repository request failed"}
	}
	scope["boardId"] = eq(list.Board)
	scope["syncCredentialIncarnation"] = eq(list.Lifetime)
	if n, err := s.db.Collection("lists").CountDocuments(ctx, scope); err != nil || n != 1 || !allowed() {
		return nil, denied
	}
	return data, nil
}

func fetchRepositoryPage(ctx context.Context, kind, origin, project, filter string, page int, token string) (json.RawMessage, error) {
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
	req, err := http.NewRequestWithContext(ctx, "GET", origin+path+"&page="+strconv.Itoa(page), nil)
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
	var rows []json.RawMessage
	if err != nil || len(body) > 4<<20 || json.Unmarshal(body, &rows) != nil || rows == nil || len(rows) > 100 {
		return nil, invalid
	}
	return body, nil
}
