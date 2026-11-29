package web

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

func init() { importTextParsers["azuredevops"] = parseAzureDevOpsCSV }

var (
	azureTitleLevel = regexp.MustCompile(`(?i)^title\s+(\d+)$`)
	azurePerson     = regexp.MustCompile(`^(.*?)\s*<([^<>]+)>$`)
)

func parseAzureDevOpsCSV(text string) (jsObject, error) {
	rows, err := readMicrosoftCSV(text, "Azure DevOps")
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("Azure DevOps CSV is empty")
	}
	header := rows[0]
	columns := map[string]int{}
	type titleColumn struct{ level, index int }
	var levels []titleColumn
	for i, name := range header {
		columns[jsLower(name)] = i
		if m := azureTitleLevel.FindStringSubmatch(name); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				levels = append(levels, titleColumn{n, i})
			}
		}
	}
	sort.SliceStable(levels, func(i, j int) bool { return levels[i].level < levels[j].level })
	if _, flat := columns["title"]; !flat && len(levels) == 0 {
		return nil, errors.New("Azure DevOps CSV needs Title or numbered Title columns")
	}
	get := func(row []string, name string) string {
		if i, ok := columns[jsLower(name)]; ok && i < len(row) {
			return row[i]
		}
		return ""
	}
	reported := strings.Split("Changed Date,Changed By,Rev,History,Board Column Done,Activated Date,Activated By,Resolved Date,Resolved By,Closed By,State Change Date", ",")
	known := strings.Split("id,work item type,title,state,board column,board lane,assigned to,created by,tags,description,acceptance criteria,repro steps,parent,created date,start date,target date,due date,finish date,closed date,completed work", ",")
	unsupported := []any{}
	for _, name := range reported {
		known = append(known, jsLower(name))
		if _, exists := columns[jsLower(name)]; exists {
			unsupported = append(unsupported, importUnsupportedObj("/columns/"+name, fmt.Sprintf("Azure DevOps column %q is not imported", name)))
		}
	}
	dateNames := []string{"Created Date", "Start Date", "Target Date", "Due Date", "Finish Date", "Closed Date"}
	dayFirst := false
	for _, row := range rows[1:] {
		for _, name := range dateNames {
			if m := microsoftDatePattern.FindStringSubmatch(get(row, name)); m != nil && m[2] == "/" && m[4] == "/" {
				n, _ := strconv.Atoi(m[1])
				dayFirst = dayFirst || n > 12
			}
		}
	}
	firstNonempty := func(values ...string) string {
		for _, value := range values {
			if value != "" {
				return value
			}
		}
		return ""
	}
	person := func(s string) string {
		if m := azurePerson.FindStringSubmatch(s); m != nil {
			return firstNonempty(jsTrim(m[1]), jsTrim(m[2]))
		}
		return s
	}
	number := func(s string) (float64, bool) {
		n, ok := jsToNumber(strings.Replace(s, ",", ".", 1))
		return n, s != "" && ok && !math.IsInf(n, 0)
	}
	var tasks, lanes []any
	var laneNames []string
	tree := []titleColumn{}
	treeRefs := []string{}
	for n, row := range rows[1:] {
		at := fmt.Sprintf("/row/%d", n+2)
		title, level := get(row, "Title"), 0
		if title == "" {
			for _, col := range levels {
				if col.index < len(row) && row[col.index] != "" {
					title, level = row[col.index], col.level
					break
				}
			}
		}
		if title == "" {
			unsupported = append(unsupported, importUnsupportedObj(at, "an Azure DevOps row without a title is not imported"))
			continue
		}
		ref := firstNonempty(get(row, "ID"), fmt.Sprintf("row-%d", n+2))
		parent := get(row, "Parent")
		if level > 0 {
			for len(tree) > 0 && tree[len(tree)-1].level >= level {
				tree, treeRefs = tree[:len(tree)-1], treeRefs[:len(treeRefs)-1]
			}
			if parent == "" && len(tree) > 0 && tree[len(tree)-1].level == level-1 {
				parent = treeRefs[len(treeRefs)-1]
			}
			tree = append(tree, titleColumn{level: level})
			treeRefs = append(treeRefs, ref)
		}
		lane := firstNonempty(get(row, "Board Lane"), "Default")
		if !contains(laneNames, lane) {
			laneNames = append(laneNames, lane)
			lanes = append(lanes, jsObject{{"name", lane}})
		}
		var description []string
		for _, name := range []string{"Description", "Acceptance Criteria", "Repro Steps"} {
			if value, _ := vikunjaHTMLToText(get(row, name), false); value != "" {
				if name != "Description" {
					value = name + ":\n" + value
				}
				description = append(description, value)
			}
		}
		tags := []string{get(row, "Work Item Type")}
		for _, tag := range strings.Split(get(row, "Tags"), ";") {
			tags = append(tags, jsTrim(tag))
		}
		task := jsObject{{"title", title}, {"description", strings.Join(description, "\n\n")},
			{"column_name", firstNonempty(get(row, "Board Column"), get(row, "State"), "New")},
			{"swimlane_name", lane}, {"tags", toAny(uniqueNonEmpty(tags))}, {"ref", ref}}
		for _, field := range [][2]string{{"parent_ref", parent}, {"owner_username", person(get(row, "Assigned To"))}, {"requested_by", person(get(row, "Created By"))}} {
			if field[1] != "" {
				task.set(field[0], field[1])
			}
		}
		for i, name := range dateNames {
			field := []string{"date_creation", "date_started", "date_due", "date_due", "date_due", "date_end"}[i]
			if value := get(row, name); value != "" && jsGet(task, field) == nil {
				if iso, ok := microsoftCSVDate(value, dayFirst); ok {
					task.set(field, iso)
				} else {
					unsupported = append(unsupported, importUnsupportedObj(at+"/"+name, fmt.Sprintf("Azure DevOps date %q is not a date", value)))
				}
			}
		}
		if spent, ok := number(get(row, "Completed Work")); ok && spent > 0 {
			task.set("spent_hours", spent)
		}
		custom := jsObject{}
		for i, name := range header {
			if i >= len(row) || row[i] == "" || name == "" || contains(known, jsLower(name)) || azureTitleLevel.MatchString(name) {
				continue
			}
			if value, ok := number(row[i]); ok && !strings.HasSuffix(jsLower(name), "path") {
				custom.set(name, value)
			} else {
				custom.set(name, row[i])
			}
		}
		if len(custom) > 0 {
			task.set("custom_fields", custom)
		}
		tasks = append(tasks, task)
	}
	if len(tasks) == 0 {
		return nil, errors.New("Azure DevOps CSV has no work items")
	}
	doc := importDoc("Imported Azure DevOps work items", uniqColumns(tasks), tasks, []any{}, unsupported)
	doc.set("swimlanes", lanes)
	return doc, nil
}
