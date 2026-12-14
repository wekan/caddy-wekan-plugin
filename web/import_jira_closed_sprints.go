package web

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type jiraHistoricalChange struct {
	at                        time.Time
	field, from, fromName, to string
}

type jiraSprintSnapshotRow struct {
	index    int
	list     string
	estimate any
	done     bool
}

type jiraClosedSprint struct {
	id, name, goal                               string
	started, completed, plannedStart, plannedEnd time.Time
	start, close                                 []jiraSprintSnapshotRow
	members                                      []int
	activeHistory                                map[string]bool
	wekanRecordID                                string
	active                                       bool
}

func jiraIssueChanges(issue any) ([]jiraHistoricalChange, bool) {
	histories, ok := jsGet(jsGet(issue, "changelog"), "histories").([]any)
	var changes []jiraHistoricalChange
	for _, history := range histories {
		at, valid := importedDate(jiraImportDate(jsGet(history, "created")))
		if !valid {
			continue
		}
		items, _ := jsGet(history, "items").([]any)
		for _, item := range items {
			field := strings.ToLower(strOf(jsGet(item, "field")))
			if jsGet(item, "fieldId") == "issuetype" || field == "issue type" || field == "issuetype" {
				changes = append(changes, jiraHistoricalChange{at, "issuetype", jiraIssueID(jsGet(item, "from")), strOf(jsGet(item, "fromString")), ""})
				continue
			}
			switch field {
			case "sprint":
				changes = append(changes, jiraHistoricalChange{at, field, jiraIssueID(jsGet(item, "from")), "", jiraIssueID(jsGet(item, "to"))})
			case "status":
				changes = append(changes, jiraHistoricalChange{at, field, jiraIssueID(jsGet(item, "from")), strOf(jsGet(item, "fromString")), ""})
			}
		}
	}
	slices.SortStableFunc(changes, func(a, b jiraHistoricalChange) int { return cmp.Compare(b.at.UnixMilli(), a.at.UnixMilli()) })
	return changes, ok
}

func jiraClosedSprintDates(record jsObject) (start, end, close time.Time, valid bool) {
	start, hasStart := importedDate(jsGet(record, "startedAt"))
	if !hasStart {
		start, hasStart = importedDate(jsGet(record, "plannedStart"))
	}
	end, hasEnd := importedDate(jsGet(record, "plannedEnd"))
	close, hasClose := importedDate(jsGet(record, "completedAt"))
	if !hasClose {
		close, hasClose = end, hasEnd
	}
	if !hasEnd || end.Before(start) {
		end = time.Time{}
	}
	return start, end, close, hasStart && hasClose && !close.Before(start)
}

func jiraCategoryCompletion(fields any) time.Time {
	if jsGet(fields, "security") != nil || jsGet(jsGet(jsGet(fields, "status"), "statusCategory"), "key") != "done" {
		return time.Time{}
	}
	at, valid := importedDate(jiraImportDate(jsGet(fields, "statuscategorychangedate")))
	created, _ := importedDate(jiraImportDate(jsGet(fields, "created")))
	if !valid || (!created.IsZero() && at.Before(created)) {
		return time.Time{}
	}
	return at
}

