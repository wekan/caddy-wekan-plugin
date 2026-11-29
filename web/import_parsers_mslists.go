package web

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func init() { importTextParsers["mslists"] = parseMicrosoftListsCSV }

var (
	microsoftDatePattern   = regexp.MustCompile(`^(\d{1,2})([/.])(\d{1,2})([/.])(\d{4})(?:[ T]+(\d{1,2})[:.](\d{2})(?:[:.](\d{2}))?\s*([AaPp][Mm])?)?$`)
	msListsPersonSeparator = regexp.MustCompile(`;#|;`)
	msListsLookupID        = regexp.MustCompile(`^[0-9]+$`)
)

func microsoftCSVDate(value string, dayFirst bool) (string, bool) {
	if m := microsoftDatePattern.FindStringSubmatch(value); m != nil && m[2] == m[4] {
		number := func(i int) int {
			n, _ := strconv.Atoi(m[i])
			return n
		}
		month, day, year, hour, minute, second := number(1), number(3), number(5), number(6), number(7), number(8)
		if m[2] == "." || dayFirst {
			month, day = day, month
		}
		switch strings.ToLower(m[9]) {
		case "pm":
			if hour < 12 {
				hour += 12
			}
		case "am":
			if hour == 12 {
				hour = 0
			}
		}
		date := time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC)
		if int(date.Month()) != month || date.Day() != day || date.Hour() != hour || date.Minute() != minute || date.Second() != second {
			return "", false
		}
		return jsISO(date), true
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02", "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if date, err := time.Parse(layout, value); err == nil {
			return jsISO(date), true
		}
	}
	return "", false
}

func readMicrosoftCSV(text, source string) ([][]string, error) {
	csvFile := csv.NewReader(strings.NewReader(strings.TrimPrefix(text, "\ufeff")))
	csvFile.FieldsPerRecord = -1
	var rows [][]string
	for {
		row, err := csvFile.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		nonempty := false
		for i := range row {
			row[i] = jsTrim(row[i])
			nonempty = nonempty || row[i] != ""
		}
		if nonempty {
			rows = append(rows, row)
			if len(rows) > 100001 {
				return nil, fmt.Errorf("%s CSV has more than 100000 data rows", source)
			}
		}
	}
	return rows, nil
}

func parseMicrosoftListsCSV(text string) (jsObject, error) {
	rows, err := readMicrosoftCSV(text, "Microsoft Lists")
	if err != nil {
		return nil, err
	}
	if len(rows) < 2 {
		return nil, errors.New("Microsoft Lists CSV needs a header row and at least one item")
	}
	header := rows[0]
	aliases := map[string][]string{
		"title": {"Title", "Name", "Item", "Task"}, "status": {"Status", "Progress", "Stage", "State", "Bucket", "Board column"},
		"description": {"Description", "Notes", "Details", "Comments"}, "people": {"Assigned to", "Owner", "Assignee", "Assigned"},
		"requested_by": {"Created By"}, "date_started": {"Start date", "Start"},
		"date_due": {"Due date", "Date due", "End date", "Target date", "Due"}, "date_creation": {"Created"},
		"date_end": {"Completed date", "Date completed", "Completed on"}, "tags": {"Tags", "Category", "Categories", "Labels"},
		"ref": {"ID"},
	}
	cols := map[string]int{"title": 0}
	used := map[int]bool{}
	for field, names := range aliases {
		for _, name := range names {
			found := false
			for i, col := range header {
				if strings.EqualFold(col, name) {
					cols[field], found = i, true
					break
				}
			}
			if found {
				break
			}
		}
	}
	for _, col := range cols {
		used[col] = true
	}
	unsupported := []any{}
	reports := strings.Split("modified,modified by,item type,path,content type,version,attachments,compliance asset id,label applied by,retention label,retention label applied", ",")
	for i, name := range header {
		if contains(reports, jsLower(name)) {
			used[i] = true
			unsupported = append(unsupported, importUnsupportedObj("/columns/"+name, fmt.Sprintf("Microsoft Lists column %q is SharePoint's own and is not imported", name)))
		}
	}
	get := func(row []string, field string) string {
		if i, ok := cols[field]; ok && i < len(row) {
			return row[i]
		}
		return ""
	}
	dateFields := []string{"date_creation", "date_started", "date_due", "date_end"}
	dayFirst := false
	for _, row := range rows[1:] {
		for _, field := range dateFields {
			if m := microsoftDatePattern.FindStringSubmatch(get(row, field)); m != nil && m[2] == "/" && m[4] == "/" {
				first, _ := strconv.Atoi(m[1])
				dayFirst = dayFirst || first > 12
			}
		}
	}
	split := func(value string) []string {
		var out []string
		for _, part := range msListsPersonSeparator.Split(value, -1) {
			if name := jsTrim(part); name != "" && !msListsLookupID.MatchString(name) {
				out = append(out, name)
			}
		}
		return out
	}
	var tasks []any
	for n, row := range rows[1:] {
		at := fmt.Sprintf("/row/%d", n+2)
		title := get(row, "title")
		if title == "" {
			unsupported = append(unsupported, importUnsupportedObj(at, "a Microsoft Lists item without a title is not imported"))
			continue
		}
		column := get(row, "status")
		if column == "" {
			column = "Items"
		}
		task := jsObject{{"title", title}, {"description", get(row, "description")}, {"column_name", column},
			{"swimlane_name", "Default"}, {"tags", toAny(uniqueNonEmpty(split(get(row, "tags"))))}}
		if ref := get(row, "ref"); ref != "" {
			task.set("ref", ref)
		}
		if people := split(get(row, "people")); len(people) > 0 {
			task.set("owner_username", people[0])
			if len(people) > 1 {
				task.set("assignees", toAny(people[1:]))
			}
		}
		if author := get(row, "requested_by"); author != "" {
			if names := split(author); len(names) > 0 {
				author = names[0]
			}
			task.set("requested_by", author)
		}
		for _, field := range dateFields {
			if value := get(row, field); value != "" {
				if iso, ok := microsoftCSVDate(value, dayFirst); ok {
					task.set(field, iso)
				} else {
					unsupported = append(unsupported, importUnsupportedObj(at+"/"+header[cols[field]], fmt.Sprintf("Microsoft Lists date %q is not a date", value)))
				}
			}
		}
		fields := jsObject{}
		for i, name := range header {
			if used[i] || name == "" || i >= len(row) || row[i] == "" {
				continue
			}
			switch strings.ToLower(row[i]) {
			case "true", "false":
				fields.set(name, strings.EqualFold(row[i], "true"))
			default:
				fields.set(name, row[i])
			}
		}
		if len(fields) > 0 {
			task.set("custom_fields", fields)
		}
		tasks = append(tasks, task)
	}
	if len(tasks) == 0 {
		return nil, errors.New("Microsoft Lists CSV has no items with a title")
	}
	return importDoc("Imported Microsoft Lists list", uniqColumns(tasks), tasks, []any{}, unsupported), nil
}
