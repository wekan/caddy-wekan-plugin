package web

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// An import from another tool, as Node.js WeKan's models/kanboardCreator.js
// makes it: each tool's parser (import_parsers*.go, as WeKan's
// externalParsers.js) gives one "Kanboard shape" document - board, columns,
// swimlanes, tasks - and importGeneral writes it: the board and its labels
// from the tasks' tags, the swimlanes and lists in order with their WIP
// limits, a card per task with what importedTaskPlan decides (import_plan.go),
// its checklists and comments, the board's custom fields, and then the
// parent and dependency links between the import's own cards.
//
// The file's people are placeholder users, or with "me" the person
// importing; Weddy has no members-mapping step yet. Activities are written
// as WeKan's .direct inserts, without rules or notifications for an import.

// jsLookup is o[k] and whether o has the key - JavaScript's undefined is a
// missing key, which JSON.stringify leaves out; null is kept.
func jsLookup(o any, k string) (any, bool) {
	obj, ok := o.(jsObject)
	if !ok {
		return nil, false
	}
	for _, kv := range obj {
		if kv.Key == k {
			return kv.Value, true
		}
	}
	return nil, false
}

// setDefined sets k when the value is defined, as a spread of a source's
// property does.
func (o *jsObject) setDefined(k string, v any, defined bool) {
	if defined {
		o.set(k, v)
	}
}

// jsOr is a || b.
func jsOr(vs ...any) any {
	for _, v := range vs {
		if jsTruthy(v) {
			return v
		}
	}
	if len(vs) == 0 {
		return nil
	}
	return vs[len(vs)-1]
}

// allowedColors are WeKan's ALLOWED_COLORS (config/const.js): its card and
// label colors.
var allowedColors = append([]string{"white"}, labelPalette...)

const importStoryPointsField = "Story points"

type generalImport struct {
	scopedSnapshotUnit string
	omitScrum          bool
	jiraEstimateField  string
	releases           map[string]string
	// losses are the creator's own, beside the parser's: fields, watchers,
	// attachments and links that did not come over (WeKan's this.losses).
	losses        []any
	s             *Server
	ctx           context.Context
	u             *User
	source        string
	now           time.Time
	members       map[string]string
	lists         map[string]string
	order         []string // list names in order
	lanes         map[string]string
	laneIDs       []string
	sprints       map[string]string
	auth          *importAttachmentAuth // the sign-in for the files
	deckColumnIDs []string
}

func importTasks(doc any) []any {
	if a, ok := doc.([]any); ok {
		return a
	}
	tasks, _ := jsGet(doc, "tasks").([]any)
	return tasks
}

