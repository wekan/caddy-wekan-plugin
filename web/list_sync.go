package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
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
	if err := s.disconnectListSync(r, b.ID, id, revision); err != nil {
		if _, ok := err.(*methodError); ok {
			w.WriteHeader(http.StatusConflict)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) methodSetListSyncSource(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	id, err := stringArg(args, 0)
	if err != nil || id == "" || len(args) != 2 || (string(args[1]) != "null" && args[1][0] != '{') {
		return nil, &methodError{"Match.Error", "Expected a list ID and configuration or null"}
	}
	var list struct {
		Board    string `bson:"boardId"`
		Revision string `bson:"syncRevision"`
		Source   bson.M `bson:"syncSource"`
	}
	err = s.db.Collection("lists").FindOne(r.Context(), bson.M{"_id": eq(id), "archived": bson.M{"$ne": true}}).Decode(&list)
	if err == mongo.ErrNoDocuments {
		return nil, &methodError{"list-not-found", "List not found"}
	}
	if err != nil {
		return nil, err
	}
	board, err := s.boardFor(r.Context(), list.Board, u)
	if err != nil || board.Archived || !board.AdminOf(u.ID) || assignedOnlyOn(board, u) {
		return nil, &methodError{"not-authorized", "Cannot configure list sync"}
	}
	if string(args[1]) != "null" {
		var cfg map[string]any
		invalid := &methodError{"invalid-sync-source", "Unsupported public repository configuration"}
		if json.Unmarshal(args[1], &cfg) != nil {
			return nil, invalid
		}
		for key, value := range cfg {
			switch key {
			case "expectedRevision":
				revision, ok := value.(string)
				if !ok {
					return nil, invalid
				}
				if revision != list.Revision {
					return nil, &methodError{"sync-config-changed", "List sync configuration changed"}
				}
			case "type", "projectKey", "url", "filterId", "estimateSourceField", "estimateCustomFieldId":
				if _, ok := value.(string); !ok {
					return nil, invalid
				}
			case "enabled":
				if _, ok := value.(bool); !ok {
					return nil, invalid
				}
			case "createCards", "archiveCards", "syncState", "syncLabels", "syncComments", "issueDetails":
				if _, ok := value.(bool); !ok {
					return nil, invalid
				}
			case "writeBack", "writeBackState":
				if value != false {
					return nil, invalid
				}
			case "token":
				if _, ok := value.(string); value != nil && !ok {
					return nil, invalid
				}
			case "username":
				if _, ok := value.(string); !ok {
					return nil, invalid
				}
			case "fields":
				if _, ok := value.([]any); !ok {
					return nil, invalid
				}
			default:
				return nil, invalid
			}
		}
		provider, _ := cfg["type"].(string)
		_, origin := publicProvider(provider)
		if provider == "" || origin == "" || (provider != "mstodo" && cfg["url"] != nil && cfg["url"] != "" && cfg["url"] != origin) {
			return nil, invalid
		}
		project, _ := cfg["projectKey"].(string)
		filter, _ := cfg["filterId"].(string)
		var taskFields []string
		var estimate, sprint, people, releases, title, description bool
		if fields, ok := cfg["fields"].([]any); ok {
			for _, field := range fields {
				switch field {
				case "spentTime":
					if provider != "mstodo" {
						return nil, invalid
					}
				case "title":
					title = true
				case "description":
					description = true
				case "startDate", "dueDate", "reminderDate", "labels", "dueComplete", "subtasks":
					if provider == "googlekeep" || (field == "startDate" && provider == "googletasks") || (field == "subtasks" && !taskHierarchy(provider)) {
						return nil, invalid
					}
					if !taskProvider(provider) || (field == "reminderDate" && provider != "mstodo") || (field == "labels" && provider != "mstodo" && provider != "plannerapi") || (field == "dueComplete" && provider != "ticktickapi" && provider != "plannerapi") {
						return nil, invalid
					}
					if !slices.Contains(taskFields, field.(string)) {
						taskFields = append(taskFields, field.(string))
					}
				case "comments":
					if provider != "todoistapi" {
						return nil, invalid
					}
					if !slices.Contains(taskFields, "comments") {
						taskFields = append(taskFields, "comments")
					}
				case "estimate":
					estimate = true
				case "sprint":
					sprint = true
				case "releases":
					releases = true
				case "asanaPeople", "todoistPeople", "plannerPeople":
					if (provider != "asana" || field != "asanaPeople") && (provider != "todoistapi" || field != "todoistPeople") && (provider != "plannerapi" || field != "plannerPeople") {
						return nil, invalid
					}
					people = true
				case "repositoryPeople":
					if taskProvider(provider) {
						return nil, invalid
					}
					people = true
				default:
					return nil, invalid
				}
			}
			if !title {
				return nil, invalid
			}
		}
		source, _ := cfg["estimateSourceField"].(string)
		fieldID, _ := cfg["estimateCustomFieldId"].(string)
		if estimate != (source != "" || fieldID != "") {
			return nil, invalid
		}
		token, _ := cfg["token"].(string)
		username, _ := cfg["username"].(string)
		if strings.ContainsAny(token+username, "\x00\r\n") || (token != "" && strings.TrimSpace(token) == "") || (username != "" && token == "") {
			return nil, invalid
		}
		switch s.savePublicRepository(r, u, board, id, list.Revision, provider, project, filter, strconv.FormatBool(cfg["enabled"] != false), releases, people, cfg["createCards"] != false, cfg["archiveCards"] == true, cfg["syncState"] == true, cfg["syncLabels"] == true, cfg["syncComments"] == true, cfg["issueDetails"] == true, cfg["fields"] == nil || description, sprint, source, fieldID, token, username, true, taskFields) {
		case http.StatusNoContent:
			return map[string]bool{"ok": true}, nil
		case http.StatusConflict:
			return nil, &methodError{"sync-config-changed", "List sync configuration changed"}
		case http.StatusBadRequest:
			return nil, invalid
		default:
			return nil, fmt.Errorf("could not save public repository")
		}
	}
	if list.Source != nil {
		if list.Revision == "" {
			return nil, &methodError{"sync-config-changed", "Missing list sync revision"}
		}
		if err := s.disconnectListSync(r, list.Board, id, list.Revision); err != nil {
			return nil, err
		}
	}
	return map[string]bool{"cleared": true}, nil
}

func (s *Server) disconnectListSync(r *http.Request, boardID, id, revision string) error {
	s.githubImportMu.Lock()
	defer s.githubImportMu.Unlock()
	filter := bson.M{"_id": eq(id), "boardId": eq(boardID), "syncRevision": eq(revision),
		"archived": bson.M{"$ne": true}, "syncSource.type": bson.M{"$exists": true}}
	change := bson.M{"$unset": bson.M{"syncSource": ""}, "$set": bson.M{"syncRevision": randomID()}}
	var before bson.M
	lists := s.db.Collection("lists")
	err := lists.FindOne(r.Context(), filter, options.FindOne().SetProjection(bson.M{"syncCredentialIncarnation": 1})).Decode(&before)
	if err == mongo.ErrNoDocuments {
		return &methodError{"sync-config-changed", "List sync configuration changed"}
	}
	if err != nil {
		return err
	}
	lifetime, exists := before["syncCredentialIncarnation"]
	value, ok := lifetime.(string)
	if exists {
		if !ok || value == "" {
			return &methodError{"sync-config-changed", "Invalid list lifetime"}
		}
		filter["syncCredentialIncarnation"] = eq(value)
	} else {
		filter["syncCredentialIncarnation"] = bson.M{"$exists": false}
	}
	result, err := lists.UpdateOne(r.Context(), filter, change)
	if err != nil {
		return err
	}
	if result.MatchedCount != 1 {
		return &methodError{"sync-config-changed", "List sync configuration changed"}
	}
	s.removePreviousCredential(r.Context(), id, revision, value)
	s.hub.publishFrom(boardID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return nil
}

// Never delete by list ID alone. Another writer may already have staged
// the next version. A failed cleanup must not undo an acknowledged save.
func (s *Server) removePreviousCredential(ctx context.Context, id, revision, lifetime string) {
	if revision == "" {
		return
	}
	selector := bson.M{"_id": eq(revision), "configurationId": eq(revision), "listId": eq(id), "incarnation": bson.M{"$exists": false}}
	if lifetime != "" {
		selector["incarnation"] = eq(lifetime)
	}
	_, _ = s.db.Collection("listSyncCredentials").DeleteOne(ctx, selector)
}

var gitlabSyncTarget = regexp.MustCompile(`^([1-9][0-9]{0,19}|(?:[a-z0-9_][a-z0-9_.-]*/)+[a-z0-9_][a-z0-9_.-]*)(?:@([1-9][0-9]{0,15}))?$`)

func repositoryProvider(r *http.Request) (string, string) {
	return publicProvider(r.PostFormValue("provider"))
}

func publicProvider(name string) (string, string) {
	switch name {
	case "googlekeep":
		return name, "https://keep.googleapis.com"
	case "mstodo", "plannerapi":
		return name, "https://graph.microsoft.com"
	case "googletasks":
		return name, "https://tasks.googleapis.com"
	case "todoistapi":
		return name, "https://api.todoist.com"
	case "asana":
		return name, "https://app.asana.com"
	case "ticktickapi":
		return name, "https://api.ticktick.com"
	case "", "github":
		return "github", "https://api.github.com"
	case "forgejo":
		return "forgejo", "https://codeberg.org"
	case "gitea":
		return "gitea", "https://gitea.com"
	case "gitlab":
		return "gitlab", "https://gitlab.com"
	}
	return "", ""
}

func repositoryKey(provider, origin, project string) string {
	if provider == "ticktickapi" || provider == "plannerapi" {
		project, _, _ = strings.Cut(project, "/")
	}
	key, _ := json.Marshal([]string{provider, origin, project})
	return string(key)
}

var todoistTarget = regexp.MustCompile(`^([a-zA-Z0-9]{1,128}(?:/[a-zA-Z0-9]{1,128})?)$`)
var todoistID = regexp.MustCompile(`^[a-zA-Z0-9]{1,128}$`)

func taskHierarchy(provider string) bool {
	return provider == "asana" || provider == "todoistapi" || provider == "googletasks"
}

var keepNoteID = regexp.MustCompile(`^notes/[a-zA-Z0-9_-]{1,512}$`)
var keepProject = regexp.MustCompile(`^(all)$`)
var msTaskID = regexp.MustCompile(`^([a-zA-Z0-9_-]{1,512}={0,2})$`)
var googleTaskID = regexp.MustCompile(`^([a-zA-Z0-9_-]{1,128})$`)

func taskID(provider, id string) bool {
	if provider == "googletasks" {
		return googleTaskID.MatchString(id)
	}
	if provider == "todoistapi" {
		return todoistID.MatchString(id)
	}
	return asanaID.MatchString(id)
}

var asanaTarget = regexp.MustCompile(`^([0-9]{1,32}(?:/[0-9]{1,32})?)$`)
var asanaID = regexp.MustCompile(`^[0-9]{1,32}$`)

func taskProvider(provider string) bool {
	return taskHierarchy(provider) || (provider == "ticktickapi" || provider == "plannerapi") || provider == "mstodo" || provider == "googlekeep"
}

var tickTickTarget = regexp.MustCompile(`^([a-zA-Z0-9_-]{1,128}(?:/[a-zA-Z0-9_-]{1,128})?)$`)
var tickTickID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
var forgeSyncTarget = regexp.MustCompile(`^([a-z0-9_.-]{1,100}/[a-z0-9_.-]{1,100})(?:[@/]([1-9][0-9]{0,15}))?$`)
var githubSyncTarget = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,38}/[a-z0-9_.-]{1,100})(?:/([1-9][0-9]{0,15}))?$`)
var githubMilestone = regexp.MustCompile(`^[1-9][0-9]{0,15}$`)

func (s *Server) saveGitHubSync(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	b, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil || b.Archived || !b.AdminOf(u.ID) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.WriteHeader(s.savePublicRepository(r, u, b, r.PostFormValue("list"), r.PostFormValue("revision"), r.PostFormValue("provider"), r.PostFormValue("project"), r.PostFormValue("filterId"), r.PostFormValue("enabled"), r.PostFormValue("releases") == "true", r.PostFormValue("people") == "true", r.PostFormValue("createCards") != "false", r.PostFormValue("archiveCards") == "true", r.PostFormValue("syncState") == "true", r.PostFormValue("syncLabels") == "true", r.PostFormValue("syncComments") == "true", r.PostFormValue("issueDetails") == "true", r.PostFormValue("syncDescription") != "false", r.PostFormValue("sprint") == "true", r.PostFormValue("estimateSourceField"), r.PostFormValue("estimateCustomFieldId"), "", "", false, nil))
}

func (s *Server) savePublicRepository(r *http.Request, u *User, b *Board, id, previous, name, targetProject, filterID, enabled string, releases, people, createCards, archiveCards, syncState, syncLabels, syncComments, issueDetails, syncDescription, sprint bool, estimateSource, estimateField, token, username string, method bool, taskFields []string) int {
	ctx := r.Context()
	project := strings.ToLower(strings.TrimSpace(targetProject))
	provider, origin := publicProvider(name)
	forge := provider == "gitea" || provider == "forgejo"
	if provider == "" || (!taskProvider(provider) && (len(project) > 218 || (!forge && len(project) > 157))) {
		return http.StatusBadRequest
	}
	pattern := githubSyncTarget
	if forge {
		pattern = forgeSyncTarget
	}
	if provider == "gitlab" {
		pattern = gitlabSyncTarget
	}
	if taskProvider(provider) {
		if !method || filterID != "" || releases || (people && !taskHierarchy(provider) && provider != "plannerapi") || sprint || archiveCards || issueDetails || syncComments || syncLabels || username != "" {
			return http.StatusBadRequest
		}
		project = strings.TrimSpace(targetProject)
		pattern = tickTickTarget
		if provider == "googlekeep" {
			pattern = keepProject
		}
		if provider == "mstodo" || provider == "googletasks" {
			if project == "all" {
				return http.StatusBadRequest
			}
			pattern = googleTaskID
			if provider == "mstodo" {
				pattern = msTaskID
			}
		}
		if provider == "todoistapi" {
			pattern = todoistTarget
		}
		if provider == "asana" {
			pattern = asanaTarget
		}
		syncState = true
		syncComments = slices.Contains(taskFields, "comments")
		syncLabels = slices.Contains(taskFields, "labels")
	}
	target := pattern.FindStringSubmatch(project)
	if target == nil {
		return http.StatusBadRequest
	}
	project = target[1]
	milestone := strings.TrimSpace(filterID)
	if len(target) > 2 {
		if milestone == "" {
			milestone = target[2]
		} else if !githubMilestone.MatchString(milestone) || (target[2] != "" && target[2] != milestone) {
			return http.StatusBadRequest
		}
	}
	if id == "" || strings.HasPrefix(project, "./") || strings.HasPrefix(project, "../") || strings.HasSuffix(project, "/.") ||
		strings.HasSuffix(project, "/..") || (enabled != "true" && enabled != "false") {
		return http.StatusBadRequest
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
		Source     bson.M  `bson:"syncSource"`
		Lifetime   string  `bson:"syncCredentialIncarnation"`
		Generation *int64  `bson:"syncCredentialGeneration"`
		Fence      *string `bson:"syncCredentialFence"`
	}
	if lists.FindOne(ctx, filter).Decode(&list) != nil {
		return http.StatusConflict
	}
	if list.Source != nil {
		private := list.Source["credentialedRepository"] == true
		if previous == "" || list.Source["type"] != provider || (private && !method) || (!private && list.Source["publicRepository"] != true) {
			return http.StatusConflict
		}
		if private {
			filter["syncSource.credentialedRepository"] = true
			if token == "" && list.Source["projectKey"] == project && list.Source["url"] == origin {
				var old struct {
					Token    string `bson:"token"`
					Username string `bson:"username"`
				}
				if list.Lifetime == "" || s.db.Collection("listSyncCredentials").FindOne(ctx, bson.M{"_id": eq(previous), "configurationId": eq(previous), "listId": eq(id), "runAsUserId": eq(u.ID), "incarnation": eq(list.Lifetime), "sourceKey": eq(repositoryKey(provider, origin, project))}).Decode(&old) != nil || old.Token == "" {
					return http.StatusConflict
				}
				token, username = old.Token, old.Username
			}
		} else {
			filter["syncSource.publicRepository"] = true
		}
		filter["syncSource.type"] = provider
	} else {
		filter["syncSource"] = bson.M{"$exists": false}
	}
	if taskProvider(provider) && token == "" {
		return http.StatusBadRequest
	}
	oldLifetime := list.Lifetime
	if list.Lifetime == "" {
		filter["syncCredentialIncarnation"] = bson.M{"$exists": false}
		list.Lifetime = randomID()
	} else {
		filter["syncCredentialIncarnation"] = eq(list.Lifetime)
	}
	if list.Fence == nil {
		filter["syncCredentialFence"] = bson.M{"$exists": false}
	} else {
		filter["syncCredentialFence"] = eq(*list.Fence)
	}
	var generation int64
	if list.Generation == nil {
		filter["syncCredentialGeneration"] = bson.M{"$exists": false}
	} else {
		generation = *list.Generation
		filter["syncCredentialGeneration"] = generation
	}
	revision := randomID()
	source := bson.M{"type": provider, "url": origin, "projectKey": project,
		"enabled": enabled == "true", "publicRepository": token == "", "createCards": createCards,
		"archiveCards": archiveCards, "syncState": syncState, "syncLabels": syncLabels, "syncComments": syncComments, "fields": bson.A{"title"}}
	for _, f := range taskFields {
		source["fields"] = append(source["fields"].(bson.A), f)
	}
	if issueDetails {
		source["issueDetails"] = true
		source["syncState"], source["syncLabels"], source["syncComments"] = true, true, true
	}
	if syncDescription {
		source["fields"] = append(source["fields"].(bson.A), "description")
	}
	if estimateSource != "" || estimateField != "" {
		if !s.validGitlabEstimate(ctx, b.ID, provider, estimateSource, estimateField) {
			return http.StatusBadRequest
		}
		source["estimateSourceField"], source["estimateCustomFieldId"] = estimateSource, estimateField
		source["fields"] = append(source["fields"].(bson.A), "estimate")
	}
	if sprint {
		if provider != "gitlab" {
			return http.StatusBadRequest
		}
		source["fields"] = append(source["fields"].(bson.A), "sprint")
	}
	if releases {
		source["fields"] = append(source["fields"].(bson.A), "releases")
	}
	if people {
		field := "repositoryPeople"
		if provider == "plannerapi" {
			field = "plannerPeople"
		}
		if provider == "todoistapi" {
			field = "todoistPeople"
		}
		if provider == "asana" {
			field = "asanaPeople"
		}
		source["fields"] = append(source["fields"].(bson.A), field)
	}
	if milestone != "" {
		source["filterId"] = milestone
	}
	credential := bson.M{"_id": revision, "configurationId": revision, "listId": id,
		"generation": generation, "incarnation": list.Lifetime, "runAsUserId": u.ID,
		"username": username, "sourceKey": repositoryKey(provider, origin, project)}
	if token != "" {
		credential["token"] = token
		source["credentialedRepository"] = true
	}
	credentials := s.db.Collection("listSyncCredentials")
	if _, err := credentials.InsertOne(ctx, credential); err != nil {
		return http.StatusInternalServerError
	}
	result, err := lists.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"syncSource": source,
		"syncRevision": revision, "syncCredentialIncarnation": list.Lifetime}})
	if err != nil {
		// An ambiguous write may have activated this revision.
		return http.StatusInternalServerError
	}
	if result.MatchedCount != 1 {
		s.removePreviousCredential(ctx, id, revision, list.Lifetime)
		return http.StatusConflict
	}
	if list.Source != nil {
		s.removePreviousCredential(ctx, id, previous, oldLifetime)
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return http.StatusNoContent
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
	provider, origin := repositoryProvider(r)
	id, lane := r.PostFormValue("list"), r.PostFormValue("lane")
	revision, number := r.PostFormValue("revision"), r.PostFormValue("number")
	title, body := strings.TrimSpace(r.PostFormValue("title")), r.PostFormValue("body")
	discussion := provider == "todoistapi" && todoistID.MatchString(r.PostFormValue("project")) && number == "todoist-project:"+r.PostFormValue("project")
	if !validID(id) || !validID(lane) || revision == "" || (provider == "googlekeep" && !keepNoteID.MatchString(number)) || (provider == "mstodo" && !msTaskID.MatchString(number)) || ((provider == "ticktickapi" || provider == "plannerapi") && !tickTickID.MatchString(number)) || (taskHierarchy(provider) && !discussion && !taskID(provider, number)) || (!taskProvider(provider) && !githubIssueNumber.MatchString(number)) ||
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
		(!list.SyncSource.PublicRepository && !list.SyncSource.CredentialedRepository) || provider == "" || list.SyncSource.Type != provider ||
		list.SyncSource.FilterID != r.PostFormValue("filterId") || list.SyncSource.ProjectKey != r.PostFormValue("project") ||
		(list.SyncSource.Enabled != nil && !*list.SyncSource.Enabled) {
		w.WriteHeader(http.StatusConflict)
		return
	}
	if discussion && (!list.SyncSource.SyncComments || !slices.Contains(list.SyncSource.Fields, "comments")) {
		w.WriteHeader(409)
		return
	}
	if list.SyncSource.CredentialedRepository {
		// Only the administrator who obtained the preview can publish it to the board.
		selector := bson.M{"_id": eq(revision), "configurationId": eq(revision), "listId": eq(id),
			"incarnation": eq(list.SyncCredentialIncarnation), "runAsUserId": eq(u.ID),
			"sourceKey": eq(repositoryKey(provider, origin, list.SyncSource.ProjectKey)), "token": bson.M{"$type": "string", "$ne": ""}}
		if list.SyncCredentialIncarnation == "" || assignedOnlyOn(b, u) || list.SyncSource.Origin != origin {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if n, err := s.db.Collection("listSyncCredentials").CountDocuments(ctx, selector); err != nil || n != 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	var people *githubPeople
	if list.SyncSource.SyncPeople() && r.PostFormValue("emails") != "" {
		people, err = s.githubPeopleFor(r, b)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	milestone := r.PostFormValue("milestoneId")
	if !list.SyncSource.SyncReleases() {
		milestone = ""
	}
	var estimate *gitlabIssueEstimate
	tasks := bson.M{}
	if taskProvider(provider) {
		for _, f := range list.SyncSource.Fields {
			raw := r.PostFormValue(f)
			if raw == "" {
				continue
			}
			switch f {
			case "dueComplete":
				if raw != "true" && raw != "false" {
					w.WriteHeader(400)
					return
				}
				tasks[f] = raw == "true"
			case "startDate", "dueDate", "reminderDate":
				if raw == "clear" {
					tasks[f] = ""
					continue
				}
				ms, err := strconv.ParseInt(raw, 10, 64)
				if err != nil || ms < -62135596800000 || ms > 253402300799999 {
					w.WriteHeader(400)
					return
				}
				tasks[f] = ms
			}
		}
	}
	if slices.Contains(list.SyncSource.Fields, "estimate") {
		src, field := list.SyncSource.EstimateSourceField, list.SyncSource.EstimateCustomFieldID
		if !s.validGitlabEstimate(ctx, b.ID, provider, src, field) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if raw := r.PostFormValue("estimate"); raw != "" {
			unit := "points"
			if src == "time_estimate" {
				unit = "hours"
			}
			identity, _ := json.Marshal([]string{field, "gitlab:" + src, unit})
			estimate = &gitlabIssueEstimate{field: field, identity: string(identity)}
			if json.Unmarshal([]byte(raw), &estimate.value) != nil || estimateText(estimate.value) == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
	}
	iteration := r.PostFormValue("iterationId")
	if !list.SyncSource.SyncSprint() || r.PostFormValue("state") != "open" {
		iteration = ""
	}
	if milestone != "" || iteration != "" {
		enabled, err := s.db.Collection("boards").CountDocuments(ctx, bson.M{"_id": eq(b.ID), "scrum.enabled": true})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if enabled == 0 {
			iteration = ""
			milestone = ""
		}
	}
	project := list.SyncSource.ProjectKey
	key := repositoryKey(provider, origin, project)
	cards := s.db.Collection("cards")
	match := bson.M{"boardId": eq(b.ID), "listId": eq(id), "syncSourceKey": key, "syncExternalId": eq(number)}
	parentRef := r.PostFormValue("taskParent")
	parentID := ""
	if parentRef != "" {
		if !list.SyncSource.SyncSubtasks() || parentRef == number {
			w.WriteHeader(400)
			return
		}
		if parentRef != "-" {
			if !taskID(provider, parentRef) {
				w.WriteHeader(400)
				return
			}
			filter := bson.M{"boardId": eq(b.ID), "listId": eq(id), "syncSourceKey": key, "syncSourceType": provider, "syncExternalId": eq(parentRef), "deletedAt": nil, "archived": bson.M{"$ne": true}}
			var parent struct {
				ID string `bson:"_id"`
			}
			if n, e := cards.CountDocuments(ctx, filter); e != nil || n != 1 || cards.FindOne(ctx, filter).Decode(&parent) != nil {
				w.WriteHeader(409)
				return
			}
			parentID = parent.ID
		}
	}
	count, err := cards.CountDocuments(ctx, match)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if r.PostFormValue("state") == "missing" {
		if list.SyncSource.FilterID != "" || r.PostFormValue("reviewedCard") == "" || count != 1 || assignedOnlyOn(b, u) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		match["_id"] = eq(r.PostFormValue("reviewedCard"))
		match["title"] = eq(r.PostFormValue("title"))
	}
	state := r.PostFormValue("state")
	if list.SyncSource.SyncState && state != "open" && state != "closed" && state != "missing" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if state == "closed" && (!list.SyncSource.SyncState || list.SyncSource.ArchiveCards) || state == "missing" {
		if !list.SyncSource.ArchiveCards || count > 1 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if count == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		match["syncSourceType"] = provider
		match["deletedAt"] = nil
		var linked Card
		if cards.FindOne(ctx, match).Decode(&linked) != nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if linked.Archived {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		children, err := cards.CountDocuments(ctx, bson.M{"archived": bson.M{"$ne": true}, "$or": bson.A{bson.M{"parentId": eq(linked.ID)}, bson.M{"parentIds": eq(linked.ID)}}})
		if err != nil || children != 0 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		match["_id"] = eq(linked.ID)
		match["archived"] = bson.M{"$ne": true}
		now := time.Now().UTC()
		archive := bson.M{"archived": true, "archivedAt": now, "syncArchivedFromSourceAt": now, "modifiedAt": now}
		if list.SyncSource.SyncState && state == "closed" {
			archive["syncIssueState"] = state
		}
		result, err := s.cardsUpdateOne(ctx, u.ID, match, bson.M{"$set": archive})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if result.MatchedCount != 1 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		s.activity(ctx, u.ID, "archivedCard", bson.M{"boardId": b.ID, "cardId": linked.ID, "listId": id, "swimlaneId": linked.SwimlaneID})
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	link := "https://github.com/" + project + "/issues/" + number
	if provider == "forgejo" || provider == "gitea" {
		link = origin + "/" + project + "/issues/" + number
	} else if provider == "gitlab" {
		link = origin + "/" + project + "/-/issues/" + number
		if !strings.Contains(project, "/") {
			link = origin + "/api/v4/projects/" + project + "/issues/" + number
		}
	}
	description := strings.TrimSpace(body + "\n\nSource: #" + number + " " + link)
	if taskProvider(provider) {
		description = body
	}
	if !list.SyncSource.SyncDescription() {
		description = ""
	}
	review := r.PostFormValue("review")
	detach := r.PostFormValue("detach")
	if count > 1 {
		type mapping struct {
			ID    string `bson:"_id" json:"id"`
			Title string `bson:"title" json:"title"`
		}
		match["syncSourceType"] = provider
		match["archived"] = bson.M{"$ne": true}
		match["deletedAt"] = nil
		cursor, err := cards.Find(ctx, match)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var duplicates []mapping
		if cursor.All(ctx, &duplicates) != nil || int64(len(duplicates)) != count {
			w.WriteHeader(http.StatusConflict)
			return
		}
		sort.Slice(duplicates, func(i, j int) bool { return duplicates[i].ID < duplicates[j].ID })
		snapshot, err := json.Marshal(duplicates)
		if err != nil || (review != "" && review != string(snapshot)) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if review == "" && detach == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"review": string(snapshot), "duplicates": duplicates})
			return
		}
		for _, duplicate := range duplicates {
			if review == "" || detach != duplicate.ID {
				continue
			}
			match["_id"] = eq(detach)
			match["title"] = eq(duplicate.Title)
			result, err := cards.UpdateOne(ctx, match, bson.M{"$unset": bson.M{
				"syncSourceKey": "", "syncExternalId": "", "syncSourceType": "", "syncLastSource": "",
				"syncLabelIds": "", "syncIssueState": "", "repositorySyncedMemberIds": "", "asanaSyncedMemberIds": "", "plannerSyncedMemberIds": "", "todoistSyncedMemberIds": "", "syncParentId": "", "syncClosedByWeKan": "", "syncArchivedFromSourceAt": ""},
				"$set": bson.M{"modifiedAt": time.Now().UTC()}})
			if err != nil || result.MatchedCount != 1 {
				w.WriteHeader(http.StatusConflict)
				return
			}
			s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
			w.WriteHeader(http.StatusResetContent)
			return
		}
		w.WriteHeader(http.StatusConflict)
		return
	}
	if detach != "" || (review != "" && count != 1) {
		w.WriteHeader(http.StatusConflict)
		return
	}
	if count == 0 && !list.SyncSource.AllowsCreation() {
		w.Header().Set("X-Sync-Skipped", "true")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var comments []repositoryComment
	var commentCard string
	if raw := r.PostFormValue("issueComments"); list.SyncSource.SyncComments && raw != "" {
		if len(raw) > 1<<20 || json.Unmarshal([]byte(raw), &comments) != nil || len(comments) > 1000 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, c := range comments {
			if (provider == "todoistapi" && !todoistID.MatchString(c.ID)) || (provider != "todoistapi" && !githubIssueNumber.MatchString(c.ID)) || strings.TrimSpace(c.Text) == "" || strings.ContainsRune(c.Text, 0) || c.Created < 0 || c.Created > 253402300799999 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
	}
	mergeLabels := func(current, previous []string, set bson.M) (bool, error) {
		raw := r.PostFormValue("issueLabels")
		if !list.SyncSource.SyncLabels || raw == "" {
			return false, nil
		}
		var names []string
		if json.Unmarshal([]byte(raw), &names) != nil || names == nil || len(names) > 100 {
			return false, fmt.Errorf("invalid labels")
		}
		for _, name := range names {
			if strings.TrimSpace(name) == "" || len(name) > 200 || strings.IndexFunc(name, func(c rune) bool { return c < 32 }) >= 0 {
				return false, fmt.Errorf("invalid label")
			}
		}
		var wanted []string
		for _, name := range names {
			id, err := s.ensureBoardLabel(ctx, b, u, strings.TrimSpace(name))
			if err != nil || id == "" {
				return false, fmt.Errorf("cannot create label")
			}
			wanted = append(wanted, id)
		}
		return mergeRepositoryIDs(current, previous, wanted, true, set, "labelIds", "syncLabelIds"), nil
	}
	if count == 1 {
		var card struct {
			Parent        any       `bson:"parentId"`
			Parents       any       `bson:"parentIds"`
			SyncParent    any       `bson:"syncParentId"`
			Labels        []string  `bson:"labelIds"`
			OwnedLabels   []string  `bson:"syncLabelIds"`
			IssueState    string    `bson:"syncIssueState"`
			Archived      bool      `bson:"archived"`
			ArchivedAt    time.Time `bson:"archivedAt"`
			SourceArchive time.Time `bson:"syncArchivedFromSourceAt"`
			Lane          string    `bson:"swimlaneId"`
			ID            string    `bson:"_id"`
			Title         string    `bson:"title"`
			Description   string    `bson:"description"`
			Members       []string  `bson:"members"`
			Owned         []string  `bson:"repositorySyncedMemberIds"`
			TodoistOwned  []string  `bson:"todoistSyncedMemberIds"`
			PlannerOwned  []string  `bson:"plannerSyncedMemberIds"`
			AsanaOwned    []string  `bson:"asanaSyncedMemberIds"`
			Scrum         bson.M    `bson:"scrum"`
			Revision      any       `bson:"scrumRevision"`
			Start         any       `bson:"startAt"`
			Due           any       `bson:"dueAt"`
			Reminder      any       `bson:"reminderAt"`
			Complete      any       `bson:"dueComplete"`
			Last          bson.M    `bson:"syncLastSource"`
			Custom        any       `bson:"customFields"`
		}

		match["deletedAt"] = nil
		match["syncSourceType"] = provider
		if cards.FindOne(ctx, match).Decode(&card) != nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		match["_id"] = eq(card.ID)
		local := map[string]string{"title": card.Title, "description": card.Description}
		set := bson.M{}
		if list.SyncSource.SyncState && card.IssueState != state {
			set["syncIssueState"] = state
		}
		match["archived"] = bson.M{"$ne": true}
		if card.Archived {

			if r.PostFormValue("state") != "open" || card.SourceArchive.IsZero() || !card.SourceArchive.Equal(card.ArchivedAt) {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			match["archived"] = true
			match["archivedAt"] = card.ArchivedAt
			match["syncArchivedFromSourceAt"] = card.SourceArchive
			set["archived"] = false
		}
		conflicts := map[string]string{}
		snapshot := map[string]string{"id": card.ID, "title": card.Title, "description": card.Description,
			"incomingTitle": title, "incomingDescription": description}
		for field, incoming := range map[string]string{"title": title, "description": description} {
			if field == "description" && !list.SyncSource.SyncDescription() {
				continue
			}
			last, known := card.Last[field].(string)
			if !known {
				w.WriteHeader(http.StatusConflict)
				return
			}
			snapshot["last"+field] = last
			if local[field] != last && incoming != last && local[field] != incoming {
				conflicts[field] = incoming
			}
			// Compare selected fields again in the write to protect concurrent edits.
			match[field] = eq(local[field])
			match["syncLastSource."+field] = eq(last)
			if incoming != last {
				set[field] = incoming
				set["syncLastSource."+field] = incoming
			}
		}
		for f, v := range tasks {
			key := taskCardField(f)
			raw := bson.M{"startAt": card.Start, "dueAt": card.Due, "reminderAt": card.Reminder, "dueComplete": card.Complete}[key]
			current := plain(raw)
			if date, ok := current.(time.Time); ok {
				current = date.UnixMilli()
			}
			if current == nil {
				if f == "dueComplete" {
					current = false
				} else {
					current = ""
				}
			}
			old, known := card.Last[f]
			snapshot[f], snapshot["last"+f], snapshot["incoming"+f] = fmt.Sprint(current), fmt.Sprint(old), fmt.Sprint(v)
			match[key], match["syncLastSource."+f] = raw, old
			if known && old == v {
				continue
			}
			if current != v && current != old && (known || (current != "" && current != false)) {
				local[f], conflicts[f] = fmt.Sprint(current), fmt.Sprint(v)
			}
			set[key] = taskCardValue(v)
			set["syncLastSource."+f] = v
		}
		if estimate != nil && !estimate.merge(card.Custom, card.Last, match, set, local, conflicts, snapshot) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		encoded, err := json.Marshal(snapshot)
		if err != nil || (review != "" && review != string(encoded)) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if len(conflicts) > 0 && review == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"review": string(encoded), "local": local, "conflicts": conflicts})
			return
		}
		for field := range conflicts {
			switch r.PostFormValue(field + "Choice") {
			case "local":
				if field == "estimate" {
					delete(set, "customFields")
				} else {
					delete(set, taskCardField(field))
				}
			case "source":
			default:
				w.WriteHeader(http.StatusConflict)
				return
			}
		}
		if milestone != "" {
			ids, err := s.githubRelease(r, b.ID, milestone)
			if err != nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			old := stringsOf(card.Last["releases"])
			if !slices.Equal(ids, old) {
				localIDs := cardReleaseIds(card.Scrum)
				next := slices.DeleteFunc(slices.Clone(localIDs), func(id string) bool { return slices.Contains(old, id) && !slices.Contains(ids, id) })
				for _, id := range ids {
					if len(next) < 100 && !slices.Contains(old, id) && !slices.Contains(next, id) {
						next = append(next, id)
					}
				}
				set["syncLastSource.releases"] = ids
				match["scrumRevision"] = card.Revision
				if !slices.Equal(localIDs, next) {
					set["scrum"] = withCardReleaseIds(card.Scrum, next)
				}
			}
		}
		if iteration != "" {
			sid, apply, err := s.gitlabSprint(r, b.ID, iteration)
			if err != nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			if old, known := card.Last["sprint"].(string); apply && (!known || old != sid) {
				match["scrumRevision"] = card.Revision
				match["syncLastSource.sprint"] = card.Last["sprint"]
				set["syncLastSource.sprint"] = sid
				local := docString(card.Scrum, "sprintId")
				if local != sid && (known || sid != "") {
					sc, ok := set["scrum"].(map[string]any)
					if !ok {
						sc = map[string]any{}
						for k, v := range card.Scrum {
							sc[k] = v
						}
					}
					past := stringsOf(plain(sc["pastSprintIds"]))
					if local != "" && !slices.Contains(past, local) {
						sc["pastSprintIds"] = append(past, local)
					}
					if sid == "" {
						delete(sc, "sprintId")
					} else {
						sc["sprintId"] = sid
					}
					set["scrum"] = sc
				}
			}
		}
		if changed, err := mergeLabels(card.Labels, card.OwnedLabels, set); err != nil {
			w.WriteHeader(http.StatusConflict)
			return
		} else if changed {
			match["labelIds"] = card.Labels
			match["syncLabelIds"] = card.OwnedLabels
		}
		if parentRef != "" {
			parents := syncParents(card.Parent, card.Parents)
			old, _ := card.SyncParent.(string)
			if old != parentID && old != "" {
				parents = slices.DeleteFunc(parents, func(p string) bool { return p == old })
				set["syncParentId"] = nil
			}
			if parentID != "" && !slices.Contains(parents, parentID) {
				if !s.safeSyncParent(ctx, card.ID, parentID) {
					w.WriteHeader(409)
					return
				}
				parents = append(parents, parentID)
				set["syncParentId"] = parentID
			}
			if _, changed := set["syncParentId"]; changed {
				match["parentId"], match["parentIds"], match["syncParentId"] = card.Parent, card.Parents, card.SyncParent
				set["parentIds"], set["parentId"] = parents, ""
				if len(parents) > 0 {
					set["parentId"] = parents[0]
				}
			}
		}
		if provider == "asana" {
			card.Owned = card.AsanaOwned
		} else if provider == "plannerapi" {
			card.Owned = card.PlannerOwned
		} else if provider == "todoistapi" {
			card.Owned = card.TodoistOwned
		}
		if people != nil && people.merge(card.Members, card.Owned, set) {
			match["members"] = card.Members
			match[people.ownership] = card.Owned
		}
		commentCard = card.ID
		if len(set) == 0 && len(comments) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if len(set) > 0 {
			set["modifiedAt"] = time.Now().UTC()
			update := bson.M{"$set": set}
			unset := bson.M{}
			if card.Archived {
				unset["archivedAt"], unset["syncArchivedFromSourceAt"] = "", ""
			}
			if value, changed := set["syncParentId"]; changed && value == nil {
				delete(set, "syncParentId")
				unset["syncParentId"] = ""
			}
			if len(unset) > 0 {
				update["$unset"] = unset
			}
			if _, changed := set["scrum"]; changed {
				update["$inc"] = bson.M{"scrumRevision": 1}
			}
			result, err := cards.UpdateOne(ctx, match, update)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if result.MatchedCount != 1 {
				w.WriteHeader(http.StatusConflict)
				return
			}
			if card.Archived {
				s.activity(ctx, u.ID, "restoredCard", bson.M{"boardId": b.ID, "cardId": card.ID, "listId": id, "swimlaneId": card.Lane})
			}
		}
	} else {
		extra := bson.M{"description": description,
			"syncExternalId": number, "syncSourceType": provider, "syncSourceKey": key,
			"syncLastSource": bson.M{"title": title, "description": description}}
		if parentID != "" {
			extra["parentId"], extra["parentIds"], extra["syncParentId"] = parentID, []string{parentID}, parentID
		}
		for f, v := range tasks {
			extra[taskCardField(f)] = taskCardValue(v)
			extra["syncLastSource"].(bson.M)[f] = v
		}
		if estimate != nil {
			last := extra["syncLastSource"].(bson.M)
			last["estimate"], last["estimateMapping"] = estimate.value, estimate.identity
			if estimate.value != nil {
				extra["customFields"] = bson.A{bson.M{"_id": estimate.field, "value": estimate.value}}
			}
		}
		if list.SyncSource.SyncState {
			extra["syncIssueState"] = state
		}
		if milestone != "" {
			ids, err := s.githubRelease(r, b.ID, milestone)
			if err != nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			extra["syncLastSource"].(bson.M)["releases"] = ids
			if len(ids) > 0 {
				extra["scrum"] = withCardReleaseIds(nil, ids)
				extra["scrumRevision"] = 1
			}
		}
		if iteration != "" {
			sid, apply, err := s.gitlabSprint(r, b.ID, iteration)
			if err != nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			if apply {
				extra["syncLastSource"].(bson.M)["sprint"] = sid
				if sid != "" {
					sc, _ := extra["scrum"].(map[string]any)
					if sc == nil {
						sc = map[string]any{}
					}
					sc["sprintId"] = sid
					extra["scrum"], extra["scrumRevision"] = sc, 1
				}
			}
		}
		if people != nil {
			people.merge(nil, nil, extra)
		}
		if _, err := mergeLabels(nil, nil, extra); err != nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		created, err := s.AddCardWith(ctx, b, u, id, lane, title, extra)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		commentCard = created.ID
	}
	for _, c := range comments {
		if err := s.mergeRepositoryComment(ctx, b.ID, commentCard, u.ID, c); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	w.WriteHeader(http.StatusNoContent)
}

type repositoryComment struct {
	ID      string `json:"id"`
	Text    string `json:"text"`
	Created int64  `json:"created"`
}

func (s *Server) mergeRepositoryComment(ctx context.Context, board, card, user string, c repositoryComment) error {
	col := s.db.Collection("card_comments")
	match := bson.M{"boardId": eq(board), "cardId": eq(card), "syncCommentId": eq(c.ID)}
	var previous struct {
		ID   string `bson:"_id"`
		Text string `bson:"text"`
	}
	err := col.FindOne(ctx, match).Decode(&previous)
	if err == mongo.ErrNoDocuments {
		created := time.Now().UTC()
		if c.Created > 0 {
			created = time.UnixMilli(c.Created).UTC()
		}
		hash := sha256.Sum256([]byte(card + "\x00" + c.ID))
		_, err = col.InsertOne(ctx, bson.M{"_id": fmt.Sprintf("%x", hash[:12]), "boardId": board, "cardId": card, "userId": user, "syncCommentId": c.ID, "text": c.Text, "createdAt": created})
		return err
	}
	if err != nil || previous.Text == c.Text {
		return err
	}
	match["_id"] = eq(previous.ID)
	match["text"] = eq(previous.Text)
	result, err := col.UpdateOne(ctx, match, bson.M{"$set": bson.M{"text": c.Text, "modifiedAt": time.Now().UTC()}})
	if err == nil && result.MatchedCount != 1 {
		return fmt.Errorf("comment changed")
	}
	return err
}

func (summary *listSyncSummary) SyncDescription() bool {
	return summary.Fields == nil || slices.Contains(summary.Fields, "description")
}

func (summary *listSyncSummary) SyncSprint() bool {
	return summary.Type == "gitlab" && slices.Contains(summary.Fields, "sprint")
}

func (summary *listSyncSummary) SyncReleases() bool {
	return slices.Contains(summary.Fields, "releases")
}

// GitHub milestone IDs are global. Use listSyncPlanning.js's board-scoped ID.
func (s *Server) githubRelease(r *http.Request, boardID, milestone string) ([]string, error) {
	if milestone == "none" {
		return []string{}, nil
	}
	name := strings.TrimSpace(r.PostFormValue("milestoneName"))
	if !githubIssueNumber.MatchString(milestone) || name == "" || len(name) > 1024 {
		return nil, fmt.Errorf("invalid milestone")
	}
	provider, origin := repositoryProvider(r)
	raw, _ := json.Marshal([]string{boardID, "release", provider, origin, milestone})
	digest := sha256.Sum256(raw)
	id := fmt.Sprintf("sync-release-%x", digest[:12])
	releases := s.db.Collection("scrumReleases")
	var existing struct {
		ID string `bson:"_id"`
	}
	filter := bson.M{"boardId": eq(boardID), "provenance.system": provider, "provenance.projectId": origin, "provenance.recordId": eq(milestone)}
	if err := releases.FindOne(r.Context(), filter).Decode(&existing); err == nil {
		return []string{existing.ID}, nil
	} else if err != mongo.ErrNoDocuments {
		return nil, err
	}
	state := "planned"
	if r.PostFormValue("milestoneState") == "closed" {
		state = "released"
	}
	notes := []rune(r.PostFormValue("milestoneNotes"))
	if len(notes) > 10000 {
		notes = notes[:10000]
	}
	record := bson.M{"_id": id, "boardId": boardID, "name": name, "state": state, "notes": string(notes),
		"provenance": bson.M{"system": provider, "projectId": origin, "recordId": milestone}}
	date := func(field string) (time.Time, bool) {
		ms, err := strconv.ParseInt(r.PostFormValue(field), 10, 64)
		return time.UnixMilli(ms).UTC(), err == nil && ms >= 0 && ms < 253402300800000
	}
	due, planned := date("milestoneDue")
	if planned {
		record["plannedEnd"] = due
	}
	if state == "released" {
		if closed, ok := date("milestoneClosed"); ok {
			record["releasedAt"] = closed
		} else if planned {
			record["releasedAt"] = due
		}
	}
	_, err := releases.InsertOne(r.Context(), record)
	return []string{id}, err
}

func (summary *listSyncSummary) TaskFields() string {
	var fields []string
	for _, field := range []string{"description", "startDate", "dueDate", "reminderDate", "dueComplete", "labels", "comments", "subtasks", "asanaPeople", "plannerPeople", "todoistPeople"} {
		if slices.Contains(summary.Fields, field) || (field == "description" && summary.Fields == nil) {
			fields = append(fields, field)
		}
	}
	return strings.Join(fields, ",")
}

func (summary *listSyncSummary) SyncSubtasks() bool {
	return taskHierarchy(summary.Type) && slices.Contains(summary.Fields, "subtasks")
}

func (summary *listSyncSummary) SyncPeople() bool {
	if summary.Type == "plannerapi" {
		return slices.Contains(summary.Fields, "plannerPeople")
	}
	if summary.Type == "todoistapi" {
		return slices.Contains(summary.Fields, "todoistPeople")
	}
	if summary.Type == "asana" {
		return slices.Contains(summary.Fields, "asanaPeople")
	}
	return slices.Contains(summary.Fields, "repositoryPeople")
}

type githubPeople struct {
	ownership string
	wanted    []string
	complete  bool
}

func (s *Server) githubPeopleFor(r *http.Request, b *Board) (*githubPeople, error) {
	var emails []string
	if json.Unmarshal([]byte(r.PostFormValue("emails")), &emails) != nil || emails == nil || len(emails) > 100 {
		return nil, fmt.Errorf("invalid assignees")
	}
	people := &githubPeople{complete: true, ownership: "repositorySyncedMemberIds"}
	if r.PostFormValue("provider") == "plannerapi" {
		people.ownership = "plannerSyncedMemberIds"
	} else if taskHierarchy(r.PostFormValue("provider")) {
		if len(emails) > 1 {
			return nil, fmt.Errorf("multiple task assignees")
		}
		people.ownership = "asanaSyncedMemberIds"
		if r.PostFormValue("provider") == "todoistapi" {
			people.ownership = "todoistSyncedMemberIds"
		}
	}
	if len(emails) == 0 {
		return people, nil
	}
	ids := []string{}
	for _, m := range b.Members {
		if m.IsActive {
			ids = append(ids, m.UserID)
		}
	}
	ctx := r.Context()
	cur, err := s.db.Collection("users").Find(ctx, bson.M{"_id": bson.M{"$in": ids}},
		options.Find().SetProjection(bson.M{"emails": 1}))
	if err != nil {
		return nil, err
	}
	var users []struct {
		ID     string  `bson:"_id"`
		Emails []Email `bson:"emails"`
	}
	if err := cur.All(ctx, &users); err != nil {
		return nil, err
	}
	people.complete = len(users) == len(ids)
	byEmail := map[string]string{}
	for _, user := range users {
		for _, email := range user.Emails {
			if !email.Verified {
				continue
			}
			address := strings.ToLower(strings.TrimSpace(email.Address))
			if previous, ok := byEmail[address]; ok && previous != user.ID {
				byEmail[address] = ""
			} else {
				byEmail[address] = user.ID
			}
		}
	}
	for _, email := range emails {
		id, found := byEmail[email]
		if email == "" || (found && id == "") {
			people.complete = false
			continue
		}
		if found && !slices.Contains(people.wanted, id) {
			people.wanted = append(people.wanted, id)
		}
	}
	return people, nil
}

// Only remove assignments this source added, and only on a complete lookup.
func (p *githubPeople) merge(current, previous []string, set bson.M) bool {
	return mergeRepositoryIDs(current, previous, p.wanted, p.complete, set, "members", p.ownership)
}
func mergeRepositoryIDs(current, previous, wanted []string, complete bool, set bson.M, field, ownedField string) bool {
	members, owned := []string{}, []string{}
	for _, id := range current {
		if slices.Contains(previous, id) {
			if complete && !slices.Contains(wanted, id) {
				continue
			}
			owned = append(owned, id)
		}
		members = append(members, id)
	}
	for _, id := range wanted {
		if !slices.Contains(members, id) {
			members = append(members, id)
			owned = append(owned, id)
		}
	}
	if slices.Equal(current, members) && slices.Equal(previous, owned) {
		return false
	}
	set[field], set[ownedField] = members, owned
	return true
}

// Only report whether this list's current repository has a stored token.
// A detached revision or an uncommitted replacement cannot satisfy the lookup.
func (s *Server) methodHasListSyncCredential(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	id, err := stringArg(args, 0)
	if err != nil || len(args) != 1 || id == "" {
		return nil, &methodError{"Match.Error", "Expected list ID"}
	}
	ctx := r.Context()
	var list bson.M
	err = s.db.Collection("lists").FindOne(ctx, bson.M{"_id": eq(id), "archived": bson.M{"$ne": true}, "deletedAt": nil}).Decode(&list)
	if err == mongo.ErrNoDocuments {
		return nil, &methodError{"list-not-found", "List not found"}
	}
	if err != nil {
		return nil, err
	}
	boardID, _ := list["boardId"].(string)
	board, err := s.boardFor(ctx, boardID, u)
	if err != nil || board.Archived || !board.AdminOf(u.ID) || assignedOnlyOn(board, u) || !s.canAddCardIn(ctx, board, id, u) {
		return nil, &methodError{"not-authorized", "Cannot inspect list sync"}
	}
	src, _ := list["syncSource"].(bson.M)
	if doc, ok := list["syncSource"].(bson.D); ok {
		src = docMap(doc)
	}
	if plain, ok := list["syncSource"].(map[string]any); ok {
		src = plain
	}
	kind, _ := src["type"].(string)
	project, _ := src["projectKey"].(string)
	origin, _ := src["url"].(string)
	_, expected := publicProvider(kind)
	if origin == "" && (kind == "github" || kind == "gitlab") {
		origin = expected
	}
	if kind == "" || expected == "" || origin != expected || project == "" {
		return false, nil
	}
	query := bson.M{"listId": eq(id), "sourceKey": eq(repositoryKey(kind, origin, project))}
	for key, field := range map[string]string{"syncRevision": "configurationId", "syncCredentialIncarnation": "incarnation"} {
		value, exists := list[key]
		if !exists {
			query[field] = bson.M{"$exists": false}
			continue
		}
		text, ok := value.(string)
		if !ok || text == "" {
			return false, nil
		}
		query[field] = eq(text)
		if key == "syncRevision" {
			query["_id"] = eq(text)
		}
	}
	var credential bson.M
	err = s.db.Collection("listSyncCredentials").FindOne(ctx, query, options.FindOne().SetProjection(bson.M{"token": 1})).Decode(&credential)
	if err == mongo.ErrNoDocuments {
		return false, nil
	}
	if err != nil {
		return nil, err
	}
	token, _ := credential["token"].(string)
	return token != "", nil
}

func (s *Server) methodRepositoryLinkedCards(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	id, err := stringArg(args, 0)
	rev, e := stringArg(args, 1)
	denied := &methodError{"not-authorized", "Repository comparison unavailable"}
	if len(args) != 2 || err != nil || e != nil || id == "" || rev == "" {
		return nil, denied
	}
	ctx := r.Context()
	var list List
	if s.db.Collection("lists").FindOne(ctx, bson.M{"_id": eq(id), "syncRevision": eq(rev), "archived": bson.M{"$ne": true}, "deletedAt": nil}).Decode(&list) != nil || list.SyncSource == nil {
		return nil, denied
	}
	src := list.SyncSource
	b, err := s.boardFor(ctx, list.BoardID, u)
	if err != nil || b.Archived || !b.AdminOf(u.ID) || assignedOnlyOn(b, u) || !s.canAddCardIn(ctx, b, id, u) || !src.ArchiveCards || src.FilterID != "" || (src.Enabled != nil && !*src.Enabled) {
		return nil, denied
	}
	_, origin := publicProvider(src.Type)
	if src.Type == "" || origin == "" || origin != src.Origin || (!src.PublicRepository && !src.CredentialedRepository) {
		return nil, denied
	}
	key := repositoryKey(src.Type, origin, src.ProjectKey)
	if src.CredentialedRepository {
		selector := bson.M{"_id": eq(rev), "configurationId": eq(rev), "listId": eq(id), "incarnation": eq(list.SyncCredentialIncarnation), "runAsUserId": eq(u.ID), "sourceKey": eq(key)}
		if n, err := s.db.Collection("listSyncCredentials").CountDocuments(ctx, selector); err != nil || n != 1 {
			return nil, denied
		}
	}
	match := bson.M{"boardId": eq(b.ID), "listId": eq(id), "syncSourceKey": eq(key), "syncSourceType": eq(src.Type), "archived": bson.M{"$ne": true}, "deletedAt": nil}
	cur, err := s.db.Collection("cards").Find(ctx, match, options.Find().SetProjection(bson.M{"title": 1, "syncExternalId": 1}))
	if err != nil {
		return nil, err
	}
	rows := []struct {
		ID     string `bson:"_id" json:"id"`
		Title  string `bson:"title" json:"title"`
		Number string `bson:"syncExternalId" json:"number"`
	}{}
	if err := cur.All(ctx, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// A locally closed sprint is never reopened by an issue import.
func (s *Server) gitlabSprint(r *http.Request, boardID, iteration string) (string, bool, error) {
	if iteration == "none" {
		return "", true, nil
	}
	name := strings.TrimSpace(r.PostFormValue("iterationName"))
	if !githubIssueNumber.MatchString(iteration) || name == "" || len(name) > 1024 {
		return "", false, fmt.Errorf("invalid iteration")
	}
	provider, origin := repositoryProvider(r)
	col := s.db.Collection("scrumSprints")
	filter := bson.M{"boardId": eq(boardID), "provenance.system": provider, "provenance.projectId": origin, "provenance.recordId": eq(iteration)}
	var existing struct {
		ID    string `bson:"_id"`
		State string `bson:"state"`
	}
	if err := col.FindOne(r.Context(), filter).Decode(&existing); err == nil {
		return existing.ID, existing.State == "planned" || existing.State == "active", nil
	} else if err != mongo.ErrNoDocuments {
		return "", false, err
	}
	raw, _ := json.Marshal([]string{boardID, "sprint", provider, origin, iteration})
	digest := sha256.Sum256(raw)
	id := fmt.Sprintf("sync-sprint-%x", digest[:12])
	goal := []rune(r.PostFormValue("iterationGoal"))
	record := bson.M{"_id": id, "boardId": boardID, "name": name, "state": "planned", "goal": string(goal[:min(len(goal), 10000)]), "provenance": bson.M{"system": provider, "projectId": origin, "recordId": iteration}}
	for key, field := range map[string]string{"iterationStart": "plannedStart", "iterationEnd": "plannedEnd"} {
		if ms, err := strconv.ParseInt(r.PostFormValue(key), 10, 64); err == nil && ms >= 0 && ms < 253402300800000 {
			record[field] = time.UnixMilli(ms).UTC()
		}
	}
	_, err := col.InsertOne(r.Context(), record)
	return id, true, err
}

func (s *Server) validGitlabEstimate(ctx context.Context, board, provider, source, field string) bool {
	return provider == "gitlab" && (source == "weight" || source == "time_estimate") && validID(field) && field != "" &&
		s.findDoc(ctx, "customFields", bson.M{"_id": eq(field), "boardIds": eq(board), "type": "number"}) != nil
}

func syncParents(primary, others any) []string {
	ids := []string{}
	if id, _ := primary.(string); id != "" {
		ids = append(ids, id)
	}
	for _, id := range stringsOf(others) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *Server) safeSyncParent(ctx context.Context, child, parent string) bool {
	seen := map[string]bool{}
	queue := []string{parent}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if id == child {
			return false
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		var row struct {
			Parent  any `bson:"parentId"`
			Parents any `bson:"parentIds"`
		}
		if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&row) != nil {
			return false
		}
		queue = append(queue, syncParents(row.Parent, row.Parents)...)
	}
	return true
}

func taskCardField(f string) string {
	switch f {
	case "startDate":
		return "startAt"
	case "dueDate":
		return "dueAt"
	case "reminderDate":
		return "reminderAt"
	}
	return f
}
func taskCardValue(v any) any {
	if ms, ok := v.(int64); ok {
		return time.UnixMilli(ms).UTC()
	}
	if v == "" {
		return nil
	}
	return v
}

type gitlabIssueEstimate struct {
	field, identity string
	value           any
}

func estimateText(v any) string {
	if v == nil {
		return "—"
	}
	if n, ok := toFloat(v); ok && n >= 0 && n <= 1e12 {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	return ""
}

// Compare only estimates from the same mapping. Keep unrelated custom fields
// in their original BSON form, including dates and dropdown selections.
func (e *gitlabIssueEstimate) merge(raw any, last, match, set bson.M, local, conflicts, snapshot map[string]string) bool {
	fields, ok := raw.(bson.A)
	if raw != nil && !ok {
		return false
	}
	index := -1
	current := "—"
	for i, item := range fields {
		f, _ := plain(item).(map[string]any)
		if docString(f, "_id") != e.field {
			continue
		}
		if index >= 0 {
			return false
		}
		index = i
		current = estimateText(f["value"])
		if current == "" {
			return false
		}
	}
	previous, known := last["estimate"]
	old, incoming := estimateText(previous), estimateText(e.value)
	known = known && last["estimateMapping"] == e.identity
	if known && old == incoming {
		return true
	}
	match["customFields"] = raw
	match["syncLastSource.estimateMapping"] = last["estimateMapping"]
	match["syncLastSource.estimate"] = previous
	set["syncLastSource.estimateMapping"] = e.identity
	set["syncLastSource.estimate"] = e.value
	if current == incoming {
		return true
	}
	if !known || current != old {
		local["estimate"], conflicts["estimate"] = current, incoming
		snapshot["estimate"], snapshot["lastEstimate"], snapshot["incomingEstimate"] = current, old, incoming
	}
	next := slices.Clone(fields)
	if e.value == nil {
		next = slices.Delete(next, index, index+1)
	} else if index < 0 {
		next = append(next, bson.M{"_id": e.field, "value": e.value})
	} else {
		var f bson.M
		data, err := bson.Marshal(fields[index])
		if err != nil || bson.Unmarshal(data, &f) != nil {
			return false
		}
		f["value"] = e.value
		next[index] = f
	}
	set["customFields"] = next
	return true
}

// Only public tracker assets, never a repository API or a sign-in page.
func repositoryAssetAllowed(kind string, target *url.URL, redirect bool) bool {
	if target.Scheme != "https" || target.User != nil || target.Fragment != "" || (!redirect && target.RawQuery != "") || strings.Contains(target.Path, "..") || strings.ContainsAny(target.Path, "\\\x00") {
		return false
	}
	switch kind {
	case "github":
		switch target.Host {
		case "github.com":
			return strings.HasPrefix(target.Path, "/user-attachments/assets/") || strings.HasPrefix(target.Path, "/user-attachments/files/")
		case "user-images.githubusercontent.com", "private-user-images.githubusercontent.com":
			return true
		case "objects.githubusercontent.com", "github-production-user-asset-6210df.s3.amazonaws.com", "github-production-user-asset-6210df.s3.us-east-1.amazonaws.com", "github-production-repository-file-5c1aeb.s3.amazonaws.com":
			return redirect
		}
	case "gitlab":
		return target.Host == "gitlab.com" && strings.Contains(target.Path, "/uploads/")
	case "gitea", "forgejo":
		_, origin := publicProvider(kind)
		return origin == "https://"+target.Host && strings.HasPrefix(target.Path, "/attachments/")
	}
	return false
}

func (s *Server) importRepositoryFile(w http.ResponseWriter, r *http.Request, u *User) {
	s.repositoryFile(w, r, u, nil, "")
}

func (s *Server) repositoryFile(w http.ResponseWriter, r *http.Request, u *User, download []byte, expectedCard string) {
	ctx := r.Context()
	q := r.URL.Query()
	id, rev, number, url := q.Get("list"), q.Get("revision"), q.Get("number"), q.Get("url")
	if !validID(id) || rev == "" || !githubIssueNumber.MatchString(number) || !strings.HasPrefix(url, "https://") || len(url) > 2048 || strings.ContainsAny(url, "\x00\r\n") {
		w.WriteHeader(400)
		return
	}
	b, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil || b.Archived || !b.AdminOf(u.ID) || assignedOnlyOn(b, u) || s.attachmentUploadBlocked(r) {
		w.WriteHeader(403)
		return
	}
	var list List
	var card Card
	s.githubImportMu.Lock()
	locked := true
	defer func() {
		if locked {
			s.githubImportMu.Unlock()
		}
	}()
	if s.db.Collection("lists").FindOne(ctx, bson.M{"_id": eq(id), "boardId": eq(b.ID), "syncRevision": eq(rev), "archived": bson.M{"$ne": true}, "deletedAt": nil}).Decode(&list) != nil || list.SyncSource == nil {
		w.WriteHeader(409)
		return
	}
	src := list.SyncSource
	_, origin := publicProvider(src.Type)
	if !src.IssueDetails || origin == "" || src.Origin != origin || (src.Enabled != nil && !*src.Enabled) || (!src.PublicRepository && !src.CredentialedRepository) {
		w.WriteHeader(409)
		return
	}
	key := repositoryKey(src.Type, origin, src.ProjectKey)
	if src.CredentialedRepository && (list.SyncCredentialIncarnation == "" || s.findDoc(ctx, "listSyncCredentials", bson.M{"_id": eq(rev), "configurationId": eq(rev), "listId": eq(id), "incarnation": eq(list.SyncCredentialIncarnation), "runAsUserId": eq(u.ID), "sourceKey": eq(key), "token": bson.M{"$type": "string", "$ne": ""}}) == nil) {
		w.WriteHeader(403)
		return
	}
	cards := s.db.Collection("cards")
	match := bson.M{"boardId": eq(b.ID), "listId": eq(id), "syncSourceKey": eq(key), "syncSourceType": eq(src.Type), "syncExternalId": eq(number), "archived": bson.M{"$ne": true}, "deletedAt": nil}
	if n, err := cards.CountDocuments(ctx, match); err != nil || n != 1 || cards.FindOne(ctx, match).Decode(&card) != nil || !b.WritableIn(ctx, s, u, "write", &card) {
		w.WriteHeader(409)
		return
	}
	exists, err := s.db.Collection("attachments").CountDocuments(ctx, bson.M{"meta.boardId": eq(b.ID), "meta.cardId": eq(card.ID), "meta.syncUrl": eq(url), "deletedAt": nil})
	if err != nil {
		w.WriteHeader(500)
		return
	}
	if exists > 0 {
		w.WriteHeader(204)
		return
	}
	if name := q.Get("download"); name != "" {
		if !validAttachmentName(name) {
			w.WriteHeader(400)
			return
		}
		if expectedCard == "" {
			// Release the import lock during network I/O. Repeat all checks before storage.
			locked = false
			s.githubImportMu.Unlock()
			data, typ, err := downloadRepositoryAsset(ctx, src.Type, url)
			if err != nil || strings.EqualFold(typ, "text/html") {
				w.WriteHeader(502)
				return
			}

			s.repositoryFile(w, r, u, data, card.ID)
			return
		}
		if expectedCard != card.ID {
			w.WriteHeader(409)
			return
		}
		if _, err := s.storeAttachment(r, b, &card, u, name, "application/octet-stream", bytes.NewReader(download), url); err != nil {
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(204)
		return
	}
	if r.ContentLength == 0 {
		w.WriteHeader(200)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 11<<20)
	file, h, err := r.FormFile("file")
	if err != nil {
		w.WriteHeader(400)
		return
	}
	defer file.Close()
	if h.Size > 10<<20 || !validAttachmentName(h.Filename) {
		w.WriteHeader(400)
		return
	}
	if _, err := s.storeAttachment(r, b, &card, u, h.Filename, "application/octet-stream", file, url); err != nil {
		w.WriteHeader(500)
		return
	}
	w.WriteHeader(204)
}

func downloadRepositoryAsset(ctx context.Context, kind, raw string) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return fetchAttachmentLimited(ctx, raw, nil, 10<<20, func(target *url.URL) bool {
		return repositoryAssetAllowed(kind, target, target.String() != raw)
	})
}
