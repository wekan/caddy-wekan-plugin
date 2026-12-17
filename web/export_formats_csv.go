package web

import (
	"math/big"
	"strconv"
	"strings"
	"time"
)

// Leo's outline and the CSV that MeisterTask, Todoist, Linear and TickTick
// import, as Node.js WeKan's leoOutlineFormat.js, meistertaskCsvFormat.js,
// todoistCsvFormat.js, linearCsvFormat.js and ticktickCsvFormat.js write
// them - checked byte for byte against those (TestExternalFormatsAreWeKans).

// csvField is the formatters' field(): quoted when it holds a comma, a quote
// or a line break.
func csvField(v string) string {
	if strings.ContainsAny(v, "\",\r\n") {
		return `"` + strings.ReplaceAll(v, `"`, `""`) + `"`
	}
	return v
}

func writeCSVRows(rows [][]string, field func(string) string, eol string) string {
	lines := make([]string, len(rows))
	for i, cells := range rows {
		out := make([]string, len(cells))
		for k, c := range cells {
			out[k] = field(c)
		}
		lines[i] = strings.Join(out, ",")
	}
	return strings.Join(lines, eol) + eol
}

// --- Leo

var leoEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
var leoBodyLineBreaks = strings.NewReplacer("\r", "&#13;", "\n", "&#10;")

// formatLeo is WeKan's: lists, cards and checklists as nested nodes, each
// numbered as it is made - a node before its children.
func formatLeo(d extBoard, includePeople bool) string {
	planning := exportTextPlanning(d)
	next := 0
	var bodies []string
	type kid func(indent string) string
	var node func(headline, body, stamp string, marked bool, kids []kid, indent, extra string) string
	node = func(headline, body, stamp string, marked bool, kids []kid, indent, extra string) string {
		next++
		gnx := "wekan." + stamp + "." + strconv.Itoa(next)
		if body != "" {
			bodies = append(bodies, `<t tx="`+gnx+`">`+leoBodyLineBreaks.Replace(leoEscape.Replace(body))+"</t>")
		}
		mark := ""
		if marked {
			mark = ` a="M"`
		}
		open := indent + `<v t="` + gnx + `"` + mark + extra + "><vh>" + leoEscape.Replace(headline) + "</vh>"
		if len(kids) == 0 {
			return open + "</v>"
		}
		parts := make([]string, len(kids))
		for k, f := range kids {
			parts[k] = f(indent + "  ")
		}
		return open + "\n" + strings.Join(parts, "\n") + "\n" + indent + "</v>"
	}
	var vnodes []string
	seen := map[string]bool{}
	for _, l := range d.Lists {
		if seen[l.Title] {
			continue
		}
		seen[l.Title] = true
		var cards []kid
		for _, i := range d.Items {
			if i.ListTitle != l.Title {
				continue
			}
			i := i
			cards = append(cards, func(indent string) string {
				var cls []kid
				for _, c := range i.Checklists {
					c := c
					cls = append(cls, func(ind string) string {
						var xs []kid
						for _, x := range c.Items {
							x := x
							xs = append(xs, func(in string) string { return node(x.Title, "", "1", x.Done, nil, in, "") })
						}
						return node(c.Title, "", "1", false, xs, ind, "")
					})
				}
				stamp := "1"
				if created := parseISO(i.CreatedAt); !created.IsZero() {
					stamp = created.Format("20060102150405")
				}
				body := outlineCardBody(i)
				if lines := planning(i); len(lines) > 0 {
					if body != "" {
						body += "\n"
					}
					body += strings.Join(lines, "\n")
				}
				return node(i.Title, body, stamp, isClosedList(i.ListTitle), cls, indent, outlinePeopleAttrs(i, includePeople))
			})
		}
		vnodes = append(vnodes, node(l.Title, "", "1", false, cards, "", ""))
	}
	lines := []string{`<?xml version="1.0" encoding="utf-8"?>`, `<leo_file xmlns:leo="http://leoeditor.com/namespaces/leo-python-editor/1.1">`,
		`<leo_header file_format="2" wekan_board="` + leoEscape.Replace(d.Board.Title) + `"/>`, "<vnodes>"}
	lines = append(lines, vnodes...)
	lines = append(lines, "</vnodes>", "<tnodes>")
	lines = append(lines, bodies...)
	lines = append(lines, "</tnodes>", "</leo_file>", "")
	return strings.Join(lines, "\n")
}

// --- MeisterTask

func formatMeisterTaskCsv(d extBoard) string {
	planning := exportTextPlanning(d)
	project := d.Board.Title
	if project == "" {
		project = "WeKan board"
	}
	rows := [][]string{{"project", "section", "name", "notes", "due_date", "status", "tags"}}
	for _, i := range d.Items {
		section := i.ListTitle
		if section == "" {
			section = "No section"
		}
		name := jsTrim(i.Title)
		if name == "" {
			name = "Untitled"
		}
		due := ""
		if t := parseISO(i.DueAt); !t.IsZero() {
			due = t.Format("2006-01-02T15:04:05") + "+00:00"
		}
		status := "1"
		if i.EndAt != "" {
			status = "2"
		}
		var tags []string
		for _, l := range i.Labels {
			if t := jsTrim(strings.ReplaceAll(l, ";", ",")); t != "" {
				tags = append(tags, t)
			}
		}
		description := outlineCardBody(i)
		for _, line := range planning(i) {
			if description != "" {
				description += "\n"
			}
			description += line
		}
		rows = append(rows, []string{project, section, name, description, due, status, strings.Join(tags, "; ")})
	}
	return writeCSVRows(rows, csvField, "\r\n")
}

// --- Todoist

var todoistColumns = []string{"TYPE", "CONTENT", "DESCRIPTION", "PRIORITY", "INDENT", "AUTHOR", "RESPONSIBLE",
	"DATE", "DATE_LANG", "TIMEZONE", "DURATION", "DURATION_UNIT", "DEADLINE", "DEADLINE_LANG"}

// todoistDate is csvDate(): "2026-10-10", or with the time when it is not
// midnight UTC.
func todoistDate(iso string) string {
	t := parseISO(iso)
	if t.IsZero() {
		return ""
	}
	if c := t.Format("15:04"); c != "00:00" {
		return t.Format("2006-01-02") + " " + c
	}
	return t.Format("2006-01-02")
}