func importNames(doc any, key string, nameKeys []string, taskKeys []string, fallback string) []string {
	if list, ok := jsGet(doc, key).([]any); ok && len(list) > 0 {
		var out []string
		for _, c := range list {
			if n, ok := jsOr(jsGet(c, nameKeys[0]), jsGet(c, nameKeys[1])).(string); ok && n != "" {
				out = append(out, n)
			}
		}
		return out
	}
	var out []string
	for _, t := range importTasks(doc) {
		n, _ := jsOr(jsGet(t, taskKeys[0]), jsGet(t, taskKeys[1]), fallback).(string)
		if n != "" && !contains(out, n) {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return []string{fallback}
	}
	return out
}

// columnLimit is _columnLimit: wip_limit or Kanboard's task_limit, a whole
// number above 0.
func columnLimit(doc any, name string) int {
	list, _ := jsGet(doc, "columns").([]any)
	for _, c := range list {
		if jsOr(jsGet(c, "title"), jsGet(c, "name")) != name {
			continue
		}
		v, ok := jsLookup(c, "wip_limit")
		if !ok || v == nil {
			v = jsGet(c, "task_limit")
		}
		// A whole number, at most what an int holds on every platform: a
		// larger one is no limit anybody set, and is not converted.
		if n, ok := jsToNumber(v); ok && n > 0 && n <= math.MaxInt32 && n == math.Trunc(n) {
			return int(n)
		}
		return 0
	}
	return 0
}

// importGeneral is KanboardCreator.create for one parsed document.
func (s *Server) importGeneral(ctx context.Context, u *User, doc any, source string, people importPeopleOptions) (*Board, error) {
	if importWorkbookSources[source] || source == "mslists" || source == "azuredevops" || source == "todoist" || source == "meistertask" || source == "quire" || source == "redmine" || source == "clickup" || source == "ticktick" || source == "notion" || source == "focalboard" || source == "zenkit" || source == "superproductivity" || source == "tasksorg" || source == "kanboard" || source == "deck" || source == "vikunja" || source == "github" || source == "gitea" || source == "forgejo" {
		if workbook, ok := doc.(jsObject); ok {
			planning := textPlanning{sprintSeen: map[string]bool{}, releaseSeen: map[string]bool{}}
			tasks := importTasks(workbook)
			for index, raw := range tasks {
				task, ok := raw.(jsObject)
				if !ok {
					continue
				}
				description := strOf(jsGet(task, "description"))
				var kept []string
				for _, line := range jsLines(description) {
					if !planning.readLine(line, &task) {
						kept = append(kept, line)
					}
				}
				task.set("description", strings.Join(kept, "\n"))
				tasks[index] = task
			}
			planning.addTo(&workbook, source)
			doc = workbook
		}
	}
	if _, ok := doc.(jsObject); !ok {
		if _, isArr := doc.([]any); !isArr {
			return nil, errors.New("error-json-schema")
		}
	}
	if err := s.mayCreateBoard(ctx, u, "board", "import:"+source); err != nil {
		return nil, err
	}
	g := &generalImport{omitScrum: people.OmitScrum, s: s, ctx: ctx, u: u, source: source, now: time.Now().UTC(), lists: map[string]string{}, lanes: map[string]string{}, auth: people.Auth}
	tasks := importTasks(doc)
	// "me": every person of the file is the person importing; otherwise each
	// becomes a placeholder user (import_placeholders.go).
	g.members = map[string]string{}
	var placeholders []string
	if importMembersMode(people.Mode) == "me" {
		for _, p := range importedPeople(tasks) {
			g.members[p] = u.ID
		}
	} else {
		// "map": the people the page mapped to existing users; the rest, and
		// everyone with "placeholder", become placeholder users.
		for key, id := range s.validImportMapping(ctx, people.Mapping) {
			g.members[key] = id
		}
		placeholders = s.importPlaceholders(ctx, importPeople(tasks), g.members, source)
	}
	title, _ := jsOr(jsGet(jsGet(doc, "board"), "name"), jsGet(jsGet(doc, "board"), "title")).(string)
	if title == "" {
		title = "Imported Kanboard Board " + g.now.Format(time.RFC1123)
	}
	b, err := s.insertBoard(ctx, u, title, "board", s.boardPermission(ctx, "private", "import:"+source))
	if err != nil {
		return nil, err
	}
	if err := s.addPlaceholderMembers(ctx, b.ID, placeholders); err != nil {
		return nil, err
	}
	// The tasks' tags as the board's labels, black unless the source gives
	// a color - on the tag, or in label_colors.
	sourceColors, _ := jsGet(doc, "label_colors").(jsObject)
	b.Labels = nil
	labelTasks := tasks
	labelKey := "jira_board_labels"
	if source == "openproject" {
		labelKey = "boardLabels"
	}
	if labels, ok := jsGet(doc, labelKey).([]any); (source == "openproject" || source == "jira") && ok {
		tags := []any{}
		for _, label := range labels {
			if name := strOf(jsGet(label, "name")); strings.TrimSpace(name) != "" {
				tags = append(tags, jsObject{{"name", name}, {"color", jsGet(label, "color")}})
			}
		}
		labelTasks = append([]any{jsObject{{"tags", tags}}}, tasks...)
	}
	components := map[string]any{}
	if records, ok := jsGet(doc, "jira_components").([]any); source == "jira" && ok {
		tags := []any{}
		for _, record := range records {
			name := strings.TrimSpace(strOf(jsGet(record, "name")))
			if _, seen := components[name]; name != "" && !seen {
				components[name] = record
				tags = append(tags, name)
			}
		}
		labelTasks = append(labelTasks, jsObject{{"tags", tags}})
	}
	componentUsers := s.validImportMapping(ctx, people.Mapping)
	if importMembersMode(people.Mode) == "me" {
		if records, ok := jsGet(doc, "jira_components").([]any); ok {
			for _, person := range jiraComponentPeople(records) {
				componentUsers[strOf(jsGet(person, "key"))] = u.ID
			}
		}
	}
	for _, l := range planImportedLabels(labelTasks, allowedColors) {
		color := l.Color
		if named, ok := jsGet(sourceColors, l.Name).(string); ok && color == "black" && contains(allowedColors, named) {
			color = named
		}
		component := readJiraComponent(components[l.Name])
		component.mapPeople(components[l.Name], false, componentUsers)
		b.Labels = append(b.Labels, Label{ID: randomString(idAlphabet, 6), Color: color, Name: l.Name, JiraComponent: component})
	}
	if b.Labels == nil {
		b.Labels = []Label{}
	}
	boardFields := bson.M{"labels": b.Labels}
	for key, field := range map[string]string{"jiraProjectCategory": "jira_project_category", "jiraProjectIdentity": "jira_project_identity"} {
		if value, ok := jsGet(doc, field).(jsObject); ok {
			boardFields[key] = plainJiraProject(value)
		}
	}
	if statuses, ok := jsGet(doc, "jira_project_statuses").([]any); source == "jira" && !people.OmitScrum && ok {
		boardFields["jiraProjectStatuses"] = jiraStatusCatalogDocuments(statuses)
	}
	if settings, ok := jsGet(doc, "jira_board_settings").(jsObject); source == "jira" && ok {
		for _, field := range settings {
			if field.Key != "commitmentList" {
				boardFields[field.Key] = field.Value
			}
		}
	}
	if description, ok := jsGet(jsGet(doc, "board"), "description").(string); source == "openproject" && ok {
		boardFields["description"] = description
	}
	if _, err := s.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": boardFields}); err != nil {
		return nil, err
	}
	_, _ = s.db.Collection("activities").InsertOne(ctx, bson.M{"_id": randomID(), "activityType": "importBoard", "boardId": b.ID, // inserted, not a filter
		"createdAt": g.now, "source": bson.M{"id": b.ID, "system": "Kanboard"}, "userId": u.ID})
	containerColors := func(key string) map[string]string {
		colors := map[string]string{}
		if source == "openproject" || source == "jira" {
			if rows, ok := jsGet(doc, key).([]any); ok {
				for _, row := range rows {
					title := strOf(jsGet(row, "title"))
					if color := importedColor(jsGet(row, "color"), allowedColors); title != "" && color != "" {
						colors[title] = color
					}
				}
			}
		}
		return colors
	}
	laneColors := containerColors("openproject_swimlane_colors")
	if source == "openproject" {
		lanes, _ := jsGet(doc, "swimlanes").([]any)
		for _, lane := range lanes {
			laneColors[strOf(jsGet(lane, "name"))] = strOf(jsGet(lane, "color"))
		}
	}
	for n, name := range importNames(doc, "swimlanes", []string{"name", "title"}, []string{"swimlane_name", "swimlane"}, "Default") {
		id := randomID()
		lane := bson.M{"_id": id, "archived": false, "boardId": b.ID, // inserted, not a filter
			"createdAt": g.now, "title": name, "sort": float64(n), "type": "swimlane"}
		if color := laneColors[name]; color != "" {
			lane["color"] = color
		}
		if _, err := s.db.Collection("swimlanes").InsertOne(ctx, lane); err != nil {
			return nil, err
		}
		if _, dup := g.lanes[name]; !dup {
			g.lanes[name] = id
		}
		g.laneIDs = append(g.laneIDs, id)
	}
	columns := importNames(doc, "columns", []string{"title", "name"}, []string{"column_name", "column"}, "Imported")
	sectionTitles := map[string]string{}
	if source == "asana" {
		columns = nil
		for _, task := range tasks {
			key := strOf(jsGet(task, "asana_section"))
			if _, exists := sectionTitles[key]; !exists {
				columns = append(columns, key)
				sectionTitles[key] = strOf(jsGet(task, "column_name"))
			}
		}
		if len(columns) == 0 {
			columns = []string{"Imported"}
		}
	}
	jiraCategories := map[string]string{}
	if source == "jira" && !people.OmitScrum {
		sourceColumns, _ := jsGet(doc, "columns").([]any)
		for _, column := range sourceColumns {
			jiraCategories[strOf(jsGet(column, "title"))] = strOf(jsGet(column, "jira_category"))
		}
	}
	listColors := containerColors("openproject_list_colors")
	cardListColors := map[string]bool{}
	if rows, ok := jsGet(doc, "openproject_list_colors").([]any); (source == "openproject" || source == "jira") && ok {
		for _, row := range rows {
			if inherit, present := jsGet(row, "cardsUseListColor").(bool); present {
				cardListColors[strOf(jsGet(row, "title"))] = inherit
			}
		}
	}
	listLimits := map[string]bson.M{}
	if rows, ok := jsGet(doc, "openproject_list_limits").([]any); (source == "openproject" || source == "jira") && ok {
		for _, row := range rows {
			title := strOf(jsGet(row, "title"))
			value, ok := jsGet(row, "value").(float64)
			if title != "" && ok && value >= 1 && value <= 9007199254740991 {
				listLimits[title] = bson.M{"value": value, "enabled": jsGet(row, "enabled") == true, "soft": jsGet(row, "soft") == true}
			}
		}
	}
	if source == "openproject" {
		entries, _ := jsGet(doc, "columns").([]any)
		for _, entry := range entries {
			title := strOf(jsGet(entry, "title"))
			listColors[title] = strOf(jsGet(entry, "color"))
			if inherit, ok := jsGet(entry, "cardsUseListColor").(bool); ok {
				cardListColors[title] = inherit
			}
			if limit, ok := jsGet(entry, "wipLimit").(jsObject); ok {
				listLimits[title] = bson.M{"value": jsGet(limit, "value"), "enabled": jsGet(limit, "enabled"), "soft": jsGet(limit, "soft")}
			}
		}
	}
	listFlow := map[string]bson.M{}
	if rows, ok := jsGet(doc, "jira_list_flow").([]any); source == "jira" && ok {
		for _, row := range rows {
			settings := bson.M{}
			if policy := jsTrim(strOf(jsGet(row, "policy"))); policy != "" && len(policy) <= 10000 && !strings.ContainsRune(policy, 0) {
				settings["policy"] = policy
			}
			if split, ok := jsGet(row, "split").(bool); ok {
				settings["split"] = split
			}
			listFlow[strOf(jsGet(row, "title"))] = settings
		}
	}
	archivedLists, _ := jsGet(doc, "jira_archived_lists").([]string)
	for n, name := range columns {
		id := randomID()
		list := bson.M{"_id": id, "archived": false, "boardId": b.ID, "createdAt": g.now, "title": name, "sort": float64(n), // inserted, not a filter
			"type": "list", "swimlaneId": ""}
		if title, ok := sectionTitles[name]; ok {
			list["title"] = title
		}
		if color := listColors[name]; color != "" {
			list["color"] = color
		}
		if inherit, present := cardListColors[name]; present && (source == "openproject" || listColors[name] != "") {
			list["cardsUseListColor"] = inherit
		}
		if limit := listLimits[name]; limit != nil {
			list["wipLimit"] = limit
		} else if limit := columnLimit(doc, name); limit > 0 {
			list["wipLimit"] = bson.M{"value": limit, "enabled": true, "soft": false}
		}
		for key, value := range listFlow[name] {
			list[key] = value
		}
		if category := jiraCategories[name]; category != "" {
			list["scrum"] = bson.M{"category": category}
		}
		if source == "jira" && slices.Contains(archivedLists, name) {
			list["archived"] = true
			list["archivedAt"] = g.now
		}
		resetCopiedListSync(list)
		if _, err := s.db.Collection("lists").InsertOne(ctx, list); err != nil {
			return nil, err
		}
		if source == "deck" {
			g.deckColumnIDs = append(g.deckColumnIDs, id)
		}
		if _, dup := g.lists[name]; !dup {
			g.lists[name] = id
			g.order = append(g.order, id)
		}
	}
	if !people.OmitScrum && (source == "asana" || source == "taiga" || source == "jira" || source == "openproject" || source == "gitlab" || source == "pivotal" || source == "linear" || source == "todotxt" || source == "markdown" || source == "obsidian" || source == "orgmode" || source == "opml" || source == "leo" || source == "nullboard" || source == "kanri" || source == "taskwarrior" || importWorkbookSources[source] || source == "mslists" || source == "azuredevops" || source == "todoist" || source == "meistertask" || source == "quire" || source == "redmine" || source == "clickup" || source == "ticktick" || source == "notion" || source == "focalboard" || source == "zenkit" || source == "superproductivity" || source == "tasksorg" || source == "kanboard" || source == "deck" || source == "vikunja" || source == "github" || source == "gitea" || source == "forgejo" || source == "plane") {
		if err := g.importExternalSprints(b.ID, doc); err != nil {
			return nil, err
		}
	}
	if source == "jira" {
		title := strOf(jsGet(jsGet(doc, "jira_board_settings"), "commitmentList"))
		if id := g.lists[title]; title != "" && id != "" {
			if _, err := s.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"commitmentListId": id}}); err != nil {
				return nil, err
			}
		}
	}
	if !people.OmitScrum && (source == "jira") {
		if err := g.importJiraEstimate(b.ID, jsGet(doc, "jira_estimate_mapping")); err != nil {
			return nil, err
		}
	}
	if !people.OmitScrum && (source == "taiga" || source == "pivotal" || source == "jira" || source == "openproject" || source == "gitlab" || source == "asana" || source == "linear" || source == "todotxt" || source == "markdown" || source == "obsidian" || source == "orgmode" || source == "opml" || source == "leo" || source == "nullboard" || source == "kanri" || source == "taskwarrior" || importWorkbookSources[source] || source == "mslists" || source == "azuredevops" || source == "todoist" || source == "meistertask" || source == "quire" || source == "redmine" || source == "clickup" || source == "ticktick" || source == "notion" || source == "focalboard" || source == "zenkit" || source == "superproductivity" || source == "tasksorg" || source == "kanboard" || source == "deck" || source == "vikunja" || source == "github" || source == "gitea" || source == "forgejo" || source == "plane") {
		if err := g.importExternalReleases(b.ID, doc); err != nil {
			return nil, err
		}
	}
	if err := g.cards(b, tasks, columns, doc); err != nil {
		return nil, err
	}
	unsupported, _ := jsGet(doc, "unsupported").([]any)
	warnings, _ := jsGet(doc, "warnings").([]any)
	planningLosses, _ := jsGet(doc, source+"_planning_losses").([]any)
	if !people.OmitScrum {
		g.losses = append(g.losses, planningLosses...)
	}
	boardTitle, _ := jsOr(jsGet(jsGet(doc, "board"), "name"), jsGet(jsGet(doc, "board"), "title")).(string)
	s.recordImportLosses(ctx, source, warnings, append(append([]any{}, unsupported...), g.losses...), b.ID, boardTitle, u.ID)
	s.hub.publish(b.ID, "board-changed")
	return b, nil
}

