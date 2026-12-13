package web

import (
	"errors"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

func init() { importParsers["jira"] = parseJira }

func validJiraCreator(value string) bool {
	return value != "" && value == jsTrim(value) && utf16Len(value) <= 255 &&
		strings.IndexFunc(value, func(r rune) bool { return r < 32 || r == 127 }) < 0
}

func jiraDescription(value any, markdown bool) string {
	var out strings.Builder
	var walk func(any, int)
	walk = func(node any, depth int) {
		if depth > 64 {
			return
		}
		kind := strOf(jsGet(node, "type"))
		switch kind {
		case "text":
			out.WriteString(strOf(jsGet(node, "text")))
		case "hardBreak":
			out.WriteByte('\n')
		case "mention", "emoji":
			out.WriteString(strOf(jsGet(jsGet(node, "attrs"), "text")))
		case "inlineCard":
			out.WriteString(strOf(jsGet(jsGet(node, "attrs"), "url")))
		default:
			children, _ := jsGet(node, "content").([]any)
			for _, child := range children {
				walk(child, depth+1)
			}
			switch kind {
			case "paragraph", "heading", "listItem", "codeBlock", "tableRow":
				if out.Len() == 0 || out.String()[out.Len()-1] != '\n' {
					out.WriteByte('\n')
				}
			}
		}
	}
	if text, ok := value.(string); ok {
		if markdown {
			return text
		}
		return jiraWikiMarkdown(text)
	}
	walk(value, 0)
	return strings.TrimRight(out.String(), "\n")
}

func jiraWatcherKeys(issue, fields any) []any {
	raw := jsGet(issue, "watchers")
	watchers, ok := raw.([]any)
	if !ok {
		watchers, ok = jsGet(raw, "watchers").([]any)
	}
	if !ok {
		watchers, _ = jsGet(jsGet(fields, "watches"), "watchers").([]any)
	}
	var keys []any
	for _, watcher := range watchers {
		if key, ok := importKey(jsOr(jsGet(watcher, "accountId"), jsGet(watcher, "name"), jsGet(watcher, "key"), jsGet(watcher, "emailAddress"), jsGet(watcher, "displayName"))); ok {
			keys = append(keys, key)
		}
	}
	return jsUniq(keys)
}

func jiraDescriptionWithLinks(issue, fields any, markdown bool) string {
	description := jiraDescription(jsGet(fields, "description"), markdown)
	rows, ok := jsGet(issue, "remotelinks").([]any)
	if !ok {
		rows, _ = jsGet(issue, "remoteLinks").([]any)
	}
	var links []string
	for _, row := range rows {
		object := jsGet(row, "object")
		url := strings.TrimSpace(strOf(jsGet(object, "url")))
		if !httpURL.MatchString(url) {
			continue
		}
		title := strings.TrimSpace(strings.NewReplacer("\n", " ", "\r", " ").Replace(strOf(jsGet(object, "title"))))
		if title == "" {
			title = url
		}
		links = append(links, "- "+markdownLinkText(title, url))
	}
	if len(links) == 0 {
		return description
	}
	if description != "" {
		description += "\n\n"
	}
	return description + "**Links**\n\n" + strings.Join(links, "\n")
}

func jiraImportDate(value any) any {
	if text, ok := value.(string); ok {
		if date, err := time.Parse("2006-01-02T15:04:05.999999999-0700", text); err == nil {
			return jsDate(date.UTC())
		}
	}
	return value
}

func jiraImportComments(fields any, markdown bool) ([]any, bool) {
	commentPage := jsGet(fields, "comment")
	items, _ := jsGet(commentPage, "comments").([]any)
	comments := []any{}
	for _, item := range items {
		text := jiraDescription(jsGet(item, "body"), markdown)
		if strings.TrimSpace(text) == "" {
			continue
		}
		person := jsGet(item, "author")
		author, _ := jsOrDefined(person, "accountId", "name", "emailAddress", "displayName")
		row := jsObject{{"text", text}, {"author", author},
			{"authorName", strOf(jsGet(person, "displayName"))}, {"date", jiraImportDate(jsGet(item, "created"))}}
		if markdown {
			row.set("ref", strOf(jsGet(item, "wekanCommentId")))
			row.set("reply_to", strOf(jsGet(item, "wekanParentId")))
			row.set("reactions", jsGet(item, "wekanReactions"))
		}
		comments = append(comments, row)
	}
	total, _ := jsGet(commentPage, "total").(float64)
	start, _ := jsGet(commentPage, "startAt").(float64)
	return comments, start > 0 || total > float64(len(items))
}

func jiraPlanningField(data any, schemaType, displayName string) string {
	if schema, ok := jsGet(data, "schema").(jsObject); ok {
		for _, field := range schema {
			if jiraEstimateKey.MatchString(field.Key) && jsGet(field.Value, "custom") == schemaType {
				return field.Key
			}
		}
	}
	if names, ok := jsGet(data, "names").(jsObject); ok {
		for _, field := range names {
			if jiraEstimateKey.MatchString(field.Key) && strings.EqualFold(strings.TrimSpace(strOf(field.Value)), displayName) {
				return field.Key
			}
		}
	}
	return ""
}

func jiraIssueID(value any) string {
	switch id := value.(type) {
	case string:
		return id
	case float64:
		return jsNumber(id)
	}
	return ""
}

var jiraSprintSeparator = regexp.MustCompile(`,[a-zA-Z]+=`)
var jiraPortableIssueKey = regexp.MustCompile(`^WEKAN-[1-9][0-9]*$`)
var jiraSprintID = regexp.MustCompile(`^[0-9]+$`)

func jiraSprintRecord(raw any) jsObject {
	if text, ok := raw.(string); ok {
		text = strings.TrimSpace(text)
		start := strings.IndexByte(text, '[')
		if start < 0 || !strings.HasSuffix(text, "]") {
			return nil
		}
		body := text[start+1 : len(text)-1]
		legacy := jsObject{}
		offset := 0
		for _, match := range jiraSprintSeparator.FindAllStringIndex(body, -1) {
			if key, value, ok := strings.Cut(body[offset:match[0]], "="); ok {
				legacy.set(key, value)
			}
			offset = match[0] + 1
		}
		if key, value, ok := strings.Cut(body[offset:], "="); ok {
			legacy.set(key, value)
		}
		raw = legacy
	}
	id := jiraIssueID(jsGet(raw, "id"))
	name := strings.TrimSpace(strOf(jsGet(raw, "name")))
	state := strings.ToLower(strOf(jsGet(raw, "state")))
	if !jiraSprintID.MatchString(id) || name == "" || (state != "future" && state != "active" && state != "closed") {
		return nil
	}
	goal := strOf(jsGet(raw, "goal"))
	if goal == "<null>" {
		goal = ""
	}
	return jsObject{{"recordId", id}, {"name", jsSlice16(name, 200)}, {"state", state}, {"goal", goal},
		{"plannedStart", jiraImportDate(jsGet(raw, "startDate"))}, {"startedAt", jiraImportDate(jsGet(raw, "activatedDate"))}, {"plannedEnd", jiraImportDate(jsGet(raw, "endDate"))}, {"completedAt", jiraImportDate(jsGet(raw, "completeDate"))}}
}

var jiraImportTimeEstimates = [...]struct{ kind, name, nested, flat string }{
	{"original", "Jira original estimate (hours)", "originalEstimateSeconds", "timeoriginalestimate"},
	{"remaining", "Jira remaining estimate (hours)", "remainingEstimateSeconds", "timeestimate"},
}

func jiraImportTime(fields any, nested, flat string) (hours float64, present bool, err error) {
	raw := jsGet(jsGet(fields, "timetracking"), nested)
	if raw == nil {
		raw = jsGet(fields, flat)
	}
	if raw == nil {
		return 0, false, nil
	}
	seconds, ok := raw.(float64)
	if !ok || !(seconds >= 0 && seconds <= 9007199254740991) || math.Trunc(seconds) != seconds {
		return 0, false, &methodError{"invalid-jira-time", "invalid Jira " + nested}
	}
	return seconds / 3600, true, nil
}

func jiraImportEstimate(data any) (*jiraEstimateMapping, error) {
	schema, _ := jsGet(data, "schema").(jsObject)
	var mapping jiraEstimateMapping
	mapping.unit = "points"
	if raw, present := jsLookup(data, "wekanScrumMapping"); present {
		config, ok := raw.(jsObject)
		if !ok {
			return nil, &methodError{"invalid-jira-estimate", "invalid Jira estimate mapping"}
		}
		for _, field := range config {
			if field.Key != "estimateFieldId" && field.Key != "estimateUnit" {
				return nil, &methodError{"invalid-jira-estimate", "invalid Jira estimate mapping"}
			}
		}
		mapping.key = strOf(jsGet(config, "estimateFieldId"))
		if !jiraEstimateKey.MatchString(mapping.key) {
			return nil, &methodError{"invalid-jira-estimate", "invalid Jira estimate field ID"}
		}
		if value, present := jsLookup(config, "estimateUnit"); present {
			unit, ok := value.(string)
			mapping.unit = strings.TrimSpace(unit)
			if !ok || mapping.unit == "" || utf16Len(unit) > 80 || strings.ContainsRune(unit, 0) {
				return nil, &methodError{"invalid-jira-estimate", "invalid Jira estimate unit"}
			}
		}
	} else {
		for _, field := range schema {
			if !jiraEstimateKey.MatchString(field.Key) || jsGet(field.Value, "type") != "number" ||
				(jsGet(field.Value, "custom") != "com.pyxis.greenhopper.jira:jsw-story-points" &&
					!(jsGet(field.Value, "custom") == "com.atlassian.jira.plugin.system.customfieldtypes:float" &&
						strings.EqualFold(strings.TrimSpace(strOf(jsGet(jsGet(data, "names"), field.Key))), "story points"))) {
				continue
			}
			if mapping.key != "" {
				return nil, nil
			}
			mapping.key = field.Key
		}
	}
	if mapping.key == "" {
		rows, _ := jsGet(jsGet(data, "jiraDataLakeSprintHistory"), "estimates").([]any)
		for _, row := range rows {
			id := strOf(jsGet(row, "fieldId"))
			if !jiraEstimateKey.MatchString(id) || jsGet(jsGet(schema, id), "type") != "number" {
				continue
			}
			if mapping.key != "" && mapping.key != id {
				return nil, nil
			}
			mapping.key = id
		}
	}
	if mapping.key == "" {
		return nil, nil
	}
	if field, present := jsLookup(schema, mapping.key); present && jsGet(field, "type") != "number" {
		return nil, errors.New("Jira estimate field schema must be numeric")
	}
	return &mapping, nil
}

func jiraPortableContainerNames(document any, key string) []string {
	rows, _ := jsGet(document, key).([]any)
	var names []string
	seen := map[string]bool{}
	for _, raw := range rows {
		name, ok := raw.(string)
		if ok && strings.TrimSpace(name) != "" && !strings.ContainsRune(name, 0) && !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	return names
}

func jiraDropdownCatalogs(data any) map[string]importField {
	rows, _ := jsGet(data, "wekanDropdownCatalogs").([]any)
	fields := map[string]importField{}
	for _, row := range rows {
		name, kind := fieldName(strOf(jsGet(row, "name"))), strOf(jsGet(row, "type"))
		values, ok := jsGet(row, "options").([]any)
		if !ok || name == "" || (kind != "dropdown" && kind != "dropdownMultiSelect") {
			continue
		}
		field := importField{Name: name, Type: kind}
		seen := map[string]bool{}
		for _, raw := range values {
			title := strOf(raw)
			if jsTrim(title) == "" || strings.ContainsRune(title, 0) || seen[title] {
				continue
			}
			seen[title] = true
			field.OpenProjectOptions = append(field.OpenProjectOptions, openProjectChoiceOption{ID: strconv.Itoa(len(field.OpenProjectOptions) + 1), Name: title})
		}
		if len(field.OpenProjectOptions) > 0 {
			fields[name] = field
		}
	}
	return fields
}

func jiraNativeDropdowns(data any, issues []any) map[string]importField {
	fields := map[string]importField{}
	schema, _ := jsGet(data, "schema").(jsObject)
	for _, entry := range schema {
		kind := ""
		switch jsGet(entry.Value, "custom") {
		case "com.atlassian.jira.plugin.system.customfieldtypes:select", "com.atlassian.jira.plugin.system.customfieldtypes:radiobuttons":
			kind = "dropdown"
		case "com.atlassian.jira.plugin.system.customfieldtypes:multiselect", "com.atlassian.jira.plugin.system.customfieldtypes:multicheckboxes":
			kind = "dropdownMultiSelect"
		}
		if kind == "" || !jiraEstimateKey.MatchString(entry.Key) {
			continue
		}
		field := importField{Type: kind}
		seen := map[string]bool{}
		for _, issue := range issues {
			value := jsGet(jsGet(issue, "fields"), entry.Key)
			values := []any{value}
			if kind == "dropdownMultiSelect" {
				values, _ = value.([]any)
			}
			for _, raw := range values {
				if object, ok := raw.(jsObject); ok {
					raw = jsGet(object, "value")
				}
				title := strOf(raw)
				if jsTrim(title) == "" || strings.ContainsRune(title, 0) || seen[title] {
					continue
				}
				seen[title] = true
				field.OpenProjectOptions = append(field.OpenProjectOptions, openProjectChoiceOption{
					ID: strconv.Itoa(len(field.OpenProjectOptions) + 1), Name: title,
				})
			}
		}
		if len(field.OpenProjectOptions) > 0 {
			fields[entry.Key] = field
		}
	}
	return fields
}

func jiraDropdownSelection(field importField, raw any) any {
	optionID := func(value any) string {
		if object, ok := value.(jsObject); ok {
			value = jsGet(object, "value")
		}
		title := strOf(value)
		for _, option := range field.OpenProjectOptions {
			if option.Name == title {
				return option.ID
			}
		}
		return ""
	}
	if field.Type == "dropdown" {
		if id := optionID(raw); id != "" {
			return id
		}
	} else if values, ok := raw.([]any); ok {
		ids := []any{}
		for _, value := range values {
			if id := optionID(value); id != "" && !slices.Contains(ids, any(id)) {
				ids = append(ids, id)
			}
		}
		return ids
	}
	return nil
}

func parseJira(data any) (jsObject, error) {
	issues, ok := data.([]any)
	if !ok {
		issues, ok = jsGet(data, "issues").([]any)
	}
	if !ok {
		return nil, errors.New("invalid Jira issue export")
	}
	markdown := jsGet(data, "wekanTextFormat") == "markdown"
	catalogs := jiraDropdownCatalogs(data)
	nativeCatalogs := jiraNativeDropdowns(data, issues)
	var dropdownDefinitions []importField
	seenDropdowns := map[string]bool{}
	estimate, err := jiraImportEstimate(data)
	if err != nil {
		return nil, err
	}
	estimateSeen := false
	tasks, columns, losses := []any{}, []any{}, []any{}
	seen := map[string]bool{}
	if markdown {
		for _, name := range jiraPortableContainerNames(data, "wekanLists") {
			columns = append(columns, jsObject{{"title", name}})
			seen[name] = true
		}
	}
	releases, sprints := []any{}, []any{}
	sprintStates := map[string]string{}
	activeBoundaries := map[string]time.Time{}
	startOnly := map[string]bool{}
	metadataOnly := map[string]bool{}
	if snapshots, ok := jsGet(data, "wekanSprintSnapshots").([]any); ok {
		for _, snapshot := range snapshots {
			if jsGet(snapshot, "startSnapshot") != nil && jsGet(snapshot, "closeSnapshot") == nil {
				boundary := jsGet(snapshot, "startSnapshot")
				if at, ok := importedDate(jsGet(boundary, "at")); ok {
					if _, rows := jsGet(boundary, "cards").([]any); rows {
						activeBoundaries[jiraIssueID(jsGet(snapshot, "id"))] = at
					}
				}
				startOnly[jiraIssueID(jsGet(snapshot, "id"))] = true
			}
			if jsGet(snapshot, "metadataOnly") == true {
				metadataOnly[jiraIssueID(jsGet(snapshot, "id"))] = true
			}
		}
	}
	assigned := map[string]bool{}
	if sprintKey := jiraPlanningField(data, "com.pyxis.greenhopper.jira:gh-sprint", "Sprint"); sprintKey != "" {
		for _, issue := range issues {
			value := jsGet(jsGet(issue, "fields"), sprintKey)
			rows, ok := value.([]any)
			if !ok {
				rows = []any{value}
			}
			for _, row := range rows {
				assigned[strOf(jsGet(jiraSprintRecord(row), "recordId"))] = true
			}
		}
	}
	var closedSprints []jsObject
	for _, issue := range issues {
		if jsGet(jsGet(issue, "fields"), "security") != nil || jsGet(issue, "jiraHistoryUnavailable") == true {
			continue
		}
		changes, _ := jiraIssueChanges(issue)
		for _, change := range changes {
			if change.field != "sprint" {
				continue
			}
			for _, id := range strings.Split(change.from+","+change.to, ",") {
				if id = strings.TrimSpace(id); jiraSprintID.MatchString(id) {
					assigned[id] = true
				}
			}
		}
	}
	if catalog, ok := jsGet(data, "jiraProjectSprints").([]any); ok {
		for _, raw := range catalog {
			record := jiraSprintRecord(raw)
			id, state := strOf(jsGet(record, "recordId")), strOf(jsGet(record, "state"))
			if id == "" || sprintStates[id] != "" {
				continue
			}
			_, hasStart := importedDate(jsGet(record, "plannedStart"))
			_, hasEnd := importedDate(jsGet(record, "plannedEnd"))
			_, hasCompletion := importedDate(jsGet(record, "completedAt"))
			activated := jiraImportDate(jsGet(raw, "activatedDate"))
			_, hasActivation := importedDate(activated)
			undated := !hasStart && !hasEnd && !hasCompletion && !hasActivation
			if state == "closed" && (metadataOnly[id] || !assigned[id]) {
				if undated && !metadataOnly[id] {
					losses = append(losses, importUnsupportedObj("/sprints/"+id, "closed Jira sprint is imported without snapshots because its lifecycle dates are unavailable"))
				}
				record.set("catalogClosed", true)
				if !metadataOnly[id] && !undated {
					record.set("catalogSnapshot", true)
					if startOnly[id] {
						record.del("completedAt")
					}
					losses = append(losses, importUnsupportedObj("/sprints/"+id, "no imported issues establish its commitment or close"))
				}
				if hasActivation {
					record.set("startedAt", activated)
				} else {
					record.set("startedAt", jsGet(record, "plannedStart"))
				}
			} else if state == "closed" {
				if _, _, _, valid := jiraClosedSprintDates(record); !valid {
					continue
				}
				sprintStates[id] = state
				closedSprints = append(closedSprints, record)
				continue
			} else if state == "active" && markdown && !activeBoundaries[id].IsZero() {
				start := jsGet(record, "startedAt")
				if start == nil {
					start = jsGet(record, "plannedStart")
				}
				at, ok := importedDate(start)
				if !ok || !at.Equal(activeBoundaries[id]) {
					continue
				}
				record.set("startedAt", jsDate(at))
				record.set("catalogSnapshot", true)
			} else if state == "active" {
				if !hasActivation {
					continue
				}
			} else if state != "future" {
				continue
			}
			sprintStates[id] = state
			sprints = append(sprints, record)
		}
	}

	seenReleases := map[string]bool{}
	addRelease := func(version any) string {
		id := jiraIssueID(jsGet(version, "id"))
		name := jsTrim(strOf(jsGet(version, "name")))
		if id == "" || name == "" || seenReleases[id] {
			return id
		}
		seenReleases[id] = true
		state := "planned"
		if jsGet(version, "released") == true {
			state = "released"
		}
		start := jiraImportDate(jsGet(version, "startDate"))
		end := jiraImportDate(jsGet(version, "releaseDate"))
		var released any
		if state == "released" {
			released = end
		}
		system, record := "jira", id
		if metadata := jsGet(version, "wekanRelease"); markdown && metadata != nil {
			if candidate := jiraIssueID(jsGet(metadata, "recordId")); candidate != "" {
				system, record = "wekan", candidate
				if candidate := strOf(jsGet(metadata, "state")); candidate == "planned" || candidate == "released" || candidate == "cancelled" {
					state = candidate
				}
				start = jiraImportDate(jsGet(metadata, "plannedStart"))
				end = jiraImportDate(jsGet(metadata, "plannedEnd"))
				released = jiraImportDate(jsGet(metadata, "releasedAt"))
			}
		}
		releases = append(releases, jsObject{{"id", id}, {"name", jsSlice16(name, 200)}, {"state", state},
			{"notes", strOf(jsGet(version, "description"))}, {"plannedStart", start}, {"plannedEnd", end},
			{"releasedAt", released}, {"system", system}, {"recordId", record}})
		return id
	}
	if versions, ok := jsGet(data, "jiraProjectVersions").([]any); ok {
		for _, version := range versions {
			addRelease(version)
		}
	}

	categories := map[string]string{}
	byKey, byID := map[string]string{}, map[string]string{}
	standaloneKeys, standaloneIDs := map[string]bool{}, map[string]bool{}
	for _, issue := range issues {
		if key := strOf(jsGet(issue, "key")); key != "" {
			standaloneKeys[key] = true
		}
		if id := jiraIssueID(jsGet(issue, "id")); id != "" {
			standaloneIDs[id] = true
		}
	}
	type rankedIssue struct {
		index int
		rank  string
	}
	var ranked []rankedIssue
	rankField := jiraPlanningField(data, "com.pyxis.greenhopper.jira:gh-lexo-rank", "Rank")
	sprintField := jiraPlanningField(data, "com.pyxis.greenhopper.jira:gh-sprint", "Sprint")
	epicField := jiraPlanningField(data, "com.pyxis.greenhopper.jira:gh-epic-link", "Epic Link")
	names := jsGet(data, "names")
	fieldNames, usedNames := map[string]string{}, map[string]bool{"Jira votes": true}
	for _, estimate := range jiraImportTimeEstimates {
		usedNames[estimate.name] = true
	}
	if estimate != nil {
		usedNames[fieldName(jsOr(strOf(jsGet(names, estimate.key)), estimate.key).(string))] = true
	}
	for index, issue := range issues {
		if _, ok := issue.(jsObject); !ok {
			return nil, errors.New("invalid Jira issue")
		}
		fields := jsGet(issue, "fields")
		if _, ok := fields.(jsObject); !ok {
			return nil, errors.New("invalid Jira issue fields")
		}
		key, title := strOf(jsGet(issue, "key")), strOf(jsGet(fields, "summary"))
		ref := strconv.Itoa(index + 1)
		if key != "" {
			if byKey[key] != "" {
				return nil, errors.New("duplicate Jira issue key")
			}
			byKey[key] = ref
		}
		if id := jiraIssueID(jsGet(issue, "id")); id != "" {
			if byID[id] != "" {
				return nil, errors.New("duplicate Jira issue ID")
			}
			byID[id] = ref
		}
		if key != "" && !(markdown && jiraPortableIssueKey.MatchString(key)) {
			title = strings.TrimSpace("[" + key + "] " + title)
		}
		column := jsOr(strOf(jsGet(jsGet(fields, "status"), "name")), "Imported").(string)
		if name, ok := jsGet(issue, "wekanListName").(string); markdown && ok && strings.TrimSpace(name) != "" {
			column = name
		}
		if !seen[column] {
			seen[column] = true
			columns = append(columns, jsObject{{"title", column}})
		}
		category := strOf(jsGet(jsGet(jsGet(fields, "status"), "statusCategory"), "key"))
		switch category {
		case "new":
			category = "todo"
		case "indeterminate":
			category = "doing"
		case "done":
		default:
			category = ""
		}
		if category != "" {
			if previous := categories[column]; previous != "" && previous != category {
				return nil, &methodError{"invalid-jira-scrum", "Jira statuses with the same name have conflicting Scrum categories"}
			}
			categories[column] = category
		}
		task := jsObject{}
		if raw := jsGet(jsGet(fields, "issuetype"), "name"); raw != nil {
			issueType, ok := raw.(string)
			if !ok || utf16Len(issueType) > 100 || strings.ContainsRune(issueType, 0) {
				return nil, &methodError{"invalid-jira-scrum", "invalid Jira issue type"}
			}
			task.set("jira_issue_type", issueType)
		}
		if estimate != nil {
			if value, present := jsLookup(fields, estimate.key); present {
				estimateSeen = true
				if value != nil {
					number, ok := value.(float64)
					if !ok || !(number >= 0 && number <= 1e12) {
						return nil, &methodError{"invalid-jira-estimate", "invalid Jira estimate value"}
					}
				}
				task.set("jira_estimate", value)
			}
		}
		spent, present, err := jiraImportTime(fields, "timeSpentSeconds", "timespent")
		if err != nil {
			return nil, err
		}
		logs, missingLogs := jiraWorklogs(fields, markdown)
		if len(logs) > 0 {
			task.set("jira_worklogs", logs)
			if !present {
				for _, log := range logs {
					spent += roundJiraHours(log.hours)
				}
				present = true
			}
		}
		if missingLogs > 0 {
			losses = append(losses, jiraWorklogLoss(index, missingLogs))
		}
		if present {
			task.set("spentTime", spent)
		}
		if markdown && jsTrim(strOf(jsGet(issue, "wekanListName"))) != "" {
			if name := jsTrim(strOf(jsGet(jsGet(fields, "status"), "name"))); name != "" {
				task.set("jiraSourceStatus", name)
			}
		}
		if priority := jsGet(fields, "priority"); priority != nil {
			if id, name := jiraIssueID(jsGet(priority, "id")), jsTrim(strOf(jsGet(priority, "name"))); id != "" && name != "" {
				task.set("jiraSourcePriority", map[string]any{"id": id, "name": name})
			}
		}
		customFields := jsObject{}
		creator, _ := jsGet(jsGet(fields, "creator"), "displayName").(string)
		if validJiraCreator(creator) {
			customFields.set("Jira creator", creator)
		}
		if votes, ok := scrumSafeInt(jsGet(jsGet(fields, "votes"), "votes")); ok && votes > 0 {
			customFields.set("Jira votes", votes)
		}
		for _, estimate := range jiraImportTimeEstimates {
			hours, present, err := jiraImportTime(fields, estimate.nested, estimate.flat)
			if err != nil {
				return nil, err
			}
			if present {
				customFields.set(estimate.name, hours)
			}
		}
		for _, field := range fields.(jsObject) {
			id := field.Key
			if !jiraEstimateKey.MatchString(id) || id == sprintField || id == rankField || id == epicField ||
				(estimate != nil && id == estimate.key) {
				continue
			}
			value := field.Value
			if object, ok := value.(jsObject); ok {
				value = jsGet(object, "value")
			}
			name := fieldNames[id]
			if name == "" {
				name = fieldName(strOf(jsGet(names, id)))
				if name == "" {
					name = id
				}
				base := name
				for n := 2; usedNames[name]; n++ {
					suffix := " (" + strconv.Itoa(n) + ")"
					name = jsSlice16(base, maxCustomFieldNameRunes-len(suffix)) + suffix
				}
				fieldNames[id], usedNames[name] = name, true
			}
			catalog, ok := catalogs[fieldName(strOf(jsGet(names, id)))]
			if !markdown || !ok {
				catalog, ok = nativeCatalogs[id]
			}
			if ok {
				catalog.Name = name
				if !seenDropdowns[name] {
					dropdownDefinitions = append(dropdownDefinitions, catalog)
					seenDropdowns[name] = true
				}
				if selection := jiraDropdownSelection(catalog, field.Value); selection != nil {
					customFields.set(name, selection)
				}
				continue
			}
			switch value.(type) {
			case string, bool, float64:
			default:
				continue
			}
			customFields.set(name, value)
		}
		if len(customFields) > 0 {
			task.set("custom_fields", customFields)
		}
		task.set("externalId", key)
		task.set("ref", ref)
		task.set("title", jsOr(title, "Imported issue"))
		task.set("description", jiraDescriptionWithLinks(issue, fields, markdown))
		task.set("column_name", column)
		if markdown && jsGet(issue, "wekanArchived") == true {
			task.set("archived", true)
		}
		lane := strOf(jsGet(issue, "wekanSwimlane"))
		if strings.TrimSpace(lane) == "" {
			lane = "Default"
		}
		task.set("swimlane_name", lane)
		for _, date := range [][2]string{{"duedate", "date_due"}, {"created", "date_creation"}, {"updated", "date_modification"}, {"resolutiondate", "date_end"}} {
			value, defined := jsLookup(fields, date[0])
			task.setDefined(date[1], jiraImportDate(value), defined)
		}
		portableDates := jsGet(issue, "wekanCardDates")
		for _, date := range [][2]string{{"startAt", "date_started"}, {"receivedAt", "date_received"}, {"endAt", "date_end"}, {"reminderAt", "date_reminder"}} {
			if value, ok := importedDate(jiraImportDate(jsGet(portableDates, date[0]))); ok {
				task.set(date[1], jsDate(value))
			}
		}
		switch recurrence := jsGet(portableDates, "recurrence"); recurrence {
		case "daily", "weekly", "monthly":
			task.set("recurrence_interval", recurrence)
		}
		if complete, ok := jsGet(issue, "wekanDueComplete").(bool); ok {
			task.set("due_complete", complete)
		} else if category == "done" {
			task.set("due_complete", true)
		}
		owner, defined := jsOrDefined(jsGet(fields, "assignee"), "accountId", "name", "emailAddress")
		task.setDefined("owner_username", owner, defined)
		requester, defined := jsOrDefined(jsGet(fields, "reporter"), "displayName", "name", "emailAddress", "accountId")
		task.setDefined("requested_by", requester, defined)
		tags := []any{}
		labels, _ := jsGet(fields, "labels").([]any)
		for _, label := range labels {
			if name := strOf(label); name != "" {
				tags = append(tags, name)
			}
		}
		if priority := strOf(jsGet(jsGet(fields, "priority"), "name")); priority != "" {
			tags = append(tags, "priority:"+priority)
		}
		components, _ := jsGet(fields, "components").([]any)
		for _, component := range components {
			if name := strOf(jsGet(component, "name")); name != "" {
				tags = append(tags, name)
				if markdown || jsGet(data, "jiraProjectComponents") != nil {
					tags = append(tags, "component:"+name)
				}
			}
		}
		if sprintField != "" {
			raw := jsGet(fields, sprintField)
			listed, ok := raw.([]any)
			if !ok && raw != nil {
				listed = []any{raw}
			}
			selected := ""
			first := ""
			multiple := false
			path := "/issues/" + strconv.Itoa(index) + "/fields/" + sprintField
			for _, entry := range listed {
				record := jiraSprintRecord(entry)
				if record == nil {
					losses = append(losses, importUnsupportedObj(path, "unrecognized Jira sprint skipped"))
					continue
				}
				id := strOf(jsGet(record, "recordId"))
				state := strOf(jsGet(record, "state"))
				if sprintStates[id] == "" {
					sprintStates[id] = state
					switch state {
					case "closed":
						closedSprints = append(closedSprints, record)
					default:
						sprints = append(sprints, record)
						if state == "active" {
							losses = append(losses, importUnsupportedObj(path, "active Jira sprint "+id+" imported as planned"))
						}
					}
				}
				if state == "closed" && sprintStates[id] == "closed" {
					if _, _, _, valid := jiraClosedSprintDates(record); valid {
						for i, previous := range closedSprints {
							if jsGet(previous, "recordId") != id {
								continue
							}
							if _, _, _, valid := jiraClosedSprintDates(previous); !valid {
								closedSprints[i] = record
							}
							break
						}
					}
				}
				if state != "closed" && sprintStates[id] != "closed" {
					if first == "" {
						first = id
					}
					multiple = multiple || id != first
					selected = id
				}
			}
			if multiple {
				losses = append(losses, importUnsupportedObj(path, "multiple Jira sprint assignments; kept sprint "+selected))
			}
			if selected != "" {
				task.set("jira_sprint", selected)
			}
		}
		versions, _ := jsGet(fields, "fixVersions").([]any)
		releaseRefs := []string{}
		cardReleases := map[string]bool{}
		for _, version := range versions {
			id := jiraIssueID(jsGet(version, "id"))
			name := strings.TrimSpace(strOf(jsGet(version, "name")))
			if name == "" {
				continue
			}
			if id == "" {
				tags = append(tags, "version:"+name)
				continue
			}
			addRelease(version)
			if !cardReleases[id] {
				cardReleases[id] = true
				releaseRefs = append(releaseRefs, id)
			}
		}
		affected, _ := jsGet(fields, "versions").([]any)
		for _, version := range affected {
			if name := strOf(jsGet(version, "name")); name != "" {
				tags = append(tags, "affects:"+name)
			}
		}
		if watchers := jiraWatcherKeys(issue, fields); len(watchers) > 0 {
			task.set("watchers", watchers)
		}
		task.set("tags", jsUniq(tags))
		if len(releaseRefs) > maxCardReleases {
			return nil, errors.New("too many Jira fix versions on one issue")
		}
		if len(releaseRefs) > 0 {
			task.set("jira_release_refs", releaseRefs)
		}
		subtasks, _ := jsGet(fields, "subtasks").([]any)
		items := []any{}
		for _, subtask := range subtasks {
			key := strOf(jsGet(subtask, "key"))
			id := jiraIssueID(jsGet(subtask, "id"))
			if standaloneKeys[key] || standaloneIDs[id] {
				continue
			}
			details := jsGet(subtask, "fields")
			title := strings.TrimSpace(strOf(jsGet(details, "summary")))
			if key != "" {
				title = strings.TrimSpace("[" + key + "] " + title)
			}
			if title == "" {
				continue
			}
			category := jsGet(jsGet(jsGet(details, "status"), "statusCategory"), "key")
			items = append(items, jsObject{{"title", title}, {"done", category == "done"}})
		}
		var checklists []any
		portableChecks, _ := jsGet(issue, "wekanChecklists").([]any)
		for _, checklist := range portableChecks {
			_, titled := jsGet(checklist, "title").(string)
			_, hasItems := jsGet(checklist, "items").([]any)
			if titled && hasItems {
				checklists = append(checklists, checklist)
			}
		}
		if len(checklists) > 0 {
			task.set("checklists", checklists)
			task.set("keep_empty_checklists", true)
		} else if len(items) > 0 {
			task.set("checklists", []any{jsObject{{"title", "Subtasks"}, {"items", items}}})
		}
		files, _ := jsGet(fields, "attachment").([]any)
		attachments := []any{}
		for attachmentIndex, file := range files {
			address := strOf(jsGet(file, "content"))
			if !httpURL.MatchString(address) {
				path := "/issues/" + strconv.Itoa(index) + "/fields/attachment/" + strconv.Itoa(attachmentIndex)
				losses = append(losses, importUnsupportedObj(path, "an attachment with no HTTP or HTTPS download address"))
				continue
			}
			attachments = append(attachments, jsObject{{"name", jsOr(strOf(jsGet(file, "filename")), "attachment")},
				{"url", address}})
		}
		if len(attachments) > 0 {
			task.set("attachments", attachments)
		}
		comments, incomplete := jiraImportComments(fields, markdown)
		if len(comments) > 0 {
			task.set("comments", comments)
		}
		if incomplete {
			losses = append(losses, importUnsupportedObj("/issues/"+strconv.Itoa(index)+"/fields/comment",
				"the Jira export contains only part of this issue's comments"))
		}
		if rank := strOf(jsGet(fields, rankField)); rankField != "" && rank != "" {
			ranked = append(ranked, rankedIssue{index, rank})
		}
		if color := importedColor(jsGet(issue, "wekanCardColor"), allowedColors); color != "" {
			task.set("color", color)
		}
		switch kind := strOf(jsGet(issue, "wekanCardKind")); kind {
		case "story", "task":
			task.set("card_kind", kind)
		}
		if jsGet(issue, "wekanSplitDone") == true {
			task.set("splitDone", true)
		}
		if jsGet(issue, "wekanBlocked") == true {
			task.set("blocked", true)
			if reason, ok := jsGet(issue, "wekanBlockedReason").(string); ok {
				task.set("blocked_reason", reason)
			}
		}
		tasks = append(tasks, task)
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].rank < ranked[j].rank })
	for i, issue := range ranked {
		task := tasks[issue.index].(jsObject)
		task.set("jira_backlog_rank", i+1)
		tasks[issue.index] = task
	}
	// Some exports list the relationship only on the parent.
	parentsByChild := map[string]string{}
	ambiguousParents := map[string]bool{}
	for i, issue := range issues {
		parent := strOf(jsGet(tasks[i], "ref"))
		subtasks, _ := jsGet(jsGet(issue, "fields"), "subtasks").([]any)
		for _, subtask := range subtasks {
			child := jsOr(byID[jiraIssueID(jsGet(subtask, "id"))], byKey[strOf(jsGet(subtask, "key"))]).(string)
			if child == "" || child == parent {
				continue
			}
			if prior := parentsByChild[child]; prior != "" && prior != parent {
				ambiguousParents[child] = true
			}
			parentsByChild[child] = parent
		}
	}
	seenLinks := map[[2]string]string{}

	for i, issue := range issues {
		fields := jsGet(issue, "fields")
		parent, direct := jsGet(fields, "parent").(jsObject)
		field, target, ref := "parent", "", ""
		if direct {
			key := strOf(jsGet(parent, "key"))
			id := jiraIssueID(jsGet(parent, "id"))
			target = jsOr(key, id).(string)
			ref = jsOr(byID[id], byKey[key]).(string)
		}
		if target == "" && epicField != "" {
			field = epicField
			target = strOf(jsGet(fields, epicField))
			ref = byKey[target]
		}
		if target == "" {
			child := strOf(jsGet(tasks[i], "ref"))
			if ambiguousParents[child] {
				losses = append(losses, importUnsupportedObj("/issues/"+strconv.Itoa(i)+"/fields/parent",
					"multiple Jira issues list this subtask; no parent was inferred"))
			} else {
				ref = parentsByChild[child]
			}
		}
		if ref != "" {
			task := tasks[i].(jsObject)
			task.set("parent_ref", ref)
			tasks[i] = task
		} else if target != "" {
			losses = append(losses, importUnsupportedObj("/issues/"+strconv.Itoa(i)+"/fields/"+field,
				"parent "+strconv.Quote(target)+" is not part of this import"))
		}
		if raw := jsGet(fields, "issuelinks"); raw != nil {
			task := tasks[i].(jsObject)
			sourceRef := strOf(jsGet(task, "ref"))
			path := "/issues/" + strconv.Itoa(i) + "/fields/issuelinks"
			links, ok := raw.([]any)
			if !ok {
				losses = append(losses, importUnsupportedObj(path, "invalid Jira issue links"))
			}
			var deps []any
			for n, link := range links {
				linkPath := path + "/" + strconv.Itoa(n)
				outward, inward := jsGet(link, "outwardIssue"), jsGet(link, "inwardIssue")
				if (outward == nil) == (inward == nil) {
					losses = append(losses, importUnsupportedObj(linkPath, "invalid Jira issue link direction"))
					continue
				}
				target := outward
				if inward != nil {
					target = inward
				}
				targetRef := jsOr(byID[jiraIssueID(jsGet(target, "id"))], byKey[strOf(jsGet(target, "key"))]).(string)
				if targetRef == "" || targetRef == sourceRef {
					losses = append(losses, importUnsupportedObj(linkPath, "linked issue is outside this import or is the same issue"))
					continue
				}
				kind := "related-to"
				switch name := strings.ToLower(strings.TrimSpace(strOf(jsGet(jsGet(link, "type"), "name")))); name {
				case "blocks":
					kind = "blocks"
					if inward != nil {
						kind = "is-blocked-by"
					}
				case "duplicate", "duplicates":
					kind = "duplicates"
					if inward != nil {
						kind = "is-duplicated-by"
					}
				case "fixes":
					kind = "fixes"
					if inward != nil {
						kind = "is-fixed-by"
					}
				case "relates":
				default:
					losses = append(losses, importUnsupportedObj(linkPath, "unrecognized Jira link type imported as related-to"))
				}
				pair := [2]string{sourceRef, targetRef}
				previous := seenLinks[pair]
				if previous == "" {
					previous = importDependencyInverse[seenLinks[[2]string{targetRef, sourceRef}]]
				}
				if previous != "" {
					if previous != kind {
						losses = append(losses, importUnsupportedObj(linkPath, "additional Jira link skipped; kept the first dependency between these issues"))
					}
					continue
				}
				seenLinks[pair] = kind
				deps = append(deps, jsObject{{"ref", targetRef}, {"type", kind}})
			}
			if len(deps) > 0 {
				task.set("dependencies", deps)
				tasks[i] = task
			}
		}
	}
	if rows, ok := jsGet(data, "wekanListCategories").([]any); markdown && ok {
		for _, row := range rows {
			title, category := strOf(jsGet(row, "title")), strOf(jsGet(row, "category"))
			if category == "todo" || category == "doing" || category == "done" {
				categories[title] = category
			}
		}
	}
	for i, raw := range columns {
		column := raw.(jsObject)
		if category := categories[strOf(jsGet(column, "title"))]; category != "" {
			column.set("jira_category", category)
			columns[i] = column
		}
	}
	var lanes []any
	seenLanes := map[string]bool{}
	if markdown {
		for _, name := range jiraPortableContainerNames(data, "wekanSwimlanes") {
			lanes = append(lanes, jsObject{{"name", name}})
			seenLanes[name] = true
		}
	}
	for _, task := range tasks {
		lane := strOf(jsGet(task, "swimlane_name"))
		if !seenLanes[lane] {
			lanes = append(lanes, jsObject{{"name", lane}})
			seenLanes[lane] = true
		}
	}
	if len(lanes) == 0 {
		lanes = []any{jsObject{{"name", "Default"}}}
	}
	statusCatalog, _ := jsGet(data, "jiraProjectStatuses").([]any)
	closed, closedLosses := jiraClosedSprintPlans(closedSprints, issues, tasks, sprintField, statusCatalog, data, estimate)
	lake := jsGet(data, "jiraDataLakeSprintHistory")
	lakeSprints, _ := jsGet(lake, "sprints").([]any)
	for _, raw := range sprints {
		if jsGet(raw, "state") != "active" || jsGet(raw, "catalogSnapshot") == true {
			continue
		}
		start, valid := importedDate(jsGet(raw, "startedAt"))
		if !valid {
			for _, row := range lakeSprints {
				if jiraIssueID(jsGet(row, "sprintId")) == jsGet(raw, "recordId") {
					start, valid = importedDate(jiraImportDate(jsGet(row, "activatedAt")))
					if valid {
						break
					}
				}
			}
		}
		if !valid {
			continue
		}
		record := raw.(jsObject)
		rows := reconstructJiraActiveStart(record, issues, tasks, sprintField, start, lake, jsGet(data, "jiraSprintBoardColumns"))
		if len(rows) == 0 {
			continue
		}
		planned, _ := importedDate(jsGet(raw, "plannedStart"))
		end, _ := importedDate(jsGet(raw, "plannedEnd"))
		closed = append(closed, jiraClosedSprint{active: true, id: strOf(jsGet(raw, "recordId")), name: strOf(jsGet(raw, "name")),
			goal: strOf(jsGet(raw, "goal")), started: start, plannedStart: planned, plannedEnd: end, start: rows})
	}
	if markdown || jsGet(data, "wekanSprintSnapshotLists") != nil || lake != nil {
		pending := sprints[:0]
		for _, record := range sprints {
			if jsGet(record, "catalogSnapshot") != true {
				pending = append(pending, record)
				continue
			}
			if jsGet(record, "state") == "active" {
				pending = append(pending, record)
			}
			start, _ := importedDate(jsGet(record, "startedAt"))
			end, _ := importedDate(jsGet(record, "plannedEnd"))
			complete, _ := importedDate(jsGet(record, "completedAt"))
			planned, _ := importedDate(jsGet(record, "plannedStart"))
			sprint := jiraClosedSprint{active: jsGet(record, "state") == "active", id: strOf(jsGet(record, "recordId")), name: strOf(jsGet(record, "name")),
				goal: strOf(jsGet(record, "goal")), started: start, completed: complete, plannedStart: planned, plannedEnd: end}
			if lake != nil && estimate != nil && !sprint.active {
				sprint.start = jiraLakeEstimateRows(lake, issues, tasks, sprint.id, estimate.key, start)
				sprint.close = jiraLakeEstimateRows(lake, issues, tasks, sprint.id, estimate.key, complete)
			}
			closed = append(closed, sprint)
		}
		sprints = pending
		restoreJiraSnapshotRows(data, issues, tasks, closed)
	}
	if mappings, ok := jsGet(data, "wekanLocalSprintIds").([]any); markdown && ok {
		local := map[string]string{}
		for _, row := range mappings {
			id, record := jiraIssueID(jsGet(row, "id")), strOf(jsGet(row, "recordId"))
			if jiraSprintID.MatchString(id) && strings.TrimSpace(record) != "" && len(record) <= 200 && !strings.ContainsRune(record, 0) {
				local[id] = record
			}
		}
		for i, raw := range sprints {
			if record := local[strOf(jsGet(raw, "recordId"))]; record != "" {
				row := raw.(jsObject)
				row.set("wekanRecordId", record)
				sprints[i] = row
			}
		}
		for i := range closed {
			closed[i].wekanRecordID = local[closed[i].id]
		}
	}
	losses = append(losses, closedLosses...)
	out := jsObject{
		{"board", jsObject{{"name", jsOr(jsGet(jsGet(data, "board"), "name"), "Imported Jira Board")}}},
		{"columns", columns}, {"swimlanes", lanes}, {"tasks", tasks}, {"unsupported", losses}, {"jira_releases", releases}, {"jira_sprints", sprints}, {"jira_closed_sprints", closed},
	}
	if category := jiraProjectCategory(jsGet(jsGet(data, "board"), "projectCategory")); category != nil {
		out.set("jira_project_category", category)
	}
	if identity := jiraProjectIdentity(jsGet(jsGet(data, "board"), "projectIdentity")); identity != nil {
		out.set("jira_project_identity", identity)
	}
	if rows, ok := jsGet(jsGet(data, "board"), "labels").([]any); ok {
		labels, _ := jsGet(out, "jira_board_labels").([]any)
		for _, row := range rows {
			if name := strings.TrimSpace(strOf(row)); name != "" {
				labels = append(labels, jsObject{{"name", name}})
			}
		}
		out.set("jira_board_labels", labels)
	}
	if components, ok := jsGet(data, "jiraProjectComponents").([]any); ok {
		out.set("jira_components", components)
	}
	out.set("jiraDropdownDefinitions", dropdownDefinitions)
	if len(statusCatalog) > 0 {
		out.set("jira_project_statuses", statusCatalog)
	}
	if markdown {
		out.set("jira_archived_lists", jiraPortableContainerNames(data, "wekanArchivedSprintSnapshotLists"))
	}
	if markdown {
		out.set("jira_list_flow", jsGet(data, "wekanListFlow"))
		out.set("jira_board_settings", jiraBoardSettings(data))
		out.set("openproject_list_colors", jsGet(data, "wekanListColors"))
		out.set("openproject_swimlane_colors", jsGet(data, "wekanSwimlaneColors"))
		out.set("openproject_list_limits", jsGet(data, "wekanListLimits"))
	}
	if labels, ok := jsGet(data, "wekanLabelColors").([]any); ok {
		out.set("jira_board_labels", labels)
	}
	if estimate != nil {
		if !estimateSeen && jsGet(jsGet(jsGet(data, "schema"), estimate.key), "type") != "number" {
			return nil, errors.New("Jira estimate field is absent from the imported issues")
		}
		name := jsOr(strOf(jsGet(jsGet(data, "names"), estimate.key)), estimate.key)
		out.set("jira_estimate_mapping", jsObject{{"key", estimate.key}, {"unit", estimate.unit}, {"name", name}})
	}
	return out, nil
}

