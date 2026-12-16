package web

import (
	"net/http"
	"regexp"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Invalidate the credential pointer in the same write that removes the source.
// The credential sweeper can reclaim the detached version independently.
func (s *Server) stopListSync(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil || b.Archived || !b.AdminOf(u.ID) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	id, revision := r.PostFormValue("list"), r.PostFormValue("revision")
	if id == "" || revision == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.githubImportMu.Lock()
	defer s.githubImportMu.Unlock()
	filter := bson.M{"_id": eq(id), "boardId": eq(b.ID), "syncRevision": eq(revision),
		"archived": bson.M{"$ne": true}, "syncSource.type": bson.M{"$exists": true}}
	change := bson.M{"$unset": bson.M{"syncSource": ""}, "$set": bson.M{"syncRevision": randomID()}}
	result, err := s.db.Collection("lists").UpdateOne(r.Context(), filter, change)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if result.MatchedCount != 1 {
		w.WriteHeader(http.StatusConflict)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	w.WriteHeader(http.StatusNoContent)
}

var githubSyncTarget = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,38}/[a-z0-9_.-]{1,100})(?:/([1-9][0-9]{0,15}))?$`)
var githubMilestone = regexp.MustCompile(`^[1-9][0-9]{0,15}$`)

func (s *Server) saveGitHubSync(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	b, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil || b.Archived || !b.AdminOf(u.ID) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	id, previous := r.PostFormValue("list"), r.PostFormValue("revision")
	project := strings.ToLower(strings.TrimSpace(r.PostFormValue("project")))
	enabled := r.PostFormValue("enabled")
	target := githubSyncTarget.FindStringSubmatch(project)
	milestone := strings.TrimSpace(r.PostFormValue("filterId"))
	if target == nil || (milestone != "" && (!githubMilestone.MatchString(milestone) ||
		(target[2] != "" && target[2] != milestone))) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	project = target[1]
	if milestone == "" {
		milestone = target[2]
	}
	if id == "" || strings.HasSuffix(project, "/.") ||
		strings.HasSuffix(project, "/..") || (enabled != "true" && enabled != "false") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.githubImportMu.Lock()
	defer s.githubImportMu.Unlock()
	filter := bson.M{"_id": eq(id), "boardId": eq(b.ID), "archived": bson.M{"$ne": true}}
	if previous == "" {
		filter["syncRevision"] = bson.M{"$exists": false}
	} else {
		filter["syncRevision"] = eq(previous)
	}
	lists := s.db.Collection("lists")
	var list struct {
		Source     bson.M `bson:"syncSource"`
		Lifetime   string `bson:"syncCredentialIncarnation"`
		Generation *int64 `bson:"syncCredentialGeneration"`
	}
	if lists.FindOne(ctx, filter).Decode(&list) != nil {
		w.WriteHeader(http.StatusConflict)
		return
	}
	if list.Source != nil {
		if previous == "" || list.Source["type"] != "github" || list.Source["publicRepository"] != true {
			w.WriteHeader(http.StatusConflict)
			return
		}
		filter["syncSource.publicRepository"] = true
		filter["syncSource.type"] = "github"
	} else {
		filter["syncSource"] = bson.M{"$exists": false}
	}
	if list.Lifetime == "" {
		filter["syncCredentialIncarnation"] = bson.M{"$exists": false}
		list.Lifetime = randomID()
	} else {
		filter["syncCredentialIncarnation"] = eq(list.Lifetime)
	}
	var generation int64
	if list.Generation == nil {
		filter["syncCredentialGeneration"] = bson.M{"$exists": false}
	} else {
		generation = *list.Generation
		filter["syncCredentialGeneration"] = generation
	}
	revision := randomID()
	source := bson.M{"type": "github", "url": "https://api.github.com", "projectKey": project,
		"enabled": enabled == "true", "publicRepository": true, "createCards": true,
		"archiveCards": false, "fields": bson.A{"title", "description"}}
	if milestone != "" {
		source["filterId"] = milestone
	}
	credential := bson.M{"_id": revision, "configurationId": revision, "listId": id,
		"generation": generation, "incarnation": list.Lifetime, "runAsUserId": u.ID,
		"username": "", "sourceKey": `["github","https://api.github.com","` + project + `"]`}
	credentials := s.db.Collection("listSyncCredentials")
	if _, err := credentials.InsertOne(ctx, credential); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	result, err := lists.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"syncSource": source,
		"syncRevision": revision, "syncCredentialIncarnation": list.Lifetime}})
	if err != nil {
		// An ambiguous write may have activated this revision.
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if result.MatchedCount != 1 {
		_, _ = credentials.DeleteOne(ctx, bson.M{"_id": eq(revision)})
		w.WriteHeader(http.StatusConflict)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	w.WriteHeader(http.StatusNoContent)
}

var githubIssueNumber = regexp.MustCompile(`^[1-9][0-9]{0,15}$`)

// A board admin imports one reviewed issue from the browser preview. Only
// the saved configuration supplies the repository and the card identity.
func (s *Server) importGitHubIssue(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	b, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil || b.Archived || !b.AdminOf(u.ID) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	id, lane := r.PostFormValue("list"), r.PostFormValue("lane")
	revision, number := r.PostFormValue("revision"), r.PostFormValue("number")
	title, body := strings.TrimSpace(r.PostFormValue("title")), r.PostFormValue("body")
	if !validID(id) || !validID(lane) || revision == "" || !githubIssueNumber.MatchString(number) ||
		title == "" || len(title) > 4096 || len(body) > 262144 || strings.ContainsRune(title+body, 0) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !s.canAddCardIn(ctx, b, id, u) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	s.githubImportMu.Lock()
	defer s.githubImportMu.Unlock()
	if n, err := s.db.Collection("swimlanes").CountDocuments(ctx, bson.M{"_id": eq(lane),
		"boardId": eq(b.ID), "archived": bson.M{"$ne": true}, "deletedAt": nil}); err != nil || n != 1 {
		w.WriteHeader(http.StatusConflict)
		return
	}
	var list List
	if s.db.Collection("lists").FindOne(ctx, bson.M{"_id": eq(id), "boardId": eq(b.ID),
		"syncRevision": eq(revision), "deletedAt": nil, "archived": bson.M{"$ne": true}}).Decode(&list) != nil ||
		(list.SwimlaneID != "" && list.SwimlaneID != lane) || list.SyncSource == nil ||
		!list.SyncSource.PublicRepository || list.SyncSource.Type != "github" ||
		list.SyncSource.FilterID != r.PostFormValue("filterId") || list.SyncSource.ProjectKey != r.PostFormValue("project") ||
		(list.SyncSource.Enabled != nil && !*list.SyncSource.Enabled) {
		w.WriteHeader(http.StatusConflict)
		return
	}
	project := list.SyncSource.ProjectKey
	key := `["github","https://api.github.com","` + project + `"]`
	count, err := s.db.Collection("cards").CountDocuments(ctx, bson.M{"boardId": eq(b.ID),
		"listId": eq(id), "syncSourceKey": key, "syncExternalId": eq(number)})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if count == 0 {
		description := strings.TrimSpace(body + "\n\nSource: #" + number + " https://github.com/" + project + "/issues/" + number)
		_, err = s.AddCardWith(ctx, b, u, id, lane, title, bson.M{"description": description,
			"syncExternalId": number, "syncSourceType": "github", "syncSourceKey": key,
			"syncLastSource": bson.M{"title": title, "description": description}})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	w.WriteHeader(http.StatusNoContent)
}
