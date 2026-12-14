package web

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

// Jira's issues collection, as Node.js WeKan's externalExportFormatters.js
// jira writes it - the shape its Jira import reads back: each card an issue
// keyed WEKAN-n, its list the status, labels, dates, people, its parent, its
// checklists as subtasks, its comments, and the time spent as Jira's time
// tracking. Selected custom values use Jira’s names map and field keys.

func init() { apiFormatters["jira"] = formatJira }

// jsOptional is a value JSON.stringify writes, or undefined (left out) for
// what WeKan's item has none of.
func jsOptional(s string) any {
	if s == "" {
		return undefinedValue{}
	}
	return s
}

type jiraEstimateMapping struct {
	key, unit, localID, name string
}

var jiraEstimateKey = regexp.MustCompile(`^customfield_[0-9]{1,20}$`)

func (fr *fieldReader) jiraEstimateMapping() *jiraEstimateMapping {
	var match *jiraEstimateMapping
	for id, definition := range fr.defs {
		settings := asM(definition["settings"])
		key := strOf(settings["jiraEstimateFieldId"])
		if strOf(definition["type"]) != "number" || key == "" {
			continue
		}
		if match != nil || !jiraEstimateKey.MatchString(key) || !fr.mayRead(id) {
			return nil
		}
		unit := "points"
		if raw, exists := settings["jiraEstimateUnit"]; exists {
			name, ok := raw.(string)
			unit = strings.TrimSpace(name)
			if !ok || unit == "" || len(utf16.Encode([]rune(name))) > 80 {
				return nil
			}
		}
		match = &jiraEstimateMapping{key: key, unit: unit, localID: id, name: strOf(definition["name"])}
	}
	return match
}

func (m jiraEstimateMapping) value(card map[string]any) jsObject {
	var result jsObject
	found := false
	for _, field := range fieldValues(card) {
		if strOf(field["_id"]) != m.localID {
			continue
		}
		if found {
			return nil
		}
		found = true
		var value float64
		switch n := field["value"].(type) {
		case nil:
			result = jsObject{{m.key, nil}}
			continue
		case float64:
			value = n
		case int32:
			value = float64(n)
		case int64:
			value = float64(n)
		default:
			return nil
		}
		if !(value >= 0 && value <= 1e12) {
			return nil
		}
		result = jsObject{{m.key, value}}
	}
	return result
}

var jiraTimeEstimateFields = [...]struct{ kind, key string }{
	{"original", "originalEstimateSeconds"},
	{"remaining", "remainingEstimateSeconds"},
}

func jiraTimeSeconds(value any) (float64, bool) {
	hours, ok := toFloat(value)
	seconds := math.Round(hours * 3600)
	return seconds, ok && hours >= 0 && seconds <= 9007199254740991
}

func (fr *fieldReader) jiraTimeEstimateIds() [2]string {
	var ids [2]string
	var counts [2]int
	for id, definition := range fr.defs {
		if strOf(definition["type"]) != "number" {
			continue
		}
		kind := strOf(asM(definition["settings"])["jiraTimeField"])
		for i, field := range jiraTimeEstimateFields {
			if field.kind == kind {
				counts[i]++
				ids[i] = id
			}
		}
	}
	for i, id := range ids {
		if counts[i] != 1 || !fr.mayRead(id) {
			ids[i] = ""
		}
	}
	return ids
}

func jiraTimeEstimates(card map[string]any, ids [2]string, tracking *jsObject) {
	var values [2]any
	var counts [2]int
	for _, assignment := range fieldValues(card) {
		for i, id := range ids {
			if id != "" && strOf(assignment["_id"]) == id {
				counts[i]++
				values[i] = assignment["value"]
			}
		}
	}
	for i, field := range jiraTimeEstimateFields {
		if seconds, ok := jiraTimeSeconds(values[i]); counts[i] == 1 && ok {
			tracking.set(field.key, seconds)
		}
	}
}

