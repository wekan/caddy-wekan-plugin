package web

type linearPlanningRow struct {
	cycleID, cycle, start, end, milestoneID, milestone string
	done                                               bool
}

func linearImportPlanning(doc *jsObject, tasks []any, rows []linearPlanningRow) {
	unfinished, cycles, milestones := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, row := range rows {
		if !row.done {
			unfinished[row.cycleID] = true
		}
	}
	var sprints, releases, losses []any
	for index, row := range rows {
		task := tasks[index].(jsObject)
		if id := row.cycleID; id != "" {
			path := "/cycles/" + id
			if !cycles[id] {
				cycles[id] = true
				if unfinished[id] {
					name, _ := truncText(row.cycle, 200)
					record := jsObject{{"recordId", id}, {"name", name}}
					start, hasStart := linearCycleDate(row.start)
					end, hasEnd := linearCycleDate(row.end)
					if row.start != "" && !hasStart {
						losses = append(losses, importUnsupportedObj(path+"/Cycle Start", "invalid planned start date was omitted"))
					}
					if row.end != "" && !hasEnd {
						losses = append(losses, importUnsupportedObj(path+"/Cycle End", "invalid planned end date was omitted"))
					}
					switch {
					case hasStart && hasEnd && end < start:
						losses = append(losses, importUnsupportedObj(path, "reversed planned dates were omitted"))
					default:
						record.set("plannedStart", jsOptional(start))
						record.set("plannedEnd", jsOptional(end))
					}
					sprints = append(sprints, record)
					losses = append(losses, importUnsupportedObj(path, "cycle has no state in the export and was imported as planned"))
				} else {
					losses = append(losses, importUnsupportedObj(path, "cycle contains only done issues and was skipped because the export lacks snapshots"))
				}
			}
			if unfinished[id] {
				task.set("linear_cycle", id)
			}
		}
		if name, _ := truncText(row.milestone, 200); name != "" {
			id, _ := truncText(row.milestoneID, 200)
			if id == "" {
				id = "name:" + name
			}
			if !milestones[id] {
				milestones[id] = true
				releases = append(releases, jsObject{{"id", id}, {"name", name}, {"notes", ""}, {"state", "planned"}})
				losses = append(losses, importUnsupportedObj("/milestones/"+id, "project milestone has no dates or state in the export and was imported as planned"))
			}
			task.set("linear_milestone", id)
		}
		tasks[index] = task
	}
	if len(sprints) > 0 {
		doc.set("linear_sprints", sprints)
	}
	if len(releases) > 0 {
		doc.set("linear_releases", releases)
	}
	if len(losses) > 0 {
		doc.set("linear_planning_losses", losses)
	}
}

func linearCycleDate(value string) (string, bool) {
	if len(value) > 10 {
		value = value[:10]
	}
	return linearDate(value)
}