func jiraClosedSprintPlans(records []jsObject, issues, tasks []any, sprintField string, statusCatalog []any, document any, mapping *jiraEstimateMapping) ([]jiraClosedSprint, []any) {
	if len(records) == 0 {
		return nil, nil
	}
	type issuePlanning struct {
		current                          []string
		changes                          []jiraHistoricalChange
		hasHistory, hasCurrent           bool
		created                          time.Time
		resolved, unchangedSince         time.Time
		historyUnavailable, observedDone bool
		issueTypeID, issueTypeName       string
	}
	rows := make([]issuePlanning, len(issues))
	statuses := map[string]bool{}
	for i, issue := range issues {
		fields := jsGet(issue, "fields")
		status := jsGet(fields, "status")
		name := strOf(jsGet(status, "name"))
		if name != "" {
			statuses[name] = jsGet(jsGet(status, "statusCategory"), "key") == "done"
		}
		issueType := jsGet(fields, "issuetype")
		rows[i].issueTypeID = jiraIssueID(jsGet(issueType, "id"))
		rows[i].issueTypeName = strOf(jsGet(issueType, "name"))
		raw, hasCurrent := jsLookup(fields, sprintField)
		rows[i].hasCurrent = hasCurrent
		rows[i].created, _ = importedDate(jiraImportDate(jsGet(fields, "created")))
		entries, ok := raw.([]any)
		if !ok && raw != nil {
			entries = []any{raw}
		}
		for _, entry := range entries {
			if sprint := jiraSprintRecord(entry); sprint != nil {
				rows[i].current = append(rows[i].current, strOf(jsGet(sprint, "recordId")))
			}
		}
		if jsGet(fields, "security") == nil && jsGet(issue, "jiraHistoryUnavailable") != true {
			rows[i].changes, rows[i].hasHistory = jiraIssueChanges(issue)
		}
		if jsGet(issue, "jiraHistoryUnavailable") == true {
			rows[i].historyUnavailable = true
			if jsGet(fields, "security") == nil {
				updated, updatedOK := importedDate(jiraImportDate(jsGet(fields, "updated")))
				created, createdOK := importedDate(jiraImportDate(jsGet(fields, "created")))
				if updatedOK && createdOK && !updated.Before(created) {
					rows[i].unchangedSince = updated
					rows[i].observedDone = jsGet(jsGet(status, "statusCategory"), "key") == "done"
				}
			}
		}
		rows[i].resolved, _ = importedDate(jiraImportDate(jsGet(fields, "resolutiondate")))
		if rows[i].resolved.IsZero() {
			rows[i].resolved = jiraCategoryCompletion(fields)
		}
	}
	var sprints []jiraClosedSprint
	var losses []any
	for _, record := range records {
		id := strOf(jsGet(record, "recordId"))
		start, end, close, valid := jiraClosedSprintDates(record)
		path := "/sprints/" + id
		if !valid {
			losses = append(losses, importUnsupportedObj(path, "closed Jira sprint was skipped because start and completion dates are unavailable or reversed"))
			continue
		}
		plannedStart, _ := importedDate(jsGet(record, "plannedStart"))
		sprint := jiraClosedSprint{plannedStart: plannedStart, id: id, name: strOf(jsGet(record, "name")), goal: strOf(jsGet(record, "goal")), started: start, completed: close, plannedEnd: end}
		for index, row := range rows {
			belongs := func(value string) bool {
				return slices.ContainsFunc(strings.Split(value, ","), func(value string) bool {
					return strings.TrimSpace(value) == id
				})
			}
			past := slices.Contains(row.current, id)
			for _, change := range row.changes {
				past = past || (change.field == "sprint" && (belongs(change.from) || belongs(change.to)))
			}
			if past {
				sprint.members = append(sprint.members, index)
			}
			for _, snapshot := range []struct {
				at   time.Time
				rows *[]jiraSprintSnapshotRow
			}{{start, &sprint.start}, {close, &sprint.close}} {
				unchanged := !row.unchangedSince.IsZero() && !row.unchangedSince.After(snapshot.at)
				if row.created.After(snapshot.at) || (row.historyUnavailable && !unchanged) {
					continue
				}
				current := strings.Join(row.current, ",")
				list := strOf(jsGet(tasks[index], "column_name"))
				status := list
				statusID := ""
				typeID, typeName := row.issueTypeID, row.issueTypeName
				for _, change := range row.changes {
					if !change.at.After(snapshot.at) {
						if !row.hasCurrent && change.field == "sprint" {
							current = change.to
							break
						}
						continue
					}
					switch change.field {
					case "sprint":
						current = change.from
					case "status":
						statusID, status = change.from, change.fromName
					case "issuetype":
						typeID, typeName = change.from, change.fromName
					}
				}
				if !belongs(current) {
					continue
				}
				category := ""
				if statusID != "" {
					for _, entry := range statusCatalog {
						if jiraIssueID(jsGet(entry, "id")) != statusID {
							continue
						}
						id, name := jiraIssueID(jsGet(entry, "issueTypeId")), strOf(jsGet(entry, "issueTypeName"))
						if (id != "" || name != "") && (id == "" || id != typeID) && (name == "" || name != typeName) {
							continue
						}
						category = strOf(jsGet(entry, "category"))
						if title := jsTrim(strOf(jsGet(entry, "name"))); title != "" {
							status = title
						}
						break
					}
				}
				done, known := statuses[status]
				if status != "" && !strings.ContainsRune(status, 0) {
					list = status
				}
				if !known && category != "" {
					done = category == "done"
				}
				if !row.hasHistory {
					done = !row.resolved.IsZero() && !row.resolved.After(snapshot.at)
				}
				if unchanged {
					done = row.observedDone
					list = strOf(jsGet(tasks[index], "column_name"))
				}
				*snapshot.rows = append(*snapshot.rows, jiraSprintSnapshotRow{index, list, jiraClosedEstimateAt(document, issues[index], mapping, snapshot.at, jsGet(tasks[index], "jira_estimate")), done})
			}
		}
		sprints = append(sprints, sprint)
		losses = append(losses, importUnsupportedObj(path, "closed Jira sprint snapshots were reconstructed from the exported issues and are partial"))
	}
	return sprints, losses
}

