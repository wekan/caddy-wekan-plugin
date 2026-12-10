package web

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The tools' Excel imports - Wrike's and Teamwork.com's templates - as
// Node.js WeKan's wrikeFormat.js and teamworkFormat.js write their rows and
// server/lib/wrikeWorkbook.js and teamworkWorkbook.js their workbooks. The
// rows are checked against WeKan's formatters (testdata/external), the
// workbooks by reading them back.

var (
	wrikeWorkflowColumns = []string{"Default task workflow", "Default project workflow", "Workflow", "Status", "Custom Status"}
	wrikeExportColumns   = append(append([]string{"Key", "Parent Task", "Title"}, wrikeWorkflowColumns...),
		"Priority", "Assigned To", "Start Date", "Duration", "End Date", "Depends On", "Start Date Constraint", "Description")
	teamworkColumns = []string{"Tasklist", "Task", "Description", "Assign to", "Start date", "Due date",
		"Priority", "Estimated time", "Tags", "Status"}
)

type workbookRows struct {
	Sheet string  `json:"sheet,omitempty"`
	Name  string  `json:"name,omitempty"`
	Rows  [][]any `json:"rows"`
}

// formatWrikeRows is WeKan's: the import template on a "Tasks" sheet, a
// folder row above each swimlane's cards but Default's, sequential Keys, each
// card's list as its custom status in the workflow named after the board.
func formatWrikeRows(d extBoard, rules []bson.M) workbookRows {
	var lists []bson.M
	if len(d.Lists) > 0 {
		for _, l := range d.Lists {
			lists = append(lists, bson.M{"title": l.Title, "color": l.Color})
		}
	} else {
		var titles []string
		for _, i := range d.Items {
			if i.ListTitle != "" && !contains(titles, i.ListTitle) {
				titles = append(titles, i.ListTitle)
				lists = append(lists, bson.M{"title": i.ListTitle})
			}
		}
	}
	wf, statusOf := wrikeWorkflowParts(d.Board.Title, lists, rules)
	workflowName := wf[1].Value.([]any)[0].(jsObject)[0].Value.(string)
	columns := append([]string(nil), wrikeExportColumns...)
	for _, item := range d.Items {
		for _, field := range item.CustomFields {
			name := jsLower(field.Key)
			if name != "priority" && name != "duration" && wrikeRoleOf(field.Key) == "" && !contains(columns, field.Key) {
				columns = append(columns, field.Key)
			}
		}
	}
	rows := [][]any{toAny(columns)}
	priorities := map[string]string{
		"urgent": "High", "highest": "High", "high": "High",
		"medium": "Normal", "normal": "Normal", "low": "Low", "lowest": "Low",
	}
	lane := func(i extItem) string {
		if i.SwimlaneTitle != "" && i.SwimlaneTitle != "Default" {
			return i.SwimlaneTitle
		}
		return "Default"
	}
	var lanes []string
	for _, i := range d.Items {
		if !contains(lanes, lane(i)) {
			lanes = append(lanes, lane(i))
		}
	}
	// Default first: its cards need no folder row (a stable sort).
	if n := indexOf(lanes, "Default"); n > 0 {
		lanes = append(append([]string{"Default"}, lanes[:n]...), lanes[n+1:]...)
	}
	keyOf := map[string]int{}
	type entry struct {
		folder string
		item   *extItem
		key    int
	}
	var order []entry
	next := 1
	for _, ln := range lanes {
		if ln != "Default" {
			order = append(order, entry{folder: ln, key: next})
			next++
		}
		for n := range d.Items {
			if lane(d.Items[n]) != ln {
				continue
			}
			keyOf[d.Items[n].CardID] = next
			order = append(order, entry{item: &d.Items[n], key: next})
			next++
		}
	}
	predecessors := map[string][]string{}
	for _, item := range d.Items {
		if keyOf[item.CardID] == 0 {
			continue
		}
		for _, dep := range item.Dependencies {
			if dep.CardID == item.CardID || keyOf[dep.CardID] == 0 {
				continue
			}
			target, predecessor := item.CardID, dep.CardID
			switch dep.Type {
			case "blocks":
				target, predecessor = predecessor, target
			case "is-blocked-by":
			default:
				continue
			}
			ref := strconv.Itoa(keyOf[predecessor]) + "FS"
			if !contains(predecessors[target], ref) {
				predecessors[target] = append(predecessors[target], ref)
			}
		}
	}

	for _, e := range order {
		if e.item == nil {
			var parts []string
			for _, p := range strings.Split(e.folder, "/") {
				if t := jsTrim(p); t != "" {
					parts = append(parts, t)
				}
			}
			path := strings.Join(parts, "/")
			if path == "" {
				path = "Folder"
			}
			row := make([]any, len(columns))
			for c, name := range columns {
				switch name {
				case "Key":
					row[c] = e.key
				case "Title":
					row[c] = "/" + path + "/"
				case "Default task workflow":
					row[c] = workflowName
				default:
					row[c] = ""
				}
			}
			rows = append(rows, row)
			continue
		}
		i := *e.item
		title := jsTrim(i.Title)
		if title == "" {
			title = "Untitled"
		}
		var parent any = ""
		if n, ok := keyOf[i.ParentCardID]; ok && i.ParentCardID != "" {
			parent = n
		}
		statusName, group := statusOf(i.ListTitle)
		fieldText := func(name string) string {
			for _, field := range i.CustomFields {
				if jsLower(field.Key) == name {
					return cdString(field.Value)
				}
			}
			return ""
		}
		priority := priorities[jsLower(jsTrim(fieldText("priority")))]
		v := map[string]any{"Key": e.key, "Parent Task": parent, "Title": title, "Workflow": workflowName, "Status": group,
			"Custom Status": statusName, "Priority": priority, "Assigned To": strings.Join(people(i), ", "), "Start Date": obsidianDay(i.StartAt),
			"Duration": fieldText("duration"), "End Date": obsidianDay(i.DueAt), "Depends On": strings.Join(predecessors[i.CardID], ", "), "Start Date Constraint": "", "Description": i.Description}
		row := make([]any, len(columns))
		for c, name := range columns {
			if x, ok := v[name]; ok {
				row[c] = x
			} else if value := jsGet(i.CustomFields, name); value != nil {
				row[c] = value
			} else {
				row[c] = ""
			}
		}
		rows = append(rows, row)
	}
	return workbookRows{Sheet: "Tasks", Rows: rows}
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for k, s := range ss {
		out[k] = s
	}
	return out
}