// importedPeople are the keys the task plan looks people up by: owners,
// assignees and watchers as they are, comment authors trimmed.
func importedPeople(tasks []any) []string {
	var out []string
	add := func(k string, ok bool) {
		if ok && k != "" && !contains(out, k) {
			out = append(out, k)
		}
	}
	for _, t := range tasks {
		add(importKey(jsOr(jsGet(t, "owner_id"), jsGet(t, "owner_username"), jsGet(t, "owner_name"))))
		for _, f := range []string{"assignees", "watchers"} {
			list, _ := jsGet(t, f).([]any)
			for _, k := range list {
				add(importKey(k))
			}
		}
		for _, checklist := range importedChecklists(jsGet(t, "checklists"), false) {
			for _, item := range checklist.Items {
				add(item.Assignee, item.Assignee != "")
			}
		}
		comments, _ := jsGet(t, "comments").([]any)
		for _, c := range comments {
			k := jsTrim(importText(jsGet(c, "author")))
			add(k, k != "")
		}
		logs, _ := jsGet(t, "jira_worklogs").([]jiraWorklog)
		for _, log := range logs {
			add(log.author, log.author != "")
		}
	}
	return out
}

func (s *Server) storeImportedCommentReactions(ctx context.Context, boardID, cardID, commentID string, rows []any, members map[string]string, fallback string) error {
	reactions := bson.A{}
	seen := map[rune]bool{}
	for _, row := range rows {
		emoji := []rune(strOf(jsGet(row, "emoji")))
		authors, _ := jsGet(row, "authors").([]any)
		if len(emoji) != 1 || emoji[0] < 128 || len(authors) == 0 || seen[emoji[0]] {
			continue
		}
		ids := []string{}
		for _, author := range authors {
			name := strOf(author)
			if name == "" {
				continue
			}
			id := members[name]
			if id == "" {
				id = fallback
			}
			if id != "" && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			seen[emoji[0]] = true
			reactions = append(reactions, bson.M{"reactionCodepoint": "&#" + strconv.Itoa(int(emoji[0])) + ";", "userIds": ids})
		}
	}
	if len(reactions) == 0 {
		return nil
	}
	_, err := s.db.Collection("card_comment_reactions").InsertOne(ctx, bson.M{"_id": randomID(),
		"boardId": boardID, "cardId": cardID, "cardCommentId": commentID, "reactions": reactions})
	return err
}