func jiraClosedEstimateAt(document, issue any, mapping *jiraEstimateMapping, at time.Time, current any) any {
	if mapping == nil || jsGet(jsGet(issue, "fields"), "security") != nil || jsGet(issue, "jiraHistoryUnavailable") == true {
		return current
	}
	name := strings.TrimSpace(strOf(jsGet(jsGet(document, "names"), mapping.key)))
	names, _ := jsGet(document, "names").(jsObject)
	matches := 0
	for _, entry := range names {
		if strings.EqualFold(strings.TrimSpace(strOf(entry.Value)), name) {
			matches++
		}
	}
	histories, _ := jsGet(jsGet(issue, "changelog"), "histories").([]any)
	var before, after time.Time
	var earlier, later any
	for _, history := range histories {
		when, ok := importedDate(jiraImportDate(jsGet(history, "created")))
		if !ok {
			continue
		}
		items, _ := jsGet(history, "items").([]any)
		for _, item := range items {
			id := strOf(jsGet(item, "fieldId"))
			if id != mapping.key && !(id == "" && matches == 1 && jsGet(item, "fieldtype") == "custom" &&
				strings.EqualFold(strings.TrimSpace(strOf(jsGet(item, "field"))), name)) {
				continue
			}
			value := func(key string) any {
				number, err := strconv.ParseFloat(jiraIssueID(jsOr(jsGet(item, key), jsGet(item, key+"String"))), 64)
				if err == nil && number >= 0 && number <= 1e12 {
					return number
				}
				return nil
			}
			if when.After(at) && (after.IsZero() || when.Before(after)) {
				after, later = when, value("from")
			} else if !when.After(at) && (before.IsZero() || when.After(before)) {
				before, earlier = when, value("to")
			}
		}
	}
	if !before.IsZero() {
		return earlier
	}
	if !after.IsZero() {
		return later
	}
	return current
}