func indexOf(list []string, s string) int {
	for k, x := range list {
		if x == s {
			return k
		}
	}
	return -1
}

// teamworkDay is a date as a Date at 00:00 UTC, or "".
func teamworkDay(iso string) any {
	t := parseISO(iso)
	if t.IsZero() {
		return ""
	}
	return jsDate(time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC))
}

// formatTeamworkSheet is WeKan's: Teamwork.com's task import template, a
// subtask after its parent with one "-" a level when both are in one list.
func formatTeamworkSheet(d extBoard) workbookRows {
	byID := map[string]int{}
	for n, i := range d.Items {
		byID[i.CardID] = n // a Map's set: the last card of an id wins
	}
	parentOf := func(n int) int {
		i := d.Items[n]
		p, ok := byID[i.ParentCardID]
		if i.ParentCardID == "" || !ok || p == n || d.Items[p].ListTitle != i.ListTitle {
			return -1
		}
		return p
	}
	children := map[int][]int{}
	var roots []int
	for n := range d.Items {
		if p := parentOf(n); p >= 0 {
			children[p] = append(children[p], n)
		} else {
			roots = append(roots, n)
		}
	}
	rows := [][]any{toAny(teamworkColumns)}
	seen := map[int]bool{}
	var write func(n, depth int)
	write = func(n, depth int) {
		if seen[n] {
			return
		}
		seen[n] = true
		i := d.Items[n]
		title := strings.TrimLeftFunc(i.Title, func(r rune) bool { return r == '-' || r == '#' || r == '>' || jsSpace(r) })
		if title = jsTrim(title); title == "" {
			title = "Untitled"
		}
		list := i.ListTitle
		if list == "" {
			list = "Tasks"
		}
		var tags []string
		for _, l := range i.Labels {
			if t := jsTrim(strings.ReplaceAll(l, ",", " ")); t != "" {
				tags = append(tags, t)
			}
		}
		status := "Active"
		if complete, _ := jsGet(i.CustomFields, "Complete").(bool); complete || i.DueComplete || i.EndAt != "" {
			status = "Complete"
		}
		priority := jsLower(cdOr(jsGet(i.CustomFields, "Priority")))
		if !contains(teamworkPriority, priority) {
			priority = ""
		}
		estimate := ""
		if hours, ok := jsToNumber(cdString(jsGet(i.CustomFields, "Estimated time (hours)"))); ok {
			if minutes := math.Round(hours * 60); minutes > 0 && !math.IsInf(minutes, 0) {
				estimate = fmt.Sprintf("%02.0f:%02.0f", math.Floor(minutes/60), math.Mod(minutes, 60))
			}
		}
		rows = append(rows, []any{list, strings.Repeat("-", depth) + title, i.Description, strings.Join(people(i), ", "),
			teamworkDay(i.StartAt), teamworkDay(i.DueAt), priority, estimate, strings.Join(tags, ", "), status})
		for _, c := range children[n] {
			write(c, depth+1)
		}
	}
	for _, n := range roots {
		write(n, 0)
	}
	for n := range d.Items {
		write(n, 0) // a parent loop leaves cards no root reaches
	}
	name := d.Board.Title
	if name == "" {
		name = "Tasks"
	}
	return workbookRows{Name: name, Rows: rows}
}

