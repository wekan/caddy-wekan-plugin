package web

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The issue trackers' and boards' JSON - NextCloud Deck, Kanboard,
// OpenProject, GitHub, Gitea, Forgejo, GitLab, Trello and Asana - as Node.js
// WeKan's externalExportFormatters.js writes them, key for key, so WeKan's
// importers and theirs read Weddy's export as WeKan's. Weddy has no sprints
// yet, so GitLab and OpenProject go without the Scrum parts, as WeKan writes
// them for a board with none.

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

func formatDeck(d extBoard) any {
	type deckBoard struct {
		Title  string      `json:"title"`
		Stacks []deckStack `json:"stacks"`
	}
	out := deckBoard{Title: d.Board.Title, Stacks: []deckStack{}}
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
			c := deckCard{Title: i.Title, Description: i.Description, Duedate: i.DueAt,
				Timetracking: i.Timetracking, Labels: []deckTitle{}, CreatedAt: i.CreatedAt}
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
	type kanboardBoard struct {
		Board     kanboardName   `json:"board"`
		Columns   []deckTitle    `json:"columns"`
		Swimlanes []kanboardName `json:"swimlanes"`
		Tasks     []kanboardTask `json:"tasks"`
	}
	links := kanboardTaskLinks(d.Items)
	out := kanboardBoard{Board: kanboardName{Name: d.Board.Title}, Columns: []deckTitle{}, Swimlanes: []kanboardName{}, Tasks: []kanboardTask{}}
	for _, l := range d.Lists {
		out.Columns = append(out.Columns, deckTitle{Title: l.Title})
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
		t.EstimatedTime = kanboardPositiveField(i, "Time estimate (hours)")
		t.Score = kanboardPositiveField(i, "Score")
		if value := jsGet(i.CustomFields, "Reference"); value != nil {
			t.Reference = cdString(value)
		}
		out.Tasks = append(out.Tasks, t)
	}
	return out
}

var kanboardExportRecurrence = map[string][2]int{"daily": {1, 0}, "weekly": {7, 0}, "monthly": {1, 1}}