func (g *generalImport) storeJiraClosedSprints(boardID string, cards []string, sprints []jiraClosedSprint) error {
	if len(sprints) == 0 {
		return nil
	}
	settings := defaultScrumSettings()
	if g.scopedSnapshotUnit != "" {
		settings["estimateUnit"] = g.scopedSnapshotUnit
		if g.jiraEstimateField != "" {
			settings["estimateSource"] = "customField"
			settings["estimateCustomFieldId"] = g.jiraEstimateField
		}
	} else if g.jiraEstimateField != "" {
		board := g.s.findDoc(g.ctx, "boards", bson.M{"_id": eq(boardID)})
		settings = normalizeScrumSettings(plain(board["scrum"]))
	}
	for _, sprint := range sprints {
		id := randomID()
		if sprint.active {
			id = g.sprints[sprint.id]
			if id == "" {
				continue
			}
		}
		snapshot := func(kind string, at time.Time, rows []jiraSprintSnapshotRow) (map[string]any, error) {
			value := sprintSnapshot(nil, settings, nil, at)
			data := make([]any, 0, len(rows))
			total, missing := 0.0, 0
			for _, row := range rows {
				if points, ok := toFloat(row.estimate); ok {
					total += points
				} else {
					missing++
				}
				listID := g.lists[row.list]
				if listID == "" && row.list != "" {
					listID = randomID()
					if _, err := g.s.db.Collection("lists").InsertOne(g.ctx, bson.M{"_id": listID, "title": row.list,
						"boardId": boardID, "archived": !sprint.activeHistory[row.list], "createdAt": g.now}); err != nil {
						return nil, err
					}
					g.lists[row.list] = listID
				}
				data = append(data, bson.M{"cardId": cards[row.index], "listId": listID, "estimate": row.estimate, "done": row.done, "archived": false}) // document, not a filter
			}
			value["cards"], value["totalEstimate"], value["missingEstimates"], value["partial"] = data, storedNum(total), int32(missing), true
			return g.s.storeScrumSnapshot(g.ctx, boardID, id, kind, value)
		}
		row := bson.M{"_id": id, "boardId": boardID, "name": sprint.name, "goal": sprint.goal, "state": "closed", // document, not a filter
			"revision": int32(1), "incarnation": randomID(), "createdBy": g.u.ID, "updatedBy": g.u.ID,
			"createdAt": g.now, "updatedAt": g.now, "provenance": bson.M{"system": "jira", "recordId": sprint.id}}
		if sprint.wekanRecordID != "" {
			row["provenance"] = bson.M{"system": "wekan", "recordId": sprint.wekanRecordID}
		}
		for _, boundary := range []struct {
			kind, field string
			at          time.Time
			rows        []jiraSprintSnapshotRow
		}{
			{"start", "startedAt", sprint.started, sprint.start}, {"close", "completedAt", sprint.completed, sprint.close},
		} {
			if boundary.at.IsZero() {
				continue
			}
			value, err := snapshot(boundary.kind, boundary.at, boundary.rows)
			if err != nil {
				return err
			}
			row[boundary.field] = boundary.at
			row[boundary.kind+"Snapshot"] = value
		}
		if !sprint.plannedStart.IsZero() {
			row["plannedStart"] = sprint.plannedStart
		}
		if !sprint.plannedEnd.IsZero() {
			row["plannedEnd"] = sprint.plannedEnd
		}
		if sprint.active {
			fields := bson.M{"state": "active", "startedAt": row["startedAt"], "startSnapshot": row["startSnapshot"]}
			if _, err := g.s.db.Collection("scrumSprints").UpdateOne(g.ctx,
				bson.M{"_id": eq(id), "boardId": eq(boardID)}, bson.M{"$set": fields}); err != nil {
				return err
			}
			continue
		}
		if err := g.s.insertImportedSprint(g.ctx, row); err != nil {
			return err
		}
		for _, index := range sprint.members {
			if _, err := g.s.db.Collection("cards").UpdateOne(g.ctx, bson.M{"_id": eq(cards[index])}, bson.M{"$addToSet": bson.M{"scrum.pastSprintIds": id}}); err != nil {
				return err
			}
		}
	}
	if g.scopedSnapshotUnit != "" {
		return nil
	}
	_, err := g.s.db.Collection("boards").UpdateOne(g.ctx, bson.M{"_id": eq(boardID)}, bson.M{"$set": bson.M{"scrum.enabled": true}})
	return err
}