// The workbooks, as WeKan's writers write them.
func wrikeWorkbook(r workbookRows) ([]byte, error) {
	var dates []int
	for c, h := range r.Rows[0] {
		if s, _ := h.(string); contains([]string{"start date", "end date", "start date constraint"}, strings.ToLower(jsTrim(s))) {
			dates = append(dates, c)
		}
	}
	return xlsxBook([]xlsxSpec{{Name: "Tasks", Rows: r.Rows, BoldRow: 1, DateCols: dates}})
}

func teamworkWorkbook(r workbookRows) ([]byte, error) {
	title := xlsxSheetName(jsTrim(strings.Map(func(c rune) rune {
		if strings.ContainsRune(`\/?*[]:`, c) {
			return ' '
		}
		return c
	}, r.Name)), "Tasks")
	return xlsxBook([]xlsxSpec{{Name: title, Rows: r.Rows, BoldRow: 1}})
}

// --- monday.com, Businessmap and Microsoft Planner, as WeKan's
// mondayFormat.js, businessmapFormat.js and plannerFormat.js write their
// rows and mondayWorkbook.js, businessmapWorkbook.js and plannerWorkbook.js
// their workbooks.

type workbookSheet struct {
	Name string  `json:"name"`
	Rows [][]any `json:"rows"`
}

type workbookSheets struct {
	Sheets []workbookSheet `json:"sheets"`
}

var mondayColumns = []string{"Name", "Group", "Status", "Person", "Date", "Timeline", "Tags", "Priority", "Description", "Item ID"}

func formatMondaySheets(d extBoard) workbookSheets {
	columns := append([]string(nil), mondayColumns...)
	for _, item := range d.Items {
		for _, field := range item.CustomFields {
			if mondayRoleOf(field.Key) == "" && !contains(columns, field.Key) {
				columns = append(columns, field.Key)
			}
		}
	}
	rows := [][]any{toAny(columns)}
	for _, i := range d.Items {
		name := jsTrim(i.Title)
		if name == "" {
			name = "Untitled"
		}
		group := ""
		if i.SwimlaneTitle != "" && i.SwimlaneTitle != "Default" {
			group = i.SwimlaneTitle
		}
		timeline := ""
		if i.StartAt != "" && i.DueAt != "" {
			timeline = obsidianDay(i.StartAt) + " - " + obsidianDay(i.DueAt)
		}
		tags := make([]string, len(i.Labels))
		for k, l := range i.Labels {
			tags[k] = strings.ReplaceAll(l, ",", " ")
		}
		priority := ""
		if value := jsGet(i.CustomFields, "Priority"); value != nil {
			priority = cdString(value)
		}
		row := []any{name, group, i.ListTitle, strings.Join(people(i), ", "), obsidianDay(i.DueAt), timeline,
			strings.Join(tags, ", "), priority, i.Description, i.CardID}
		for _, column := range columns[len(mondayColumns):] {
			row = append(row, jsGet(i.CustomFields, column))
		}
		rows = append(rows, row)
	}
	title := d.Board.Title
	if title == "" {
		title = "board"
	}
	return workbookSheets{Sheets: []workbookSheet{{Name: jsSlice16(strings.ToLower(title), 31), Rows: rows}}}
}