func formatTodoistCsv(d extBoard) string {
	planning := exportTextPlanning(d)
	row := func(values map[string]string) []string {
		out := make([]string, len(todoistColumns))
		for k, c := range todoistColumns {
			out[k] = values[c]
		}
		return out
	}
	rows := [][]string{todoistColumns, row(map[string]string{"TYPE": "meta", "CONTENT": "view_style=board"})}
	section := func(i extItem) string {
		if i.ListTitle == "" {
			return "No section"
		}
		return i.ListTitle
	}
	var lists []string
	for _, i := range d.Items {
		if !contains(lists, section(i)) {
			lists = append(lists, section(i))
		}
	}
	for _, list := range lists {
		if list != "No section" {
			rows = append(rows, row(map[string]string{"TYPE": "section", "CONTENT": list}))
		}
		for _, i := range d.Items {
			if section(i) != list {
				continue
			}
			priority := ""
			var tags []string
			for _, l := range i.Labels {
				if len(l) == 2 && l[0] == 'p' && l[1] >= '1' && l[1] <= '3' {
					if priority == "" {
						priority = l[1:]
					}
					continue
				}
				tags = append(tags, "@"+jsCollapse(jsTrim(l), "_"))
			}
			if priority == "" {
				priority = "4"
			}
			title := jsTrim(jsCollapse(i.Title, " "))
			if title == "" {
				title = "Untitled"
			}
			description := outlineCardBody(i)
			for _, line := range planning(i) {
				if description != "" {
					description += "\n"
				}
				description += line
			}
			v := map[string]string{"TYPE": "task", "CONTENT": strings.Join(append([]string{title}, tags...), " "), "DESCRIPTION": description,
				"PRIORITY": priority, "INDENT": "1", "RESPONSIBLE": i.Owner}
			start, due := todoistDate(i.StartAt), todoistDate(i.DueAt)
			// A repeating DATE can coexist with DEADLINE, but not a start date.
			repeat := ""
			switch i.Recurrence {
			case "daily":
				repeat = "every day"
			case "weekly":
				repeat = "every week"
			case "monthly":
				repeat = "every month"
			}
			switch {
			case start == "" && repeat != "":
				v["DATE"], v["DEADLINE"] = repeat, due
			case start != "" && due == "" && repeat != "":
				v["DATE"] = start
			case start != "" && due != "":
				v["DATE"], v["DEADLINE"] = start, due
			case due != "":
				v["DATE"] = due
			}
			if v["DATE"] != "" {
				v["DATE_LANG"], v["TIMEZONE"] = "en", "UTC"
			}
			if v["DEADLINE"] != "" {
				v["DEADLINE_LANG"] = "en"
			}
			rows = append(rows, row(v))
			for _, x := range checklistEntries(i) {
				// Todoist exports no completed tasks, so a finished item is left out too.
				if !x.Done {
					rows = append(rows, row(map[string]string{"TYPE": "task", "CONTENT": x.Title, "PRIORITY": "4", "INDENT": "2"}))
				}
			}
			for _, c := range i.Comments {
				if jsTrim(c.Text) != "" {
					rows = append(rows, row(map[string]string{"TYPE": "note", "CONTENT": c.Text, "AUTHOR": c.Author}))
				}
			}
		}
	}
	return writeCSVRows(rows, csvField, "\r\n")
}

// --- Linear

var linearColumns = []string{"ID", "Team", "Title", "Description", "Status", "Estimate", "Priority", "Project ID",
	"Project", "Creator", "Assignee", "Labels", "Cycle Number", "Cycle Name", "Cycle Start", "Cycle End", "Created",
	"Updated", "Started", "Triaged", "Completed", "Canceled", "Archived", "Due Date", "Parent issue", "Initiatives",
	"Project Milestone ID", "Project Milestone", "SLA Status"}

// linearField is Linear's field(): a value a spreadsheet would read as a
// formula starts with "'".
func linearField(v string) string {
	if r := []rune(v); len(r) > 0 && strings.ContainsRune("+-=@∑√∏<>＜＞≤≥＝≠±÷×", r[0]) {
		v = "'" + v
	}
	return csvField(v)
}