func reconstructJiraActiveStart(record jsObject, issues, tasks []any, sprintField string, at time.Time, lake, columns any) []jiraSprintSnapshotRow {
	id := strOf(jsGet(record, "recordId"))
	var rows []jiraSprintSnapshotRow
	for index, issue := range issues {
		fields := jsGet(issue, "fields")
		if jsGet(fields, "security") != nil {
			continue
		}
		if lakeRow, known := jiraLakeActiveRow(lake, columns, id, strOf(jsGet(issue, "key")), at); known {
			if lakeRow.list != "" {
				lakeRow.index = index
				rows = append(rows, lakeRow)
			}
			continue
		}
		changes, hasHistory := jiraIssueChanges(issue)
		if !hasHistory || jsGet(fields, "security") != nil || jsGet(issue, "jiraHistoryUnavailable") == true {
			continue
		}
		raw := jsGet(fields, sprintField)
		memberships, ok := raw.([]any)
		if !ok {
			memberships = []any{raw}
		}
		current := []string{}
		for _, raw := range memberships {
			current = append(current, strOf(jsGet(jiraSprintRecord(raw), "recordId")))
		}
		list := strOf(jsGet(tasks[index], "column_name"))
		done := jsGet(jsGet(jsGet(fields, "status"), "statusCategory"), "key") == "done"
		rewound := false
		for _, change := range changes {
			if !change.at.After(at) {
				break
			}
			switch change.field {
			case "sprint":
				rewound = true
				current = strings.Split(change.from, ",")
			case "status":
				if change.fromName != "" {
					list = change.fromName
				}
				done = false
			}
		}
		for _, change := range changes {
			if rewound || change.field != "sprint" || change.at.After(at) {
				continue
			}
			if change.to != "" {
				current = strings.Split(change.to, ",")
			}
			break
		}
		if slices.ContainsFunc(current, func(value string) bool { return strings.TrimSpace(value) == id }) {
			rows = append(rows, jiraSprintSnapshotRow{index, list, jsGet(tasks[index], "jira_estimate"), done})
		}
	}
	return rows
}

func jiraLakeEstimateRows(lake any, issues, tasks []any, sprintID, fieldID string, at time.Time) []jiraSprintSnapshotRow {
	if at.IsZero() {
		return nil
	}
	estimates, _ := jsGet(lake, "estimates").([]any)
	var rows []jiraSprintSnapshotRow
	for index, issue := range issues {
		fields := jsGet(issue, "fields")
		key := strOf(jsGet(issue, "key"))
		if key == "" || jsGet(fields, "security") != nil {
			continue
		}
		member, known := jiraLakeMembership(lake, sprintID, key, at)
		if !known || !member {
			continue
		}
		row := jiraSprintSnapshotRow{index: index, list: strOf(jsGet(tasks[index], "column_name"))}
		created, hasCreated := importedDate(jiraImportDate(jsGet(fields, "created")))
		updated, hasUpdated := importedDate(jiraImportDate(jsGet(fields, "updated")))
		if hasCreated && hasUpdated && !updated.Before(created) && !updated.After(at) {
			row.estimate = jsGet(tasks[index], "jira_estimate")
			row.done = jsGet(jsGet(jsGet(fields, "status"), "statusCategory"), "key") == "done"
		}
		var latest time.Time
		for _, estimate := range estimates {
			if jsGet(estimate, "issueKey") != key || jsGet(estimate, "fieldId") != fieldID {
				continue
			}
			start, ok := importedDate(jiraImportDate(jsGet(estimate, "start")))
			end, hasEnd := importedDate(jiraImportDate(jsGet(estimate, "end")))
			if !ok || start.After(at) || start.Before(latest) || (hasEnd && !at.Before(end)) {
				continue
			}
			value := jsGet(estimate, "value")
			if number, ok := value.(float64); value != nil && (!ok || !(number >= 0 && number <= 1e12)) {
				continue
			}
			latest, row.estimate = start, value
		}
		rows = append(rows, row)
	}
	return rows
}

func jiraLakeMembership(lake any, sprintID, issueKey string, at time.Time) (bool, bool) {
	events, _ := jsGet(lake, "membership").([]any)
	member := false
	var latest time.Time
	for _, event := range events {
		if jiraIssueID(jsGet(event, "sprintId")) != sprintID || jsGet(event, "issueKey") != issueKey {
			continue
		}
		changed, ok := importedDate(jiraImportDate(jsGet(event, "at")))
		if !ok || changed.After(at) || changed.Before(latest) {
			continue
		}
		switch jsGet(event, "action") {
		case "added", "removed":
			latest = changed
			member = jsGet(event, "action") == "added"
		}
	}
	return member, !latest.IsZero()
}