func formatBusinessmapSheets(d extBoard) workbookSheets {
	type bmRow struct {
		v        map[string]any
		comments []string
		extra    jsObject
	}
	var rows []bmRow
	var extraNames []string
	cardIDs := map[string]any{}
	for _, item := range d.Items {
		cardIDs[item.CardID] = jsGet(item.CustomFields, "Card ID")
	}
	priorities := map[string]string{
		"low": "low", "lowest": "low", "minor": "low",
		"average": "average", "medium": "average", "normal": "average",
		"high": "high", "major": "high",
		"critical": "critical", "urgent": "critical", "highest": "critical", "blocker": "critical",
	}
	for _, i := range d.Items {
		color := ""
		if len(i.Color) == 7 && kanriHexPattern.MatchString(i.Color) && strings.HasPrefix(i.Color, "#") {
			color = strings.ToUpper(i.Color)
		} else if hex := wekanColorHex[i.Color]; hex != "" {
			color = strings.ToUpper(hex)
		}
		var labels []string
		for _, l := range i.Labels {
			if t := jsTrim(strings.ReplaceAll(l, ",", " ")); t != "" {
				labels = append(labels, t)
			}
		}
		tags := strings.Join(labels, ", ")
		if len(labels) == 1 && strings.IndexFunc(labels[0], jsSpace) >= 0 {
			tags = labels[0] + "," // a lone tag with a space is not split
		}
		title := jsTrim(i.Title)
		if title == "" {
			title = "Untitled"
		}
		var comments []string
		for _, c := range i.Comments {
			t := jsTrim(c.Text)
			if t == "" {
				continue
			}
			if c.Author != "" {
				t = c.Author + ": " + t
			}
			comments = append(comments, t)
		}
		lane := ""
		if i.SwimlaneTitle != "" && i.SwimlaneTitle != "Default" {
			lane = i.SwimlaneTitle
		}
		values := map[string]any{"Title": title, "Description": i.Description,
			"Column": i.ListTitle, "Lane": lane, "Owner": i.Owner, "Co-Owners": strings.Join(uniqueKeep(i.Assignees), ", "),
			"Color": color, "Tags": tags, "Deadline": obsidianDay(i.DueAt), "Start Date": obsidianDay(i.StartAt),
			"End Date": obsidianDay(i.EndAt), "Parent": ""}
		for _, name := range businessmapFieldOfRole {
			values[name] = ""
			if value := jsGet(i.CustomFields, name); value != nil {
				values[name] = value
			}
		}
		values["Priority"] = priorities[jsLower(jsTrim(cdOr(values["Priority"])))]
		size, ok := jsToNumber(cdString(values["Size"]))
		if ok && size >= 0 && !math.IsInf(size, 0) && values["Size"] != "" {
			values["Size"] = size
		} else {
			values["Size"] = ""
		}
		if parentID := cardIDs[i.ParentCardID]; i.ParentCardID != "" && parentID != nil {
			values["Parent"] = parentID
		}
		var extra jsObject
		for _, field := range i.CustomFields {
			if businessmapRole(field.Key) != "" {
				continue
			}
			if !contains(extraNames, field.Key) {
				extraNames = append(extraNames, field.Key)
			}
			extra = append(extra, field)
		}
		rows = append(rows, bmRow{v: values, comments: comments, extra: extra})
	}
	always := []string{"Title", "Description", "Column", "Lane", "Owner", "Co-Owners", "Tags", "Deadline", "Color"}
	optional := []string{"Card ID", "Custom Card ID", "Workflow name", "Priority", "Size", "Type", "Start Date", "End Date", "Planned Start", "Planned End", "Track", "Parent"}
	order := []string{"Card ID", "Custom Card ID", "Title", "Description", "Workflow name", "Column", "Lane", "Owner", "Co-Owners",
		"Priority", "Color", "Size", "Tags", "Deadline", "Start Date", "End Date", "Type", "Planned Start", "Planned End", "Track", "Parent"}
	var named []string
	for _, n := range order {
		if contains(always, n) {
			named = append(named, n)
			continue
		}
		if contains(optional, n) {
			for _, r := range rows {
				if r.v[n] != "" {
					named = append(named, n)
					break
				}
			}
		}
	}
	nComments := 0
	for _, r := range rows {
		nComments = max(nComments, len(r.comments))
	}
	header := append(toAny(named), toAny(repeatCells("Comment", nComments))...)
	out := [][]any{append(header, toAny(extraNames)...)}
	for _, r := range rows {
		row := []any{}
		for _, n := range named {
			row = append(row, r.v[n])
		}
		for k := 0; k < nComments; k++ {
			c := ""
			if k < len(r.comments) {
				c = r.comments[k]
			}
			row = append(row, c)
		}
		for _, name := range extraNames {
			row = append(row, jsGet(r.extra, name))
		}
		out = append(out, row)
	}
	title := d.Board.Title
	if title == "" {
		title = "Cards"
	}
	return workbookSheets{Sheets: []workbookSheet{{Name: jsSlice16(title, 31), Rows: out}}}
}