func pruneJiraTasks(doc *jsObject, fields []string) {
	want := func(group string) bool { return slices.Contains(fields, group) }
	if !want("description") {
		doc.del("jira_project_category")
		doc.del("jira_project_identity")
	}
	if !want("labels") {
		doc.del("jira_board_labels")
		doc.del("jira_components")
	}
	if !want("people") {
		if rows, ok := jsGet(*doc, "jira_components").([]any); ok {
			for i, raw := range rows {
				if row, ok := raw.(jsObject); ok {
					for _, role := range []string{"lead", "assignee", "realAssignee"} {
						if name := strOf(jsGet(jsGet(row, role), "displayName")); name != "" {
							row.set(role+"DisplayName", name)
						}
						row.del(role)
					}
					rows[i] = row
				}
			}
		}
	}
	if !want("custom-fields") {
		doc.del("jiraDropdownDefinitions")
		if !want("scrum") {
			doc.del("jira_estimate_mapping")
		}
	}
	groups := map[string][]string{
		"description":   {"description"},
		"dates":         {"spentTime", "jira_worklogs", "date_creation", "date_modification", "date_started", "date_due", "date_end", "date_received", "date_reminder", "due_complete", "recurrence_interval"},
		"people":        {"owner_username", "assignees", "requested_by", "watchers"},
		"custom-fields": {"custom_fields", "jira_original_estimate", "jira_remaining_estimate", "jira_estimate"},
		"comments":      {"comments"},
		"checklists":    {"checklists"},
		"subtasks":      {"parent_ref"},
		"dependencies":  {"dependencies"},
		"attachments":   {"attachments"},
		"labels":        {"tags"},
	}
	tasks := importTasks(*doc)
	for index, raw := range tasks {
		task := raw.(jsObject)
		for group, keys := range groups {
			if !want(group) {
				for _, key := range keys {
					task.del(key)
				}
			}
		}
		tasks[index] = task
	}
}