func formatLinearCsv(d extBoard) string {
	rows := [][]string{linearColumns}
	type cycle struct {
		number, name, start, end string
	}
	cycles := map[string]cycle{}
	reserved := map[string]bool{}
	for _, sprint := range d.Sprints {
		if strOf(sprint["state"]) == "cancelled" {
			continue
		}
		source := asM(sprint["provenance"])
		number := strOf(source["recordId"])
		number = number[strings.LastIndexByte(number, '#')+1:]
		n, err := strconv.ParseUint(number, 10, 53)
		if source["system"] == "linear" && err == nil && n > 0 && strconv.FormatUint(n, 10) == number && !reserved[number] {
			reserved[number] = true
			cycles[strOf(sprint["_id"])] = cycle{number: number}
		}
	}
	next := 1
	for _, sprint := range d.Sprints {
		if strOf(sprint["state"]) == "cancelled" {
			continue
		}
		start, end := isoDate(sprint["plannedStart"]), isoDate(sprint["plannedEnd"])
		if start != "" {
			start = start[:10]
		}
		if end != "" {
			end = end[:10]
		}
		if start != "" && end != "" && end < start {
			start, end = "", ""
		}
		id := strOf(sprint["_id"])
		number := cycles[id].number
		if number == "" {
			for reserved[strconv.Itoa(next)] {
				next++
			}
			number = strconv.Itoa(next)
			next++
		}
		cycles[id] = cycle{number, strOf(sprint["name"]), start, end}
	}
	type milestone struct{ id, name string }
	milestones := map[string]milestone{}
	for _, release := range d.Releases {
		if strOf(release["state"]) == "cancelled" {
			continue
		}
		id := strOf(release["_id"])
		exportID := id
		source := asM(release["provenance"])
		if record := strOf(source["recordId"]); strOf(source["system"]) == "linear" && record != "" {
			exportID = record
		}
		milestones[id] = milestone{exportID, strOf(release["name"])}
	}
	for _, i := range d.Items {
		title := jsTrim(i.Title)
		if title == "" {
			title = "Untitled"
		}
		status := i.ListTitle
		if status == "" {
			status = "No status"
		}
		team := ""
		if i.SwimlaneTitle != "" && i.SwimlaneTitle != "Default" {
			team = i.SwimlaneTitle
		}
		creator := i.RequestedBy
		if creator == "" {
			creator = i.Creator
		}
		labels := make([]string, len(i.Labels))
		for k, l := range i.Labels {
			labels[k] = strings.ReplaceAll(l, ",", " ")
		}
		due := ""
		if i.DueAt != "" {
			due = isoDate(parseISO(i.DueAt))[:10]
		}
		fields := i.CustomFields
		priority := jsOrString(jsGet(fields, "Priority"))
		switch priority {
		case "Urgent", "High", "Medium", "Low":
		default:
			priority = "No priority"
		}
		estimate := ""
		if raw := jsGet(fields, "Estimate"); raw != nil && raw != "" {
			switch raw.(type) {
			case int, int32, int64:
				raw = cdString(raw)
			}
			if number, ok := jsToNumber(raw); ok && !isInf(number) {
				estimate = jsStr(raw)
			}
		}
		completed, canceled := isoDate(parseISO(i.EndAt)), ""
		if value := jsGet(fields, "Canceled"); value == true || value == "true" {
			canceled, completed = completed, ""
		}
		v := map[string]string{"ID": i.CardID, "Team": team, "Title": title, "Description": i.Description, "Status": status,
			"Priority": priority, "Estimate": estimate, "Project ID": jsOrString(jsGet(fields, "Project ID")), "Project": jsOrString(jsGet(fields, "Project")), "Cycle Name": jsOrString(jsGet(fields, "Cycle")), "Creator": creator, "Assignee": i.Owner, "Labels": strings.Join(labels, ", "),
			"Created": isoDate(parseISO(i.CreatedAt)), "Updated": isoDate(parseISO(i.ModifiedAt)), "Started": isoDate(parseISO(i.StartAt)), "Triaged": isoDate(parseISO(jsOrString(jsGet(fields, "Triaged")))), "Completed": completed, "Canceled": canceled,
			"Due Date": due, "Parent issue": i.ParentCardID, "Initiatives": jsOrString(jsGet(fields, "Initiatives")), "SLA Status": jsOrString(jsGet(fields, "SLA Status"))}
		if i.Archived {
			v["Archived"] = i.ArchivedAt
		}
		if i.SprintID != "" {
			v["Cycle Name"] = ""
		}
		if cycle, ok := cycles[i.SprintID]; ok {
			v["Cycle Number"], v["Cycle Name"] = cycle.number, cycle.name
			v["Cycle Start"], v["Cycle End"] = cycle.start, cycle.end
		}
		releaseIDs := i.MilestoneReleaseIDs
		if len(releaseIDs) == 0 {
			releaseIDs = []string{i.ReleaseID}
		}
		for _, id := range releaseIDs {
			if release := milestones[id]; release.name != "" {
				v["Project Milestone ID"], v["Project Milestone"] = release.id, release.name
				break
			}
		}
		cells := make([]string, len(linearColumns))
		for k, c := range linearColumns {
			cells[k] = v[c]
		}
		rows = append(rows, cells)
	}
	return writeCSVRows(rows, linearField, "\r\n")
}

// --- TickTick

var ticktickColumns = []string{"Folder Name", "List Name", "Title", "Kind", "Tags", "Content", "Is Check list",
	"Start Date", "Due Date", "Reminder", "Repeat", "Priority", "Status", "Created Time", "Completed Time", "Order",
	"Timezone", "Is All Day", "Is Floating", "Column Name", "Column Order", "View Mode", "taskId", "parentId", "projectKind"}

func ticktickQuoted(v string) string { return `"` + strings.ReplaceAll(v, `"`, `""`) + `"` }

func ticktickStamp(iso string) string {
	if t := parseISO(iso); !t.IsZero() {
		return t.Format("2006-01-02T15:04:05") + "+0000"
	}
	return ""
}

// formatTickTickCsv is WeKan's: a backup TickTick's Import backup reads, the
// board as one TickTick list and its lists as that list's kanban columns.
func formatTickTickCsv(d extBoard, now time.Time) string {
	return tickTickCsv(d, now, false)
}