// uniqueKeep is values.filter(Boolean), in order, repeats kept.
func uniqueKeep(values []string) []string {
	var out []string
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

var plannerColumns = []string{"Task ID", "Task Name", "Bucket Name", "Progress", "Priority", "Assigned To",
	"Created By", "Created Date", "Start Date", "Due Date", "Late", "Completed Date", "Completed By",
	"Description", "Completed Checklist Items", "Checklist Items", "Labels"}

// plannerDateText is MM/DD/YYYY, as Planner writes a date.
func plannerDateText(iso string) string {
	if t := parseISO(iso); !t.IsZero() {
		return t.Format("01/02/2006")
	}
	return ""
}

func formatPlannerRows(d extBoard, now time.Time) workbookRows {
	title := d.Board.Title
	if title == "" {
		title = "WeKan board"
	}
	rows := [][]any{{"Plan name", title}, {"Plan ID", d.Board.ID}, {"Date of export", now.UTC().Format("01/02/2006")}, {}, toAny(plannerColumns)}
	for _, i := range d.Items {
		progress, _ := jsGet(i.CustomFields, "Progress").(string)
		if !contains(plannerProgress, progress) {
			progress = "Not started"
			if i.EndAt != "" {
				progress = "Completed"
			}
		}
		completed := progress == "Completed"
		priority, _ := jsGet(i.CustomFields, "Priority").(string)
		if !contains(plannerPriority, priority) {
			priority = "Medium"
		}
		entries := checklistEntries(i)
		done := 0
		var items []string
		for _, x := range entries {
			if x.Done {
				done++
			}
			if t := jsTrim(strings.ReplaceAll(x.Title, ";", ",")); t != "" {
				items = append(items, t)
			}
		}
		count := ""
		if len(entries) > 0 {
			count = strconv.Itoa(done) + "/" + strconv.Itoa(len(entries))
		}
		labels := make([]string, len(i.Labels))
		for k, l := range i.Labels {
			labels[k] = strings.ReplaceAll(l, ";", ",")
		}
		late := "false"
		if due := parseISO(i.DueAt); !due.IsZero() && !completed && due.Before(now) {
			late = "true"
		}
		name := jsTrim(i.Title)
		if name == "" {
			name = "Untitled"
		}
		bucket := i.ListTitle
		if bucket == "" {
			bucket = "No bucket"
		}
		creator := i.Creator
		if creator == "" {
			creator = i.RequestedBy
		}
		completedDate, completedBy := "", ""
		if completed {
			completedDate = plannerDateText(i.EndAt)
			completedBy = cdOr(jsGet(i.CustomFields, "Completed By"))
		}
		rows = append(rows, []any{i.CardID, name, bucket, progress, priority, strings.Join(people(i), ";"), creator,
			plannerDateText(i.CreatedAt), plannerDateText(i.StartAt), plannerDateText(i.DueAt), late, completedDate, completedBy,
			i.Description, count, strings.Join(items, ";"), strings.Join(labels, ";")})
	}
	return workbookRows{Sheet: "Tasks", Rows: rows}
}

func sheetsWorkbook(w workbookSheets) ([]byte, error) {
	var specs []xlsxSpec
	for n, sh := range w.Sheets {
		bold := 0
		if len(sh.Rows) > 0 {
			bold = 1
		}
		specs = append(specs, xlsxSpec{Name: xlsxSheetName(sh.Name, "sheet"+strconv.Itoa(n+1)), Rows: sh.Rows, BoldRow: bold})
	}
	return xlsxBook(specs)
}

func plannerWorkbook(r workbookRows) ([]byte, error) {
	bold := 0
	for n, row := range r.Rows {
		for _, c := range row {
			if c == "Task Name" {
				bold = n + 1
				break
			}
		}
		if bold != 0 {
			break
		}
	}
	return xlsxBook([]xlsxSpec{{Name: "Tasks", Rows: r.Rows, BoldRow: bold}})
}