func (g *generalImport) cards(b *Board, tasks []any, columns []string, doc any) error {
	mapStoryPoints := jsGet(doc, g.source+"_story_points") == true && !((g.source == "pivotal" || g.source == "taiga") && g.omitScrum)
	s, ctx := g.s, g.ctx
	fields := importedFieldDefinitions(tasks, doc)
	for _, u := range fields.Unsupported {
		g.losses = append(g.losses, importUnsupportedObj(u.Path, u.Reason))
	}
	fieldIDs := map[string]string{}
	var sourceUpdatedID string
	if g.source == "openproject" {
		for _, task := range tasks {
			if jsGet(task, "openProjectOriginalUpdated") == nil {
				continue
			}
			sourceUpdatedID = randomID()
			if _, err := s.db.Collection("customFields").InsertOne(ctx, bson.M{
				"_id": sourceUpdatedID, "boardIds": bson.A{b.ID}, "name": "OpenProject last updated", "type": "text",
			}); err != nil {
				return err
			}
			break
		}
	}
	storyPointsID := ""
	for _, f := range fields.Fields {
		id := randomID()
		settings := f.settings()
		if g.source == "jira" && f.Type == "number" {
			for _, estimate := range jiraImportTimeEstimates {
				if f.Name == estimate.name {
					settings["jiraTimeField"] = estimate.kind
				}
			}
		}
		if _, err := s.db.Collection("customFields").InsertOne(ctx, bson.M{"_id": id, "boardIds": bson.A{b.ID}, "name": f.Name, // inserted, not a filter
			"type": f.Type, "settings": settings, "showOnCard": false, "automaticallyOnCard": false, "alwaysOnCard": false,
			"showLabelOnMiniCard": false, "createdAt": g.now}); err != nil {
			return err
		}
		fieldIDs[f.Name] = id
		if mapStoryPoints && f.Name == importStoryPointsField && f.Type == "number" {
			storyPointsID = id
		}
	}
	if storyPointsID != "" {
		if _, err := s.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": eq(b.ID)}, bson.M{"$set": bson.M{
			"scrum.estimateSource": "customField", "scrum.estimateCustomFieldId": storyPointsID, "scrum.estimateUnit": "points",
		}}); err != nil {
			return err
		}
	} else if mapStoryPoints {
		g.losses = append(g.losses, importUnsupportedObj("/custom_fields", "the imported Story points field is unavailable as a numeric Scrum estimate"))
	}
	cardIDs := make([]string, len(tasks))
	for n, task := range tasks {
		column, _ := jsOr(jsGet(task, "column_name"), jsGet(task, "column")).(string)
		if g.source == "asana" {
			column = strOf(jsGet(task, "asana_section"))
		}
		if column == "" && len(columns) > 0 {
			column = columns[0]
		}
		lane, _ := jsOr(jsGet(task, "swimlane_name"), jsGet(task, "swimlane"), "Default").(string)
		plan := planImportedTask(task, g.members, allowedColors, []string{g.u.ID})
		if plan.UnwatchedCount > 0 {
			g.losses = append(g.losses, importUnsupportedObj("/tasks/"+strconv.Itoa(n)+"/watchers",
				strconv.Itoa(plan.UnwatchedCount)+" watcher(s) are not members of this board and do not watch the card"))
		}
		card := bson.M{"_id": randomID(), "boardId": b.ID, "dateLastActivity": g.now, "sort": float64(n), "userId": g.u.ID, // inserted, not a filter
			"labelIds": bson.A{}, "type": "cardType-card"}
		for _, kv := range plan.Card {
			if d, ok := kv.Value.(jsDate); ok {
				card[kv.Key] = time.Time(d)
			} else {
				card[kv.Key] = kv.Value
			}
		}
		if g.source == "openproject" {
			for _, key := range []string{"members", "assignees"} {
				if _, exists := card[key]; !exists {
					card[key] = bson.A{}
				}
			}
		}
		if g.source == "openproject" || g.source == "asana" || g.source == "pivotal" {
			if complete, ok := jsGet(task, "due_complete").(bool); ok {
				card["dueComplete"] = complete
			}
		}
		if g.source == "jira" {
			if complete, ok := jsGet(task, "due_complete").(bool); ok && complete {
				card["dueComplete"] = true
			}
			for _, key := range []string{"jiraSourceStatus", "jiraSourcePriority"} {
				if value := jsGet(task, key); value != nil {
					card[key] = value
				}
			}
		}
		if g.source == "ticktick" || g.source == "taskwarrior" || g.source == "obsidian" || g.source == "orgmode" || g.source == "todoist" {
			switch interval := jsGet(task, "recurrence"); interval {
			case "daily", "weekly", "monthly":
				card["recurrenceInterval"], card["lastRecurrenceAt"] = interval, g.now
			}
		}
		if _, ok := card["createdAt"]; !ok {
			card["createdAt"] = g.now
		}
		card["listId"] = g.lists[column]
		if g.source == "deck" {
			if index, ok := jsGet(task, "_deckColumn").(int); ok && index >= 0 && index < len(g.deckColumnIDs) {
				card["listId"] = g.deckColumnIDs[index]
			}
		}
		if card["listId"] == "" && len(g.order) > 0 {
			card["listId"] = g.order[0]
		}
		card["swimlaneId"] = g.lanes[lane]
		if card["swimlaneId"] == "" && len(g.laneIDs) > 0 {
			card["swimlaneId"] = g.laneIDs[0]
		}
		if card["archived"] == true && card["archivedAt"] == nil {
			card["archivedAt"] = g.now
		}
		tags, _ := jsGet(task, "tags").([]any)
		for _, t := range tags {
			name, ok := t.(string)
			if !ok {
				name, _ = jsGet(t, "name").(string)
			}
			for _, l := range b.Labels {
				if name != "" && l.Name == name {
					card["labelIds"] = append(card["labelIds"].(bson.A), l.ID)
					break
				}
			}
		}
		if len(plan.MemberIDs) > 0 {
			card["members"] = plan.MemberIDs
			if g.source == "openproject" {
				card["assignees"] = plan.MemberIDs
			}
		}
		if len(plan.WatcherIDs) > 0 {
			card["watchers"] = plan.WatcherIDs
		}
		values := bson.A{}
		for _, v := range importedCustomFieldValues(task, fields.Fields) {
			value := v.Value
			if date, ok := value.(jsDate); ok {
				value = time.Time(date)
			}
			values = append(values, bson.M{"_id": fieldIDs[v.Name], "value": value}) // inserted, not a filter
		}
		if updated, ok := jsGet(task, "openProjectOriginalUpdated").(string); ok && sourceUpdatedID != "" {
			values = append(values, bson.M{"_id": sourceUpdatedID, "value": updated}) // document, not a filter
		}
		if g.jiraEstimateField != "" {
			if value := jsGet(task, "jira_estimate"); value != nil {
				values = append(values, bson.M{"_id": g.jiraEstimateField, "value": value}) // document, not a filter
			}
		}
		if len(values) > 0 || g.source == "jira" {
			card["customFields"] = values
		}
		if g.source == "jira" && !g.omitScrum {
			scrum := bson.M{}
			if id := g.sprints[strOf(jsGet(task, "jira_sprint"))]; id != "" {
				scrum["sprintId"] = id
			}
			if issueType, ok := jsGet(task, "jira_issue_type").(string); ok {
				scrum["issueType"] = issueType
			}
			if rank, ok := jsGet(task, "jira_backlog_rank").(int); ok {
				scrum["backlogRank"] = rank
			}
			refs, _ := jsGet(task, "jira_release_refs").([]string)
			ids := bson.A{}
			for _, ref := range refs {
				if id := g.releases[ref]; id != "" {
					ids = append(ids, id)
				}
			}
			if len(ids) > 0 {
				scrum["releaseId"] = ids[0]
			}
			if len(ids) > 1 {
				scrum["releaseIds"] = ids
			}
			if len(scrum) > 0 {
				card["scrum"] = scrum
			}
		}
		if g.source == "jira" {
			if modified, ok := importedDate(jsGet(task, "date_modification")); ok {
				card["modifiedAt"] = modified
			}
			if spent, ok := jsGet(task, "spentTime").(float64); ok {
				card["spentTime"] = spent
			}
		}
		if g.source == "openproject" || g.source == "gitlab" || g.source == "linear" {
			sprintKey, releaseKey := "openproject_sprint", "openproject_version"
			switch g.source {
			case "gitlab":
				sprintKey, releaseKey = "gitlab_iteration", "gitlab_milestone"
			case "linear":
				sprintKey, releaseKey = "linear_cycle", "linear_milestone"
			}
			scrum := bson.M{}
			if id := g.sprints[strOf(jsGet(task, sprintKey))]; id != "" {
				scrum["sprintId"] = id
			}
			if id := g.releases[strOf(jsGet(task, releaseKey))]; id != "" {
				scrum["releaseId"] = id
			}
			if sourceIDs, ok := jsGet(task, "openproject_versions").([]string); ok {
				var ids []string
				for _, sourceID := range sourceIDs {
					if id := g.releases[sourceID]; id != "" {
						ids = append(ids, id)
					}
				}
				if len(ids) > 0 {
					scrum["releaseId"] = ids[0]
				}
				if len(ids) > 1 {
					scrum["releaseIds"] = ids
				}
			}
			if rank, ok := jsGet(task, "openproject_rank").(float64); ok {
				scrum["backlogRank"] = rank
			}
			if len(scrum) > 0 {
				card["scrum"] = scrum
			}
		}
		if g.source == "pivotal" || g.source == "todotxt" || g.source == "markdown" || g.source == "obsidian" || g.source == "orgmode" || g.source == "opml" || g.source == "leo" || g.source == "nullboard" || g.source == "kanri" || g.source == "taskwarrior" || importWorkbookSources[g.source] || g.source == "mslists" || g.source == "azuredevops" || g.source == "todoist" || g.source == "meistertask" || g.source == "quire" || g.source == "redmine" || g.source == "clickup" || g.source == "ticktick" || g.source == "notion" || g.source == "focalboard" || g.source == "zenkit" || g.source == "superproductivity" || g.source == "tasksorg" || g.source == "kanboard" || g.source == "deck" || g.source == "vikunja" || g.source == "github" || g.source == "gitea" || g.source == "forgejo" || g.source == "plane" {
			scrum := bson.M{}
			sprintKey := "todotxt_sprint"
			if g.source == "pivotal" {
				sprintKey = "pivotal_iteration"
			}
			if id := g.sprints[strOf(jsGet(task, sprintKey))]; id != "" {
				scrum["sprintId"] = id
			}
			var names []string
			switch values := jsGet(task, "todotxt_releases").(type) {
			case []string:
				names = values
			case []any:
				for _, value := range values {
					if name, ok := value.(string); ok {
						names = append(names, name)
					}
				}
			}
			var ids []string
			for _, name := range names {
				if id := g.releases[name]; id != "" {
					ids = append(ids, id)
				}
			}
			if len(ids) > 0 {
				scrum["releaseId"] = ids[0]
			}
			if len(ids) > 1 {
				scrum["releaseIds"] = ids
			}
			if len(scrum) > 0 {
				card["scrum"] = scrum
			}
		}
		if g.source == "asana" {
			scrum := bson.M{}
			if sprint := g.sprints[strOf(jsGet(task, "asana_sprint"))]; sprint != "" {
				scrum["sprintId"] = sprint
			}
			sourceIDs, _ := jsGet(task, "asana_release_ids").([]any)
			ids := bson.A{}
			for _, sourceID := range sourceIDs {
				if id := g.releases[strOf(sourceID)]; id != "" {
					ids = append(ids, id)
				}
			}
			if len(ids) > 0 {
				if primary := g.releases[strOf(jsGet(task, "asana_primary_release"))]; primary != "" {
					if index := slices.Index(ids, any(primary)); index > 0 {
						copy(ids[1:index+1], ids[:index])
						ids[0] = primary
					}
				}
				scrum["releaseId"] = ids[0]
				if len(ids) > 1 {
					scrum["releaseIds"] = ids
				}
			}
			if len(scrum) > 0 {
				card["scrum"] = scrum
			}
		}
		if (g.source == "taiga" || g.source == "openproject" || g.source == "jira") && jsGet(task, "blocked") == true {
			card["flow"] = bson.M{"blocked": true, "blockedReason": importText(jsGet(task, "blocked_reason"))}
		}
		if g.source == "jira" && card["splitDone"] == true {
			flow := asM(card["flow"])
			flow["splitDoneListId"] = card["listId"]
			card["flow"] = flow
		}
		if g.source == "taiga" && !g.omitScrum {
			scrum := bson.M{}
			refs, _ := jsGet(task, "taiga_release_ids").([]string)
			var ids []string
			for _, ref := range refs {
				if id := g.releases[ref]; id != "" {
					ids = append(ids, id)
				}
			}
			if len(ids) > 0 {
				scrum["releaseId"] = ids[0]
			}
			if len(ids) > 1 {
				scrum["releaseIds"] = ids
			}
			if name, _ := jsGet(task, "taiga_milestone").(string); g.sprints[name] != "" {
				scrum["sprintId"] = g.sprints[name]
			}
			if rank, ok := toFloat(jsGet(task, "taiga_backlog_rank")); ok && rank >= 1 && rank <= 50000 {
				scrum["backlogRank"] = rank
			}
			if len(scrum) > 0 {
				card["scrum"] = scrum
			}
		}
		if _, err := s.db.Collection("cards").InsertOne(ctx, card); err != nil {
			return err
		}
		cardID := card["_id"].(string)
		cardIDs[n] = cardID
		if logs, ok := jsGet(task, "jira_worklogs").([]jiraWorklog); g.source == "jira" && !g.omitScrum && ok {
			total, _ := toFloat(card["spentTime"])
			if err := g.s.storeJiraWorklogs(ctx, b.ID, cardID, logs, total, g.members); err != nil {
				return err
			}
		}
		// The attachments a parser found, downloaded as WeKan's
		// createAttachments does: through the guard, with the import's
		// sign-in; one that cannot be fetched is a loss, never fatal.
		if atts, _ := jsGet(task, "attachments").([]any); len(atts) > 0 {
			g.storeAttachments(b, cardID, n, atts, g.auth)
		}
		// Subtasks of many sources arrive as checklists.
		for _, cl := range plan.Checklists {
			clID := randomID()
			_, _ = s.db.Collection("checklists").InsertOne(ctx, bson.M{"_id": clID, "boardId": b.ID, "cardId": cardID, "title": cl.Title, // inserted, not a filter
				"sort": float64(cl.Sort), "createdAt": g.now})
			for _, it := range cl.Items {
				row := bson.M{"_id": randomID(), "boardId": b.ID, "cardId": cardID, // inserted, not a filter
					"checklistId": clID, "title": it.Title, "sort": float64(it.Sort), "isFinished": it.IsFinished}
				if !it.DueAt.IsZero() {
					row["dueAt"] = it.DueAt
				}
				if id := g.members[it.Assignee]; (g.source == "openproject" || g.source == "jira" || g.source == "todotxt") && id != "" {
					row["assigneeId"] = id
				}
				_, _ = s.db.Collection("checklistItems").InsertOne(ctx, row)
			}
		}
		commentIDs := map[string]string{}
		commentRefs := map[string]int{}
		for _, comment := range plan.Comments {
			if comment.Ref != "" {
				commentRefs[comment.Ref]++
			}
		}
		for ref, count := range commentRefs {
			if count == 1 {
				commentIDs[ref] = randomID()
			}
		}
		for _, c := range plan.Comments {
			at := g.now
			if c.CreatedAt != nil {
				at = time.Time(*c.CreatedAt)
			}
			by := g.u.ID
			if c.UserID != nil {
				by = *c.UserID
			}
			commentID := commentIDs[c.Ref]
			if commentID == "" {
				commentID = randomID()
			}
			row := bson.M{"_id": commentID, "boardId": b.ID, "cardId": cardID, // document, not a filter
				"createdAt": at, "modifiedAt": at, "text": c.Text, "userId": by}
			if parent := commentIDs[c.Parent]; parent != "" && parent != commentID {
				row["parentId"] = parent
			}
			if c.OpenProjectJournal != nil {
				row["openProjectJournal"] = c.OpenProjectJournal
				row["openProjectActivityDetailLengths"] = openProjectJournalLengths(c.OpenProjectJournal["details"].([]string))
			}
			_, _ = s.db.Collection("card_comments").InsertOne(ctx, row)
			if g.source == "openproject" || g.source == "jira" {
				if err := s.storeImportedCommentReactions(ctx, b.ID, cardID, commentID, c.Reactions, g.members, g.u.ID); err != nil {
					return err
				}
			}
			_, _ = s.db.Collection("activities").InsertOne(ctx, bson.M{"_id": randomID(), "activityType": "addComment", "boardId": b.ID, // inserted, not a filter
				"cardId": cardID, "commentId": commentID, "createdAt": at, "userId": by})
		}
	}
	if sprints, ok := jsGet(doc, "jira_closed_sprints").([]jiraClosedSprint); g.source == "jira" && ok {
		if err := g.storeJiraClosedSprints(b.ID, cardIDs, sprints); err != nil {
			return err
		}
	}
	// Parents and dependencies point at cards of this import.
	links := planImportedLinks(tasks)
	for _, u := range links.Unsupported {
		g.losses = append(g.losses, importUnsupportedObj(u.Path, u.Reason))
	}
	for _, p := range links.Parents {
		_, _ = s.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": eq(cardIDs[p.Index])}, bson.M{"$set": bson.M{"parentId": cardIDs[p.Parent]}})
	}
	for _, d := range links.Dependencies {
		var deps bson.A
		for _, x := range d.Deps {
			deps = append(deps, dependency{CardID: cardIDs[x.Target], Type: x.Type, Color: defaultDependencyColor, Icon: defaultDependencyIcon})
		}
		_, _ = s.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": eq(cardIDs[d.Index])}, bson.M{"$set": bson.M{"cardDependencies": deps}})
	}
	return nil
}

