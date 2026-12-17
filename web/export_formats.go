package web

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// A board in other tools' formats, as Node.js WeKan's models/lib/
// externalExporters.js collects it and its formatters write it: Markdown
// (markdown-kanban task lists), OPML (Workflowy's outline) and todo.txt -
// /api/boards/{board}/export/{format}, and in the export of all boards. The
// same access as every export, and the people in it anonymized when Admin
// Panel says so.

// externalFormats are the formats Weddy writes: extension and content type.
// Each is checked byte for byte against WeKan's own formatter
// (TestExternalFormatsAreWeKans, testdata/external).
var externalFormats = map[string][2]string{
	"azuredevops":       {"csv", "text/csv"},
	"mslists":           {"csv", "text/csv"},
	"markdown":          {"md", "text/markdown"},
	"mbox":              {"mbox", "application/mbox"},
	"enex":              {"enex", "application/enex+xml"},
	"opml":              {"opml", "text/x-opml"},
	"todotxt":           {"txt", "text/plain"},
	"taskwarrior":       {"json", "application/json"},
	"zenkit":            {"json", "application/json"},
	"nullboard":         {"nbx", "application/json"},
	"obsidian":          {"md", "text/markdown"},
	"orgmode":           {"org", "text/x-org"},
	"kanri":             {"json", "application/json"},
	"deck":              {"json", "application/json"},
	"kanboard":          {"json", "application/json"},
	"openproject":       {"json", "application/json"},
	"github":            {"json", "application/json"},
	"gitea":             {"json", "application/json"},
	"forgejo":           {"json", "application/json"},
	"gitlab":            {"json", "application/json"},
	"trello":            {"json", "application/json"},
	"trellozip":         {"zip", "application/zip"},
	"asana":             {"json", "application/json"},
	"jira":              {"json", "application/json"},
	"taiga":             {"json", "application/json"},
	"leo":               {"leo", "application/xml"},
	"meistertask":       {"csv", "text/csv"},
	"todoist":           {"csv", "text/csv"},
	"linear":            {"csv", "text/csv"},
	"ticktick":          {"csv", "text/csv"},
	"clickup":           {"csv", "text/csv"},
	"pivotal":           {"csv", "text/csv"},
	"quire":             {"csv", "text/csv"},
	"redmine":           {"csv", "text/csv"},
	"notion":            {"csv", "text/csv"},
	"focalboard":        {"boardarchive", "application/x-ndjson"},
	"tasksorg":          {"json", "application/json"},
	"superproductivity": {"json", "application/json"},
	"wrikeworkflow":     {"json", "application/json"},
	"wrike":             {"xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
	"teamwork":          {"xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
	"monday":            {"xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
	"businessmap":       {"xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
	"planner":           {"xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
	"vikunja":           {"zip", "application/zip"},
}

type extChecklistItem struct {
	Assignee string `json:"assignee,omitempty"`
	Due      string `json:"due,omitempty"`
	Title    string `json:"title"`
	Done     bool   `json:"done"`
}

type extChecklist struct {
	Title string             `json:"title"`
	Items []extChecklistItem `json:"items"`
}

type extDependency struct {
	CardID string `json:"cardId"`
	Type   string `json:"type,omitempty"`
}

type extComment struct {
	ID, ParentID       string         `json:"-"`
	Reactions          []jsObject     `json:"-"`
	OpenProjectJournal map[string]any `json:"-"`
	DisplayName        string         `json:"-"`
	Text               string         `json:"text"`
	Author             string         `json:"author,omitempty"`
	Date               string         `json:"date,omitempty"`
}

// extItem is a card as WeKan's collect() gathers it and the formatters read
// it - the same JSON shape, so testdata/external/collected.json is given to
// WeKan's formatters and to these alike. Dates are WeKan's toISOString().
// Weddy has no export selection: everything WeKan's default selection
// includes is here, but custom fields (WeKan lets them out only after its
// admin-only check) and Scrum fields (Weddy has no sprints yet).
type extItem struct {
	JiraSourceStatus         string                    `json:"-"`
	JiraSourcePriority       map[string]any            `json:"-"`
	JiraDropdowns            []jsObject                `json:"-"`
	BacklogRank              *float64                  `json:"-"`
	Blocked                  bool                      `json:"-"`
	BlockedReason            string                    `json:"-"`
	ArchivedAt               string                    `json:"archivedAt,omitempty"`
	Archived                 bool                      `json:"archived,omitempty"`
	ModifiedAt               string                    `json:"modifiedAt,omitempty"`
	OpenProjectSourceUpdated string                    `json:"-"`
	OpenProjectScalarTypes   map[string]string         `json:"-"`
	OpenProjectChoices       []openProjectExportChoice `json:"-"`
	CustomFields             jsObject                  `json:"-"`
	CardID                   string                    `json:"cardId"`
	SwimlaneID               string                    `json:"-"`
	ListID                   string                    `json:"listId"`
	Title                    string                    `json:"title"`
	Description              string                    `json:"description"`
	ListTitle                string                    `json:"listTitle"`
	SwimlaneTitle            string                    `json:"swimlaneTitle"`
	DueAt                    string                    `json:"dueAt,omitempty"`
	PortableDueComplete      *bool                     `json:"-"`
	DueComplete              bool                      `json:"dueComplete,omitempty"`
	Color                    string                    `json:"color,omitempty"`
	LabelIDs                 []string                  `json:"labelIds"`
	Labels                   []string                  `json:"labels"`
	StartAt                  string                    `json:"startAt,omitempty"`
	ReceivedAt               string                    `json:"-"`
	ReminderAt               string                    `json:"-"`
	SplitDone                bool                      `json:"-"`
	CardKind                 string                    `json:"-"`
	EndAt                    string                    `json:"endAt,omitempty"`
	CreatedAt                string                    `json:"createdAt,omitempty"`
	Recurrence               string                    `json:"recurrence,omitempty"`
	Owner                    string                    `json:"owner,omitempty"`
	Assignees                []string                  `json:"assignees,omitempty"`
	Creator                  string                    `json:"creator,omitempty"`
	RequestedBy              string                    `json:"requestedBy,omitempty"`
	ParentCardID             string                    `json:"parentCardId,omitempty"`
	Dependencies             []extDependency           `json:"dependencies,omitempty"`
	SpentTime                float64                   `json:"spentTime,omitempty"`
	Comments                 []extComment              `json:"comments,omitempty"`
	Checklists               []extChecklist            `json:"checklists,omitempty"`
	// Timetracking is what WeKan's collect() gives the Jira export: the time
	// spent in seconds (models/lib/jiraTimeTracking.js).
	Timetracking                      jsObject   `json:"timetracking,omitempty"`
	SprintID, ReleaseID               string     `json:"-"`
	MilestoneReleaseIDs               []string   `json:"-"`
	AsanaReleaseIDs                   []string   `json:"-"`
	OpenProjectReleaseIDs             []string   `json:"-"`
	Voters                            []string   `json:"-"`
	Watchers                          []string   `json:"-"`
	JiraWorklogs                      []jsObject `json:"-"`
	TaigaStoryPoints                  *float64   `json:"-"`
	JiraEstimate                      jsObject   `json:"-"`
	JiraPastSprintIDs                 []string   `json:"-"`
	JiraReleaseIDs                    []string   `json:"-"`
	JiraIssueType, JiraStatusCategory string     `json:"-"`
}

type extWipLimit struct {
	Soft    bool    `json:"-"`
	Enabled bool    `json:"enabled"`
	Value   float64 `json:"value"`
}

type extNamed struct {
	JiraCategory, Policy string       `json:"-"`
	Split                *bool        `json:"-"`
	CardsUseListColor    *bool        `json:"-"`
	Archived             bool         `json:"archived,omitempty"`
	ID                   string       `json:"_id"`
	Title                string       `json:"title"`
	WipLimit             *extWipLimit `json:"wipLimit,omitempty"`
	Color                string       `json:"color,omitempty"`
}

type extBoard struct {
	Board struct {
		ID          string  `json:"_id"`
		Title       string  `json:"title"`
		Description string  `json:"description,omitempty"`
		Labels      []Label `json:"labels"`
		CreatedAt   string  `json:"createdAt,omitempty"`
		ModifiedAt  string  `json:"modifiedAt,omitempty"`
	} `json:"board"`
	Lists               []extNamed           `json:"lists"`
	Swimlanes           []extNamed           `json:"swimlanes"`
	Items               []extItem            `json:"items"`
	JiraProjectCategory any                  `json:"-"`
	JiraProjectIdentity any                  `json:"-"`
	JiraProjectStatuses any                  `json:"-"`
	JiraHistoricalLists map[string]string    `json:"-"`
	TaigaScoped         bool                 `json:"-"`
	AsanaScoped         bool                 `json:"-"`
	JiraScoped          bool                 `json:"-"`
	JiraPlanningCatalog bool                 `json:"-"`
	JiraBoardSettings   jsObject             `json:"-"`
	JiraEstimate        *jiraEstimateMapping `json:"-"`
	Sprints, Releases   []map[string]any     `json:"-"`
}

// formatWrikeWorkflow is WeKan's: the collected lists, and the board's rules
// a Wrike status group is read from, as a Wrike workflow.
func formatWrikeWorkflow(d extBoard, rules []bson.M) jsObject {
	lists := make([]bson.M, len(d.Lists))
	for k, l := range d.Lists {
		lists[k] = bson.M{"title": l.Title, "color": l.Color}
	}
	return wrikeWorkflowFromBoard(d.Board.Title, lists, rules)
}

// listTitles are the board's list titles, in order.
func (d extBoard) listTitles() []string {
	out := []string{}
	for _, l := range d.Lists {
		out = append(out, l.Title)
	}
	return out
}

// isoDate is WeKan's iso(): toISOString, "" for none.
func isoDate(v any) string {
	var t time.Time
	switch x := v.(type) {
	case bson.DateTime:
		t = x.Time()
	case time.Time:
		t = x
	default:
		return ""
	}
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// parseISO reads one of isoDate's back.
func parseISO(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// collectExternal is WeKan's collect(): the unarchived lists, swimlanes and
// cards in their order, each card's labels by name, its people by username,
// its comments and its checklists - Admin Panel's Anonymize export users
// applied to all of it.
//
// want is the export's ?fields= selection (exportWanted): a section left out
// is not read, and gateItem's description, labels and due date are emptied.
func (s *Server) collectExternal(ctx context.Context, b *Board, u *User, format string, want exportWant, scope exportScope, includeArchived ...bool) extBoard {
	includeArchivedCards := (format == "linear" || format == "jira" || format == "mbox" || format == "enex") && len(includeArchived) > 0 && includeArchived[0]
	var out extBoard
	out.JiraScoped = scope.scoped()
	out.TaigaScoped = format == "taiga" && scope.scoped()
	out.AsanaScoped = format == "asana" && scope.scoped()
	out.Board.ID, out.Board.Title, out.Board.Labels = b.ID, b.Title, b.Labels
	if (format == "openproject" || format == "jira") && !want.has("labels") {
		out.Board.Labels = nil
	}
	workbook := slices.Contains([]string{"monday", "teamwork", "businessmap", "planner", "wrike"}, format)
	planning := want.has("scrum") && (workbook || slices.Contains([]string{
		"pivotal", "linear", "openproject", "gitlab", "taiga", "jira", "asana", "deck", "kanboard", "zenkit", "trello", "trellozip",
		"github", "gitea", "forgejo", "markdown", "opml", "leo", "todoist", "meistertask", "kanri", "nullboard", "mbox", "enex", "ticktick", "taskwarrior", "orgmode", "focalboard", "clickup", "quire", "redmine", "mslists", "azuredevops", "obsidian", "tasksorg", "superproductivity", "vikunja", "notion", "todotxt",
	}, format))
	if planning {
		filter := bson.M{"boardId": eq(b.ID), "state": bson.M{"$ne": "cancelled"}}
		out.Sprints = s.findDocs(ctx, "scrumSprints", filter, options.Find().SetSort(bson.D{{Key: "plannedStart", Value: 1}, {Key: "name", Value: 1}, {Key: "_id", Value: 1}}))
		// Jira loads its own releases, including cancelled versions, below.
		if format != "jira" {
			if format == "asana" {
				filter = bson.M{"boardId": eq(b.ID)}
			}
			out.Releases = s.findDocs(ctx, "scrumReleases", filter, options.Find().SetSort(bson.D{{Key: "plannedEnd", Value: 1}, {Key: "name", Value: 1}, {Key: "_id", Value: 1}}))
		}
	}
	if format == "jira" && want.has("scrum") {
		out.JiraPlanningCatalog = !scope.scoped()
		out.JiraHistoricalLists = map[string]string{}
		for _, row := range s.findDocs(ctx, "lists", bson.M{"boardId": eq(b.ID), "deletedAt": nil}, nil) {
			out.JiraHistoricalLists[strOf(row["_id"])] = strOf(row["title"])
		}
		for _, sprint := range out.Sprints {
			for _, field := range []string{"startSnapshot", "closeSnapshot"} {
				if sprint[field] == nil {
					continue
				}
				if rows, err := s.scrumSnapshotRows(ctx, sprint, field); err == nil {
					sprint[field+"Rows"] = rows
				}
			}
		}
		out.Releases = s.findDocs(ctx, "scrumReleases", bson.M{"boardId": eq(b.ID)}, nil)
	}
	var bdoc bson.M
	if s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(b.ID)}).Decode(&bdoc) == nil {
		out.Board.CreatedAt, out.Board.ModifiedAt = isoDate(bdoc["createdAt"]), isoDate(bdoc["modifiedAt"])
		out.Board.Description = strOf(bdoc["description"])
		if format == "jira" && !scope.scoped() && want.has("description") {
			out.JiraProjectCategory = plain(bdoc["jiraProjectCategory"])
			out.JiraProjectIdentity = plain(bdoc["jiraProjectIdentity"])
		}
		if out.JiraPlanningCatalog {
			out.JiraProjectStatuses = plain(bdoc["jiraProjectStatuses"])
		}
	}
	out.Lists, out.Swimlanes = []extNamed{}, []extNamed{}
	sorted := options.Find().SetSort(bson.D{{Key: "sort", Value: 1}})
	if format == "jira" && !scope.scoped() {
		out.JiraBoardSettings = jiraPortableBoardSettings(bdoc, want.has("description"))
	}
	listTitle, laneTitle := map[string]string{}, map[string]string{}
	listCategories := map[string]string{}
	for coll, dst := range map[string]*[]extNamed{"lists": &out.Lists, "swimlanes": &out.Swimlanes} {
		filter := bson.M{"boardId": b.ID, "archived": false}
		if includeArchivedCards || ((format == "trello" || format == "trellozip") && coll == "lists") {
			delete(filter, "archived")
			filter["deletedAt"] = nil
		}
		if cur, err := s.db.Collection(coll).Find(ctx, filter, sorted); err == nil {
			var docs []bson.M
			_ = cur.All(ctx, &docs)
			for _, d := range docs {
				x := extNamed{Archived: d["archived"] == true, ID: strOf(d["_id"]), Title: strOf(d["title"]), Color: strOf(d["color"])}
				if inherit, ok := d["cardsUseListColor"].(bool); coll == "lists" && ok {
					x.CardsUseListColor = &inherit
				}
				if coll == "lists" && format == "jira" && want.has("scrum") {
					x.JiraCategory = strOf(asM(d["scrum"])["category"])
					listCategories[x.ID] = x.JiraCategory
				}
				if coll == "lists" && format == "jira" {
					x.Policy = strOf(d["policy"])
					if split, ok := d["split"].(bool); ok {
						x.Split = &split
					}
				}
				if w := asM(d["wipLimit"]); len(w) > 0 { // stored: decoded as bson.D
					v, _ := plain(w["value"]).(float64)
					if n, ok := plain(w["value"]).(int32); ok {
						v = float64(n)
					}
					if n, ok := plain(w["value"]).(int64); ok {
						v = float64(n)
					}
					x.WipLimit = &extWipLimit{Enabled: w["enabled"] == true, Soft: w["soft"] == true, Value: v}
				}
				*dst = append(*dst, x)
			}
		}
	}
	for _, l := range out.Lists {
		listTitle[l.ID] = l.Title
	}
	for _, l := range out.Swimlanes {
		laneTitle[l.ID] = l.Title
	}
	labels := map[string]string{}
	for _, l := range b.Labels {
		labels[l.ID] = l.Name
	}
	var cards []bson.M
	for id, title := range out.JiraHistoricalLists {
		if listTitle[id] == "" {
			listTitle[id] = title
		}
	}
	cardFilter := bson.M{"boardId": b.ID, "archived": false}
	if out.JiraPlanningCatalog && !includeArchivedCards {
		var historicalIDs bson.A
		seen := map[string]bool{}
		for _, sprint := range out.Sprints {
			for _, key := range []string{"startSnapshotRows", "closeSnapshotRows"} {
				rows, _ := sprint[key].([]map[string]any)
				for _, row := range rows {
					id := strOf(row["cardId"])
					if id != "" && !seen[id] {
						historicalIDs = append(historicalIDs, id)
						seen[id] = true
					}
				}
			}
		}
		if len(historicalIDs) > 0 {
			delete(cardFilter, "archived")
			cardFilter["deletedAt"] = nil
			cardFilter["$or"] = bson.A{bson.M{"archived": false}, bson.M{"_id": dbIn(historicalIDs)}}
		}
	}
	if includeArchivedCards || format == "trello" || format == "trellozip" {
		delete(cardFilter, "archived")
		cardFilter["deletedAt"] = nil
	}
	for key, id := range map[string]string{"_id": scope.CardID, "listId": scope.ListID, "swimlaneId": scope.SwimlaneID} {
		if id != "" {
			cardFilter[key] = eq(id)
		}
	}
	if cur, err := s.db.Collection("cards").Find(ctx, cardFilter, sorted); err == nil {
		_ = cur.All(ctx, &cards)
	}
	ids := bson.A{}
	for _, c := range cards {
		ids = append(ids, strOf(c["_id"]))
	}
	var comments, checklists, items []bson.M
	var jiraWorklogs []map[string]any
	if len(ids) > 0 {
		if format == "jira" && want.has("dates") {
			jiraWorklogs = s.findDocs(ctx, "timeEntries", bson.M{"boardId": eq(b.ID), "cardId": dbIn(ids), "source": "manual"},
				options.Find().SetSort(bson.D{{Key: "date", Value: 1}, {Key: "_id", Value: 1}}))
		}
		if want.has("comments") {
			if cur, err := s.db.Collection("card_comments").Find(ctx, bson.M{"cardId": dbIn(ids)}, options.Find().SetSort(bson.D{{Key: "createdAt", Value: 1}})); err == nil {
				_ = cur.All(ctx, &comments)
			}
		}
		if want.has("checklists") {
			if cur, err := s.db.Collection("checklists").Find(ctx, bson.M{"cardId": dbIn(ids)}, sorted); err == nil {
				_ = cur.All(ctx, &checklists)
			}
		}
		clIDs := bson.A{}
		for _, cl := range checklists {
			clIDs = append(clIDs, strOf(cl["_id"]))
		}
		if len(clIDs) > 0 {
			if cur, err := s.db.Collection("checklistItems").Find(ctx, bson.M{"checklistId": dbIn(clIDs)}, sorted); err == nil {
				_ = cur.All(ctx, &items)
			}
		}
	}
	commentsByID := map[string][]bson.M{}
	if (format == "openproject" || format == "jira") && want.has("comments") && want.has("people") {
		for _, row := range s.findDocs(ctx, "card_comment_reactions", bson.M{"boardId": eq(b.ID), "cardId": dbIn(ids)}, nil) {
			commentsByID[strOf(row["cardCommentId"])] = append(commentsByID[strOf(row["cardCommentId"])], row)
		}
	}
	// The people the cards and comments name, by username.
	userIDs := bson.A{}
	seen := map[string]bool{}
	addUser := func(v any) {
		if id := strOf(v); id != "" && !seen[id] {
			seen[id] = true
			userIDs = append(userIDs, id)
		}
	}
	activeMembers, boardMembers := make(map[string]bool), make(map[string]bool)
	for _, member := range b.Members {
		boardMembers[member.UserID] = true
		if member.IsActive {
			activeMembers[member.UserID] = true
		}
	}
	publicVoters := func(card bson.M) []string {
		vote := asM(card["vote"])
		if format == "jira" && vote["public"] == true {
			return stringsOf(vote["positive"])
		}
		return nil
	}
	for _, c := range cards {
		if !want.has("people") {
			break
		}
		addUser(c["userId"])
		for _, f := range []string{"assignees", "members"} {
			list, _ := c[f].(bson.A)
			for _, id := range list {
				addUser(id)
			}
		}
		if format == "jira" || format == "openproject" {
			for _, id := range stringsOf(c["watchers"]) {
				if activeMembers[id] {
					addUser(id)
				}
			}
			for _, id := range publicVoters(c) {
				if boardMembers[id] {
					addUser(id)
				}
			}
		}
	}
	itemDetails := format == "openproject" || format == "jira" || format == "todotxt"
	if itemDetails && want.has("people") {
		for _, item := range items {
			addUser(item["assigneeId"])
		}
	}
	for _, cm := range comments {
		addUser(cm["userId"])
	}
	for _, rows := range commentsByID {
		for _, row := range rows {
			for _, reaction := range cdList(plain(row["reactions"])) {
				for _, id := range cdList(cdGet(reaction, "userIds")) {
					addUser(id)
				}
			}
		}
	}
	if want.has("people") {
		for _, log := range jiraWorklogs {
			addUser(log["userId"])
		}
	}
	var users []bson.M
	if len(userIDs) > 0 {
		if cur, err := s.db.Collection("users").Find(ctx, bson.M{"_id": dbIn(userIDs)}); err == nil {
			_ = cur.All(ctx, &users)
		}
	}
	// Admin Panel -> Anonymize export users: the names and what the cards
	// and comments say about people.
	anon := s.exportAnonymizer(ctx, b, users)
	if format == "openproject" {
		if want.has("description") {
			out.Board.Description = anon.text(out.Board.Description)
		} else {
			out.Board.Description = ""
		}
	}
	anon.cards(cards)
	anon.comments(comments)
	username, displayName := map[string]string{}, map[string]string{}
	importedUsers := make(map[string]bool)
	for _, u := range users {
		anon.user(u)
		id := strOf(u["_id"])
		username[id] = strOf(u["username"])
		importedUsers[id] = u["authenticationMethod"] == "imported"
		if format == "jira" && want.has("people") {
			displayName[id] = strOf(asM(u["profile"])["fullname"])
		}
	}
	worklogsByCard := map[string][]jsObject{}
	for _, log := range jiraWorklogs {
		seconds, ok := jiraTimeSeconds(log["hours"])
		if !ok || seconds <= 0 || seconds > 3600000 {
			continue
		}
		date := strOf(log["date"])
		if parsed, err := time.Parse("2006-01-02", date); err != nil || parsed.Format("2006-01-02") != date {
			continue
		}
		entry := jsObject{{"started", date + "T00:00:00.000+0000"}, {"timeSpentSeconds", seconds}}
		if user := username[strOf(log["userId"])]; want.has("people") && user != "" {
			entry.set("author", jsObject{{"name", user}})
		}
		if note := strOf(log["note"]); want.has("comments") && note != "" {
			entry.set("comment", anon.text(note))
		}
		id := strOf(log["cardId"])
		worklogsByCard[id] = append(worklogsByCard[id], entry)
	}
	var exportFields *fieldReader
	var jiraTimeIds [2]string
	var taigaPointsField string
	var nativeJiraFields map[string]bool
	if (format == "mbox" || format == "enex" || format == "meistertask" || format == "todoist" || format == "deck" || format == "todotxt" || format == "kanri" || format == "nullboard" || format == "markdown" || format == "leo" || format == "opml" || format == "taskwarrior" || format == "github" || format == "gitea" || format == "forgejo" || format == "gitlab" || format == "openproject" || format == "kanboard" || format == "orgmode" || format == "trello" || format == "trellozip" || format == "asana" || format == "zenkit" || format == "linear" || format == "quire" || format == "pivotal" || format == "redmine" || format == "clickup" || format == "ticktick" || format == "notion" || format == "focalboard" || format == "superproductivity" || format == "tasksorg" || format == "vikunja" || format == "obsidian" || format == "planner" || format == "teamwork" || format == "monday" || format == "businessmap" || format == "wrike" || format == "azuredevops" || format == "mslists" || format == "jira" || format == "taiga") && (want.has("custom-fields") || (format == "openproject" && want.has("dates"))) {
		exportFields = s.fieldReaderFor(ctx, b, u)
		if format == "taiga" && want.has("scrum") {
			settings := asM(bdoc["scrum"])
			id := strOf(settings["estimateCustomFieldId"])
			if settings["estimateSource"] == "customField" && settings["estimateUnit"] == "points" &&
				exportFields.mayRead(id) && exportFields.defs[id]["type"] == "number" {
				taigaPointsField = id
			}
		}
		if format == "jira" {
			jiraTimeIds = exportFields.jiraTimeEstimateIds()
			if want.has("scrum") {
				out.JiraEstimate = exportFields.jiraEstimateMapping()
			}
			nativeJiraFields = map[string]bool{}
			for _, id := range jiraTimeIds {
				if id != "" {
					nativeJiraFields[id] = true
				}
			}
			if out.JiraEstimate != nil {
				nativeJiraFields[out.JiraEstimate.localID] = true
			}
		}
	}
	for _, c := range cards {
		id := strOf(c["_id"])
		it := extItem{Archived: c["archived"] == true, ArchivedAt: isoDate(c["archivedAt"]), ModifiedAt: isoDate(c["modifiedAt"]), CardID: id, SwimlaneID: strOf(c["swimlaneId"]), ListID: strOf(c["listId"]), Title: strOf(c["title"]), Description: strOf(c["description"]),
			ListTitle: listTitle[strOf(c["listId"])], SwimlaneTitle: laneTitle[strOf(c["swimlaneId"])],
			DueAt: isoDate(c["dueAt"]), Color: strOf(c["color"]), LabelIDs: []string{}, Labels: []string{},
			StartAt: isoDate(c["startAt"]), ReceivedAt: isoDate(c["receivedAt"]), EndAt: isoDate(c["endAt"]), CreatedAt: isoDate(c["createdAt"]),
			Creator: username[strOf(c["userId"])], RequestedBy: strOf(c["requestedBy"]), ParentCardID: strOf(c["parentId"])}
		if planning {
			scrum := asM(c["scrum"])
			it.SprintID = strOf(scrum["sprintId"])
			if format == "openproject" || format == "taiga" || format == "jira" {
				if rank, ok := toFloat(scrum["backlogRank"]); ok && rank >= 0 && rank <= 1e12 {
					it.BacklogRank = &rank
				}
			}
			if ids := cardReleaseIds(c["scrum"]); len(ids) > 0 {
				it.ReleaseID = ids[0]
				if format != "asana" && format != "openproject" && format != "jira" {
					it.MilestoneReleaseIDs = ids
				}
				if format == "asana" {
					it.AsanaReleaseIDs = ids
				}
				if format == "openproject" {
					it.OpenProjectReleaseIDs = ids
				}
			}
		}
		if format == "jira" && want.has("scrum") {
			it.JiraSourceStatus = strOf(c["jiraSourceStatus"])
			it.JiraSourcePriority = asM(c["jiraSourcePriority"])
			it.JiraIssueType = strOf(asM(c["scrum"])["issueType"])
			it.JiraStatusCategory = listCategories[it.ListID]
			it.JiraReleaseIDs = cardReleaseIds(c["scrum"])
			it.JiraPastSprintIDs = stringsOf(asM(c["scrum"])["pastSprintIds"])
		}
		if (format == "jira" || format == "openproject") && want.has("people") {
			for _, watcher := range stringsOf(c["watchers"]) {
				if name := username[watcher]; activeMembers[watcher] && name != "" && !slices.Contains(it.Watchers, name) {
					it.Watchers = append(it.Watchers, name)
				}
			}
		}
		if anon == nil && want.has("people") {
			for _, id := range publicVoters(c) {
				if name := username[id]; boardMembers[id] && (activeMembers[id] || importedUsers[id]) && name != "" && !slices.Contains(it.Voters, name) {
					it.Voters = append(it.Voters, name)
				}
			}
		}
		if it.SwimlaneTitle == "" {
			it.SwimlaneTitle = "Default"
		}
		it.DueComplete = it.DueAt != "" && c["dueComplete"] == true
		if format == "openproject" || format == "jira" {
			it.SplitDone = c["splitDone"] == true
			switch kind := strOf(c["cardKind"]); kind {
			case "story", "task":
				it.CardKind = kind
			}
		}
		if (format == "openproject" || format == "jira") && want.has("dates") {
			it.ReminderAt = isoDate(c["reminderAt"])
		}
		if format == "asana" || ((format == "openproject" || format == "jira") && want.has("dates")) {
			if completed, ok := c["dueComplete"].(bool); ok {
				it.PortableDueComplete = &completed
			}
		}
		if n, ok := plain(c["spentTime"]).(float64); ok && n > 0 {
			it.SpentTime = n
		}
		if format == "jira" && want.has("dates") {
			it.JiraWorklogs = worklogsByCard[id]
			if seconds, ok := jiraTimeSeconds(c["spentTime"]); ok {
				it.Timetracking.set("timeSpentSeconds", seconds)
			}
		}
		// Card dependencies, for the formats with relations of their own.
		if deps, ok := c["cardDependencies"].(bson.A); ok {
			for _, dv := range deps {
				if dm := asM(dv); strOf(dm["cardId"]) != "" {
					it.Dependencies = append(it.Dependencies, extDependency{CardID: strOf(dm["cardId"]), Type: strOf(dm["type"])})
				}
			}
		}
		if list, ok := c["labelIds"].(bson.A); ok {
			for _, lid := range list {
				it.LabelIDs = append(it.LabelIDs, strOf(lid))
				if n := labels[strOf(lid)]; n != "" {
					it.Labels = append(it.Labels, n)
				}
			}
		}
		// The owner is the first of the assignees and members, as WeKan's.
		var people []string
		for _, f := range []string{"assignees", "members"} {
			list, _ := c[f].(bson.A)
			for _, uid := range list {
				if n := username[strOf(uid)]; n != "" {
					people = append(people, n)
				}
			}
		}
		if len(people) > 0 {
			it.Owner, it.Assignees = people[0], people[1:]
		}
		for _, cm := range comments {
			if strOf(cm["cardId"]) == id {
				id := strOf(cm["userId"])
				comment := extComment{ID: strOf(cm["_id"]), ParentID: strOf(cm["parentId"]), OpenProjectJournal: asM(plain(cm["openProjectJournal"])), Text: strOf(cm["text"]), Author: username[id], DisplayName: displayName[id], Date: isoDate(cm["createdAt"])}
				if format == "jira" && !want.has("people") {
					comment.Author = ""
				}
				for _, row := range commentsByID[comment.ID] {
					for _, reaction := range cdList(plain(row["reactions"])) {
						code := strOf(cdGet(reaction, "reactionCodepoint"))
						match := reactionCode.FindStringSubmatch(code)
						if len(match) != 2 {
							continue
						}
						value, err := strconv.Atoi(match[1])
						if err != nil || value < 128 || value > 0x10ffff {
							continue
						}
						authors := []string{}
						for _, raw := range cdList(cdGet(reaction, "userIds")) {
							if name := username[strOf(raw)]; name != "" {
								authors = append(authors, name)
							}
						}
						if len(authors) > 0 {
							comment.Reactions = append(comment.Reactions, jsObject{{"emoji", string(rune(value))}, {"authors", authors}})
						}
					}
				}
				it.Comments = append(it.Comments, comment)
			}
		}
		for _, cl := range checklists {
			if strOf(cl["cardId"]) != id {
				continue
			}
			x := extChecklist{Title: strOf(cl["title"]), Items: []extChecklistItem{}}
			for _, i := range items {
				if strOf(i["checklistId"]) == strOf(cl["_id"]) {
					due := ""
					if itemDetails && want.has("dates") {
						due = isoDate(i["dueAt"])
					}
					assignee := ""
					if itemDetails && want.has("people") {
						assignee = username[strOf(i["assigneeId"])]
					}
					x.Items = append(x.Items, extChecklistItem{Title: strOf(i["title"]), Done: i["isFinished"] == true, Due: due, Assignee: assignee})
				}
			}
			it.Checklists = append(it.Checklists, x)
		}
		if want.has("dates") {
			it.Recurrence = strOf(c["recurrenceInterval"])
		}
		if format == "taiga" || format == "openproject" || format == "jira" {
			flow := asM(c["flow"])
			it.Blocked = flow["blocked"] == true
			if it.Blocked {
				it.BlockedReason = anon.text(strOf(flow["blockedReason"]))
			}
		}
		if format == "openproject" && want.has("dates") && exportFields != nil {
			for _, field := range fieldValues(c) {
				id := docString(field, "_id")
				definition := exportFields.defs[id]
				if !exportFields.mayRead(id) || docString(definition, "name") != "OpenProject last updated" ||
					strOf(asM(definition["settings"])["openProjectScalarType"]) != "" {
					continue
				}
				stamp := strOf(field["value"])
				if _, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
					it.OpenProjectSourceUpdated = stamp
					break
				}
			}
		}
		if exportFields != nil && want.has("custom-fields") {
			excluded := nativeJiraFields
			if format == "openproject" {
				excluded = map[string]bool{}
				for _, field := range fieldValues(c) {
					id := docString(field, "_id")
					if !exportFields.mayRead(id) {
						continue
					}
					if choice, ok := readOpenProjectExportChoice(id, exportFields.defs[id], field["value"]); ok {
						it.OpenProjectChoices = append(it.OpenProjectChoices, choice)
						excluded[id] = true
					}
				}
			}
			if format == "jira" {
				for _, field := range fieldValues(c) {
					id := docString(field, "_id")
					definition := exportFields.defs[id]
					kind := docString(definition, "type")
					if !exportFields.mayRead(id) || definition["adminOnly"] == true || (kind != "dropdown" && kind != "dropdownMultiSelect") {
						continue
					}
					var names []string
					for _, option := range cdList(cdGet(plain(definition["settings"]), "dropdownItems")) {
						if name := strOf(cdGet(option, "name")); name != "" {
							names = append(names, name)
						}
					}
					if len(names) != 0 {
						it.JiraDropdowns = append(it.JiraDropdowns, jsObject{{"name", docString(definition, "name")}, {"type", kind}, {"options", names}})
					}
				}
			}
			it.CustomFields = exportFields.externalFieldValues(c, excluded, format == "zenkit" || format == "jira")
			if format == "openproject" {
				it.OpenProjectScalarTypes = map[string]string{}
				for _, field := range fieldValues(c) {
					id := docString(field, "_id")
					if !exportFields.mayRead(id) {
						continue
					}
					def := exportFields.defs[id]
					name := docString(def, "name")
					settings := asM(def["settings"])
					typ := strOf(settings["openProjectScalarType"])
					switch {
					case settings["openProjectDateOnly"] == true:
						typ = "Date"
					case settings["openProjectLink"] == true:
						typ = "Link"
					case settings["openProjectFormattable"] == true:
						typ = "Formattable"
					}
					if openProjectScalarLocalType(typ) != "" {
						it.OpenProjectScalarTypes[name] = typ
					}
					if value, present := field["value"]; present && value == nil && (typ != "" || openProjectEffortName(name)) {
						it.CustomFields.setDefined(name, nil, true)
					} else if stamp := isoDate(value); stamp != "" && (typ == "Date" || typ == "DateTime") {
						if typ == "Date" {
							stamp = stamp[:10]
						}
						it.CustomFields.set(name, stamp)
					}
				}
			}
			if taigaPointsField != "" {
				for _, field := range fieldValues(c) {
					if strOf(field["_id"]) == taigaPointsField {
						if value, ok := toFloat(field["value"]); ok && value >= 0 && !isInf(value) {
							it.TaigaStoryPoints = &value
						}
						break
					}
				}
			}
			if format == "jira" {
				jiraTimeEstimates(c, jiraTimeIds, &it.Timetracking)
			}
			if out.JiraEstimate != nil {
				it.JiraEstimate = out.JiraEstimate.value(c)
			}
		}
		// What the selection leaves out: collect()'s want() and gateItem().
		// dueComplete stays, as WeKan's does - it is read from the card's
		// due date before gateItem drops that.
		if !want.has("dates") {
			it.ArchivedAt = ""
			it.ReceivedAt = ""
			it.StartAt, it.EndAt, it.CreatedAt, it.ModifiedAt, it.SpentTime, it.DueAt = "", "", "", "", 0, ""
			if format == "trello" || format == "trellozip" {
				it.DueComplete = false
			}
		}
		if !want.has("people") {
			it.Owner, it.Assignees, it.Creator, it.RequestedBy = "", nil, "", ""
		}
		if !want.has("subtasks") {
			it.ParentCardID = ""
		}
		if !want.has("dependencies") {
			it.Dependencies = nil
		}
		if !want.has("description") {
			it.Description = ""
		}
		if !want.has("labels") {
			it.LabelIDs, it.Labels = []string{}, []string{}
		}
		out.Items = append(out.Items, it)
	}
	return out
}

// exportFieldKeys is WeKan's BOARD_EXPORT_FIELD_KEYS (models/lib/exportFields.js):
// what ?fields= may name, in the Export pop-over's order.
var exportFieldKeys = []string{"card-details", "board-header", "activities", "labels", "people", "board-info", "dates",
	"description", "custom-fields", "checklists", "subtasks", "comments", "attachments", "voting", "poker", "stickers",
	"locations", "dependencies", "sort", "scrum"}

// exportFieldRow is a checkbox of the Export pop-over's "what to include":
// models/lib/exportFields.js BOARD_EXPORT_FIELDS, field and label.
type exportFieldRow struct{ Field, Label string }

func exportFieldRows(lang string) []exportFieldRow {
	return []exportFieldRow{{"board-header", tr(lang, "board")}, {"activities", tr(lang, "activities")},
		{"labels", tr(lang, "labels")}, {"people", tr(lang, "export-card-field-people")},
		{"board-info", tr(lang, "export-card-field-board-info")}, {"dates", tr(lang, "export-card-field-dates")},
		{"description", tr(lang, "description")}, {"custom-fields", tr(lang, "custom-fields")},
		{"checklists", tr(lang, "checklists")}, {"subtasks", tr(lang, "export-card-subtasks")},
		{"comments", tr(lang, "comments")}, {"attachments", tr(lang, "attachments")}, {"voting", tr(lang, "voting")},
		{"poker", tr(lang, "poker-question")}, {"stickers", tr(lang, "stickers")}, {"locations", tr(lang, "location")},
		{"dependencies", tr(lang, "card-dependencies")}, {"sort", tr(lang, "sort")}, {"scrum", tr(lang, "scrum-settings")}}
}

// exportWant is an export's selection; nil is everything.
type exportWant map[string]bool

func (w exportWant) has(k string) bool { return w == nil || w[k] }

// exportWanted is parseExportFields: the named sections WeKan knows, or
// everything when the query names none of them.
func exportWanted(v string) exportWant {
	var w exportWant
	for _, e := range strings.Split(v, ",") {
		if e = strings.TrimSpace(e); slices.Contains(exportFieldKeys, e) {
			if w == nil {
				w = exportWant{}
			}
			w[e] = true
		}
	}
	return w
}

// isClosedList is WeKan's terminal-list heuristic.
var closedList = regexp.MustCompile(`(?i)done|closed|complete|archiv|finished`)

func isClosedList(title string) bool { return closedList.MatchString(title) }

var markdownSpaces = regexp.MustCompile(`[\s\p{Z}\x{FEFF}]+`)
var markdownTagSeparators = regexp.MustCompile(`[\s\p{Z}\x{FEFF}#]+`)
var markdownTagStart = regexp.MustCompile(`^[A-Za-z]`)
var markdownChecklistText = regexp.MustCompile(`^([\s\p{Z}\x{FEFF}]*)([-*+][\s\p{Z}\x{FEFF}]+\[)`)

func exportTextPlanning(d extBoard) func(extItem) []string {
	return planningLines(d, " <!-- wekan:sprint -->", " <!-- wekan:release -->")
}

func planningLines(d extBoard, sprintSuffix, releaseSuffix string) func(extItem) []string {
	sprints := exportSprintNames(d)
	oneLine := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")
	releases := make(map[string]string, len(d.Releases))
	for _, release := range d.Releases {
		if id := strOf(release["_id"]); id != "" {
			releases[id] = strOf(release["name"])
		}
	}
	return func(i extItem) []string {
		var lines []string
		if name := sprints[i.SprintID]; name != "" {
			lines = append(lines, "Sprint: "+oneLine.Replace(name)+sprintSuffix)
		}
		for _, id := range i.MilestoneReleaseIDs {
			if name := releases[id]; name != "" {
				lines = append(lines, "Release: "+oneLine.Replace(name)+releaseSuffix)
			}
		}
		return lines
	}
}

func markdownPeople(i extItem, include bool) []string {
	if !include {
		return nil
	}
	names := uniqStrings(people(i))
	if len(names) == 0 {
		return nil
	}
	data, _ := json.Marshal(names)
	return []string{"<!-- wekan:assignees " + strings.ReplaceAll(string(data), "-", "\\u002d") + " -->"}
}

// formatMarkdownKanban is markdownKanbanFormat.js.
func formatMarkdownKanban(d extBoard, includePeople bool) string {
	planning := exportTextPlanning(d)
	title := d.Board.Title
	if title == "" {
		title = "Imported board"
	}
	lines := []string{"# " + title, ""}
	for _, l := range d.listTitles() {
		var in []extItem
		for _, i := range d.Items {
			if i.ListTitle == l {
				in = append(in, i)
			}
		}
		if len(in) == 0 {
			continue
		}
		lines = append(lines, "## "+l, "")
		for _, i := range in {
			box := " "
			if isClosedList(i.ListTitle) {
				box = "x"
			}
			task := "- [" + box + "] " + i.Title
			for _, label := range i.Labels {
				if label == "done" {
					continue
				}
				tag := markdownTagSeparators.ReplaceAllString(jsTrim(label), "-")
				if markdownTagStart.MatchString(tag) {
					task += " #" + tag
				}
			}
			if due, ok := jsParseDate(i.DueAt); ok {
				task += " @{" + due.UTC().Format("2006-01-02") + "}"
				if clock := due.UTC().Format("15:04"); clock != "00:00" {
					task += " @@{" + clock + "}"
				}
			}
			lines = append(lines, task)
			for _, dl := range strings.Split(outlineCardBody(i), "\n") {
				if dl != "" {
					lines = append(lines, "  "+markdownChecklistText.ReplaceAllString(dl, `${1}\${2}`))
				}
			}
			for _, line := range append(markdownPeople(i, includePeople), planning(i)...) {
				lines = append(lines, "  "+line)
			}
			for _, checklist := range i.Checklists {
				for _, entry := range checklist.Items {
					box := " "
					if entry.Done {
						box = "x"
					}
					title := strings.TrimSpace(markdownSpaces.ReplaceAllString(entry.Title, " "))
					if title == "" {
						title = "Item"
					}
					lines = append(lines, "  - ["+box+"] "+title)
				}
			}
		}
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

// opmlAttr is opmlOutlineFormat.js's escapeAttr.
var opmlAttr = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "\r\n", "&#10;", "\r", "&#10;", "\n", "&#10;", "\t", "&#9;")

func outlineCardBody(item extItem) string {
	notes := []string{}
	if item.Description != "" {
		notes = append(notes, item.Description)
	}
	for _, field := range item.CustomFields {
		notes = append(notes, field.Key+": "+cdString(field.Value))
	}
	return strings.Join(notes, "\n")
}

func outlinePeopleAttrs(item extItem, include bool) string {
	if !include {
		return ""
	}
	var attrs strings.Builder
	for i, person := range uniqStrings(people(item)) {
		attrs.WriteString(` _wekanAssignee`)
		if i > 0 {
			attrs.WriteString(strconv.Itoa(i + 1))
		}
		attrs.WriteString(`="`)
		attrs.WriteString(opmlAttr.Replace(person.(string)))
		attrs.WriteByte('"')
	}
	return attrs.String()
}

// formatOpml is opmlOutlineFormat.js: the lists, their cards with their
// descriptions as notes, and checklists below them.
func formatOpml(d extBoard, includePeople bool) string {
	planning := exportTextPlanning(d)
	var outline func(text, note string, done bool, created, category string, kids []func(string) string, indent string, extra string) string
	outline = func(text, note string, done bool, created, category string, kids []func(string) string, indent string, extra string) string {
		attrs := `text="` + opmlAttr.Replace(text) + `"` + extra
		if note != "" {
			attrs += ` _note="` + opmlAttr.Replace(note) + `"`
		}
		if done {
			attrs += ` _complete="true"`
		}
		if created != "" {
			attrs += ` created="` + opmlAttr.Replace(created) + `"`
		}
		if category != "" {
			attrs += ` category="` + opmlAttr.Replace(category) + `"`
		}
		if len(kids) == 0 {
			return indent + "<outline " + attrs + "/>"
		}
		parts := make([]string, len(kids))
		for i, k := range kids {
			parts[i] = k(indent + "  ")
		}
		return indent + "<outline " + attrs + ">\n" + strings.Join(parts, "\n") + "\n" + indent + "</outline>"
	}
	titles := d.listTitles()
	for _, i := range d.Items {
		if i.ListTitle != "" && !contains(titles, i.ListTitle) {
			titles = append(titles, i.ListTitle)
		}
	}
	for _, item := range d.Items {
		if item.ListTitle == "" && !contains(titles, "") {
			titles = append(titles, "")
			break
		}
	}
	body := []string{}
	for _, t := range titles {
		var kids []func(string) string
		for _, i := range d.Items {
			if i.ListTitle != t {
				continue
			}
			var cks []func(string) string
			for _, c := range i.Checklists {
				var its []func(string) string
				for _, x := range c.Items {
					its = append(its, func(ind string) string { return outline(x.Title, "", x.Done, "", "", nil, ind, "") })
				}
				cks = append(cks, func(ind string) string { return outline(c.Title, "", false, "", "", its, ind, "") })
			}
			kids = append(kids, func(ind string) string {
				created := ""
				if at, ok := jsParseDate(i.CreatedAt); ok {
					created = at.UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")
				}
				var categories []string
				for _, label := range i.Labels {
					if category := jsTrim(strings.ReplaceAll(label, ",", " ")); label != "done" && category != "" {
						categories = append(categories, category)
					}
				}
				note := outlineCardBody(i)
				if lines := planning(i); len(lines) > 0 {
					if note != "" {
						note += "\n"
					}
					note += strings.Join(lines, "\n")
				}
				return outline(i.Title, note, isClosedList(i.ListTitle), created, strings.Join(categories, ","), cks, ind, outlinePeopleAttrs(i, includePeople))
			})
		}
		body = append(body, outline(t, "", false, "", "", kids, "    ", ""))
	}
	return strings.Join(append(append([]string{`<?xml version="1.0" encoding="UTF-8"?>`, `<opml version="2.0">`, "  <head>",
		"    <title>" + opmlAttr.Replace(d.Board.Title) + "</title>", "  </head>", "  <body>"}, body...), "  </body>", "</opml>", ""), "\n")
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

var priorityLabel = regexp.MustCompile(`^priority:([A-Z])$`)

// formatTodoTxt is todoTxtFormat.js: a card a line.
func formatTodoTxt(d extBoard, want exportWant) string {
	noteValue := func(value string) string {
		return jsCollapse(todoFieldEscape.Replace(todoSprintEscape.Replace(value)), "_")
	}
	sprints := exportSprintNames(d)
	releases := make(map[string]string, len(d.Releases))
	for _, release := range d.Releases {
		if id := strOf(release["_id"]); id != "" {
			releases[id] = strOf(release["name"])
		}
	}
	day := func(v string) string {
		if t := parseISO(v); !t.IsZero() {
			return t.Format("2006-01-02")
		}
		return ""
	}
	// JavaScript's trim() and \s, Unicode's spaces with them (jsTrim, jsCollapse).
	respace := func(v string) string { return jsCollapse(jsTrim(v), "_") }
	refs := map[string]string{}
	if want["subtasks"] || want["dependencies"] {
		for n, item := range d.Items {
			if item.CardID != "" {
				refs[item.CardID] = strconv.Itoa(n + 1)
			}
		}
	}
	var lines []string
	for _, i := range d.Items {
		done := isClosedList(i.ListTitle)
		var pri string
		for _, l := range i.Labels {
			if m := priorityLabel.FindStringSubmatch(l); m != nil {
				pri = m[1]
				break
			}
		}
		if value := strings.ToUpper(jsTrim(cdString(jsGet(i.CustomFields, "Priority")))); len(value) == 1 && value[0] >= 'A' && value[0] <= 'Z' {
			pri = value
		}
		var head []string
		if done {
			head = append(head, "x")
			if day(i.EndAt) != "" && day(i.CreatedAt) != "" {
				head = append(head, day(i.EndAt))
			}
		} else if pri != "" {
			head = append(head, "("+pri+")")
		}
		if day(i.CreatedAt) != "" {
			head = append(head, day(i.CreatedAt))
		}
		title := jsTrim(jsCollapse(i.Title, " "))
		if title == "" {
			title = "Untitled"
		}
		var tail []string
		for _, l := range i.Labels {
			if priorityLabel.MatchString(l) {
				continue
			}
			if strings.HasPrefix(l, "@") {
				tail = append(tail, "@"+respace(l[1:]))
			} else {
				tail = append(tail, "+"+respace(l))
			}
		}
		if done && pri != "" {
			tail = append(tail, "pri:"+pri)
		}
		if day(i.DueAt) != "" {
			tail = append(tail, "due:"+day(i.DueAt))
		}
		if day(i.StartAt) != "" {
			tail = append(tail, "t:"+day(i.StartAt))
		}
		if i.ListTitle != "" {
			tail = append(tail, "list:"+respace(i.ListTitle))
		}
		if want["people"] {
			for _, name := range uniqStrings(people(i)) {
				if value := respace(todoSprintEscape.Replace(name.(string))); value != "" {
					tail = append(tail, "wekan-assignee:"+value)
				}
			}
		}
		if want["description"] && i.Description != "" {
			tail = append(tail, "wekan-description:"+noteValue(i.Description))
		}
		if ref := refs[i.CardID]; ref != "" {
			tail = append(tail, "wekan-id:"+ref)
			if parent := refs[i.ParentCardID]; want["subtasks"] && parent != "" && parent != ref {
				tail = append(tail, "wekan-parent:"+parent)
			}
			if want["dependencies"] {
				for _, dep := range i.Dependencies {
					if target := refs[dep.CardID]; target != "" && target != ref {
						kind := dep.Type
						if !contains(importDependencyTypes, kind) {
							kind = "related-to"
						}
						tail = append(tail, "wekan-link:"+target+","+kind)
					}
				}
			}
		}
		if want["comments"] {
			// Number comments within each card so replies need no database IDs.
			refs := map[string]int{}
			for _, cm := range i.Comments {
				if jsTrim(cm.Text) != "" && cm.ID != "" {
					refs[cm.ID] = len(refs) + 1
				}
			}
			for _, cm := range i.Comments {
				if jsTrim(cm.Text) == "" {
					continue
				}
				tail = append(tail, "wekan-comment:"+noteValue(cm.Text))
				if parent := refs[cm.ParentID]; parent > 0 && cm.ParentID != cm.ID {
					tail = append(tail, "wekan-reply:"+strconv.Itoa(parent))
				}
				if want["people"] && cm.Author != "" {
					tail = append(tail, "wekan-author:"+noteValue(cm.Author))
				}
				if want["dates"] && cm.Date != "" {
					tail = append(tail, "wekan-posted:"+noteValue(cm.Date))
				}
			}
		}
		if want["checklists"] {
			for _, check := range i.Checklists {
				tail = append(tail, "wekan-checklist:"+noteValue(check.Title))
				for _, item := range check.Items {
					key := "wekan-open:"
					if item.Done {
						key = "wekan-done:"
					}
					tail = append(tail, key+noteValue(item.Title))
					if want["dates"] && item.Due != "" {
						tail = append(tail, "wekan-item-due:"+noteValue(item.Due))
					}
					if want["people"] && item.Assignee != "" {
						tail = append(tail, "wekan-item-assignee:"+noteValue(item.Assignee))
					}
				}
			}
		}
		for _, field := range i.CustomFields {
			if field.Key == "Priority" && priorityLabel.MatchString("priority:"+strings.ToUpper(jsTrim(cdString(field.Value)))) {
				continue
			}
			tail = append(tail, "wekan-field:"+noteValue(field.Key+": "+cdString(field.Value)))
		}
		if sprint := respace(todoSprintEscape.Replace(sprints[i.SprintID])); sprint != "" {
			tail = append(tail, "sprint:"+sprint)
		}
		for _, id := range i.MilestoneReleaseIDs {
			if release := respace(todoSprintEscape.Replace(releases[id])); release != "" {
				tail = append(tail, "release:"+release)
			}
		}
		lines = append(lines, strings.Join(append(append(head, title), tail...), " "))
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// externalExport is a board in one of the formats.
func (s *Server) externalExport(ctx context.Context, b *Board, u *User, format string, want exportWant, scope exportScope, includeArchived ...bool) []byte {
	d := s.collectExternal(ctx, b, u, format, want, scope, includeArchived...)
	if want.has("scrum") && slices.Contains([]string{"monday", "teamwork", "businessmap", "planner", "wrike"}, format) {
		planning := exportTextPlanning(d)
		for index := range d.Items {
			item := &d.Items[index]
			for _, line := range planning(*item) {
				if item.Description != "" {
					item.Description += "\n"
				}
				item.Description += line
			}
		}
	}
	if scope.scoped() {
		pruneExternalScope(&d, scope)
	}
	switch format {
	case "mbox":
		return []byte(formatMailbox(d))
	case "enex":
		return []byte(formatEvernote(d, time.Now()))
	case "markdown":
		return []byte(formatMarkdownKanban(d, want["people"]))
	case "opml":
		return []byte(formatOpml(d, want["people"]))
	case "todotxt":
		return []byte(formatTodoTxt(d, want))
	case "taskwarrior":
		return []byte(formatTaskwarrior(d, want["people"]))
	case "zenkit":
		return formatZenkit(d)
	case "nullboard":
		return []byte(formatNullboard(d, time.Now(), want["people"]))
	case "obsidian":
		return []byte(formatObsidianKanban(d, want["people"]))
	case "orgmode":
		return []byte(formatOrgMode(d, want["people"]))
	case "kanri":
		return formatKanri(d, time.Now(), want["people"])
	case "leo":
		return []byte(formatLeo(d, want["people"]))
	case "meistertask":
		return []byte(formatMeisterTaskCsv(d))
	case "todoist":
		return []byte(formatTodoistCsv(d))
	case "linear":
		return []byte(formatLinearCsv(d))
	case "ticktick":
		return []byte(tickTickCsv(d, time.Now(), want["people"]))
	case "clickup":
		return []byte(formatClickUpCsv(d))
	case "pivotal":
		return []byte(formatPivotalCsv(d))
	case "quire":
		return []byte(formatQuireCsv(d))
	case "redmine":
		return []byte(formatRedmineCsv(d))
	case "azuredevops":
		return []byte(formatAzureDevOpsCSV(d))
	case "mslists":
		return []byte(formatMicrosoftListsCSV(d))
	case "notion":
		return []byte(formatNotionCsv(d))
	case "wrike":
		out, _ := wrikeWorkbook(formatWrikeRows(d, s.boardRuleParts(ctx, b.ID)))
		return out
	case "teamwork":
		out, _ := teamworkWorkbook(formatTeamworkSheet(d))
		return out
	case "monday":
		out, _ := sheetsWorkbook(formatMondaySheets(d))
		return out
	case "businessmap":
		out, _ := sheetsWorkbook(formatBusinessmapSheets(d))
		return out
	case "planner":
		out, _ := plannerWorkbook(formatPlannerRows(d, time.Now()))
		return out
	case "vikunja":
		return vikunjaArchive(formatVikunja(d, time.Now()))
	case "wrikeworkflow":
		return jsJSON(formatWrikeWorkflow(d, s.boardRuleParts(ctx, b.ID)), "")
	case "superproductivity":
		return []byte(formatSuperProductivity(d, time.Now().UnixMilli(), want["people"]))
	case "tasksorg":
		return jsJSON(formatTasksOrgBackup(d, time.Now(), want["people"]), "")
	case "focalboard":
		return []byte(formatFocalboard(d, time.Now().UnixMilli()))
	case "taiga":
		return jsJSON(formatTaiga(d, time.Now()), "")
	}
	if f := apiFormatters[format]; f != nil {
		return jsJSON(f(d), "")
	}
	return nil
}

func pruneExternalScope(d *extBoard, scope exportScope) {
	cardIDs, lists, lanes := map[string]bool{}, map[string]bool{}, map[string]bool{}
	labels := map[string]bool{}
	for _, item := range d.Items {
		cardIDs[item.CardID], lists[item.ListID], lanes[item.SwimlaneID] = true, true, true
		for _, id := range item.LabelIDs {
			labels[id] = true
		}
	}
	for i := range d.Items {
		item := &d.Items[i]
		if !cardIDs[item.ParentCardID] {
			item.ParentCardID = ""
		}
		item.Dependencies = slices.DeleteFunc(item.Dependencies, func(dep extDependency) bool {
			return !cardIDs[dep.CardID]
		})
	}
	d.Board.Labels = slices.DeleteFunc(slices.Clone(d.Board.Labels), func(label Label) bool { return !labels[label.ID] })
	d.Lists = slices.DeleteFunc(d.Lists, func(row extNamed) bool { return row.ID != scope.ListID && !lists[row.ID] })
	d.Swimlanes = slices.DeleteFunc(d.Swimlanes, func(row extNamed) bool { return row.ID != scope.SwimlaneID && !lanes[row.ID] })
}

func (s *Server) exportFormatRoutes(m *http.ServeMux) {
	for f := range externalFormats {
		handler := s.apiExportFormat(f)
		if f == "trellozip" {
			handler = s.apiExportTrelloZip
		}
		m.HandleFunc("GET /api/boards/{board}/export/"+f, s.exportable(handler))
	}
}

// exportTool is one of the other tools' exports in the board's Export
// pop-over, as WeKan's exportScope.js lists it.
type exportTool struct{ Key, Label, Icon string }

// exportTools are WeKan's, in its order with its labels and icons: the ones
// Weddy writes (TestExportMenuOffersEveryFormat keeps the two in step).
var exportTools = func() []exportTool {
	all := []exportTool{{"kanboard", "Kanboard", "fa-upload"}, {"markdown", "Markdown", "fa-file-text-o"}, {"leo", "Leo", "fa-sitemap"},
		{"opml", "OPML", "fa-indent"}, {"mbox", "Mail (mbox)", "fa-envelope-o"}, {"enex", "Evernote (.enex)", "fa-sticky-note"}, {"orgmode", "Org mode", "fa-list-alt"}, {"todotxt", "todo.txt", "fa-list-ul"},
		{"taskwarrior", "Taskwarrior", "fa-terminal"}, {"focalboard", "Focalboard", "fa-th-large"}, {"todoist", "Todoist", "fa-check-square-o"},
		{"planner", "Microsoft Planner", "fa-th-list"}, {"meistertask", "MeisterTask", "fa-tasks"}, {"obsidian", "Obsidian Kanban", "fa-diamond"},
		{"linear", "Linear", "fa-bars"}, {"ticktick", "TickTick", "fa-check-circle-o"}, {"clickup", "ClickUp", "fa-check-square"},
		{"nullboard", "Nullboard", "fa-sticky-note-o"}, {"kanri", "Kanri", "fa-columns"}, {"pivotal", "Pivotal Tracker", "fa-flag"},
		{"redmine", "Redmine", "fa-bug"}, {"tasksorg", "Tasks.org", "fa-check-circle-o"}, {"monday", "monday.com", "fa-table"},
		{"superproductivity", "Super Productivity", "fa-check-circle-o"}, {"vikunja", "Vikunja", "fa-file-archive-o"},
		{"wrike", "Wrike", "fa-table"}, {"wrikeworkflow", "Wrike workflow", "fa-sitemap"}, {"teamwork", "Teamwork.com", "fa-table"},
		{"businessmap", "Businessmap (Kanbanize)", "fa-table"}, {"quire", "Quire", "fa-sitemap"}, {"notion", "Notion", "fa-table"},
		{"trello", "Trello", "fa-upload"}, {"trellozip", "Trello (.zip)", "fa-upload"}, {"jira", "Jira", "fa-upload"}, {"deck", "NextCloud Deck", "fa-upload"},
		{"openproject", "OpenProject", "fa-upload"}, {"github", "GitHub", "fa-upload"}, {"gitlab", "GitLab", "fa-upload"},
		{"gitea", "Gitea", "fa-upload"}, {"forgejo", "Forgejo", "fa-upload"}, {"asana", "Asana", "fa-upload"},
		{"zenkit", "Zenkit", "fa-upload"}, {"taiga", "Taiga", "fa-upload"},
		{"azuredevops", "Azure DevOps Boards", "fa-th-list"}, {"mslists", "Microsoft Lists", "fa-list"}}
	var out []exportTool
	for _, t := range all {
		if _, ok := externalFormats[t.Key]; ok {
			out = append(out, t)
		}
	}
	return out
}()

var scopedExportTools = slices.DeleteFunc(slices.Clone(exportTools), func(tool exportTool) bool {
	return !supportsExternalScope(tool.Key)
})

func supportsExternalScope(format string) bool {
	return format != "trello" && format != "trellozip" && format != "wrikeworkflow"
}

// exportContentType is a format's type: text with its charset, a workbook as it is.
func exportContentType(ext [2]string) string {
	if ext[0] == "xlsx" || ext[0] == "zip" {
		return ext[1]
	}
	return ext[1] + "; charset=utf-8"
}

func (s *Server) apiExportFormat(format string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _, ok := s.exportReader(w, r, false)
		if !ok {
			return
		}
		u, valid := s.exportUser(r)
		if !valid {
			apiError(w, http.StatusUnauthorized, "Invalid token")
			return
		}
		query := r.URL.Query()
		scope := exportScopeOf(query)
		if query.Has("checklistId") || (query.Has("cardId") && scope.CardID == "") ||
			(query.Has("listId") && scope.ListID == "") || (query.Has("swimlaneId") && scope.SwimlaneID == "") ||
			(scope.scoped() && !supportsExternalScope(format)) {
			apiError(w, http.StatusBadRequest, "Invalid export scope")
			return
		}
		ext := externalFormats[format]
		w.Header().Set("Content-Type", exportContentType(ext))
		w.Header().Set("Content-Disposition", `attachment; filename="export-board-`+b.ID+`.`+ext[0]+`"`)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(s.externalExport(r.Context(), b, u, format, exportWanted(query.Get("fields")), scope, query.Get("archived") == "true"))
	}
}