func jiraLakeActiveRow(lake, columns any, sprintID, issueKey string, at time.Time) (jiraSprintSnapshotRow, bool) {
	member, known := jiraLakeMembership(lake, sprintID, issueKey, at)
	if !known || !member {
		return jiraSprintSnapshotRow{}, known
	}
	statuses, _ := jsGet(lake, "statuses").([]any)
	var result jiraSprintSnapshotRow
	var statusStart time.Time
	for _, row := range statuses {
		if jsGet(row, "issueKey") != issueKey {
			continue
		}
		start, ok := importedDate(jiraImportDate(jsGet(row, "start")))
		end, hasEnd := importedDate(jiraImportDate(jsGet(row, "end")))
		if !ok || start.After(at) || start.Before(statusStart) || (hasEnd && !at.Before(end)) {
			continue
		}
		name := jsTrim(strOf(jsGet(row, "name")))
		if name == "" || strings.ContainsRune(name, 0) {
			continue
		}
		statusStart = start
		result.list = name
		result.done = strings.EqualFold(strOf(jsGet(row, "category")), "done")
		if done, known := jiraLakeBoardDone(columns, sprintID, jiraIssueID(jsGet(row, "statusId")), at); known {
			result.done = done
		}
	}
	return result, result.list != ""
}

func jiraLakeBoardDone(columns any, sprintID, statusID string, at time.Time) (bool, bool) {
	if statusID == "" {
		return false, false
	}
	boards, _ := columns.([]any)
	for _, board := range boards {
		boundary, ok := importedDate(jiraImportDate(jsGet(board, "at")))
		if jiraIssueID(jsGet(board, "sprintId")) != sprintID || !ok || !boundary.Equal(at) {
			continue
		}
		places, _ := jsGet(board, "columns").([]any)
		last := -1
		for i, raw := range places {
			if ids, ok := raw.([]any); ok && len(ids) > 0 {
				last = i
			}
		}
		for i, raw := range places {
			if ids, ok := raw.([]any); ok && slices.ContainsFunc(ids, func(id any) bool { return jiraIssueID(id) == statusID }) {
				return i == last, true
			}
		}
	}
	return false, false
}

func restoreJiraSnapshotRows(data any, issues, tasks []any, sprints []jiraClosedSprint) {
	byKey := map[string]int{}
	lists := map[string]bool{}
	for i, task := range tasks {
		if key := strOf(jsGet(issues[i], "key")); key != "" {
			byKey[key] = i
		}
		lists[strOf(jsGet(task, "column_name"))] = true
	}
	for _, name := range jiraPortableContainerNames(data, "wekanArchivedSprintSnapshotLists") {
		lists[name] = true
	}
	activeHistory := map[string]bool{}
	for _, name := range jiraPortableContainerNames(data, "wekanSprintSnapshotLists") {
		lists[name] = true
		activeHistory[name] = true
	}
	for _, name := range jiraPortableContainerNames(data, "wekanArchivedSprintSnapshotLists") {
		delete(activeHistory, name)
	}
	snapshots, _ := jsGet(data, "wekanSprintSnapshots").([]any)
	for _, snapshot := range snapshots {
		id := jiraIssueID(jsGet(snapshot, "id"))
		for i := range sprints {
			sprint := &sprints[i]
			sprint.activeHistory = activeHistory
			if sprint.id != id {
				continue
			}
			for _, boundary := range []struct {
				field string
				at    time.Time
				rows  *[]jiraSprintSnapshotRow
			}{{"startSnapshot", sprint.started, &sprint.start}, {"closeSnapshot", sprint.completed, &sprint.close}} {
				raw := jsGet(snapshot, boundary.field)
				at, valid := importedDate(jsGet(raw, "at"))
				cards, ok := jsGet(raw, "cards").([]any)
				if !valid || !at.Equal(boundary.at) || !ok {
					continue
				}
				rows := make([]jiraSprintSnapshotRow, 0, len(cards))
				seen := map[int]bool{}
				for _, card := range cards {
					index, exists := byKey[strOf(jsGet(card, "cardId"))]
					list := strOf(jsGet(card, "listId"))
					if !exists || !lists[list] || seen[index] {
						break
					}
					seen[index] = true
					rows = append(rows, jiraSprintSnapshotRow{index, list, jsGet(card, "estimate"), jsGet(card, "done") == true})
				}
				if len(rows) == len(cards) {
					*boundary.rows = rows
				}
			}
		}
	}
}