func jiraExportSprints(records []map[string]any) map[string]jsObject {
	sprints := make(map[string]jsObject)
	ids := make(map[string]bool)
	ordered := make([]string, 0, len(records))
	for _, sprint := range records {
		id, name := strOf(sprint["_id"]), strOf(sprint["name"])
		state := map[string]string{"planned": "future", "active": "active", "closed": "closed"}[strOf(sprint["state"])]
		if id == "" || strings.TrimSpace(name) == "" || state == "" {
			continue
		}
		row := jsObject{{"name", name}, {"state", state}}
		provenance := asM(sprint["provenance"])
		recordID := strOf(provenance["recordId"])
		if strOf(provenance["system"]) == "jira" && jiraSprintID.MatchString(recordID) && !ids[recordID] {
			row.set("id", recordID)
			ids[recordID] = true
		}
		for _, field := range []struct{ source, target string }{
			{"plannedStart", "startDate"}, {"plannedEnd", "endDate"}, {"completedAt", "completeDate"},
		} {
			if date := isoDate(sprint[field.source]); date != "" {
				row.set(field.target, date)
			}
		}
		if started := isoDate(sprint["startedAt"]); started != "" && started != isoDate(sprint["plannedStart"]) {
			row.set("activatedDate", started)
		}
		if goal := strOf(sprint["goal"]); goal != "" {
			row.set("goal", goal)
		}
		sprints[id] = row
		ordered = append(ordered, id)
	}
	next := 1
	for _, id := range ordered {
		row := sprints[id]
		if jsGet(row, "id") != nil {
			continue
		}
		for ids[strconv.Itoa(next)] {
			next++
		}
		row.set("id", strconv.Itoa(next))
		sprints[id] = row
		next++
	}
	return sprints
}

func jiraExportVoteCount(name string, raw any) (float64, bool) {
	if name != "Jira votes" {
		return 0, false
	}
	value, ok := toFloat(raw)
	return value, ok && value > 0 && value <= 9007199254740991 && value == math.Trunc(value)
}

func jiraExportCreator(field string, value any) string {
	name, _ := value.(string)
	if field == "Jira creator" && validJiraCreator(name) {
		return name
	}
	return ""
}