// Keep the standard backup layout unless People was explicitly selected.
func tickTickCsv(d extBoard, now time.Time, includePeople bool) string {
	columns := ticktickColumns
	var assignments [][]any
	if includePeople {
		assignments = make([][]any, len(d.Items))
		width := 1
		for k, item := range d.Items {
			assignments[k] = uniqStrings(people(item))
			width = max(width, len(assignments[k]))
		}
		columns = append(columns[:len(columns):len(columns)], "Assignee")
		for n := 2; n <= width; n++ {
			columns = append(columns, "Assignee "+strconv.Itoa(n))
		}
	}
	planning := exportTextPlanning(d)
	listName := d.Board.Title
	if listName == "" {
		listName = "WeKan board"
	}
	order := d.listTitles()
	ids := map[string]string{}
	for k, i := range d.Items {
		ids[i.CardID] = strconv.Itoa(k + 1) // a Map's set: the last card of an id wins
	}
	header := make([]string, len(columns))
	for k, c := range columns {
		header[k] = ticktickQuoted(c)
	}
	lines := []string{ticktickQuoted("Date: " + now.UTC().Format("2006-01-02") + "+0000"), ticktickQuoted("Version: 7.2"),
		ticktickQuoted("Status: \n0 Normal\n1 Completed\n2 Archived"), strings.Join(header, ",")}
	for k, i := range d.Items {
		entries := checklistEntries(i)
		var content []string
		if i.Description != "" {
			content = append(content, i.Description)
		}
		priority := map[string]string{"Low": "1", "Medium": "3", "High": "5"}[jsOrString(jsGet(i.CustomFields, "Priority"))]
		if priority == "" {
			priority = "0"
		}
		for _, field := range i.CustomFields {
			if field.Key == "Folder" || (field.Key == "Priority" && priority != "0") {
				continue
			}
			content = append(content, field.Key+": "+cdString(field.Value))
		}
		content = append(content, planning(i)...)
		for _, x := range entries {
			mark := "▫"
			if x.Done {
				mark = "▪"
			}
			if s := mark + x.Title; s != "" {
				content = append(content, s)
			}
		}
		var labels []string
		for _, l := range i.Labels {
			if t := jsTrim(strings.ReplaceAll(l, ",", " ")); t != "" {
				labels = append(labels, t)
			}
		}
		wontDo := contains(labels, "won't do")
		var tags []string
		for _, l := range labels {
			if l != "won't do" {
				tags = append(tags, l)
			}
		}
		allDay := true
		for _, v := range []string{i.StartAt, i.DueAt} {
			if v != "" && parseISO(v).Format("15:04:05") != "00:00:00" {
				allDay = false
			}
		}
		title := jsTrim(i.Title)
		if title == "" {
			title = "Untitled"
		}
		kind, check := "TEXT", "N"
		if len(entries) > 0 {
			kind, check = "CHECKLIST", "Y"
		}
		status := "0"
		if wontDo {
			status = "-1"
		} else if i.EndAt != "" {
			status = "1"
		}
		column := i.ListTitle
		if column == "" {
			column = "Tasks"
		}
		columnOrder := 0
		for n, t := range order {
			if t == i.ListTitle {
				columnOrder = n
				break
			}
		}
		taskID := ids[i.CardID]
		if taskID == "" {
			taskID = strconv.Itoa(k + 1)
		}
		parent := ""
		if i.ParentCardID != "" {
			parent = ids[i.ParentCardID]
		}
		repeat := ""
		if i.EndAt == "" {
			switch i.Recurrence {
			case "daily", "weekly", "monthly":
				repeat = "RRULE:FREQ=" + strings.ToUpper(i.Recurrence) + ";INTERVAL=1"
			}
		}
		v := map[string]string{"Folder Name": jsOrString(jsGet(i.CustomFields, "Folder")), "List Name": listName, "Title": title, "Kind": kind, "Tags": strings.Join(tags, ", "),
			"Content": strings.Join(content, "\n"), "Is Check list": check, "Start Date": ticktickStamp(i.StartAt),
			"Due Date": ticktickStamp(i.DueAt), "Priority": priority, "Repeat": repeat, "Status": status, "Created Time": ticktickStamp(i.CreatedAt),
			"Order": strconv.FormatInt(int64(k)*1099511627776, 10), "Timezone": "UTC", "Is Floating": "false",
			"Column Name": column, "Column Order": strconv.Itoa(columnOrder), "View Mode": "kanban", "taskId": taskID,
			"parentId": parent, "projectKind": "TASK"}
		if i.EndAt != "" {
			v["Completed Time"] = ticktickStamp(i.EndAt)
		}
		if i.StartAt != "" || i.DueAt != "" {
			v["Is All Day"] = strconv.FormatBool(allDay)
		}
		cells := make([]string, len(columns))
		for n, c := range columns {
			cells[n] = ticktickQuoted(v[c])
		}
		if includePeople {
			for n, name := range assignments[k] {
				cells[len(ticktickColumns)+n] = ticktickQuoted(strOf(name))
			}
		}
		lines = append(lines, strings.Join(cells, ","))
	}
	return strings.Join(lines, "\n") + "\n"
}

// repeatCells is repeat(value, count).
func repeatCells(v string, n int) []string {
	out := []string{}
	for k := 0; k < n; k++ {
		out = append(out, v)
	}
	return out
}

// monthDayYear is "Jun 2, 2026", read at UTC, as Pivotal and Quire write a date.
func monthDayYear(iso string) string {
	t := parseISO(iso)
	if t.IsZero() {
		return ""
	}
	return t.Format("Jan") + " " + strconv.Itoa(t.Day()) + ", " + strconv.Itoa(t.Year())
}