func kanboardPositiveField(item extItem, name string) float64 {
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

type opTitle struct {
	Title string `json:"title,omitempty"`
}

type opHref struct {
	Href string `json:"href"`
}

// opStatus is always written, its title "" too.
type opStatus struct {
	Title string `json:"title"`
}

type opLinks struct {
	Status      opStatus `json:"status"`
	Assignee    *opTitle `json:"assignee,omitempty"`
	Responsible *opTitle `json:"responsible,omitempty"`
	Author      *opTitle `json:"author,omitempty"`
	Parent      *opHref  `json:"parent,omitempty"`
}

type opRaw struct {
	Raw string `json:"raw"`
}

type opActivity struct {
	Type      string `json:"_type"`
	Comment   opRaw  `json:"comment"`
	CreatedAt string `json:"createdAt,omitempty"`
	Links     struct {
		User opTitle `json:"user"`
	} `json:"_links"`
}

type opActivities struct {
	Activities []opActivity `json:"activities"`
}

type opElement struct {
	ID          int           `json:"id"`
	Subject     string        `json:"subject"`
	Description opRaw         `json:"description"`
	DueDate     string        `json:"dueDate,omitempty"`
	StartDate   string        `json:"startDate,omitempty"`
	CreatedAt   string        `json:"createdAt,omitempty"`
	Links       opLinks       `json:"_links"`
	Embedded    *opActivities `json:"_embedded,omitempty"`
}

func formatOpenProject(d extBoard) any {
	type opCollection struct {
		Embedded struct {
			Elements []opElement `json:"elements"`
		} `json:"_embedded"`
	}
	ids := map[string]int{}
	for k, i := range d.Items {
		ids[i.CardID] = k + 1 // a Map's set: the last card of an id wins
	}
	var out opCollection
	out.Embedded.Elements = []opElement{}
	for _, i := range d.Items {
		e := opElement{ID: ids[i.CardID], Subject: i.Title, Description: opRaw{Raw: i.Description}, DueDate: i.DueAt,
			StartDate: i.StartAt, CreatedAt: i.CreatedAt, Links: opLinks{Status: opStatus{Title: i.ListTitle}}}
		if i.Owner != "" {
			e.Links.Assignee = &opTitle{Title: i.Owner}
		}
		if len(i.Assignees) > 0 {
			e.Links.Responsible = &opTitle{Title: i.Assignees[0]}
		}
		if i.Creator != "" {
			e.Links.Author = &opTitle{Title: i.Creator}
		}
		if n, ok := ids[i.ParentCardID]; ok && i.ParentCardID != "" {
			e.Links.Parent = &opHref{Href: "/api/v3/work_packages/" + strconv.Itoa(n)}
		}
		if len(i.Comments) > 0 {
			acts := &opActivities{}
			for _, c := range i.Comments {
				a := opActivity{Type: "Activity::Comment", Comment: opRaw{Raw: c.Text}, CreatedAt: c.Date}
				a.Links.User = opTitle{Title: c.Author}
				acts.Activities = append(acts.Activities, a)
			}
			e.Embedded = acts
		}
		out.Embedded.Elements = append(out.Embedded.Elements, e)
	}
	return out
}

// --- GitHub, Gitea, Forgejo

type ghLabel struct {
	Name string `json:"name"`
}

func formatGithubLike(d extBoard) any {
	out := []jsObject{}
	for _, i := range d.Items {
		closed := isClosedList(i.ListTitle)
		labels := []jsObject{}
		for _, name := range i.Labels {
			labels = append(labels, jsObject{{"name", name}})
		}
		issue := jsObject{{"title", i.Title}, {"body", i.Description}, {"state", map[bool]string{true: "closed", false: "open"}[closed]}, {"labels", labels}}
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
		if estimate, err := strconv.ParseFloat(fmt.Sprint(jsGet(i.CustomFields, "Time estimate (hours)")), 64); err == nil && estimate > 0 && estimate <= 2501999792983 {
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
	Title       string   `json:"title"`
	Description string   `json:"description"`
	State       string   `json:"state"`
	Labels      []string `json:"labels"`
	DueDate     string   `json:"due_date,omitempty"`
	Assignees   []glUser `json:"assignees,omitempty"`
	Author      *glUser  `json:"author,omitempty"`
	CreatedAt   string   `json:"created_at,omitempty"`
	ClosedAt    string   `json:"closed_at,omitempty"`
	Notes       []glNote `json:"notes,omitempty"`
	Iteration   jsObject `json:"iteration,omitempty"`
	Milestone   jsObject `json:"milestone,omitempty"`
}

func gitLabPlanning(rows []map[string]any, sprint bool) map[string]jsObject {
	result := map[string]jsObject{}
	for index, row := range rows {
		state := strOf(row["state"])
		fields := jsObject{{"id", index + 1}, {"iid", index + 1}, {"title", strOf(row["name"])}}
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
		if date := isoDate(row["plannedStart"]); date != "" {
			fields.set("start_date", date[:10])
		}
		if date := isoDate(row["plannedEnd"]); date != "" {
			fields.set("due_date", date[:10])
		}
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
		card := jsObject{{"id", item.CardID}, {"name", item.Title}, {"desc", item.Description}, {"pos", n + 1},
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
	GID string `json:"gid"`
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
	Name string `json:"name"`
}

type asanaSection struct {
	Section asanaSectionName `json:"section"`
}

type asanaTask struct {
	Dependencies []asanaGID     `json:"dependencies,omitempty"`
	GID          string         `json:"gid"`
	Name         string         `json:"name"`
	Notes        string         `json:"notes"`
	Completed    bool           `json:"completed"`
	CompletedAt  string         `json:"completed_at,omitempty"`
	DueOn        string         `json:"due_on,omitempty"`
	TimeMinutes  float64        `json:"actual_time_minutes,omitempty"`
	StartOn      string         `json:"start_on,omitempty"`
	CreatedAt    string         `json:"created_at,omitempty"`
	Assignee     *asanaName     `json:"assignee,omitempty"`
	Parent       *asanaGID      `json:"parent,omitempty"`
	Memberships  []asanaSection `json:"memberships"`
	Tags         []ghLabel      `json:"tags"`
	CustomFields []jsObject     `json:"custom_fields,omitempty"`
	Subtasks     []asanaSubtask `json:"subtasks,omitempty"`
	Stories      []asanaStory   `json:"stories,omitempty"`
}

func formatAsana(d extBoard) any {
	type asanaDoc struct {
		Data []asanaTask `json:"data"`
	}
	out := asanaDoc{Data: []asanaTask{}}
	blockers := externalBlockers(d.Items)

	for _, i := range d.Items {
		closed := isClosedList(i.ListTitle)
		a := asanaTask{GID: i.CardID, Name: i.Title, Notes: i.Description, Completed: closed, DueOn: i.DueAt, StartOn: i.StartAt,
			CreatedAt: i.CreatedAt, Memberships: []asanaSection{{Section: asanaSectionName{Name: i.ListTitle}}}, Tags: []ghLabel{}}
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