func formatJira(d extBoard) any {
	keys := map[string]string{}
	fieldKeys := map[string]string{}
	names := jsObject{}
	nextField := 90001
	nextKey := func() string {
		key := "customfield_" + strconv.Itoa(nextField)
		nextField++
		if d.JiraEstimate != nil && key == d.JiraEstimate.key {
			key = "customfield_" + strconv.Itoa(nextField)
			nextField++
		}
		return key
	}
	for idx, i := range d.Items {
		keys[i.CardID] = "WEKAN-" + strconv.Itoa(idx+1)
		for _, field := range i.CustomFields {
			if _, native := jiraExportVoteCount(field.Key, field.Value); native || jiraExportCreator(field.Key, field.Value) != "" {
				continue
			}
			if _, exists := fieldKeys[field.Key]; exists {
				continue
			}
			key := nextKey()
			fieldKeys[field.Key] = key
			names.set(key, field.Key)
		}
	}
	versions := map[string]jsObject{}
	var releaseCatalog []jsObject
	for _, release := range d.Releases {
		id, name := strOf(release["_id"]), strOf(release["name"])
		if id == "" || jsTrim(name) == "" {
			continue
		}
		exportID := id
		if source := asM(release["provenance"]); strOf(source["system"]) == "jira" {
			if record := strOf(source["recordId"]); record != "" {
				exportID = record
			}
		}
		version := jsObject{{"id", exportID}, {"name", name}, {"released", strOf(release["state"]) == "released"}}
		date := isoDate(release["plannedEnd"])
		if date == "" {
			date = isoDate(release["releasedAt"])
		}
		if date != "" {
			version.set("releaseDate", date[:10])
		}
		if notes := strOf(release["notes"]); notes != "" {
			version.set("description", notes)
		}
		if date := isoDate(release["plannedStart"]); date != "" {
			version.set("startDate", date[:10])
		}
		versions[id] = version
		if d.JiraPlanningCatalog {
			row := append(jsObject{}, version...)
			source := asM(release["provenance"])
			if source["system"] != "jira" {
				record := strOf(source["recordId"])
				if record == "" {
					record = id
				}
				metadata := jsObject{{"recordId", record}, {"state", release["state"]}}
				for _, key := range []string{"plannedStart", "plannedEnd", "releasedAt"} {
					if date := isoDate(release[key]); date != "" {
						metadata.set(key, date)
					}
				}
				row.set("wekanRelease", metadata)
			}
			releaseCatalog = append(releaseCatalog, row)
		}
	}
	ranked := make([]extItem, 0)
	for _, item := range d.Items {
		if item.BacklogRank != nil {
			ranked = append(ranked, item)
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return *ranked[i].BacklogRank < *ranked[j].BacklogRank })
	ranks := make(map[string]string, len(ranked))
	for i, item := range ranked {
		ranks[item.CardID] = fmt.Sprintf("0|%06s:", strconv.FormatInt(int64(i+1), 36))
	}
	sprints := jiraExportSprints(d.Sprints)
	sprintField := nextKey()
	rankField := nextKey()
	schema := jsObject{}
	categories := map[string]string{"todo": "new", "doing": "indeterminate", "done": "done"}
	issues := []any{}
	componentIDs := map[string]string{}
	for _, label := range d.Board.Labels {
		if label.JiraComponent != nil {
			componentIDs[label.Name] = label.JiraComponent.ID
		}
	}
	for _, i := range d.Items {
		status := jsObject{}
		status.set("name", i.ListTitle)
		if i.JiraSourceStatus != "" {
			status.set("name", i.JiraSourceStatus)
		}
		f := jsObject{}
		f.set("summary", i.Title)
		f.set("description", i.Description)
		if category := categories[i.JiraStatusCategory]; category != "" {
			status.set("statusCategory", jsObject{{"key", category}})
		}
		f.set("status", status)
		if rank := ranks[i.CardID]; rank != "" {
			f.set(rankField, rank)
			names.set(rankField, "Rank")
			schema.set(rankField, jsObject{{"type", "string"}, {"custom", "com.pyxis.greenhopper.jira:gh-lexo-rank"}})
		}
		var issueSprints []jsObject
		seenSprints := map[string]bool{}
		for _, id := range i.JiraPastSprintIDs {
			if sprint := sprints[id]; !seenSprints[id] && jsGet(sprint, "state") == "closed" {
				issueSprints = append(issueSprints, sprint)
				seenSprints[id] = true
			}
		}
		pastSprints := append([]jsObject(nil), issueSprints...)
		if sprint := sprints[i.SprintID]; sprint != nil && !seenSprints[i.SprintID] {
			issueSprints = append(issueSprints, sprint)
		}
		if len(issueSprints) > 0 {
			f.set(sprintField, issueSprints)
			names.set(sprintField, "Sprint")
			schema.set(sprintField, jsObject{{"type", "array"}, {"items", "json"}, {"custom", "com.pyxis.greenhopper.jira:gh-sprint"}})
		}
		if i.JiraIssueType != "" {
			f.set("issuetype", jsObject{{"name", i.JiraIssueType}})
		}
		fixVersions := []jsObject{}
		for _, id := range i.JiraReleaseIDs {
			if version, ok := versions[id]; ok {
				fixVersions = append(fixVersions, version)
			}
		}
		hasAssignedVersions := len(fixVersions) != 0
		fixVersionNames := map[string]bool{}
		for _, version := range fixVersions {
			fixVersionNames[strOf(jsGet(version, "name"))] = true
		}
		labels := []string{}
		affected := []jsObject{}
		var priorities []string
		represented := map[string]bool{}
		var issueComponents []jsObject
		for _, label := range i.Labels {
			name, component := strings.CutPrefix(label, "component:")
			if !component || strings.TrimSpace(name) == "" || represented[label] || !slices.Contains(i.Labels, name) {
				continue
			}
			row := jsObject{{"name", name}}
			if id := componentIDs[name]; id != "" {
				row.set("id", id)
			}
			issueComponents = append(issueComponents, row)
			represented[label], represented[name] = true, true
		}
		for _, label := range i.Labels {
			if represented[label] {
				continue
			}
			if name, ok := strings.CutPrefix(label, "version:"); ok && jsTrim(name) != "" {
				if !hasAssignedVersions && !fixVersionNames[name] {
					fixVersions = append(fixVersions, jsObject{{"name", name}})
					fixVersionNames[name] = true
				}
				if fixVersionNames[name] {
					continue
				}
			}
			if name, ok := strings.CutPrefix(label, "affects:"); ok && strings.TrimSpace(name) != "" {
				affected = append(affected, jsObject{{"name", name}})
			} else {
				labels = append(labels, label)
				if name, ok := strings.CutPrefix(label, "priority:"); ok {
					if name != "" && strings.TrimLeftFunc(name, unicode.IsSpace) == name && !slices.Contains(priorities, name) {
						priorities = append(priorities, name)
					}
				}
			}
		}
		if len(fixVersions) != 0 {
			f.set("fixVersions", fixVersions)
		}
		if len(issueComponents) > 0 {
			f.set("components", issueComponents)
		}
		if len(priorities) == 1 {
			f.set("priority", jsObject{{"name", priorities[0]}})
		}
		if id, name := strOf(i.JiraSourcePriority["id"]), strOf(i.JiraSourcePriority["name"]); id != "" && name != "" {
			f.set("priority", jsObject{{"id", id}, {"name", name}})
		}
		if name := strOf(jsGet(jsGet(f, "priority"), "name")); name != "" {
			labels = slices.DeleteFunc(labels, func(label string) bool { return label == "priority:"+name })
		}
		f.set("labels", labels)
		f.set("versions", affected)
		f.set("duedate", jsOptional(i.DueAt))
		f.set("resolutiondate", jsOptional(i.EndAt))
		f.set("updated", jsOptional(i.ModifiedAt))
		if len(i.Timetracking) > 0 {
			f.set("timetracking", i.Timetracking)
		}
		if len(i.JiraWorklogs) > 0 {
			total := 0.0
			for _, row := range i.JiraWorklogs {
				seconds, _ := toFloat(jsGet(row, "timeSpentSeconds"))
				total += seconds
			}
			spent, _ := toFloat(jsGet(i.Timetracking, "timeSpentSeconds"))
			if total <= spent {
				f.set("worklog", jsObject{{"startAt", 0}, {"total", len(i.JiraWorklogs)}, {"maxResults", len(i.JiraWorklogs)}, {"worklogs", i.JiraWorklogs}})
			}
		}
		if i.CreatedAt != "" {
			f.set("created", i.CreatedAt)
		}
		if i.Owner != "" {
			a := jsObject{}
			a.set("name", i.Owner)
			f.set("assignee", a)
		}
		if r := jsOr(i.RequestedBy, i.Creator).(string); r != "" {
			o := jsObject{}
			o.set("displayName", r)
			f.set("reporter", o)
		}
		if k, ok := keys[i.ParentCardID]; ok {
			p := jsObject{}
			p.set("key", k)
			f.set("parent", p)
		}
		var links []jsObject
		for _, dependency := range i.Dependencies {
			target := keys[dependency.CardID]
			if target == "" || dependency.CardID == i.CardID {
				continue
			}
			name, direction := "Relates", "outwardIssue"
			switch dependency.Type {
			case "blocks", "is-blocked-by":
				name = "Blocks"
			case "duplicates", "is-duplicated-by":
				name = "Duplicate"
			case "fixes", "is-fixed-by":
				name = "Fixes"
			}
			if dependency.Type == "is-blocked-by" || dependency.Type == "is-duplicated-by" || dependency.Type == "is-fixed-by" {
				direction = "inwardIssue"
			}
			links = append(links, jsObject{{"type", jsObject{{"name", name}}}, {direction, jsObject{{"key", target}}}})
		}
		if len(links) > 0 {
			f.set("issuelinks", links)
		}
		if entries := checklistEntries(i); len(entries) > 0 {
			subs := []any{}
			for _, x := range entries {
				cat := jsObject{}
				cat.set("key", map[bool]string{true: "done", false: "new"}[x.Done])
				st := jsObject{}
				st.set("statusCategory", cat)
				sf := jsObject{}
				sf.set("summary", x.Title)
				sf.set("status", st)
				sub := jsObject{}
				sub.set("fields", sf)
				subs = append(subs, sub)
			}
			f.set("subtasks", subs)
		}
		if len(i.Comments) > 0 {
			cs := []any{}
			for _, c := range i.Comments {
				author := jsObject{}
				author.set("name", jsOptional(c.Author))
				author.set("displayName", jsOptional(c.DisplayName))
				o := jsObject{}
				o.set("body", c.Text)
				if c.Author != "" || c.DisplayName != "" {
					o.set("author", author)
				}
				o.set("created", jsOptional(c.Date))
				o.set("wekanCommentId", jsOptional(c.ID))
				o.set("wekanParentId", jsOptional(c.ParentID))
				if len(c.Reactions) > 0 {
					o.set("wekanReactions", c.Reactions)
				}
				cs = append(cs, o)
			}
			comment := jsObject{}
			comment.set("comments", cs)
			f.set("comment", comment)
		}
		voteCount := -1.0
		for _, field := range i.CustomFields {
			if creator := jiraExportCreator(field.Key, field.Value); creator != "" {
				f.set("creator", jsObject{{"displayName", creator}})
			} else if votes, native := jiraExportVoteCount(field.Key, field.Value); native {
				voteCount = float64(votes)
			} else {
				f.set(fieldKeys[field.Key], field.Value)
			}
		}
		if voteCount >= 0 || len(i.Voters) > 0 {
			vote := jsObject{{"votes", max(voteCount, float64(len(i.Voters)))}}
			if len(i.Voters) > 0 {
				voters := make([]jsObject, 0, len(i.Voters))
				for _, name := range i.Voters {
					voters = append(voters, jsObject{{"name", name}})
				}
				vote.set("voters", voters)
			}
			f.set("votes", vote)
		}
		for _, estimate := range i.JiraEstimate {
			f.set(estimate.Key, estimate.Value)
		}
		issue := jsObject{}
		if len(pastSprints) > 0 {
			issue.set("wekanPastSprints", pastSprints)
		}
		issue.set("key", keys[i.CardID])
		if i.ListTitle != "" && i.ListTitle != jsGet(status, "name") {
			issue.set("wekanListName", i.ListTitle)
		}
		if len(i.Watchers) > 0 {
			watchers := make([]jsObject, 0, len(i.Watchers))
			for _, name := range i.Watchers {
				watchers = append(watchers, jsObject{{"name", name}})
			}
			issue.set("watchers", jsObject{{"watchers", watchers}})
		}
		if i.Archived {
			issue.set("wekanArchived", true)
		}
		issue.set("wekanCardKind", jsOptional(i.CardKind))
		issue.set("wekanCardColor", jsOptional(i.Color))
		issue.set("wekanSwimlane", jsOptional(i.SwimlaneTitle))
		if i.SplitDone {
			issue.set("wekanSplitDone", true)
		}
		if i.Blocked {
			issue.set("wekanBlocked", true)
			issue.set("wekanBlockedReason", jsOptional(i.BlockedReason))
		}
		if i.StartAt != "" || i.ReceivedAt != "" || i.EndAt != "" || i.ReminderAt != "" || i.Recurrence != "" {
			dates := jsObject{}
			dates.set("startAt", jsOptional(i.StartAt))
			dates.set("receivedAt", jsOptional(i.ReceivedAt))
			dates.set("endAt", jsOptional(i.EndAt))
			dates.set("reminderAt", jsOptional(i.ReminderAt))
			dates.set("recurrence", jsOptional(i.Recurrence))
			issue.set("wekanCardDates", dates)
		}
		if i.PortableDueComplete != nil {
			issue.set("wekanDueComplete", *i.PortableDueComplete)
		}
		if len(i.Checklists) > 0 {
			issue.set("wekanChecklists", i.Checklists)
		}
		issue.set("fields", f)
		issues = append(issues, issue)
	}
	board := jsObject{}
	board.set("name", d.Board.Title)
	if d.JiraProjectCategory != nil {
		board.set("projectCategory", d.JiraProjectCategory)
	}
	if d.JiraProjectIdentity != nil {
		board.set("projectIdentity", d.JiraProjectIdentity)
	}
	out := jsObject{}
	if d.JiraPlanningCatalog && d.JiraProjectStatuses != nil {
		out.set("jiraProjectStatuses", d.JiraProjectStatuses)
	}
	if d.JiraPlanningCatalog || len(d.JiraHistoricalLists) > 0 {
		referenced := map[string]bool{}
		for _, item := range d.Items {
			referenced[item.SprintID] = true
			for _, id := range item.JiraPastSprintIDs {
				referenced[id] = true
			}
		}
		var catalog, snapshots, localSprints []jsObject
		historical := map[string]bool{}
		activeLists := map[string]bool{}
		currentLists := map[string]bool{}
		for _, item := range d.Items {
			currentLists[item.ListTitle] = true
		}
		for _, list := range d.Lists {
			activeLists[list.Title] = true
		}
		for _, sprint := range d.Sprints {
			if !d.JiraPlanningCatalog && !referenced[strOf(sprint["_id"])] {
				continue
			}
			row := append(jsObject{}, sprints[strOf(sprint["_id"])]...)
			row.set("goal", strOf(sprint["goal"]))
			if id := strOf(jsGet(row, "id")); id != "" {
				source := asM(sprint["provenance"])
				if source["system"] != "jira" {
					record := strOf(source["recordId"])
					if record == "" {
						record = strOf(sprint["_id"])
					}
					localSprints = append(localSprints, jsObject{{"id", id}, {"recordId", record}})
				}
			}

			switch jsGet(row, "state") {
			case "future":
				catalog = append(catalog, row)
			case "closed", "active":
				row.del("startDate")
				if start := isoDate(sprint["plannedStart"]); start != "" {
					row.set("startDate", start)
				}
				if activated := isoDate(sprint["startedAt"]); activated != "" && activated != isoDate(sprint["plannedStart"]) {
					row.set("activatedDate", activated)
				}
				catalog = append(catalog, row)
				snapshot := jsObject{{"id", jsGet(row, "id")}}
				for _, field := range []string{"startSnapshot", "closeSnapshot"} {
					rows, ok := sprint[field+"Rows"].([]map[string]any)
					if !ok {
						continue
					}
					meta := asM(sprint[field])
					source := strOf(meta["estimateSource"])
					if source == "customField" && (d.JiraEstimate == nil || d.JiraEstimate.localID != strOf(meta["estimateCustomFieldId"])) {
						continue
					}
					boundary := jsObject{{"at", isoDate(meta["at"])}, {"partial", meta["partial"] == true}}
					if source == "poker" || source == "customField" {
						fieldID := any(nil)
						if source == "customField" {
							fieldID = "jira-estimate"
						}
						boundary.set("estimateSource", source)
						boundary.set("estimateCustomFieldId", fieldID)
						boundary.set("unit", meta["unit"])
					}
					cards := []jsObject{}
					total, missing := 0.0, 0
					for _, row := range rows {
						card, list := keys[strOf(row["cardId"])], d.JiraHistoricalLists[strOf(row["listId"])]
						if card == "" || list == "" {
							boundary.set("partial", true)
							continue
						}
						if !currentLists[list] || !activeLists[list] {
							historical[list] = !activeLists[list]
						}
						if estimate, ok := toFloat(row["estimate"]); ok {
							total += estimate
						} else {
							missing++
						}
						cards = append(cards, jsObject{{"cardId", card}, {"listId", list}, {"done", row["done"] == true}, {"estimate", row["estimate"]}, {"archived", row["archived"] == true}})
					}
					boundary.set("cards", cards)
					boundary.set("totalEstimate", total)
					boundary.set("missingEstimates", missing)
					snapshot.set(field, boundary)
				}
				if len(snapshot) == 1 && sprint["startSnapshot"] == nil && sprint["closeSnapshot"] == nil {
					snapshot.set("metadataOnly", true)
				}
				if len(snapshot) > 1 {
					snapshots = append(snapshots, snapshot)
				}
			}
		}
		if len(catalog) > 0 {
			sort.SliceStable(catalog, func(i, j int) bool {
				return strOf(jsGet(catalog[i], "name")) < strOf(jsGet(catalog[j], "name"))
			})
			out.set("jiraProjectSprints", catalog)
		}
		if len(historical) > 0 {
			names := make([]string, 0, len(historical))
			var archived []string
			for name, isArchived := range historical {
				names = append(names, name)
				if isArchived {
					archived = append(archived, name)
				}
			}
			sort.Strings(names)
			sort.Strings(archived)
			out.set("wekanSprintSnapshotLists", names)
			if len(archived) > 0 {
				out.set("wekanArchivedSprintSnapshotLists", archived)
			}
		}
		if len(localSprints) > 0 {
			out.set("wekanLocalSprintIds", localSprints)
		}
		if len(snapshots) > 0 {
			out.set("wekanSprintSnapshots", snapshots)
		}
	}
	out.set("board", board)
	out.set("wekanTextFormat", "markdown")
	var labelColors []jsObject
	for _, label := range d.Board.Labels {
		if label.Name != "" && label.Color != "" {
			labelColors = append(labelColors, jsObject{{"name", label.Name}, {"color", label.Color}})
		}
	}
	var components []any
	for _, label := range d.Board.Labels {
		if label.JiraComponent == nil {
			continue
		}
		portable := *label.JiraComponent
		portable.LeadUserID, portable.AssigneeUserID, portable.RealAssigneeUserID = "", "", ""
		metadata, err := json.Marshal(portable)
		if err != nil {
			continue
		}
		component, err := decodeJS(metadata)
		if row, ok := component.(jsObject); err == nil && ok {
			row.set("name", label.Name)
			components = append(components, row)
		}
	}
	if len(components) > 0 && !d.JiraScoped {
		names := make([]string, 0, len(d.Board.Labels))
		for _, label := range d.Board.Labels {
			names = append(names, label.Name)
		}
		board.set("labels", names)
		out.set("board", board)
	}
	if len(components) > 0 {
		out.set("jiraProjectComponents", components)
	}
	if len(labelColors) > 0 {
		out.set("wekanLabelColors", labelColors)
	}
	if mapping := d.JiraEstimate; mapping != nil {
		if mapping.name != "" {
			names.set(mapping.key, mapping.name)
		}
		out.set("wekanScrumMapping", jsObject{{"estimateFieldId", mapping.key}, {"estimateUnit", mapping.unit}})
		schema.set(mapping.key, jsObject{{"type", "number"}})
	}
	if len(schema) > 0 {
		out.set("schema", schema)
	}
	if len(names) > 0 {
		out.set("names", names)
	}
	var lists, lanes []string
	var colors, limits, laneColors, listCategories, listFlow []jsObject
	for _, list := range d.Lists {
		if list.Archived || list.Title == "" {
			continue
		}
		lists = append(lists, list.Title)
		if list.JiraCategory != "" {
			listCategories = append(listCategories, jsObject{{"title", list.Title}, {"category", list.JiraCategory}})
		}
		if list.Policy != "" || list.Split != nil {
			row := jsObject{{"title", list.Title}}
			if list.Policy != "" {
				row.set("policy", list.Policy)
			}
			if list.Split != nil {
				row.set("split", *list.Split)
			}
			listFlow = append(listFlow, row)
		}
		if list.Color != "" {
			row := jsObject{{"title", list.Title}, {"color", list.Color}}
			if list.CardsUseListColor != nil {
				row.set("cardsUseListColor", *list.CardsUseListColor)
			}
			colors = append(colors, row)
		}
		if limit := list.WipLimit; limit != nil && limit.Value >= 1 && limit.Value <= 9007199254740991 {
			limits = append(limits, jsObject{{"title", list.Title}, {"value", limit.Value}, {"enabled", limit.Enabled}, {"soft", limit.Soft}})
		}
	}
	for _, lane := range d.Swimlanes {
		if lane.Archived || lane.Title == "" {
			continue
		}
		lanes = append(lanes, lane.Title)
		if lane.Color != "" {
			laneColors = append(laneColors, jsObject{{"title", lane.Title}, {"color", lane.Color}})
		}
	}
	if len(listCategories) > 0 {
		out.set("wekanListCategories", listCategories)
	}
	if len(listFlow) > 0 {
		out.set("wekanListFlow", listFlow)
	}
	if len(lists) > 0 {
		out.set("wekanLists", lists)
	}
	if len(lanes) > 0 {
		out.set("wekanSwimlanes", lanes)
	}
	if len(colors) > 0 {
		out.set("wekanListColors", colors)
	}
	if len(limits) > 0 {
		out.set("wekanListLimits", limits)
	}
	if len(laneColors) > 0 {
		out.set("wekanSwimlaneColors", laneColors)
	}
	var dropdowns []jsObject
	seenDropdowns := map[string]bool{}
	for _, item := range d.Items {
		for _, field := range item.JiraDropdowns {
			name := strOf(jsGet(field, "name"))
			key := fieldKeys[name]
			if key == "" || seenDropdowns[name] {
				continue
			}
			seenDropdowns[name] = true
			dropdowns = append(dropdowns, field)
			if jsGet(field, "type") == "dropdownMultiSelect" {
				schema.set(key, jsObject{{"type", "array"}, {"items", "option"}})
			} else {
				schema.set(key, jsObject{{"type", "option"}})
			}
		}
	}
	if len(dropdowns) > 0 {
		out.set("wekanDropdownCatalogs", dropdowns)
		out.set("schema", schema)
	}
	if id := strOf(jsGet(d.JiraBoardSettings, "commitmentListId")); id != "" {
		var name string
		for _, list := range d.Lists {
			if list.ID == id && !list.Archived {
				name = list.Title
				break
			}
		}
		count := 0
		for _, candidate := range lists {
			if candidate == name {
				count++
			}
		}
		if name != "" && count == 1 {
			out.set("wekanCommitmentList", name)
		}
	}
	for _, field := range d.JiraBoardSettings {
		if field.Key != "commitmentListId" {
			out.set(field.Key, field.Value)
		}
	}
	if len(releaseCatalog) > 0 {
		out.set("jiraProjectVersions", releaseCatalog)
	}
	out.set("issues", issues)
	return out
}