// uniqueNonEmpty is [...new Set(values.filter(Boolean))].
func uniqueNonEmpty(values []string) []string {
	out := []string{}
	for _, v := range values {
		if v != "" && !contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// --- ClickUp

var clickupColumns = []string{"Task ID", "Task Link", "Task Type", "Task Custom ID", "Task Name", "Task Content", "Status",
	"Date created", "Date created Text", "Due date", "Due date Text", "Start date", "Start date Text", "Parent ID", "Subtask IDs",
	"Attachments", "Assignees", "Tags", "Priority", "List Name", "Folder Name/Path", "Space Name", "Time Estimated",
	"Time Estimated Text", "Checklists", "Comments", "Assigned Comments", "Time Spent", "Time Spent Text", "Rolled Up Time",
	"Rolled Up Time Text", "Checklist"}

// clickupBracket is bracket(): "[A,B]", each without , [ or ].
func clickupBracket(values []string) string {
	if len(values) == 0 {
		return ""
	}
	clean := strings.NewReplacer(",", " ", "[", " ", "]", " ")
	out := make([]string, len(values))
	for k, v := range values {
		out[k] = jsTrim(clean.Replace(v))
	}
	return "[" + strings.Join(out, ",") + "]"
}

func clickupMillis(iso string) string {
	if t := parseISO(iso); !t.IsZero() {
		return strconv.FormatInt(t.UnixMilli(), 10)
	}
	return ""
}

func formatClickUpCsv(d extBoard) string {
	planning := exportTextPlanning(d)
	ids := map[string]bool{}
	for _, i := range d.Items {
		ids[i.CardID] = true
	}
	children := map[string][]string{}
	for _, i := range d.Items {
		if i.ParentCardID != "" && ids[i.ParentCardID] {
			children[i.ParentCardID] = append(children[i.ParentCardID], i.CardID)
		}
	}
	columns := append([]string{}, clickupColumns...)
	for _, item := range d.Items {
		for _, field := range item.CustomFields {
			if !contains(columns, field.Key) && !contains([]string{"Custom ID", "Folder", "Time Estimate (hours)"}, field.Key) {
				columns = append(columns, field.Key)
			}
		}
	}
	rows := [][]string{columns}
	for _, i := range d.Items {
		name := jsTrim(i.Title)
		if name == "" {
			name = "Untitled"
		}
		status := i.ListTitle
		if status == "" {
			status = "No status"
		}
		parent := ""
		if i.ParentCardID != "" && ids[i.ParentCardID] {
			parent = i.ParentCardID
		}
		list := ""
		if i.SwimlaneTitle != "" && i.SwimlaneTitle != "Default" {
			list = i.SwimlaneTitle
		}
		var checklist []string
		for _, x := range checklistEntries(i) {
			checklist = append(checklist, strings.ReplaceAll(x.Title, ",", " "))
		}
		fields := i.CustomFields
		milliseconds := func(hours float64) string {
			if hours > 0 && hours <= 9007199254740991.0/3600000 {
				return jsNumber(jsRound(hours * 3600000))
			}
			return ""
		}
		priority := strings.ToLower(cdString(jsGet(fields, "Priority")))
		switch priority {
		case "1":
			priority = "urgent"
		case "2":
			priority = "high"
		case "3":
			priority = "normal"
		case "4":
			priority = "low"
		case "urgent", "high", "normal", "low":
		default:
			priority = ""
		}
		estimate, _ := jsToNumber(jsGet(fields, "Time Estimate (hours)"))
		description := i.Description
		for _, line := range planning(i) {
			if description != "" {
				description += "\n"
			}
			description += line
		}
		v := map[string]string{"Task ID": i.CardID, "Task Type": jsOrString(jsOr(jsGet(fields, "Task Type"), "Task")), "Task Custom ID": jsOrString(jsGet(fields, "Custom ID")), "Task Name": name, "Task Content": description, "Status": status,
			"Date created": clickupMillis(i.CreatedAt), "Date created Text": isoDate(parseISO(i.CreatedAt)),
			"Due date": clickupMillis(i.DueAt), "Due date Text": isoDate(parseISO(i.DueAt)),
			"Start date": clickupMillis(i.StartAt), "Start date Text": isoDate(parseISO(i.StartAt)),
			"Parent ID": parent, "Subtask IDs": clickupBracket(children[i.CardID]), "Attachments": "[]",
			"Assignees": clickupBracket(people(i)), "Tags": clickupBracket(i.Labels), "List Name": list,
			"Space Name": d.Board.Title, "Priority": priority, "Folder Name/Path": jsOrString(jsGet(fields, "Folder")), "Time Estimated": milliseconds(estimate), "Time Spent": milliseconds(i.SpentTime), "Checklist": strings.Join(checklist, ",")}
		for _, field := range columns[len(clickupColumns):] {
			if value := jsGet(fields, field); value != nil {
				v[field] = cdString(value)
			}
		}
		cells := make([]string, len(columns))
		for k, c := range columns {
			cells[k] = v[c]
		}
		rows = append(rows, cells)
	}
	return writeCSVRows(rows, csvField, "\r\n")
}

// --- Pivotal Tracker

var (
	pivotalStates  = []string{"unscheduled", "unstarted", "planned", "started", "finished", "delivered", "accepted", "rejected"}
	pivotalTypes   = []string{"feature", "bug", "chore", "epic", "release"}
	pivotalColumns = []string{"Title", "Labels", "Type", "Estimate", "Priority", "Current State",
		"Created at", "Accepted at", "Deadline", "Requested By", "Description"}
)

// spaceAroundCommas is s.replace(/\s*,\s*/g, ' ').
func spaceAroundCommas(s string) string {
	rs := []rune(s)
	var b strings.Builder
	for i := 0; i < len(rs); {
		j := i
		for j < len(rs) && jsSpace(rs[j]) {
			j++
		}
		if j < len(rs) && rs[j] == ',' {
			j++
			for j < len(rs) && jsSpace(rs[j]) {
				j++
			}
			b.WriteString(" ")
			i = j
			continue
		}
		if j > i {
			b.WriteString(string(rs[i:j]))
			i = j
			continue
		}
		b.WriteRune(rs[i])
		i++
	}
	return b.String()
}

var pivotalExportPriority = jsRegexp(`(?i)^p[0-3] - \S.*$`)

func formatPivotalCsv(d extBoard) string {
	owners := func(i extItem) []string {
		p := uniqueNonEmpty(append([]string{i.Owner}, i.Assignees...))
		if len(p) > 5 {
			p = p[:5]
		}
		return p
	}
	tasks := func(i extItem) []extChecklistItem {
		var out []extChecklistItem
		for _, x := range checklistEntries(i) {
			if jsTrim(x.Title) != "" {
				out = append(out, x)
			}
		}
		return out
	}
	comments := func(i extItem) []extComment {
		var out []extComment
		for _, c := range i.Comments {
			if jsTrim(c.Text) != "" {
				out = append(out, c)
			}
		}
		return out
	}
	type iteration struct{ number, start, end string }
	iterations := map[string]iteration{}
	reserved := map[string]bool{}
	for _, sprint := range d.Sprints {
		if strOf(sprint["state"]) == "cancelled" {
			continue
		}
		source := asM(sprint["provenance"])
		number := strOf(source["recordId"])
		n, err := strconv.ParseUint(number, 10, 53)
		if source["system"] == "pivotal" && err == nil && n > 0 && strconv.FormatUint(n, 10) == number && !reserved[number] {
			reserved[number] = true
			iterations[strOf(sprint["_id"])] = iteration{number: number}
		}
	}
	next := 1
	for _, sprint := range d.Sprints {
		if strOf(sprint["state"]) == "cancelled" {
			continue
		}
		id := strOf(sprint["_id"])
		number := iterations[id].number
		if number == "" {
			for reserved[strconv.Itoa(next)] {
				next++
			}
			number = strconv.Itoa(next)
			next++
		}
		start, end := isoDate(sprint["plannedStart"]), isoDate(sprint["plannedEnd"])
		if start != "" && end != "" && start[:10] > end[:10] {
			start, end = "", ""
		}
		iterations[id] = iteration{number, monthDayYear(start), monthDayYear(end)}
	}
	releaseNames := map[string]string{}
	for _, release := range d.Releases {
		if release["state"] != "cancelled" {
			releaseNames[strOf(release["_id"])] = strOf(release["name"])
		}
	}
	releases := func(i extItem) []string {
		var names []string
		for _, id := range i.MilestoneReleaseIDs {
			if name := releaseNames[id]; name != "" && !contains(names, name) {
				names = append(names, name)
			}
		}
		return names
	}
	nReleases := 0
	hasIterations := false
	nOwners, nComments, nTasks := 1, 0, 0
	for _, i := range d.Items {
		nReleases = max(nReleases, len(releases(i)))
		hasIterations = hasIterations || iterations[i.SprintID].number != ""
		nOwners, nComments, nTasks = max(nOwners, len(owners(i))), max(nComments, len(comments(i))), max(nTasks, len(tasks(i)))
	}
	header := append([]string{}, pivotalColumns...)
	if hasIterations {
		header = append(header, "Iteration", "Iteration Start", "Iteration End")
	}
	header = append(header, repeatCells("WeKan Release", nReleases)...)
	header = append(header, repeatCells("Owned By", nOwners)...)
	header = append(header, repeatCells("Comment", nComments)...)
	for k := 0; k < nTasks; k++ {
		header = append(header, "Task", "Task Status")
	}
	rows := [][]string{header}
	guard := func(v string) string {
		if strings.HasPrefix(v, "=") {
			return "'" + v
		}
		return v
	}
	for _, i := range d.Items {
		var labels []string
		for _, l := range i.Labels {
			if t := jsTrim(l); t != "" {
				labels = append(labels, t)
			}
		}
		typeLabel := ""
		for _, l := range labels {
			if contains(pivotalTypes, strings.ToLower(l)) {
				typeLabel = l
				break
			}
		}
		typ := "feature"
		if typeLabel != "" {
			typ = strings.ToLower(typeLabel)
		}
		var rest []string
		for _, l := range labels {
			if l != typeLabel {
				rest = append(rest, spaceAroundCommas(l))
			}
		}
		state := strings.ToLower(jsTrim(i.ListTitle))
		if !contains(pivotalStates, state) {
			state = "unstarted"
			if i.EndAt != "" {
				state = "accepted"
			}
		}
		title := jsTrim(i.Title)
		if title == "" {
			title = "Untitled"
		}
		accepted, deadline := "", ""
		if state == "accepted" {
			accepted = monthDayYear(i.EndAt)
		}
		if typ == "release" {
			deadline = monthDayYear(i.DueAt)
		}
		requested := i.RequestedBy
		if requested == "" {
			requested = i.Creator
		}
		points := ""
		raw := jsGet(i.CustomFields, "Story points")
		if raw == nil {
			raw = jsGet(i.CustomFields, "Estimate")
		}
		if raw != nil {
			fraction, ok := toFloat(raw)
			if !ok {
				fraction, ok = jsToNumber(raw)
			}
			if ok && fraction >= 0 && !isInf(fraction) {
				points = jsNumber(fraction)
			}
		}
		priority := jsOrString(jsGet(i.CustomFields, "Priority"))
		if !pivotalExportPriority.MatchString(priority) {
			priority = ""
		}
		row := []string{title, strings.Join(rest, ", "), typ, points, priority, state, monthDayYear(i.CreatedAt), accepted, deadline, requested, i.Description}
		if hasIterations {
			iteration := iterations[i.SprintID]
			row = append(row, iteration.number, iteration.start, iteration.end)
		}
		names := releases(i)
		row = append(append(row, names...), repeatCells("", nReleases-len(names))...)
		owned := owners(i)
		row = append(append(row, owned...), repeatCells("", nOwners-len(owned))...)
		said := comments(i)
		for _, c := range said {
			if when := monthDayYear(c.Date); c.Author != "" && when != "" {
				row = append(row, c.Text+" ("+c.Author+" - "+when+")")
			} else {
				row = append(row, c.Text)
			}
		}
		row = append(row, repeatCells("", nComments-len(said))...)
		done := tasks(i)
		for _, x := range done {
			st := "not completed"
			if x.Done {
				st = "completed"
			}
			row = append(row, jsTrim(x.Title), st)
		}
		row = append(row, repeatCells("", (nTasks-len(done))*2)...)
		for k := range row {
			row[k] = guard(row[k])
		}
		rows = append(rows, row)
	}
	return writeCSVRows(rows, csvField, "\r\n")
}

// --- Quire

func formatQuireCsv(d extBoard) string {
	planning := exportTextPlanning(d)
	numbers := map[string]string{}
	for k, i := range d.Items {
		numbers[i.CardID] = "#" + strconv.Itoa(k+1) // a Map's set: the last card of an id wins
	}
	clean := func(v string) string { return jsTrim(strings.ReplaceAll(v, ",", " ")) }
	who := func(i extItem) []string {
		var out []string
		for _, p := range append([]string{i.Owner}, i.Assignees...) {
			out = append(out, clean(p))
		}
		return uniqueNonEmpty(out)
	}
	tags := func(i extItem) []string {
		var out []string
		for _, l := range i.Labels {
			out = append(out, clean(l))
		}
		return uniqueNonEmpty(out)
	}
	nWho, nTags := 1, 1
	for _, i := range d.Items {
		nWho, nTags = max(nWho, len(who(i))), max(nTags, len(tags(i)))
	}
	header := append(append([]string{"ID", "Parent", "Name", "Status", "Completed", "Priority", "Start", "Due"},
		repeatCells("Assignee", nWho)...), repeatCells("Tag", nTags)...)
	header = append(header, "Created", "Created by", "Description")
	rows := [][]string{header}
	for k, i := range d.Items {
		name := jsTrim(i.Title)
		if name == "" {
			name = "Untitled"
		}
		status := jsTrim(i.ListTitle)
		if status == "" {
			status = "To-Do"
		}
		parent := ""
		if i.ParentCardID != "" {
			parent = numbers[i.ParentCardID]
		}
		priority := "Medium"
		switch strings.ToLower(jsOrString(jsGet(i.CustomFields, "Priority"))) {
		case "low":
			priority = "Low"
		case "high":
			priority = "High"
		case "urgent":
			priority = "Urgent"
		}
		row := []string{"#" + strconv.Itoa(k+1), parent, name, status, monthDayYear(i.EndAt), priority, monthDayYear(i.StartAt), monthDayYear(i.DueAt)}
		w, t := who(i), tags(i)
		row = append(append(row, w...), repeatCells("", nWho-len(w))...)
		row = append(append(row, t...), repeatCells("", nTags-len(t))...)
		by := i.RequestedBy
		if by == "" {
			by = i.Creator
		}
		description := i.Description
		for _, line := range planning(i) {
			if description != "" {
				description += "\n"
			}
			description += line
		}
		row = append(row, monthDayYear(i.CreatedAt), by, description)
		rows = append(rows, row)
	}
	quire := func(v string) string {
		if strings.HasPrefix(v, "+") || strings.HasPrefix(v, "-") || strings.HasPrefix(v, "=") || strings.HasPrefix(v, "@") {
			v = "'" + v
		}
		return csvField(v)
	}
	return writeCSVRows(rows, quire, "\r\n")
}

// --- Redmine

var redmineRelations = []string{"Related to", "Blocks", "Blocked by", "Is duplicate of", "Has duplicate"}

var redmineRelationFor = map[string]string{"related-to": "Related to", "blocks": "Blocks", "is-blocked-by": "Blocked by",
	"duplicates": "Is duplicate of", "is-duplicated-by": "Has duplicate", "fixes": "Related to", "is-fixed-by": "Related to"}

var redmineColumns = append([]string{"Unique ID", "Project", "Tracker", "Status", "Priority", "Subject", "Description",
	"Author", "Assignee", "Category", "Target version", "Start date", "Due date", "Estimated time", "% Done", "Spent time",
	"Created", "Closed", "Parent task"}, redmineRelations...)

// jsToFixed2 is Number.prototype.toFixed(2): the nearest, a tie to the
// larger - not Go's ties to even.
func jsToFixed2(v float64) string {
	r := new(big.Rat).SetFloat64(v)
	if r == nil {
		return ""
	}
	r.Mul(r, big.NewRat(100, 1))
	n := new(big.Int).Div(r.Num(), r.Denom()) // floor for v >= 0
	if r.Sign() < 0 && new(big.Rat).SetInt(n).Cmp(r) != 0 {
		n.Sub(n, big.NewInt(1))
	}
	frac := new(big.Rat).Sub(r, new(big.Rat).SetInt(n))
	if frac.Cmp(big.NewRat(1, 2)) >= 0 {
		n.Add(n, big.NewInt(1))
	}
	neg := n.Sign() < 0
	digits := new(big.Int).Abs(n).String()
	for len(digits) < 3 {
		digits = "0" + digits
	}
	out := digits[:len(digits)-2] + "." + digits[len(digits)-2:]
	if neg {
		out = "-" + out
	}
	return out
}

func formatRedmineCsv(d extBoard) string {
	planning := exportTextPlanning(d)
	ids := map[string]bool{}
	for _, i := range d.Items {
		if i.CardID != "" {
			ids[i.CardID] = true
		}
	}
	columns := append([]string{}, redmineColumns...)
	reserved := map[string]bool{}
	for _, label := range redmineColumns {
		reserved[strings.ToLower(label)] = true
	}
	for _, label := range []string{"#", "ID", "Related issues", "Parent ID", "Updated", "Done ratio", "Created on", "Closed on"} {
		reserved[strings.ToLower(label)] = true
	}
	for _, item := range d.Items {
		for _, field := range item.CustomFields {
			if !reserved[strings.ToLower(field.Key)] && !contains(columns, field.Key) {
				columns = append(columns, field.Key)
			}
		}
	}
	rows := [][]string{columns}
	for _, i := range d.Items {
		relations := map[string][]string{}
		for _, dep := range i.Dependencies {
			if !ids[dep.CardID] {
				continue
			}
			name := redmineRelationFor[dep.Type]
			if name == "" {
				name = "Related to"
			}
			relations[name] = append(relations[name], dep.CardID)
		}
		project := ""
		if i.SwimlaneTitle != "" && i.SwimlaneTitle != "Default" {
			project = i.SwimlaneTitle
		}
		tracker := ""
		if len(i.Labels) > 0 {
			tracker = i.Labels[0]
		}
		status := i.ListTitle
		if status == "" {
			status = "New"
		}
		subject := jsTrim(i.Title)
		if subject == "" {
			subject = "Untitled"
		}
		author := i.RequestedBy
		if author == "" {
			author = i.Creator
		}
		minute := func(iso string) string {
			if t := parseISO(iso); !t.IsZero() {
				return t.Format("2006-01-02 15:04")
			}
			return ""
		}
		spent := ""
		if i.SpentTime > 0 {
			spent = jsToFixed2(i.SpentTime)
		}
		parent := ""
		if i.ParentCardID != "" && ids[i.ParentCardID] {
			parent = i.ParentCardID
		}
		fields := i.CustomFields
		numeric := func(key string, whole bool) string {
			raw := jsGet(fields, key)
			if raw == nil || raw == "" {
				return ""
			}
			value, ok := jsToNumber(raw)
			if !ok || isInf(value) {
				return ""
			}
			if whole {
				return jsNumber(jsRound(value))
			}
			return jsToFixed2(value)
		}
		description := i.Description
		for _, line := range planning(i) {
			if description != "" {
				description += "\n"
			}
			description += line
		}
		v := map[string]string{"Unique ID": i.CardID, "Project": project, "Tracker": tracker, "Status": status, "Subject": subject,
			"Description": description, "Author": author, "Assignee": i.Owner, "Start date": obsidianDay(i.StartAt),
			"Due date": obsidianDay(i.DueAt), "Spent time": spent, "Created": minute(i.CreatedAt), "Closed": minute(i.EndAt),
			"Parent task": parent, "Priority": jsOrString(jsGet(fields, "Priority")), "Category": jsOrString(jsGet(fields, "Category")),
			"Target version": jsOrString(jsGet(fields, "Target version")), "Estimated time": numeric("Estimated time", false), "% Done": numeric("% Done", true)}
		for _, name := range redmineRelations {
			v[name] = strings.Join(relations[name], ", ")
		}
		for _, label := range columns[len(redmineColumns):] {
			if value := jsGet(fields, label); value != nil {
				v[label] = jsStr(value)
			}
		}
		cells := make([]string, len(columns))
		for k, c := range columns {
			cells[k] = v[c]
		}
		rows = append(rows, cells)
	}
	return "\ufeff" + writeCSVRows(rows, csvField, "\r\n")
}

// --- Notion

func formatNotionCsv(d extBoard) string {
	planning := exportTextPlanning(d)
	lanes := map[string]bool{}
	lane := func(i extItem) string {
		if i.SwimlaneTitle == "" {
			return "Default"
		}
		return i.SwimlaneTitle
	}
	for _, i := range d.Items {
		lanes[lane(i)] = true
	}
	columns := []string{"Name", "Status", "Assignee", "Tags", "Start", "Due", "Description"}
	if len(lanes) > 1 {
		columns = append(columns, "Swimlane")
	}
	reserved := map[string]bool{"swimlane": true, "__proto__": true, "constructor": true, "prototype": true}
	for _, column := range columns {
		reserved[strings.ToLower(column)] = true
	}
	firstCustom := len(columns)
	for _, item := range d.Items {
		for _, field := range item.CustomFields {
			if !reserved[strings.ToLower(field.Key)] && !contains(columns, field.Key) {
				columns = append(columns, field.Key)
			}
		}
	}
	usDate := func(iso string) string {
		if t := parseISO(iso); !t.IsZero() {
			return t.Format("01/02/2006")
		}
		return ""
	}
	clean := func(v string) string { return jsTrim(strings.ReplaceAll(v, ",", " ")) }
	rows := [][]string{columns}
	for _, i := range d.Items {
		var who, tags []string
		for _, p := range append([]string{i.Owner}, i.Assignees...) {
			who = append(who, clean(p))
		}
		for _, l := range i.Labels {
			if t := clean(l); t != "" {
				tags = append(tags, t)
			}
		}
		name := jsTrim(i.Title)
		if name == "" {
			name = "Untitled"
		}
		description := i.Description
		for _, line := range planning(i) {
			if description != "" {
				description += "\n"
			}
			description += line
		}
		v := map[string]string{"Name": name, "Status": i.ListTitle, "Assignee": strings.Join(uniqueNonEmpty(who), ", "),
			"Tags": strings.Join(tags, ", "), "Start": usDate(i.StartAt), "Due": usDate(i.DueAt), "Description": description,
			"Swimlane": lane(i)}
		for _, name := range columns[firstCustom:] {
			switch value := jsGet(i.CustomFields, name).(type) {
			case nil:
			case bool:
				v[name] = map[bool]string{true: "Yes", false: "No"}[value]
			default:
				v[name] = cdString(value)
			}
		}
		cells := make([]string, len(columns))
		for k, c := range columns {
			cells[k] = v[c]
		}
		rows = append(rows, cells)
	}
	return writeCSVRows(rows, csvField, "\r\n")
}

func formatAzureDevOpsCSV(d extBoard) string {
	planning := exportTextPlanning(d)
	types := []string{"Epic", "Feature", "User Story", "Product Backlog Item", "Requirement", "Bug", "Task",
		"Issue", "Impediment", "Test Case", "Change Request", "Review", "Risk"}
	states := []string{"New", "Active", "Resolved", "Closed", "Removed", "To Do", "Doing", "Done",
		"In Progress", "Approved", "Committed", "Proposed"}
	match := func(value string, choices []string) string {
		for _, choice := range choices {
			if strings.EqualFold(jsTrim(value), choice) {
				return choice
			}
		}
		return ""
	}
	var extra []string
	for _, field := range []string{"Priority", "Story Points", "Effort", "Severity", "Area Path", "Iteration Path",
		"Original Estimate", "Remaining Work", "Value Area", "Risk", "Business Value"} {
		for _, item := range d.Items {
			if value := jsGet(item.CustomFields, field); value != nil && value != "" {
				extra = append(extra, field)
				break
			}
		}
	}
	rows := [][]string{append([]string{"ID", "Work Item Type", "Title", "Assigned To", "State", "Tags", "Description"}, extra...)}
	for _, item := range d.Items {
		kind := "Task"
		for _, label := range item.Labels {
			if found := match(label, types); found != "" {
				kind = found
				break
			}
		}
		state := match(item.ListTitle, states)
		var tags []string
		for _, label := range item.Labels {
			if !strings.EqualFold(jsTrim(label), kind) {
				tags = append(tags, label)
			}
		}
		if state == "" {
			tags = append(tags, item.ListTitle)
		}
		for i, tag := range tags {
			tags[i] = jsTrim(jsCollapse(strings.NewReplacer(",", " ", ";", " ").Replace(tag), " "))
		}
		title := jsTrim(item.Title)
		if title == "" {
			title = "Untitled"
		}
		description := ""
		content := item.Description
		for _, line := range planning(item) {
			if content != "" {
				content += "\n"
			}
			content += line
		}
		if jsTrim(content) != "" {
			description = vikunjaHTML(content, item.Checklists)
		}
		row := []string{"", kind, title, jsTrim(item.Owner), state, strings.Join(uniqueNonEmpty(tags), "; "), description}
		for _, field := range extra {
			value := jsGet(item.CustomFields, field)
			if value == nil {
				row = append(row, "")
			} else {
				row = append(row, cdString(value))
			}
		}
		rows = append(rows, row)
	}
	return "\ufeff" + writeCSVRows(rows, csvField, "\r\n")
}

func formatMicrosoftListsCSV(d extBoard) string {
	planning := exportTextPlanning(d)
	header := []string{"Title", "Status", "Assigned to", "Start date", "Due date", "Tags", "Description"}
	reserved := strings.Split("status,progress,stage,state,bucket,board column,title,name,item,task,description,notes,details,comments,assigned to,owner,assignee,assigned,created by,start date,start,due date,date due,end date,target date,due,created,completed date,date completed,completed on,tags,category,categories,labels,id", ",")
	var sources, names []string
	for _, item := range d.Items {
		for _, field := range item.CustomFields {
			clean := strings.Map(func(r rune) rune {
				if strings.ContainsRune(`~"#%&*:<>?/\{|}`, r) {
					return ' '
				}
				return r
			}, field.Key)
			clean = jsTrim(jsCollapse(clean, " "))
			if clean != "" && !contains(reserved, jsLower(clean)) && !contains(names, clean) {
				names = append(names, clean)
				sources = append(sources, field.Key)
			}
		}
	}
	rows := [][]string{append(header, names...)}
	for _, item := range d.Items {
		title := jsTrim(item.Title)
		if title == "" {
			title = "Untitled"
		}
		var assignees, tags []string
		for _, person := range append([]string{item.Owner}, item.Assignees...) {
			if name := jsTrim(person); name != "" {
				assignees = append(assignees, name)
			}
		}
		for _, label := range item.Labels {
			if name := jsTrim(strings.ReplaceAll(label, ";", " ")); name != "" {
				tags = append(tags, name)
			}
		}
		description := item.Description
		for _, line := range planning(item) {
			if description != "" {
				description += "\n"
			}
			description += line
		}
		row := []string{title, jsTrim(item.ListTitle), strings.Join(assignees, "; "), obsidianDay(item.StartAt),
			obsidianDay(item.DueAt), strings.Join(tags, "; "), description}
		for _, field := range sources {
			var text string
			switch value := jsGet(item.CustomFields, field).(type) {
			case bool:
				text = strings.ToUpper(strconv.FormatBool(value))
			case nil:
			default:
				text = cdString(value)
			}
			row = append(row, text)
		}
		rows = append(rows, row)
	}
	return "\ufeff" + writeCSVRows(rows, csvField, "\r\n")
}
