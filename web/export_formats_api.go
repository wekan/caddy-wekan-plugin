package web

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The issue trackers' and boards' JSON - NextCloud Deck, Kanboard,
// OpenProject, GitHub, Gitea, Forgejo, GitLab, Trello and Asana - as Node.js
// WeKan's externalExportFormatters.js writes them, key for key, so WeKan's
// importers and theirs read Weddy's export as WeKan's.

var apiFormatters = map[string]func(extBoard) any{
	"deck": formatDeck, "kanboard": formatKanboard, "openproject": formatOpenProject,
	"github": formatGithubLike, "gitea": formatGithubLike, "forgejo": formatGithubLike,
	"gitlab": formatGitlab, "trello": formatTrello, "asana": formatAsana,
}

// checklistEntries is checklistItems(): every checklist's items, in order.
func checklistEntries(i extItem) []extChecklistItem {
	var out []extChecklistItem
	for _, c := range i.Checklists {
		out = append(out, c.Items...)
	}
	return out
}

// people is [owner, ...assignees].filter(has).
func people(i extItem) []string {
	var out []string
	for _, p := range append([]string{i.Owner}, i.Assignees...) {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// --- NextCloud Deck

type deckUID struct {
	UID string `json:"uid"`
}

type deckUser struct {
	Participant deckUID `json:"participant"`
}

type deckComment struct {
	Message          string `json:"message"`
	ActorID          string `json:"actorId,omitempty"`
	CreationDateTime string `json:"creationDateTime,omitempty"`
}

type deckTitle struct {
	Title string `json:"title"`
}

type deckCard struct {
	Title         string        `json:"title"`
	Description   string        `json:"description"`
	Duedate       string        `json:"duedate,omitempty"`
	Timetracking  jsObject      `json:"timetracking,omitempty"`
	Labels        []deckTitle   `json:"labels"`
	CreatedAt     string        `json:"createdAt,omitempty"`
	Done          any           `json:"done,omitempty"`
	AssignedUsers []deckUser    `json:"assignedUsers,omitempty"`
	Owner         *deckUID      `json:"owner,omitempty"`
	Comments      []deckComment `json:"comments,omitempty"`
}

type deckStack struct {
	Title string     `json:"title"`
	Cards []deckCard `json:"cards"`
}

func exportSprintNames(d extBoard) map[string]string {
	names := make(map[string]string, len(d.Sprints))
	for _, sprint := range d.Sprints {
		if id := strOf(sprint["_id"]); id != "" {
			names[id] = strOf(sprint["name"])
		}
	}
	return names
}

func appendExportSprint(description, name string) string {
	if name == "" {
		return description
	}
	if description != "" {
		description += "\n"
	}
	return description + "Sprint: " + name
}

func formatDeck(d extBoard) any {
	type deckBoard struct {
		Title  string      `json:"title"`
		Stacks []deckStack `json:"stacks"`
	}
	out := deckBoard{Title: d.Board.Title, Stacks: []deckStack{}}
	planning := exportTextPlanning(d)
	for _, l := range d.Lists {
		st := deckStack{Title: l.Title, Cards: []deckCard{}}
		for _, i := range d.Items {
			matches := i.ListTitle == l.Title
			if l.ID != "" && i.ListID != "" {
				matches = i.ListID == l.ID
			}
			if !matches {
				continue
			}
			c := deckCard{Title: i.Title, Description: outlineCardBody(i), Duedate: i.DueAt,
				Timetracking: i.Timetracking, Labels: []deckTitle{}, CreatedAt: i.CreatedAt}
			for _, line := range planning(i) {
				if c.Description != "" {
					c.Description += "\n"
				}
				c.Description += line
			}
			if i.EndAt != "" {
				c.Done = i.EndAt
			} else if i.DueComplete {
				c.Done = true
			}
			for _, n := range i.Labels {
				c.Labels = append(c.Labels, deckTitle{Title: n})
			}
			if i.Owner != "" || len(i.Assignees) > 0 {
				c.AssignedUsers = []deckUser{}
				for _, p := range people(i) {
					c.AssignedUsers = append(c.AssignedUsers, deckUser{Participant: deckUID{UID: p}})
				}
			}
			if i.Creator != "" {
				c.Owner = &deckUID{UID: i.Creator}
			}
			for _, cm := range i.Comments {
				c.Comments = append(c.Comments, deckComment{Message: cm.Text, ActorID: cm.Author, CreationDateTime: cm.Date})
			}
			st.Cards = append(st.Cards, c)
		}
		out.Stacks = append(out.Stacks, st)
	}
	return out
}

// --- Kanboard

var kanboardLinkLabel = map[string]string{"related-to": "relates to", "blocks": "blocks", "is-blocked-by": "is blocked by",
	"duplicates": "duplicates", "is-duplicated-by": "is duplicated by", "fixes": "fixes", "is-fixed-by": "is fixed by"}

var kanboardOpposite = map[string]string{"relates to": "relates to", "blocks": "is blocked by", "is blocked by": "blocks",
	"duplicates": "is duplicated by", "is duplicated by": "duplicates", "fixes": "is fixed by", "is fixed by": "fixes",
	"is a child of": "is a parent of", "is a parent of": "is a child of"}

type kanboardLink struct {
	ID     int    `json:"id"`
	TaskID int    `json:"task_id"`
	Label  string `json:"label"`
}

// kanboardTaskLinks is WeKan's: each parent and dependency from both ends.
func kanboardTaskLinks(items []extItem) [][]kanboardLink {
	number := map[string]int{}
	for k, i := range items {
		number[i.CardID] = k + 1 // a Map's set: the last card of an id wins
	}
	links := make([][]kanboardLink, len(items))
	written := map[string]bool{}
	id := 0
	add := func(from, to int, label string) {
		key := itoaPair(from, to) + ":" + label
		if from == to || written[key] {
			return
		}
		written[key] = true
		written[itoaPair(to, from)+":"+kanboardOpposite[label]] = true
		id++
		links[from-1] = append(links[from-1], kanboardLink{ID: id, TaskID: to, Label: label})
		id++
		links[to-1] = append(links[to-1], kanboardLink{ID: id, TaskID: from, Label: kanboardOpposite[label]})
	}
	for k, i := range items {
		self := k + 1
		if parent := number[i.ParentCardID]; i.ParentCardID != "" && parent != 0 {
			add(self, parent, "is a child of")
		}
		for _, dep := range i.Dependencies {
			if other := number[dep.CardID]; other != 0 {
				label := kanboardLinkLabel[dep.Type]
				if label == "" {
					label = "relates to"
				}
				add(self, other, label)
			}
		}
	}
	return links
}

func itoaPair(a, b int) string { return strconv.Itoa(a) + ">" + strconv.Itoa(b) }

type kanboardSubtask struct {
	Title  string `json:"title"`
	Status int    `json:"status"`
}

type kanboardComment struct {
	Comment      string `json:"comment"`
	Username     string `json:"username,omitempty"`
	DateCreation string `json:"date_creation,omitempty"`
}

type kanboardTask struct {
	ID                  int               `json:"id"`
	Title               string            `json:"title"`
	Description         string            `json:"description"`
	ColumnName          string            `json:"column_name"`
	SwimlaneName        string            `json:"swimlane_name"`
	DateDue             string            `json:"date_due,omitempty"`
	DateStarted         string            `json:"date_started,omitempty"`
	DateCompleted       string            `json:"date_completed,omitempty"`
	DateCreation        string            `json:"date_creation,omitempty"`
	OwnerUsername       string            `json:"owner_username,omitempty"`
	CreatorUsername     string            `json:"creator_username,omitempty"`
	Tags                []string          `json:"tags"`
	Subtasks            []kanboardSubtask `json:"subtasks,omitempty"`
	Comments            []kanboardComment `json:"comments,omitempty"`
	Links               []kanboardLink    `json:"links,omitempty"`
	SpentTime           float64           `json:"time_spent,omitempty"`
	Color               string            `json:"color_id,omitempty"`
	RecurrenceStatus    int               `json:"recurrence_status,omitempty"`
	RecurrenceTrigger   *int              `json:"recurrence_trigger,omitempty"`
	RecurrenceFactor    int               `json:"recurrence_factor,omitempty"`
	RecurrenceTimeframe *int              `json:"recurrence_timeframe,omitempty"`
	EstimatedTime       float64           `json:"time_estimated,omitempty"`
	Score               float64           `json:"score,omitempty"`
	Reference           string            `json:"reference,omitempty"`
}

type kanboardName struct {
	Name string `json:"name"`
}

func formatKanboard(d extBoard) any {
	type column struct {
		Title     string `json:"title"`
		TaskLimit int64  `json:"task_limit,omitempty"`
	}
	type kanboardBoard struct {
		Board     kanboardName   `json:"board"`
		Columns   []column       `json:"columns"`
		Swimlanes []kanboardName `json:"swimlanes"`
		Tasks     []kanboardTask `json:"tasks"`
	}
	links := kanboardTaskLinks(d.Items)
	planning := exportTextPlanning(d)
	out := kanboardBoard{Board: kanboardName{Name: d.Board.Title}, Columns: []column{}, Swimlanes: []kanboardName{}, Tasks: []kanboardTask{}}
	for _, l := range d.Lists {
		row := column{Title: l.Title}
		if w := l.WipLimit; w != nil && w.Enabled && !w.Soft && w.Value >= 1 &&
			w.Value <= 9007199254740991 && math.Trunc(w.Value) == w.Value {
			row.TaskLimit = int64(w.Value)
		}
		out.Columns = append(out.Columns, row)
	}
	for _, sw := range d.Swimlanes {
		out.Swimlanes = append(out.Swimlanes, kanboardName{Name: sw.Title})
	}
	for k, i := range d.Items {
		t := kanboardTask{ID: k + 1, Title: i.Title, Description: i.Description, ColumnName: i.ListTitle, SwimlaneName: i.SwimlaneTitle,
			DateDue: i.DueAt, DateStarted: i.StartAt, DateCompleted: i.EndAt, DateCreation: i.CreatedAt,
			OwnerUsername: i.Owner, CreatorUsername: i.Creator, Tags: append([]string{}, i.Labels...), Links: links[k]}
		for _, x := range checklistEntries(i) {
			st := 0
			if x.Done {
				st = 2
			}
			t.Subtasks = append(t.Subtasks, kanboardSubtask{Title: x.Title, Status: st})
		}
		for _, c := range i.Comments {
			t.Comments = append(t.Comments, kanboardComment{Comment: c.Text, Username: c.Author, DateCreation: c.Date})
		}
		if i.SpentTime > 0 && !math.IsInf(i.SpentTime, 0) {
			t.SpentTime = i.SpentTime
		}
		for id, color := range kanboardColors {
			if color == i.Color {
				t.Color = id
				break
			}
		}
		if i.EndAt == "" {
			if recurrence, ok := kanboardExportRecurrence[i.Recurrence]; ok {
				trigger, timeframe := 0, recurrence[1]
				t.RecurrenceStatus, t.RecurrenceTrigger = 1, &trigger
				t.RecurrenceFactor, t.RecurrenceTimeframe = recurrence[0], &timeframe
			}
		}
		t.EstimatedTime = externalPositiveField(i, "Time estimate (hours)")
		t.Score = externalPositiveField(i, "Score")
		if value := jsGet(i.CustomFields, "Reference"); value != nil {
			t.Reference = cdString(value)
		}
		for _, field := range i.CustomFields {
			switch field.Key {
			case "Time estimate (hours)", "Score", "Reference":
				continue
			}
			if t.Description != "" {
				t.Description += "\n"
			}
			t.Description += field.Key + ": " + cdString(field.Value)
		}
		for _, line := range planning(i) {
			if t.Description != "" {
				t.Description += "\n"
			}
			t.Description += line
		}
		out.Tasks = append(out.Tasks, t)
	}
	return out
}

var kanboardExportRecurrence = map[string][2]int{"daily": {1, 0}, "weekly": {7, 0}, "monthly": {1, 1}}

func externalPositiveField(item extItem, name string) float64 {
	raw := jsGet(item.CustomFields, name)
	value, ok := toFloat(raw)
	if !ok {
		value, ok = jsToNumber(raw)
	}
	if ok && value > 0 && !math.IsInf(value, 0) {
		return value
	}
	return 0
}

// --- OpenProject

func setPlanningDates(fields *jsObject, row map[string]any, startKey, endKey string) {
	start, end := isoDate(row["plannedStart"]), isoDate(row["plannedEnd"])
	if start != "" {
		start = start[:10]
	}
	if end != "" {
		end = end[:10]
	}
	if start != "" && end != "" && start > end {
		return
	}
	if start != "" {
		fields.set(startKey, start)
	}
	if end != "" {
		fields.set(endKey, end)
	}
}

func openProjectPlanning(rows []map[string]any, sprint bool) ([]jsObject, map[string]jsObject) {
	var records []jsObject
	links := map[string]jsObject{}
	for _, row := range rows {
		state := strOf(row["state"])
		if state == "cancelled" {
			continue
		}
		number, name := len(records)+1, strOf(row["name"])
		kind, description, endKey := "Version", "notes", "endDate"
		collection := "versions"
		if sprint {
			kind, description, endKey, collection = "Sprint", "goal", "finishDate", "sprints"
		}
		entry := jsObject{{"_type", kind}, {"id", number}, {"name", name}}
		if raw := strOf(row[description]); raw != "" {
			entry.set("description", jsObject{{"raw", raw}})
		}
		setPlanningDates(&entry, row, "startDate", endKey)
		link := jsObject{{"href", fmt.Sprintf("/api/v3/%s/%d", collection, number)}, {"title", name}}
		if sprint {
			status, title := "in_planning", "In planning"
			switch state {
			case "active":
				status, title = "active", "Active"
			case "closed":
				status, title = "completed", "Completed"
			}
			entry.set("_links", jsObject{{"self", link}, {"status", jsObject{
				{"href", "urn:openproject-org:api:v3:sprints:status:" + status}, {"title", title},
			}}})
		} else {
			status := "open"
			provenance := asM(row["provenance"])
			if state == "released" {
				status = "closed"
			} else if provenance["system"] == "openproject" && provenance["openProjectVersionLocked"] == true {
				status = "locked"
			}
			entry.set("status", status)
			if sharing := strOf(provenance["openProjectVersionSharing"]); provenance["system"] == "openproject" && sharing != "" {
				entry.set("sharing", sharing)
			}
		}
		records = append(records, entry)
		links[strOf(row["_id"])] = link
	}
	return records, links
}

type openProjectExportChoice struct {
	ID, Name, Type string
	Selected       any
	Catalog        []jsObject
	Portable       []any
}

func readOpenProjectExportChoice(id string, definition map[string]any, value any) (openProjectExportChoice, bool) {
	choice := openProjectExportChoice{ID: id, Name: docString(definition, "name")}
	kind := strOf(definition["type"])
	if kind != "dropdown" && kind != "dropdownMultiSelect" {
		return choice, false
	}
	options := cdList(cdGet(plain(definition["settings"]), "dropdownItems"))
	local := false
	byID := map[string]jsObject{}
	for _, option := range options {
		href := strOf(cdGet(option, "openProjectHref"))
		title := cdString(cdGet(option, "name"))
		link := jsObject{{"title", title}}
		if href == "" {
			local = true
			choice.Portable = append(choice.Portable, title)
		} else {
			typ := "CustomOption"
			if openProjectChoiceID(href, "versions") != "" {
				typ = "Version"
			} else if openProjectChoiceID(href, "custom_options") == "" {
				return choice, false
			}
			if choice.Type != "" && choice.Type != typ {
				return choice, false
			}
			choice.Type = typ
			link.set("href", href)
			choice.Portable = append(choice.Portable, link)
			choice.Catalog = append(choice.Catalog, jsObject{{"_links", jsObject{{"self", link}}}})
		}
		byID[cdString(cdGet(option, "_id"))] = link
	}
	if local {
		choice.Catalog = nil
	} else {
		choice.Portable = nil
	}
	if choice.Type == "" {
		choice.Type = "CustomOption"
	}
	if kind == "dropdownMultiSelect" {
		choice.Type = "[]" + choice.Type
		var selected []jsObject
		for _, raw := range cdList(plain(value)) {
			if link := byID[strOf(raw)]; link != nil {
				selected = append(selected, link)
			}
		}
		if len(selected) > 0 {
			choice.Selected = selected
		}
	} else if link := byID[strOf(value)]; link != nil {
		choice.Selected = link
	}
	return choice, choice.Selected != nil
}

func openProjectWorkSeconds(value any) (string, bool) {
	hours, ok := toFloat(value)
	if !ok || hours < 0 || hours > 1e12 || math.IsNaN(hours) {
		return "", false
	}
	return "PT" + strconv.FormatFloat(math.Round(hours*3600), 'f', 0, 64) + "S", true
}

func formatOpenProject(d extBoard) any {
	ids, positions := map[string]int{}, map[string]int{}
	var ranked []extItem
	fields := map[string]string{}
	schema, catalogs := jsObject{}, jsObject{}
	var portableCatalogs []jsObject
	choiceKeys := map[string]string{}
	reservedNames, assignedNames := map[string]bool{}, map[string]bool{}
	for index, item := range d.Items {
		ids[item.CardID] = index + 1
		if item.BacklogRank != nil {
			ranked = append(ranked, item)
		}
		for _, field := range item.CustomFields {
			if path, ok := field.Value.(string); field.Key == openProjectSourceParentField && ok && openProjectSourceParentPath.MatchString(path) {
				continue
			}
			if fields[field.Key] == "" {
				key := "customField" + strconv.Itoa(len(schema)+1)
				fields[field.Key] = key
				assignedNames[field.Key] = true
				spec := jsObject{{"name", field.Key}}
				if typ := item.OpenProjectScalarTypes[field.Key]; typ != "" {
					spec.set("type", typ)
				}
				schema.set(key, spec)
			}
		}
	}
	for _, item := range d.Items {
		for _, choice := range item.OpenProjectChoices {
			reservedNames[choice.Name] = true
		}
	}
	for _, item := range d.Items {
		for _, choice := range item.OpenProjectChoices {
			if choiceKeys[choice.ID] != "" {
				continue
			}
			name := choice.Name
			if assignedNames[name] {
				for suffix := 2; ; suffix++ {
					name = choice.Name + " (" + strconv.Itoa(suffix) + ")"
					if !assignedNames[name] && !reservedNames[name] {
						break
					}
				}
			}
			key := "customField" + strconv.Itoa(len(schema)+1)
			choiceKeys[choice.ID], assignedNames[name] = key, true
			schema.set(key, jsObject{{"name", name}, {"type", choice.Type}})
			if len(choice.Portable) > 0 {
				kind := "dropdown"
				if strings.HasPrefix(choice.Type, "[]") {
					kind = "dropdownMultiSelect"
				}
				portableCatalogs = append(portableCatalogs, jsObject{{"name", name}, {"type", kind}, {"options", choice.Portable}})
			} else {
				catalogs.set(key, choice.Catalog)
			}
		}
	}
	slices.SortStableFunc(ranked, func(a, b extItem) int { return cmp.Compare(*a.BacklogRank, *b.BacklogRank) })
	for index, item := range ranked {
		positions[item.CardID] = index + 1
	}
	versions, versionLinks := openProjectPlanning(d.Releases, false)
	sprints, sprintLinks := openProjectPlanning(d.Sprints, true)
	relationTypes := map[string]string{
		"blocks": "blocks", "is-blocked-by": "blocked",
		"duplicates": "duplicates", "is-duplicated-by": "duplicated", "related-to": "relates",
	}
	type relationKey struct {
		kind     string
		from, to int
	}
	seenRelations := map[relationKey]bool{}
	href := func(id string) jsObject {
		return jsObject{{"href", "/api/v3/work_packages/" + strconv.Itoa(ids[id])}}
	}
	labelByID := map[string]Label{}
	for _, label := range d.Board.Labels {
		labelByID[label.ID] = label
	}
	elements := []jsObject{}
	for _, item := range d.Items {
		entry := jsObject{{"id", ids[item.CardID]}, {"subject", item.Title},
			{"description", jsObject{{"raw", item.Description}}}}
		if jsGet(item.CustomFields, "OpenProject milestone") == true {
			if item.DueAt == "" {
				entry.set("date", nil)
			} else if stamp := parseISO(item.DueAt); !stamp.IsZero() {
				entry.set("date", stamp.Format("2006-01-02"))
			}
		} else {
			entry.set("dueDate", jsOptional(item.DueAt))
		}
		entry.set("startDate", jsOptional(item.StartAt))
		entry.set("createdAt", jsOptional(item.CreatedAt))
		entry.set("updatedAt", jsOptional(item.ModifiedAt))
		if item.OpenProjectSourceUpdated != "" {
			entry.set("updatedAt", item.OpenProjectSourceUpdated)
		}
		entry.set("wekanEndAt", jsOptional(item.EndAt))
		entry.set("wekanRecurrence", jsOptional(item.Recurrence))
		entry.set("wekanReceivedAt", jsOptional(item.ReceivedAt))
		entry.set("wekanReminderAt", jsOptional(item.ReminderAt))
		entry.set("wekanCardColor", jsOptional(item.Color))
		entry.set("wekanCardKind", jsOptional(item.CardKind))
		if item.SplitDone {
			entry.set("wekanSplitDone", true)
		}
		if item.Blocked {
			entry.set("wekanBlocked", true)
			entry.set("wekanBlockedReason", jsOptional(item.BlockedReason))
		}
		entry.set("wekanSwimlane", jsOptional(item.SwimlaneTitle))
		if item.PortableDueComplete != nil {
			entry.set("wekanDueComplete", *item.PortableDueComplete)
		} else if item.DueComplete {
			entry.set("wekanDueComplete", true)
		}
		if len(item.Labels) > 0 {
			entry.set("wekanLabels", item.Labels)
		}
		colors := []jsObject{}
		for _, id := range item.LabelIDs {
			if label := labelByID[id]; label.Name != "" && label.Color != "" {
				colors = append(colors, jsObject{{"name", label.Name}, {"color", label.Color}})
			}
		}
		if len(colors) > 0 {
			entry.set("wekanLabelColors", colors)
		}
		if len(item.Checklists) > 0 {
			entry.set("wekanChecklists", item.Checklists)
		}
		if position := positions[item.CardID]; position != 0 {
			entry.set("position", position)
			if *item.BacklogRank != float64(position) {
				entry.set("wekanSourceBacklogPosition", *item.BacklogRank)
			}
		}
		hasLocalParent := item.ParentCardID != "" && ids[item.ParentCardID] != 0
		if path, ok := jsGet(item.CustomFields, openProjectSourceParentField).(string); ok && openProjectSourceParentPath.MatchString(path) {
			entry.set("wekanSourceParent", path)
		} else {
			entry.setDefined("wekanSourceParent", nil, hasLocalParent)
		}
		if item.SpentTime > 0 && item.SpentTime <= math.MaxFloat64/10000 {
			entry.set("spentTime", "PT"+jsNumber(jsRound(item.SpentTime*10000)/10000)+"H")
		}
		for _, effort := range []struct{ remote, local string }{
			{"estimatedTime", "Estimated time (hours)"}, {"remainingTime", "Remaining time (hours)"},
			{"derivedEstimatedTime", "Total estimated time (hours)"}, {"derivedRemainingTime", "Total remaining time (hours)"},
		} {
			value := jsGet(item.CustomFields, effort.local)
			if duration, ok := openProjectWorkSeconds(value); ok {
				entry.set(effort.remote, duration)
			}
		}
		for _, progress := range []struct{ remote, local string }{
			{"percentageDone", "Progress (%)"}, {"derivedPercentageDone", "Total progress (%)"},
		} {
			if value, ok := toFloat(jsGet(item.CustomFields, progress.local)); ok && value >= 0 && value <= 100 {
				entry.set(progress.remote, value)
			}
		}
		for _, field := range []struct{ remote, local string }{
			{"scheduleManually", "OpenProject manual scheduling"}, {"ignoreNonWorkingDays", "OpenProject allow non-working days"},
		} {
			if value, ok := jsGet(item.CustomFields, field.local).(bool); ok {
				entry.set(field.remote, value)
			}
		}
		for _, field := range []struct{ remote, local string }{
			{"derivedStartDate", "Derived start date"}, {"derivedDueDate", "Derived due date"},
		} {
			if stamp := strOf(jsGet(item.CustomFields, field.local)); len(stamp) >= 10 {
				if _, err := time.Parse("2006-01-02", stamp[:10]); err == nil {
					entry.set(field.remote, stamp[:10])
				}
			}
		}
		if duration := strOf(jsGet(item.CustomFields, "OpenProject scheduled duration")); duration != "" {
			if _, ok := isoDurationHours(duration, 1); ok {
				entry.set("duration", duration)
			}
		}
		if position, ok := toFloat(jsGet(item.CustomFields, "OpenProject backlog position")); ok {
			entry.set("wekanSourceBacklogPosition", position)
		}
		if path := strOf(jsGet(item.CustomFields, "OpenProject source workspace path")); openProjectWorkspacePath.MatchString(path) {
			entry.set("wekanSourceWorkspace", path)
		}
		for _, effort := range []struct{ remote, local string }{
			{"estimatedTime", "Estimated time (hours)"}, {"remainingTime", "Remaining time (hours)"}, {"percentageDone", "Progress (%)"},
		} {
			if value, present := jsLookup(item.CustomFields, effort.local); present && value == nil {
				entry.setDefined(effort.remote, nil, true)
			}
		}
		if points, ok := toFloat(jsGet(item.CustomFields, importStoryPointsField)); ok && points >= 0 && !isInf(points) {
			entry.set("storyPoints", points)
		}
		for _, field := range item.CustomFields {
			if field.Key == "OpenProject milestone" && field.Value == true {
				continue
			}
			if key := fields[field.Key]; key != "" {
				entry.set(key, field.Value)
			}
		}
		links := jsObject{{"status", jsObject{{"title", item.ListTitle}}}}
		for _, field := range []struct{ key, prefix string }{
			{"projectPhase", "OpenProject phase: "},
			{"priority", "priority:"},
		} {
			titles := map[string]struct{}{}
			for _, label := range item.Labels {
				if title, ok := strings.CutPrefix(label, field.prefix); ok {
					if title = jsTrim(title); title != "" {
						titles[title] = struct{}{}
					}
				}
			}
			if len(titles) == 1 {
				for title := range titles {
					links.set(field.key, jsObject{{"title", title}})
				}
			}
		}
		for _, field := range []struct{ key, prefix, legacy string }{
			{"targetVersions", "version:", ""},
			{"observedInVersions", "observed-in:", ""},
			{"labels", "OpenProject label: ", ""},
			{"categories", "OpenProject category: ", "category"},
		} {
			var rows []jsObject
			seen := map[string]bool{}
			for _, label := range item.Labels {
				title, ok := strings.CutPrefix(label, field.prefix)
				title = jsTrim(title)
				if ok && title != "" && !seen[title] {
					seen[title] = true
					rows = append(rows, jsObject{{"title", title}})
				}
			}
			if len(rows) > 0 {
				links.set(field.key, rows)
				if len(rows) == 1 && field.legacy != "" {
					links.set(field.legacy, rows[0])
				}
			}
		}
		for _, field := range []struct{ key, name string }{
			{"budget", "OpenProject budget name"}, {"project", "OpenProject workspace name"},
			{"status", "OpenProject work package status"}, {"type", "OpenProject work package type"},
			{"category", "OpenProject work package category"},
		} {
			if title := strOf(jsGet(item.CustomFields, field.name)); title != "" {
				links.set(field.key, jsObject{{"title", title}})
				if field.key == "category" {
					if categories, ok := jsGet(links, "categories").([]jsObject); ok && len(categories) == 1 &&
						jsGet(categories[0], "title") == title {
						links.del("categories")
					}
				}
			}
		}
		if link := versionLinks[item.ReleaseID]; link != nil {
			links.set("version", link)
		}
		if len(item.OpenProjectReleaseIDs) > 0 {
			targets := []jsObject{}
			for _, id := range item.OpenProjectReleaseIDs {
				if link := versionLinks[id]; link != nil {
					if jsGet(links, "version") == nil {
						links.set("version", link)
					}
					targets = append(targets, link)
				}
			}
			links.set("targetVersions", targets)
		}
		if link := sprintLinks[item.SprintID]; link != nil {
			links.set("sprint", link)
		}
		if item.Owner != "" {
			links.set("assignee", jsObject{{"title", item.Owner}})
		}
		if len(item.Assignees) > 0 {
			links.set("responsible", jsObject{{"title", item.Assignees[0]}})
		}
		if item.Creator != "" {
			links.set("author", jsObject{{"title", item.Creator}})
		}
		if hasLocalParent {
			links.set("parent", href(item.ParentCardID))
		}
		for _, choice := range item.OpenProjectChoices {
			links.set(choiceKeys[choice.ID], choice.Selected)
		}
		if status := strOf(jsGet(jsGet(links, "status"), "title")); status != "" && item.ListTitle != "" && item.ListTitle != status {
			entry.set("wekanListName", item.ListTitle)
		}
		entry.set("_links", links)
		embedded := jsObject{}
		if len(item.Watchers) > 0 {
			watchers := make([]jsObject, 0, len(item.Watchers))
			for _, name := range item.Watchers {
				watchers = append(watchers, jsObject{{"login", name}})
			}
			embedded.set("watchers", jsObject{{"elements", watchers}})
		}
		if len(item.Comments) > 0 {
			activities := make([]jsObject, 0, len(item.Comments))
			for _, c := range item.Comments {
				activity := jsObject{{"_type", "Activity::Comment"}, {"comment", jsObject{{"raw", c.Text}}}}
				activity.set("wekanCommentId", jsOptional(c.ID))
				activity.set("wekanParentId", jsOptional(c.ParentID))
				if len(c.Reactions) > 0 {
					activity.set("wekanReactions", c.Reactions)
				}
				journal := c.OpenProjectJournal
				raw := strOf(journal["comment"])
				var detailText []string
				var details []jsObject
				for _, detail := range cdList(plain(journal["details"])) {
					if text, ok := detail.(string); ok {
						detailText = append(detailText, text)
						details = append(details, jsObject{{"format", "custom"}, {"raw", text}})
					}
				}
				rendered := openProjectJournalText(raw, detailText)
				author := strOf(journal["author"])
				if len(details) > 0 && (rendered == c.Text || (author != "" && author+": "+rendered == c.Text)) {
					if raw == "" {
						activity.set("_type", "Activity")
					}
					activity.set("comment", jsObject{{"raw", raw}})
					activity.set("details", details)
					if id, err := strconv.ParseInt(strOf(journal["id"]), 10, 64); err == nil && id > 0 && id <= 9007199254740991 {
						activity.set("id", id)
					}
				}
				activity.set("createdAt", jsOptional(c.Date))
				activity.set("_links", jsObject{{"user", jsObject{{"title", jsOptional(c.Author)}}}})
				activities = append(activities, activity)
			}
			embedded.set("activities", activities)
		}
		var relations []jsObject
		for _, dep := range item.Dependencies {
			kind, from, to := relationTypes[dep.Type], ids[item.CardID], ids[dep.CardID]
			if kind == "" || to == 0 || from == to {
				continue
			}
			key := relationKey{kind, from, to}
			switch kind {
			case "blocked":
				key = relationKey{"blocks", to, from}
			case "duplicated":
				key = relationKey{"duplicates", to, from}
			case "relates":
				key = relationKey{kind, min(from, to), max(from, to)}
			}
			if seenRelations[key] {
				continue
			}
			seenRelations[key] = true
			relations = append(relations, jsObject{{"_type", "Relation"}, {"type", kind},
				{"_links", jsObject{{"from", href(item.CardID)}, {"to", href(dep.CardID)}}}})
		}
		if len(relations) > 0 {
			embedded.set("relations", relations)
		}
		if len(embedded) > 0 {
			entry.set("_embedded", embedded)
		}
		elements = append(elements, entry)
	}
	embedded := jsObject{}
	if len(catalogs) > 0 {
		embedded.set("customFieldCatalogs", catalogs)
	}
	if len(schema) > 0 {
		embedded.set("schemas", []jsObject{schema})
	}
	if len(versions) > 0 {
		embedded.set("versions", versions)
	}
	if len(sprints) > 0 {
		embedded.set("sprints", sprints)
	}
	embedded.set("elements", elements)
	out := jsObject{}
	if len(portableCatalogs) > 0 {
		out.set("wekanDropdownCatalogs", portableCatalogs)
	}
	if d.Board.Title != "" {
		out.set("_links", jsObject{{"self", jsObject{{"title", d.Board.Title}}}})
	}
	if d.Board.Description != "" {
		out.set("description", jsObject{{"raw", d.Board.Description}})
	}
	out.set("_embedded", embedded)
	labels := []jsObject{}
	for _, label := range d.Board.Labels {
		if label.Name != "" {
			labels = append(labels, jsObject{{"name", label.Name}, {"color", label.Color}})
		}
	}
	if len(labels) > 0 {
		out.set("wekanBoardLabels", labels)
	}
	lists := []string{}
	listColors := []jsObject{}
	listLimits := []jsObject{}
	for _, list := range d.Lists {
		if !list.Archived && list.Title != "" {
			lists = append(lists, list.Title)
			if limit := list.WipLimit; limit != nil && limit.Value >= 1 && limit.Value <= 9007199254740991 {
				listLimits = append(listLimits, jsObject{{"title", list.Title}, {"value", limit.Value}, {"enabled", limit.Enabled}, {"soft", limit.Soft}})
			}
			if list.Color != "" {
				row := jsObject{{"title", list.Title}, {"color", list.Color}}
				if list.CardsUseListColor != nil {
					row.set("cardsUseListColor", *list.CardsUseListColor)
				}
				listColors = append(listColors, row)
			}
		}
	}
	if len(lists) > 0 {
		out.set("wekanLists", lists)
	}
	if len(listColors) > 0 {
		out.set("wekanListColors", listColors)
	}
	if len(listLimits) > 0 {
		out.set("wekanListLimits", listLimits)
	}
	lanes := []string{}
	laneColors := []jsObject{}
	for _, lane := range d.Swimlanes {
		if !lane.Archived && lane.Title != "" {
			lanes = append(lanes, lane.Title)
			if lane.Color != "" {
				laneColors = append(laneColors, jsObject{{"title", lane.Title}, {"color", lane.Color}})
			}
		}
	}
	if len(lanes) > 0 {
		out.set("wekanSwimlanes", lanes)
	}
	if len(laneColors) > 0 {
		out.set("wekanSwimlaneColors", laneColors)
	}
	return out
}

// --- GitHub, Gitea, Forgejo

type ghLabel struct {
	Name string `json:"name"`
}

func formatGithubLike(d extBoard) any {
	planning := exportTextPlanning(d)
	out := []jsObject{}
	for _, i := range d.Items {
		closed := isClosedList(i.ListTitle)
		labels := []jsObject{}
		for _, name := range i.Labels {
			labels = append(labels, jsObject{{"name", name}})
		}
		body := i.Description
		for _, line := range planning(i) {
			if body != "" {
				body += "\n"
			}
			body += line
		}
		issue := jsObject{{"title", i.Title}, {"body", body}, {"state", map[bool]string{true: "closed", false: "open"}[closed]}, {"labels", labels}}
		if i.DueAt != "" {
			issue.set("due_date", i.DueAt)
		}
		if i.Owner != "" {
			assignees := []jsObject{}
			for _, login := range append([]string{i.Owner}, i.Assignees...) {
				if login != "" {
					assignees = append(assignees, jsObject{{"login", login}})
				}
			}
			issue.set("assignee", assignees[0])
			issue.set("assignees", assignees)
		}
		if i.Creator != "" {
			issue.set("user", jsObject{{"login", i.Creator}})
		}
		if i.CreatedAt != "" {
			issue.set("created_at", i.CreatedAt)
		}
		if closed && i.EndAt != "" {
			issue.set("closed_at", i.EndAt)
		}
		if estimate := externalPositiveField(i, "Time estimate (hours)"); estimate > 0 && estimate <= 9007199254740991.0/3600 {
			issue.set("time_estimate", jsRound(estimate*3600))
		}
		comments := []jsObject{}
		for _, c := range i.Comments {
			if c.Text == "" {
				continue
			}
			comment := jsObject{{"body", c.Text}}
			if c.Author != "" {
				comment.set("user", jsObject{{"login", c.Author}})
			}
			if c.Date != "" {
				comment.set("created_at", c.Date)
			}
			comments = append(comments, comment)
		}
		if len(comments) > 0 {
			issue.set("comments_data", comments)
		}
		out = append(out, issue)
	}
	return out
}

// --- GitLab

type glUser struct {
	Username string `json:"username,omitempty"`
}

type glNote struct {
	Body      string `json:"body"`
	Author    glUser `json:"author"`
	CreatedAt string `json:"created_at,omitempty"`
	System    bool   `json:"system"`
}

type glIssue struct {
	Title          string   `json:"title"`
	Description    string   `json:"description"`
	State          string   `json:"state"`
	Labels         []string `json:"labels"`
	DueDate        string   `json:"due_date,omitempty"`
	TaskCompletion jsObject `json:"task_completion_status,omitempty"`
	Weight         *float64 `json:"weight,omitempty"`
	TimeStats      jsObject `json:"time_stats,omitempty"`
	Assignees      []glUser `json:"assignees,omitempty"`
	Author         *glUser  `json:"author,omitempty"`
	CreatedAt      string   `json:"created_at,omitempty"`
	ClosedAt       string   `json:"closed_at,omitempty"`
	Notes          []glNote `json:"notes,omitempty"`
	Iteration      jsObject `json:"iteration,omitempty"`
	Milestone      jsObject `json:"milestone,omitempty"`
}

func gitLabPlanning(rows []map[string]any, sprint bool) map[string]jsObject {
	result := map[string]jsObject{}
	ids := make(map[string]int64)
	used := make(map[int64]bool)
	iids := make(map[string]int64)
	reservedIIDs := make(map[int64]bool)
	for _, row := range rows {
		source := asM(row["provenance"])
		if strOf(source["system"]) != "gitlab" {
			continue
		}
		if iid, err := strconv.ParseInt(strOf(source["gitlabIID"]), 10, 54); err == nil && iid > 0 {
			iids[strOf(row["_id"])] = iid
			reservedIIDs[iid] = true
		}
		id, err := strconv.ParseInt(strOf(source["recordId"]), 10, 54)
		if err == nil && id > 0 && !used[id] {
			ids[strOf(row["_id"])] = id
			used[id] = true
		}
	}
	var next int64 = 1
	for _, row := range rows {
		state := strOf(row["state"])
		id := ids[strOf(row["_id"])]
		if id == 0 {
			for used[next] {
				next++
			}
			id = next
			next++
		}
		iid := iids[strOf(row["_id"])]
		if iid == 0 {
			iid = id
			for reservedIIDs[iid] {
				if iid == 9007199254740991 {
					iid = 1
				} else {
					iid++
				}
			}
			reservedIIDs[iid] = true
		}
		fields := jsObject{{"id", id}, {"iid", iid}, {"title", strOf(row["name"])}}
		if sprint {
			code := map[string]int{"active": 2, "closed": 3}[state]
			if code == 0 {
				code = 1
			}
			fields.set("description", strOf(row["goal"]))
			fields.set("state", code)
		} else {
			fields.set("description", strOf(row["notes"]))
			fields.set("state", map[bool]string{true: "closed", false: "active"}[state == "released"])
		}
		setPlanningDates(&fields, row, "start_date", "due_date")
		result[strOf(row["_id"])] = fields
	}
	return result
}

func formatGitlab(d extBoard) any {
	sprints, releases := gitLabPlanning(d.Sprints, true), gitLabPlanning(d.Releases, false)
	out := []glIssue{}
	for _, i := range d.Items {
		closed := isClosedList(i.ListTitle)
		g := glIssue{Title: i.Title, Description: i.Description, State: map[bool]string{true: "closed", false: "opened"}[closed],
			Labels: append([]string{}, i.Labels...), DueDate: i.DueAt, CreatedAt: i.CreatedAt, Iteration: sprints[i.SprintID], Milestone: releases[i.ReleaseID]}
		if len(i.MilestoneReleaseIDs) > 0 {
			for _, id := range i.MilestoneReleaseIDs {
				if milestone, ok := releases[id]; ok {
					g.Milestone = milestone
					break
				}
			}
		}
		if weight, ok := toFloat(jsGet(i.CustomFields, "Weight")); ok && weight >= 0 && weight <= 9007199254740991 && math.Trunc(weight) == weight {
			g.Weight = &weight
		}
		if completed, count, ok := strings.Cut(strOf(jsGet(i.CustomFields, "Tasks")), "/"); ok {
			done, doneErr := strconv.ParseUint(completed, 10, 53)
			total, totalErr := strconv.ParseUint(count, 10, 53)
			if doneErr == nil && totalErr == nil && total > 0 && done <= total {
				g.TaskCompletion = jsObject{{"count", total}, {"completed_count", done}}
			}
		}
		if i.SpentTime > 0 && i.SpentTime <= 9007199254740991.0/3600 {
			g.TimeStats.set("total_time_spent", jsRound(i.SpentTime*3600))
		}
		if hours := externalPositiveField(i, "Time estimate (hours)"); hours > 0 && hours <= 9007199254740991.0/3600 {
			g.TimeStats.set("time_estimate", jsRound(hours*3600))
		}
		if i.Owner != "" {
			// Not filtered, as WeKan's: every assignee after the owner.
			for _, p := range append([]string{i.Owner}, i.Assignees...) {
				g.Assignees = append(g.Assignees, glUser{Username: p})
			}
		}
		if i.Creator != "" {
			g.Author = &glUser{Username: i.Creator}
		}
		if closed {
			g.ClosedAt = i.EndAt
		}
		for _, c := range i.Comments {
			g.Notes = append(g.Notes, glNote{Body: c.Text, Author: glUser{Username: c.Author}, CreatedAt: c.Date})
		}
		out = append(out, g)
	}
	return out
}

// --- Trello

type trelloLabel struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color"`
}

var trelloISODate = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(T|$)`)

func trelloFieldType(value any) string {
	if cdIsNumber(value) {
		return "number"
	}
	switch v := value.(type) {
	case bool:
		return "checkbox"
	case string:
		if trelloISODate.MatchString(v) {
			if _, ok := jsParseDate(v); ok {
				return "date"
			}
		}
	}
	return "text"
}

func trelloFieldValue(kind string, value any) jsObject {
	switch kind {
	case "checkbox":
		return jsObject{{"checked", cdString(value)}}
	case "number":
		return jsObject{{"number", cdString(value)}}
	case "date":
		stamp, _ := jsParseDate(value.(string))
		return jsObject{{"date", stamp.UTC().Format("2006-01-02T15:04:05.000Z")}}
	default:
		if array, ok := value.([]any); ok {
			parts := make([]string, len(array))
			for i, item := range array {
				if item != nil {
					parts[i] = cdString(item)
				}
			}
			return jsObject{{"text", strings.Join(parts, ", ")}}
		}
		return jsObject{{"text", cdString(value)}}
	}
}

func formatTrello(d extBoard) any {
	planning := exportTextPlanning(d)
	const epoch = "1970-01-01T00:00:00.000Z"
	firstDate := func(values ...string) string {
		for _, value := range values {
			if at := parseISO(value); !at.IsZero() {
				return at.Format("2006-01-02T15:04:05.000Z")
			}
		}
		return epoch
	}
	type trelloField struct{ id, name, kind string }
	fields := []trelloField{}
	fieldIndices := map[string]int{}
	for _, card := range d.Items {
		for _, field := range card.CustomFields {
			kind := trelloFieldType(field.Value)
			if index, exists := fieldIndices[field.Key]; exists {
				if fields[index].kind != kind {
					fields[index].kind = "text"
				}
			} else {
				boardID := d.Board.ID
				if boardID == "" {
					boardID = "board"
				}
				fieldIndices[field.Key] = len(fields)
				fields = append(fields, trelloField{fmt.Sprintf("%s-field-%d", boardID, len(fields)+1), field.Key, kind})
			}
		}
	}
	definitions := []any{}
	for n, field := range fields {
		definitions = append(definitions, jsObject{{"id", field.id}, {"idModel", d.Board.ID}, {"modelType", "board"},
			{"name", field.name}, {"type", field.kind}, {"pos", n + 1}, {"display", jsObject{{"cardFront", true}}}})
	}
	members, lists, cards, checklists, actions := []any{}, []any{}, []any{}, []any{}, []any{}
	labels := []trelloLabel{}
	seen := map[string]bool{}
	addMember := func(username string) {
		if username != "" && !seen[username] {
			seen[username] = true
			members = append(members, jsObject{{"id", username}, {"username", username}, {"fullName", username}})
		}
	}
	for _, label := range d.Board.Labels {
		labels = append(labels, trelloLabel{ID: label.ID, Name: label.Name, Color: label.Color})
	}
	for n, list := range d.Lists {
		lists = append(lists, jsObject{{"id", list.ID}, {"name", list.Title}, {"closed", list.Archived}, {"pos", n + 1}})
	}
	for n, item := range d.Items {
		cardMembers := []string{}
		for _, username := range append([]string{item.Owner}, item.Assignees...) {
			addMember(username)
			if username != "" && !contains(cardMembers, username) {
				cardMembers = append(cardMembers, username)
			}
		}
		checkIDs := []string{}
		for index, checklist := range item.Checklists {
			id := fmt.Sprintf("%s-checklist-%d", item.CardID, index+1)
			name := checklist.Title
			if name == "" {
				name = "Checklist"
			}
			entries := []any{}
			for k, entry := range checklist.Items {
				state := "incomplete"
				if entry.Done {
					state = "complete"
				}
				entries = append(entries, jsObject{{"id", fmt.Sprintf("%s-item-%d", id, k+1)}, {"name", entry.Title}, {"state", state}, {"pos", k + 1}})
			}
			checkIDs = append(checkIDs, id)
			checklists = append(checklists, jsObject{{"id", id}, {"idBoard", d.Board.ID}, {"idCard", item.CardID},
				{"name", name}, {"pos", index + 1}, {"checkItems", entries}})
		}
		var due any
		if item.DueAt != "" {
			due = item.DueAt
		}
		description := item.Description
		for _, line := range planning(item) {
			if description != "" {
				description += "\n"
			}
			description += line
		}
		card := jsObject{{"id", item.CardID}, {"name", item.Title}, {"desc", description}, {"pos", n + 1},
			{"dateLastActivity", firstDate(item.ModifiedAt, item.CreatedAt)}, {"idList", item.ListID}, {"due", due}}
		if item.StartAt != "" {
			card.set("start", item.StartAt)
		}
		values := []any{}
		for _, field := range fields {
			if value := jsGet(item.CustomFields, field.name); value != nil {
				values = append(values, jsObject{{"id", item.CardID + "-" + field.id}, {"idCustomField", field.id},
					{"idModel", item.CardID}, {"modelType", "card"}, {"value", trelloFieldValue(field.kind, value)}})
			}
		}
		card = append(card, jsObject{{"dueComplete", item.DueComplete}, {"closed", item.Archived},
			{"idLabels", append([]string{}, item.LabelIDs...)}, {"idMembers", cardMembers},
			{"idChecklists", checkIDs}, {"customFieldItems", values}}...)
		cards = append(cards, card)
		commentIndex := 0
		for _, comment := range item.Comments {
			addMember(comment.Author)
			if comment.Text == "" {
				continue
			}
			commentIndex++
			var author, authorID any
			if comment.Author != "" {
				authorID = comment.Author
				author = jsObject{{"username", comment.Author}, {"fullName", comment.Author}}
			}
			actions = append(actions, jsObject{{"id", fmt.Sprintf("%s-comment-%d", item.CardID, commentIndex)},
				{"type", "commentCard"}, {"date", firstDate(comment.Date, item.CreatedAt)}, {"idMemberCreator", authorID},
				{"memberCreator", author}, {"data", jsObject{{"text", comment.Text},
					{"card", jsObject{{"id", item.CardID}, {"name", item.Title}}},
					{"board", jsObject{{"id", d.Board.ID}}}}}})
		}
	}
	return jsObject{{"name", d.Board.Title}, {"prefs", jsObject{{"background", "blue"}, {"permissionLevel", "private"}}},
		{"members", members}, {"customFields", definitions}, {"labels", labels}, {"lists", lists}, {"cards", cards},
		{"checklists", checklists}, {"actions", actions}}
}

// --- Asana

type asanaName struct {
	Name string `json:"name,omitempty"`
}

type asanaGID struct {
	GID            string `json:"gid"`
	PrimaryRelease bool   `json:"wekan_primary_release,omitempty"`
}

type asanaSubtask struct {
	Name      string `json:"name"`
	Completed bool   `json:"completed"`
}

type asanaStory struct {
	ResourceSubtype string    `json:"resource_subtype"`
	Text            string    `json:"text"`
	CreatedBy       asanaName `json:"created_by"`
	CreatedAt       string    `json:"created_at,omitempty"`
}

// asanaSectionName is always written, its name "" too.
type asanaSectionName struct {
	GID  string `json:"gid,omitempty"`
	Name string `json:"name"`
}

type asanaSection struct {
	Section asanaSectionName `json:"section"`
}

type asanaTask struct {
	Sprint       *asanaSectionName `json:"wekan_sprint,omitempty"`
	ReleaseOrder []string          `json:"wekan_release_order,omitempty"`
	Cancelled    bool              `json:"wekan_release_cancelled,omitempty"`
	ReleaseOnly  bool              `json:"wekan_release_only,omitempty"`
	Subtype      string            `json:"resource_subtype,omitempty"`
	Dependencies []asanaGID        `json:"dependencies,omitempty"`
	GID          string            `json:"gid"`
	Name         string            `json:"name"`
	Notes        string            `json:"notes"`
	Completed    bool              `json:"completed"`
	CompletedAt  string            `json:"completed_at,omitempty"`
	DueOn        string            `json:"due_on,omitempty"`
	TimeMinutes  float64           `json:"actual_time_minutes,omitempty"`
	StartOn      string            `json:"start_on,omitempty"`
	CreatedAt    string            `json:"created_at,omitempty"`
	Assignee     *asanaName        `json:"assignee,omitempty"`
	Parent       *asanaGID         `json:"parent,omitempty"`
	Memberships  []asanaSection    `json:"memberships"`
	Tags         []ghLabel         `json:"tags"`
	CustomFields []jsObject        `json:"custom_fields,omitempty"`
	Subtasks     []asanaSubtask    `json:"subtasks,omitempty"`
	Stories      []asanaStory      `json:"stories,omitempty"`
}

func formatAsana(d extBoard) any {
	type asanaDoc struct {
		Project asanaName   `json:"project"`
		Data    []asanaTask `json:"data"`
	}
	sprints := exportSprintNames(d)
	out := asanaDoc{Project: asanaName{Name: d.Board.Title}, Data: []asanaTask{}}
	blockers := externalBlockers(d.Items)

	for _, i := range d.Items {
		closed := isClosedList(i.ListTitle)
		if i.PortableDueComplete != nil {
			closed = *i.PortableDueComplete
		}
		a := asanaTask{GID: i.CardID, Name: i.Title, Notes: i.Description, Completed: closed, DueOn: i.DueAt, StartOn: i.StartAt,
			CreatedAt: i.CreatedAt, Memberships: []asanaSection{{Section: asanaSectionName{GID: i.ListID, Name: i.ListTitle}}}, Tags: []ghLabel{}}
		if name := sprints[i.SprintID]; name != "" {
			a.Sprint = &asanaSectionName{GID: i.SprintID, Name: name}
		}
		for _, id := range blockers[i.CardID] {
			a.Dependencies = append(a.Dependencies, asanaGID{GID: id})
		}
		if i.SpentTime > 0 && i.SpentTime <= 9007199254740991.0/60 {
			a.TimeMinutes = jsRound(i.SpentTime * 60)
		}
		for _, field := range i.CustomFields {
			entry := jsObject{{"name", field.Key}}
			switch value := field.Value.(type) {
			case float64, int, int32, int64:
				entry.set("number_value", value)
			case []any:
				parts := make([]string, len(value))
				for n, part := range value {
					parts[n] = fmt.Sprint(part)
				}
				entry.set("text_value", strings.Join(parts, ", "))
			default:
				entry.set("text_value", fmt.Sprint(value))
			}
			a.CustomFields = append(a.CustomFields, entry)
		}
		if closed {
			a.CompletedAt = i.EndAt
		}
		if i.Owner != "" {
			a.Assignee = &asanaName{Name: i.Owner}
		}
		if i.ParentCardID != "" {
			a.Parent = &asanaGID{GID: i.ParentCardID}
		}
		for _, n := range i.Labels {
			a.Tags = append(a.Tags, ghLabel{Name: n})
		}
		for _, x := range checklistEntries(i) {
			a.Subtasks = append(a.Subtasks, asanaSubtask{Name: x.Title, Completed: x.Done})
		}
		for _, c := range i.Comments {
			a.Stories = append(a.Stories, asanaStory{ResourceSubtype: "comment_added", Text: c.Text, CreatedBy: asanaName{Name: c.Author}, CreatedAt: c.Date})
		}
		out.Data = append(out.Data, a)
	}
	assignments := map[string][]asanaGID{}
	for _, item := range d.Items {
		for _, id := range item.AsanaReleaseIDs {
			assignments[id] = append(assignments[id], asanaGID{GID: item.CardID, PrimaryRelease: id == item.ReleaseID})
		}
	}
	releaseGIDs := map[string]string{}
	used := map[string]bool{}
	for _, task := range out.Data {
		used[task.GID] = true
	}
	for _, release := range d.Releases {
		id := strOf(release["_id"])
		if d.AsanaScoped && len(assignments[id]) == 0 {
			continue
		}
		gid := "release:" + id
		if source := asM(release["provenance"]); source["system"] == "asana" {
			if recordID := strOf(source["recordId"]); recordID != "" && !used[recordID] {
				gid = recordID
			}
		}
		for used[gid] {
			gid = "release:" + gid
		}
		used[gid] = true
		releaseGIDs[id] = gid
		out.Data = append(out.Data, asanaTask{GID: gid, Subtype: "milestone", ReleaseOnly: true, Cancelled: release["state"] == "cancelled",
			Name: strOf(release["name"]), Notes: strOf(release["notes"]),
			Completed: release["state"] == "released", CompletedAt: isoDate(release["releasedAt"]),
			StartOn: isoDate(release["plannedStart"]), DueOn: isoDate(release["plannedEnd"]),
			Dependencies: assignments[id], Memberships: []asanaSection{}, Tags: []ghLabel{}})
	}

	for index, item := range d.Items {
		for _, id := range item.AsanaReleaseIDs {
			if gid := releaseGIDs[id]; gid != "" {
				out.Data[index].ReleaseOrder = append(out.Data[index].ReleaseOrder, gid)
			}
		}
	}
	return out
}

func externalBlockers(items []extItem) map[string][]string {
	exported := map[string]bool{}
	for _, item := range items {
		exported[item.CardID] = true
	}
	blockers := map[string][]string{}
	addBlocker := func(waiting, blocking string) {
		if waiting != blocking && exported[waiting] && exported[blocking] && !slices.Contains(blockers[waiting], blocking) {
			blockers[waiting] = append(blockers[waiting], blocking)
		}
	}
	for _, item := range items {
		for _, dep := range item.Dependencies {
			switch dep.Type {
			case "blocks":
				addBlocker(dep.CardID, item.CardID)
			case "is-blocked-by":
				addBlocker(item.CardID, dep.CardID)
			}
		}
	}

	return blockers
}