// The import's refusals, named so cmd/sync-i18n copies them.
var _ = []string{msg("error-json-malformed"), msg("error-json-schema"), msg("import-too-large"), msg("import-board-instruction-kanboard")}

// importGeneralPage is the import page's one step for another tool's JSON:
// its file or pasted text, parsed by the source's parser and written; the
// new board opens. A file that is not the source's JSON is refused, as
// WeKan's error-json-malformed and error-json-schema.
func (s *Server) importGeneralPage(w http.ResponseWriter, r *http.Request, u *User, source string) {
	limit := importPageLimit(source)
	r.Body = http.MaxBytesReader(w, r.Body, int64(limit)+1<<20)
	data := s.importData(r, u, source)
	fail := func(code string) {
		data["Error"] = code
		s.render(w, r, "import", http.StatusBadRequest, data)
	}
	if source == "markdown" && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			fail("error-json-malformed")
			return
		}
		defer r.MultipartForm.RemoveAll()
		if files := r.MultipartForm.File["markdownFiles"]; len(files) > 0 {
			data["ManyResults"] = s.importMarkdownFiles(r, u, files, limit)
			s.render(w, r, "import", http.StatusOK, data)
			return
		}
	}
	var raw []byte
	if f, _, err := r.FormFile("file"); err == nil {
		defer f.Close()
		raw, err = io.ReadAll(io.LimitReader(f, int64(limit)+1))
		if err != nil || len(raw) > limit {
			fail("error-json-malformed")
			return
		}
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		raw = []byte(r.FormValue("text"))
	}
	input, err := importInputFromRaw(source, raw)
	if err != nil {
		fail(err.Error())
		return
	}
	if doc, ok := input.(jsObject); ok && source == "jira" {
		if field := strings.TrimSpace(r.FormValue("jiraEstimateField")); field != "" {
			doc.set("wekanScrumMapping", jsObject{
				{"estimateFieldId", field},
				{"estimateUnit", strings.TrimSpace(r.FormValue("jiraEstimateUnit"))},
			})
			input = doc
			raw, err = doc.MarshalJSON()
			if err != nil {
				fail("error-json-malformed")
				return
			}
		}
	}
	omitScrum := (source == "gitlab" || source == "jira" || source == "asana" || source == "pivotal" || source == "openproject" || source == "taiga" || source == "linear" || source == "todotxt" || source == "markdown" || source == "obsidian" || source == "orgmode" || source == "opml" || source == "leo" || source == "nullboard" || source == "kanri" || source == "taskwarrior" || importWorkbookSources[source] || source == "mslists" || source == "azuredevops" || source == "todoist" || source == "meistertask" || source == "quire" || source == "redmine" || source == "clickup" || source == "ticktick" || source == "notion" || source == "focalboard" || source == "zenkit" || source == "superproductivity" || source == "tasksorg" || source == "kanboard" || source == "deck" || source == "vikunja" || source == "github" || source == "gitea" || source == "forgejo" || source == "plane") && r.FormValue("scrumSelection") == "1" && r.FormValue("includeScrum") != "1"
	mode := importMembersMode(r.FormValue("membersMode"))
	split := r.FormValue("splitBy") == "swimlane"
	// WeKan's "Import" with "Choose an existing user for each of them": the
	// file's people first, to map; "Import without mapping members" skips it.
	if r.FormValue("skipMapping") != "" {
		if mode != "me" {
			mode = "placeholder"
		}
	} else if mode == "map" {
		parsed, err := s.importParse(r, u, source, input)
		if err == nil {
			if people := importPeople(importTasks(parsed)); len(people) > 0 {
				s.importMappingStep(w, r, u, source, raw, people, split, importAuthOf(r))
				return
			}
		}
	}
	s.importFromPage(w, r, u, source, input, importPeopleOptions{Mode: mode, Split: split, Auth: importAuthOf(r), OmitScrum: omitScrum,
		OmitJiraDates:        r.FormValue("jiraTimingSelection") == "1" && r.FormValue("includeJiraDates") != "1",
		OmitJiraCustomFields: r.FormValue("jiraTimingSelection") == "1" && r.FormValue("includeJiraCustomFields") != "1"}, fail)
}

