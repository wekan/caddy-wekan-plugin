package web

import (
	"slices"
	"strconv"
)

func asanaImportPlanning(doc *jsObject, items, tasks []any) {
	type milestone struct {
		index int
		id    string
	}
	var milestones []milestone
	var releases, losses, sprints []any
	sprintIDs := map[string]bool{}
	indexByID := map[string]int{}
	reverse := map[string][]string{}
	seen := map[string]bool{}
	lost := func(path, reason string) { losses = append(losses, importUnsupportedObj(path, reason)) }
	for index, item := range items {
		id, _ := jsRefOf(jsLookup(item, "gid"))
		if id != "" {
			indexByID[id] = index
			for _, dependent := range asanaPlanningIDs(jsGet(item, "dependents")) {
				reverse[dependent] = append(reverse[dependent], id)
			}
		}
		if sprint := jsGet(item, "wekan_sprint"); id != "" && jsGet(item, "wekan_release_only") != true && sprint != nil {
			ref, _ := jsGet(sprint, "gid").(string)
			name, _ := jsGet(sprint, "name").(string)
			name, _ = truncText(jsTrim(name), 200)
			if ref != "" && len(ref) <= 200 && name != "" {
				if !sprintIDs[ref] {
					sprints = append(sprints, jsObject{{"recordId", ref}, {"name", name}})
					sprintIDs[ref] = true
				}
				task := tasks[index].(jsObject)
				task.set("asana_sprint", ref)
				tasks[index] = task
			}
		}
		if jsGet(item, "resource_subtype") != "milestone" {
			continue
		}
		name, _ := truncText(jsTrim(strOf(jsGet(item, "name"))), 200)
		if name == "" || id == "" {
			lost("/data/"+strconv.Itoa(index), "milestone needs both a name and gid to be imported as a release")
			continue
		}
		milestones = append(milestones, milestone{index, id})
		if seen[id] {
			continue
		}
		seen[id] = true
		path := "/milestones/" + id
		notes, _ := truncText(jsTrim(strOf(jsGet(item, "notes"))), 10000)
		record := jsObject{{"id", id}, {"name", name}, {"notes", notes}, {"state", "planned"}}
		if jsGet(item, "wekan_release_only") == true && jsGet(item, "wekan_release_cancelled") == true {
			record.set("state", "cancelled")
		} else if jsGet(item, "completed") == true {
			record.set("state", "released")
			if at, ok := importedDate(jsGet(item, "completed_at")); ok {
				record.set("releasedAt", jsDate(at))
			} else {
				lost(path, "completed milestone imported as released without a completion date")
			}
		}
		startRaw := jsOr(jsGet(item, "start_on"), jsGet(item, "start_at"))
		endRaw := jsOr(jsGet(item, "due_on"), jsGet(item, "due_at"))
		start, hasStart := importedDate(startRaw)
		end, hasEnd := importedDate(endRaw)
		switch {
		case (jsTruthy(startRaw) && !hasStart) || (jsTruthy(endRaw) && !hasEnd):
			lost(path, "invalid planned dates were omitted")
		case hasStart && hasEnd && end.Before(start):
			lost(path, "reversed planned dates were omitted")
		default:
			if hasStart {
				record.set("plannedStart", jsDate(start))
			}
			if hasEnd {
				record.set("plannedEnd", jsDate(end))
			}
		}
		releases = append(releases, record)
	}
	assign := func(index int, id string) {
		task := tasks[index].(jsObject)
		ids, _ := jsGet(task, "asana_release_ids").([]any)
		if !slices.Contains(ids, any(id)) {
			task.set("asana_release_ids", append(ids, id))
		}
		tasks[index] = task
	}
	for _, milestone := range milestones {
		assign(milestone.index, milestone.id)
		if jsGet(items[milestone.index], "wekan_release_only") == true {
			dependencies, _ := jsGet(items[milestone.index], "dependencies").([]any)
			for _, dependency := range dependencies {
				id, _ := jsRefOf(jsLookup(dependency, "gid"))
				if index, ok := indexByID[id]; ok && jsGet(dependency, "wekan_primary_release") == true {
					task := tasks[index].(jsObject)
					task.set("asana_primary_release", milestone.id)
					tasks[index] = task
				}
			}
		}
		ids := asanaPlanningIDs(jsGet(items[milestone.index], "dependencies"))
		ids = append(ids, reverse[milestone.id]...)
		visited := map[string]bool{}
		for _, id := range ids {
			if visited[id] {
				continue
			}
			visited[id] = true
			index, ok := indexByID[id]
			if !ok {
				lost("/data/"+strconv.Itoa(milestone.index)+"/dependencies", "task "+id+" of the milestone was absent from the import")
			} else if jsGet(items[index], "resource_subtype") != "milestone" {
				assign(index, milestone.id)
			}
		}
	}
	for index, item := range items {
		order, _ := jsGet(item, "wekan_release_order").([]any)
		task := tasks[index].(jsObject)
		ids, _ := jsGet(task, "asana_release_ids").([]any)
		if len(order) == 0 || len(ids) < 2 {
			continue
		}
		sorted := make([]any, 0, len(ids))
		for _, entry := range order {
			if id, ok := entry.(string); ok && slices.Contains(ids, any(id)) && !slices.Contains(sorted, any(id)) {
				sorted = append(sorted, id)
			}
		}
		for _, id := range ids {
			if !slices.Contains(sorted, id) {
				sorted = append(sorted, id)
			}
		}
		task.set("asana_release_ids", sorted)
		tasks[index] = task
	}

	if len(sprints) > 0 {
		doc.set("asana_sprints", sprints)
	}
	if len(releases) > 0 {
		doc.set("asana_releases", releases)
	}
	if len(losses) > 0 {
		doc.set("asana_planning_losses", losses)
	}
}

func asanaPlanningIDs(value any) []string {
	items, _ := value.([]any)
	var ids []string
	for _, item := range items {
		if id, _ := jsRefOf(jsLookup(item, "gid")); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}
