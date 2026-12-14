package web

import "strconv"

var gitLabIterationStates = map[string]string{
	"1": "upcoming", "2": "current", "3": "closed",
	"upcoming": "upcoming", "current": "current", "started": "current",
	"opened": "upcoming", "closed": "closed",
}

func gitLabImportPlanning(doc *jsObject, issues, tasks []any) {
	var losses []any
	lost := func(path, reason string) { losses = append(losses, importUnsupportedObj(path, reason)) }
	for _, kind := range []string{"iteration", "milestone"} {
		var records []any
		accepted := map[string]bool{}
		sprint := kind == "iteration"
		for index, issue := range issues {
			source := jsGet(issue, kind)
			if source == nil {
				continue
			}
			path := "/" + strconv.Itoa(index) + "/" + kind
			if _, ok := source.(jsObject); !ok {
				lost(path, "unsupported "+kind+" record was not imported")
				continue
			}
			name, _ := truncText(jsTrim(strOf(jsGet(source, "title"))), 200)
			id, _ := jsRefOf(jsLookup(source, "id"))
			if name == "" && (!sprint || id == "") {
				lost(path, "unnamed "+kind+" was not imported")
				continue
			}
			if id == "" {
				id = "title:" + name
			}
			if _, seen := accepted[id]; !seen {
				accepted[id] = false
				resourcePath := "/" + kind + "s/" + id
				startRaw, endRaw := jsGet(source, "start_date"), jsGet(source, "due_date")
				if name == "" {
					start, end := strOf(startRaw), strOf(endRaw)
					if start != "" && end != "" {
						name, _ = truncText(start+" – "+end, 200)
					} else {
						displayID, _ := jsRefOf(jsLookup(source, "iid"))
						if displayID == "" {
							displayID = id
						}
						name, _ = truncText("Iteration "+displayID, 200)
					}
				}
				state, textKey := "planned", "notes"
				if sprint {
					textKey = "goal"
					switch gitLabIterationStates[jsStr(jsGet(source, "state"))] {
					case "closed":
						lost(resourcePath, "closed iteration was skipped because the export lacks commitment and close snapshots")
						continue
					case "current":
						lost(resourcePath, "current iteration imported as planned because the export lacks a commitment snapshot")
					case "upcoming":
					default:
						if jsGet(source, "state") != nil {
							lost(resourcePath, "unknown iteration state; iteration was not imported")
							continue
						}
						lost(resourcePath, "iteration has no state; imported as planned")
					}
				} else {
					switch jsGet(source, "state") {
					case "closed":
						state = "released"
						lost(resourcePath, "closed milestone imported as released without a release date")
					case "active":
					default:
						lost(resourcePath, "missing or unknown milestone state; imported as planned")
					}
				}
				description, _ := truncText(jsTrim(strOf(jsGet(source, "description"))), 10000)
				record := jsObject{{"id", id}, {"recordId", id}, {"name", name}, {"state", state}, {textKey, description}}
				if iid, err := strconv.ParseInt(jsStr(jsGet(source, "iid")), 10, 54); err == nil && iid > 0 {
					record.set("gitlabIID", strconv.FormatInt(iid, 10))
				}
				start, hasStart := importedDate(startRaw)
				end, hasEnd := importedDate(endRaw)
				switch {
				case (startRaw != nil && !hasStart) || (endRaw != nil && !hasEnd):
					lost(resourcePath, "invalid planned dates were omitted")
				case hasStart && hasEnd && end.Before(start):
					lost(resourcePath, "reversed planned dates were omitted")
				default:
					if hasStart {
						record.set("plannedStart", jsDate(start))
					}
					if hasEnd {
						record.set("plannedEnd", jsDate(end))
					}
				}
				records = append(records, record)
				accepted[id] = true
			}
			if accepted[id] {
				task := tasks[index].(jsObject)
				task.set("gitlab_"+kind, id)
				tasks[index] = task
			}
		}
		if len(records) != 0 {
			key := "gitlab_releases"
			if sprint {
				key = "gitlab_sprints"
			}
			doc.set(key, records)
		}
	}
	if len(losses) > 0 {
		doc.set("gitlab_planning_losses", losses)
	}
}