// importFromPage writes the page's document and opens the new board - or,
// when it left something out, its loss report.
func (s *Server) importFromPage(w http.ResponseWriter, r *http.Request, u *User, source string, input any, people importPeopleOptions, fail func(string)) {
	b, err := s.importInput(r, u, source, input, people)
	if err != nil {
		var me *methodError
		switch {
		case errors.Is(err, errImportTooLarge):
			fail("import-too-large")
		case errors.As(err, &me) && me.Code == "invalid-import-format":
			fail("error-json-schema") // a parser's refusal, as the page has always shown it
		case errors.As(err, &me):
			fail(me.Code)
		default:
			fail("error-json-schema")
		}
		return
	}
	// An import that left something out says so first (WeKan's import page
	// loss report); a complete one opens its board at once.
	if len(s.importReportRows(r.Context(), u, b.ID)) > 0 {
		http.Redirect(w, r, "/import/"+url.PathEscape(source)+"/report?board="+url.QueryEscape(b.ID), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
}

// importParsedFirst are the sources WeKan's importBoard parses before the
// boundary, because cleaning their raw text as markup would break it.
var importParsedFirst = map[string]bool{"leo": true, "opml": true, "vikunja": true, "notion": true, "plane": true, "mslists": true, "azuredevops": true,
	// A workbook's cells are text only once it is opened.
	"planner": true, "monday": true, "wrike": true, "teamwork": true, "businessmap": true, "excel": true}

// storeAttachments is kanboardCreator.js createAttachments.
func (g *generalImport) storeAttachments(b *Board, cardID string, n int, atts []any, auth *importAttachmentAuth) {
	r, _ := http.NewRequestWithContext(g.ctx, http.MethodPost, "/import", nil)
	var c Card
	if g.s.db.Collection("cards").FindOne(g.ctx, bson.M{"_id": eq(cardID)}).Decode(&c) != nil {
		return
	}
	for _, a := range atts {
		name := jsOr(jsStr(jsOr(jsGet(a, "name"), "")), "attachment").(string)
		lost := func(reason string) {
			g.losses = append(g.losses, importUnsupportedObj("/tasks/"+strconv.Itoa(n)+"/attachments", name+": "+reason))
		}
		data, typ, why := g.s.downloadImportAttachment(g.ctx, g.source, a, auth)
		if why != "" {
			lost(why)
			continue
		}
		if typ == "" {
			typ = "application/octet-stream"
		}
		if _, err := g.s.StoreAttachment(r, b, &c, g.u, name, typ, bytes.NewReader(data)); err != nil {
			lost("download failed (" + err.Error() + ")")
		}
	}
}

func jiraStatusCatalogDocuments(statuses []any) []bson.M {
	rows := make([]bson.M, 0, len(statuses))
	for _, status := range statuses {
		row := bson.M{}
		for _, key := range []string{"id", "name", "category", "categoryName", "description", "issueTypeId", "issueTypeName"} {
			if value := jiraComponentValue(status, key); value != nil {
				if _, missing := value.(undefinedValue); !missing {
					row[key] = value
				}
			}
		}
		if len(row) > 0 {
			rows = append(rows, row)
		}
	}
	return rows
}
