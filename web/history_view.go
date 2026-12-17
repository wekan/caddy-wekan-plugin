package web

// The History view on Weddy's pages: WeKan's historyTable, as a page of its
// own - a board's, from the board menu, or a card's, from the card menu -
// over changeHistory.page and changeHistory.restore. And Ctrl+Z and
// Ctrl+Shift+Z on the board undo and redo one's own last change (weddy.js).

import (
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// historyGroupKeys is WeKan's GROUP_KEYS: a group by the word the card
// details already use for it; one without a word shows none.
var historyGroupKeys = map[string]string{"rules": "r-board-rules", "scrum": "scrum-settings", "title": "title", "description": "description",
	"labels": "labels", "members": "members", "assignees": "assignees", "dates": "date", "checklists": "checklists", "subtasks": "subtasks",
	"attachments": "attachments", "comments": "comments", "customFields": "custom-fields", "dependencies": "card-dependencies", "position": "sort", "lifecycle": "archives"}

// historyTypeKey is changeTypeKey.
func historyTypeKey(t string) string {
	return map[string]string{"added": msg("added"), "edited": msg("history-change-edited"), "moved": msg("history-change-moved"),
		"removed": msg("history-change-removed"), "restored": msg("history-change-restored")}[t]
}

type historyViewRow struct {
	ID, Type, Group, Summary, When, Author, Source string
	Selectable                                     bool
}

func historyViewContent(row map[string]any) map[string]any {
	content, _ := row["newContent"].(map[string]any)
	if content == nil {
		content, _ = row["previousContent"].(map[string]any)
	}
	return content
}

// Pick one property for the heading and both sides of legacy poker snapshots.
func historyShowsPokerQuestion(row, content map[string]any) bool {
	before, _ := row["previousContent"].(map[string]any)
	if row["newContent"] == nil || docString(before, "field") != "poker" {
		before = nil
	}
	old, _ := before["value"].(map[string]any)
	current, _ := content["value"].(map[string]any)
	if old["question"] == nil && current["question"] == nil {
		return false
	}
	a, b := historyNumber(old["estimation"]), historyNumber(current["estimation"])
	return (math.IsNaN(a) && math.IsNaN(b)) || (a == b && old["question"] != nil && current["question"] != nil)
}

func historyViewLabel(lang string, row, content map[string]any) string {
	entity := docString(row, "entityType")
	switch docString(content, "field") {
	case "color":
		switch entity {
		case "card":
			return tr(lang, "card-settings-card-color")
		case "list", "swimlane":
			return tr(lang, entity)
		}
	case "vote.end":
		return tr(lang, "editVoteEndDatePopup-title")
	case "poker.end":
		return tr(lang, "editPokerEndDatePopup-title")
	case "receivedAt", "startAt", "dueAt", "endAt":
		if docString(content, "field") == "dueAt" && (entity == "checklist" || entity == "checklistItem") {
			return tr(lang, "card-due")
		}
		if entity == "card" {
			field := docString(content, "field")
			return tr(lang, "card-"+strings.TrimSuffix(field, "At"))
		}
	case "deletedAt":
		if docString(row, "group") == "lifecycle" && (entity == "card" || entity == "list" || entity == "swimlane") {
			if after, _ := row["newContent"].(map[string]any); docString(after, "field") == "deletedAt" && after["value"] == nil {
				return tr(lang, "history-change-restored")
			}
			return tr(lang, "history-change-removed")
		}
	case "archived":
		if docString(row, "group") == "lifecycle" {
			return tr(lang, "archived")
		}
	case "requesters":
		if entity == "card" {
			return tr(lang, "requested-by")
		}
	case "assigneeId":
		if entity == "checklistItem" {
			return tr(lang, "assignee")
		}
	case "assigners":
		if entity == "card" {
			return tr(lang, "assigned-by")
		}
	case "vote":
		if entity == "card" {
			return tr(lang, "vote-question")
		}
	case "poker":
		if entity == "card" {
			if historyShowsPokerQuestion(row, content) {
				return tr(lang, "poker-question")
			}
			return tr(lang, "scrum-source-poker")
		}
	case "wipLimit":
		if entity == "list" {
			return tr(lang, "edit-wip-limit")
		}
	case "recurrenceInterval":
		if entity == "card" {
			return tr(lang, "card-recurrence-interval")
		}
	case "spentTime":
		if entity == "card" {
			return tr(lang, "spent-time-hours")
		}
	case "showListOnMinicard":
		return tr(lang, "show-list-on-minicard")
	case "isOvertime":
		if entity == "card" {
			return tr(lang, "overtime")
		}
	case "isFinished":
		if entity == "checklistItem" {
			return tr(lang, "completed")
		}
	case "resetInterval":
		if entity == "checklist" {
			return tr(lang, "checklist-reset-interval")
		}
	case "hideCheckedChecklistItems", "hideAllChecklistItems", "showChecklistAtMinicard":
		if entity == "checklist" {
			return tr(lang, docString(content, "field"))
		}
	case "dueComplete":
		if entity == "card" {
			return tr(lang, "due-complete")
		}
	}
	if k := historyGroupKeys[docString(row, "group")]; k != "" {
		return tr(lang, k)
	}
	return ""
}

// Resolve only snapshots belonging to this field, using the caller's scoped lookup.
func historyReferenceSummary(row, content map[string]any, nameOf func(map[string]any) string) string {
	label := func(key, missingKind string) string {
		if row[key] == nil && row["changeType"] == missingKind {
			return nameOf(nil)
		}
		snapshot, _ := row[key].(map[string]any)
		if _, present := snapshot["value"]; !present || docString(snapshot, "field") != docString(content, "field") {
			return ""
		}
		return nameOf(snapshot)
	}
	before, after := label("previousContent", "added"), label("newContent", "removed")
	if before == "" || before == after {
		return after
	}
	if after == "" {
		return before
	}
	return before + " → " + after
}

// historySummary is summarise: the row's content as one line of text.
func historyBoardLabelSummary(lang string, row map[string]any) string {
	display := func(key string) string {
		snapshot, _ := row[key].(map[string]any)
		label, _ := snapshot["label"].(map[string]any)
		if name := strings.TrimSpace(docString(label, "name")); name != "" {
			return name
		}
		color := strings.TrimSpace(docString(label, "color"))
		if color != "" {
			if translated := tr(lang, "color-"+color); translated != "color-"+color {
				return translated
			}
		}
		return color
	}
	before, after := display("previousContent"), display("newContent")
	if before != "" && after != "" && before != after {
		return before + " → " + after
	}
	return orDefault(after, orDefault(before, docString(row, "entityId")))
}

func historySummary(lang, dateFormat string, row, content map[string]any) string {
	return historySummaryWithNames(lang, dateFormat, row, content, func(id string) string { return id }, func(_, id string) string { return id }, func(id string) string { return id })
}

func historySummaryWithNames(lang, dateFormat string, row, content map[string]any, memberName func(string) string, planningName func(string, string) string, cardTitle func(string) string) string {
	if content == nil {
		return ""
	}
	if docString(row, "entityType") == "attachment" && docString(row, "group") == "lifecycle" {
		if deleted, ok := content["deleted"].(bool); ok {
			key := "history-change-restored"
			if deleted || (row["newContent"] == nil && docString(row, "changeType") == "removed") {
				key = "history-change-removed"
			}
			name := docString(content, "name")
			if name == "" {
				document, _ := content["document"].(map[string]any)
				name = docString(document, "name")
			}
			if name != "" {
				return name + " — " + tr(lang, key)
			}
			return tr(lang, key)
		}
	}
	entity, field := docString(row, "entityType"), docString(content, "field")
	// Only explicit additions and removals imply an empty missing side.
	// An edit with an incomplete snapshot shows the known value alone.
	if content["isDate"] != true {
		display := func(snapshot map[string]any) string {
			value, present := snapshot["value"]
			if !present || docString(snapshot, "field") != field || snapshot["isDate"] == true {
				return ""
			}
			if value == nil {
				return "—"
			}
			switch field {
			case "recurrenceInterval", "resetInterval":
				prefix := "card-recurrence-interval-"
				if field == "resetInterval" {
					prefix = "checklist-reset-interval-"
				}
				interval := docString(snapshot, "value")
				switch interval {
				case "none", "daily", "weekly", "monthly":
					return tr(lang, prefix+interval)
				}
				return "—"
			case "sort", "spentTime":
				if _, ok := toFloat(value); ok {
					return jsonNumberOrBool(value)
				}
			default:
				if flag, ok := value.(bool); ok {
					if flag {
						return tr(lang, "yes")
					}
					return tr(lang, "no")
				}
			}
			return ""
		}
		scalar := (entity == "card" && (field == "recurrenceInterval" || field == "spentTime")) ||
			(entity == "checklist" && field == "resetInterval") || (entity == "checklistItem" && field == "sort")
		switch field {
		case "dueComplete", "isOvertime", "showListOnMinicard", "isFinished", "hideCheckedChecklistItems", "hideAllChecklistItems", "showChecklistAtMinicard", "archived":
			scalar = true
		}
		if scalar {
			before, _ := row["previousContent"].(map[string]any)
			previous, current := display(before), display(content)
			if row["previousContent"] == nil && row["changeType"] == "added" {
				previous = "—"
			}
			if row["newContent"] == nil && row["changeType"] == "removed" && previous != "" {
				current = "—"
			}
			if previous != "" && current != "" && previous != current {
				return previous + " → " + current
			}
			if current != "" {
				return current
			}
		}
	}
	colorField := field == "color" && (entity == "card" || entity == "list" || entity == "swimlane")
	textField := (entity == "card" && field == "description") || (entity == "comment" && field == "text")
	nameField := (entity == "attachment" && field == "name") ||
		((entity == "checklist" || entity == "checklistItem" || entity == "list" || entity == "swimlane" || entity == "card") && field == "title")
	if colorField || textField || nameField {
		before, _ := row["previousContent"].(map[string]any)
		old, current := docString(before, "value"), docString(content, "value")
		// Removed rows can supply previousContent as the display fallback.
		if row["newContent"] == nil && docString(row, "changeType") == "removed" {
			current = ""
		}
		if (docString(before, "field") == field || (before == nil && docString(row, "changeType") == "added")) && old != current {
			label := func(value string) string {
				if value == "" {
					return "—"
				}
				if colorField {
					key := "color-" + value
					if translated := tr(lang, key); translated != key {
						return translated
					}
				}
				return value
			}
			return label(old) + " → " + label(current)
		}
	}
	// A Scrum row: each record's name (or id), state and Scrum metadata.
	if docString(row, "entityType") == "scrum" {
		var parts []string
		previous, _ := row["previousContent"].(map[string]any)
		previousRecords, _ := previous["records"].([]any)
		recordName := func(entry, doc map[string]any) string {
			name := docString(doc, "name")
			if docString(entry, "type") == "scrum-event" {
				key := "scrum-event-" + docString(doc, "kind")
				if scrumLabels[key] {
					label := scrumLabel(lang, key)
					if name != "" && name != label {
						return name + " — " + label
					}
					return label
				}
			}
			return name
		}
		previousDocs := make(map[[2]string]map[string]any)
		stateLabel := func(state string) string {
			if key := "scrum-state-" + state; scrumLabels[key] {
				return scrumLabel(lang, key)
			}
			return state
		}
		for _, record := range previousRecords {
			entry, _ := record.(map[string]any)
			snapshot, _ := entry["document"].(map[string]any)
			if id, kind := docString(entry, "id"), docString(entry, "type"); id != "" && kind != "" {
				previousDocs[[2]string{kind, id}] = snapshot
			}
		}
		recs, _ := content["records"].([]any)
		for _, x := range recs {
			e, _ := x.(map[string]any)
			doc, _ := e["document"].(map[string]any)
			id, kind := docString(e, "id"), docString(e, "type")
			prev := previousDocs[[2]string{kind, id}]
			if doc == nil {
				name := orDefault(recordName(e, prev), id)
				removed := tr(lang, "history-change-removed")
				if name != "" {
					removed = name + " — " + removed
				}
				parts = append(parts, removed)
				continue
			}
			var bits []string
			name := recordName(e, doc)
			if before := recordName(e, prev); before != "" && name != "" && before != name {
				name = before + " → " + name
			}
			state := docString(doc, "state")
			if before := docString(prev, "state"); before != "" && state != "" && before != state {
				state = stateLabel(before) + " → " + stateLabel(state)
			} else {
				state = stateLabel(state)
			}
			for _, b := range []string{name, state} {
				if b != "" {
					bits = append(bits, b)
				}
			}
			if name == "" {
				bits = append([]string{docString(doc, "_id")}, bits...)
			}
			appendValues := func(label, oldText, value string) {
				if prev != nil && oldText != value {
					bits = append(bits, tr(lang, label)+": "+orDefault(oldText, "—")+" → "+orDefault(value, "—"))
				} else if value != "" {
					bits = append(bits, tr(lang, label)+": "+value)
				}
			}
			appendText := func(field, label string) {
				appendValues(label, docString(prev, field), docString(doc, field))
			}
			appendNumber := func(field, label string) {
				number := func(snapshot map[string]any) string {
					value := snapshot[field]
					if value == nil {
						return ""
					}
					return scrumNum(value)
				}
				appendValues(label, number(prev), number(doc))
			}
			appendDate := func(field, label string, withTime bool) {
				date := func(snapshot map[string]any) string {
					if ms := msOf(plain(snapshot[field])); finite(ms) {
						return formatDateByUserPreference(time.UnixMilli(int64(ms)), dateFormat, withTime, "")
					}
					return ""
				}
				appendValues(label, date(prev), date(doc))
			}
			if kind == "scrum-sprint" || kind == "scrum-release" {
				appendDate("plannedStart", "start", false)
				appendDate("plannedEnd", "card-end", false)
			}
			switch kind {
			case "scrum-sprint":
				appendText("goal", "scrum-sprint-goal")
				appendNumber("capacity", "scrum-capacity")
				appendText("capacityUnit", "scrum-estimate-unit")
				appendText("cancellationReason", "scrum-cancel-reason")
				appendDate("startedAt", "scrum-state-active", true)
				appendDate("completedAt", "scrum-state-closed", true)
				appendDate("cancelledAt", "scrum-state-cancelled", true)
			case "scrum-release":
				appendText("goal", "scrum-product-goal")
				appendDate("releasedAt", "scrum-released-at", true)
				appendText("notes", "scrum-notes")
			case "scrum-event":
				appendValues("scrum-sprint", planningName("scrumSprints", docString(prev, "sprintId")), planningName("scrumSprints", docString(doc, "sprintId")))
				appendText("notes", "scrum-notes")
				appendDate("startsAt", "date", true)
				appendNumber("timeboxMinutes", "scrum-timebox")
				followUps := func(snapshot map[string]any) string {
					if snapshot == nil {
						return ""
					}
					return strconv.Itoa(len(stringsOf(snapshot["followUpCardIds"])))
				}
				appendValues("scrum-follow-up-cards", followUps(prev), followUps(doc))
				before, after := stringsOf(prev["followUpCardIds"]), stringsOf(doc["followUpCardIds"])
				changes := func(ids, other []string, label string) {
					seen := make(map[string]bool, len(other))
					for _, id := range other {
						seen[id] = true
					}
					count := 0
					var names []string
					for _, id := range ids {
						if seen[id] {
							continue
						}
						count++
						if count <= 5 {
							names = append(names, cardTitle(id))
						}
					}
					if count == 0 {
						return
					}
					if count > len(names) {
						names = append(names, "…")
					}
					text := " (" + strings.Join(names, ", ") + ")"
					if prev == nil {
						bits[len(bits)-1] += text
						return
					}
					bits = append(bits, tr(lang, label)+": "+strconv.Itoa(count)+text)
				}
				changes(after, before, "added")
				changes(before, after, "history-change-removed")
			}
			if kind == "board" || kind == "card" || kind == "list" || kind == "swimlane" {
				// Read both snapshots so later board edits cannot change the summary.
				value := func(snapshot map[string]any, field string) string {
					meta, _ := snapshot["scrum"].(map[string]any)
					if key, ok := strings.CutPrefix(field, "visibility."); ok {
						meta, _ = meta["visibility"].(map[string]any)
						field = key
					}
					if b, ok := meta[field].(bool); ok {
						if b {
							return tr(lang, "yes")
						}
						return tr(lang, "no")
					}
					switch field {
					case "estimateCustomFieldId":
						return planningName("customFields", docString(meta, field))
					case "estimateSource":
						switch docString(meta, field) {
						case "poker":
							return tr(lang, "scrum-source-poker")
						case "customField":
							return tr(lang, "scrum-source-customField")
						}
					case "completionPolicy":
						switch docString(meta, field) {
						case "doneLists":
							return tr(lang, "scrum-policy-doneLists")
						case "dueComplete":
							return tr(lang, "scrum-policy-dueComplete")
						}
					case "workingDays":
						days, _ := meta[field].([]any)
						var out []string
						for _, d := range days {
							day := scrumNum(d)
							if n, err := strconv.Atoi(day); err == nil && n >= 1 && n <= len(scrumWeekdays) {
								day = tr(lang, scrumWeekdays[n-1])
							}
							out = append(out, day)
						}
						return strings.Join(out, ", ")
					case "category":
						switch docString(meta, field) {
						case "backlog":
							return tr(lang, "scrum-category-backlog")
						case "todo":
							return tr(lang, "scrum-category-todo")
						case "doing":
							return tr(lang, "scrum-category-doing")
						case "done":
							return tr(lang, "scrum-category-done")
						}
					case "releaseIds":
						var names []string
						for _, id := range cardReleaseIds(meta) {
							names = append(names, planningName("scrumReleases", id))
						}
						return strings.Join(names, ", ")
					case "releaseId":
						return planningName("scrumReleases", docString(meta, field))
					case "sprintId":
						return planningName("scrumSprints", docString(meta, field))
					case "productOwnerId", "scrumMasterId":
						return memberName(docString(meta, field))
					case "developerIds":
						var names []string
						for _, id := range stringsOf(meta[field]) {
							names = append(names, memberName(id))
						}
						return strings.Join(names, ", ")
					case "pastSprintIds":
						var names []string
						for _, id := range stringsOf(meta[field]) {
							names = append(names, planningName("scrumSprints", id))
						}
						return strings.Join(names, ", ")
					case "backlogRank", "standupMinutes":
						if meta[field] != nil {
							return scrumNum(meta[field])
						}
						return ""
					}
					return docString(meta, field)
				}
				appendMetadata := func(field, label string) {
					appendValues(label, value(prev, field), value(doc, field))
				}
				switch kind {
				case "board":
					boardField := func(field, label string) {
						old, current := value(prev, field), value(doc, field)
						if prev != nil && old != current {
							bits = append(bits, label+": "+orDefault(old, "—")+" → "+orDefault(current, "—"))
						} else if prev == nil && current != "" {
							bits = append(bits, label+": "+current)
						}
					}
					boardField("enabled", tr(lang, "scrum-enabled"))
					boardField("productGoal", tr(lang, "scrum-product-goal"))
					boardField("definitionOfDone", tr(lang, "scrum-definition-of-done"))
					boardField("definitionOfReady", tr(lang, "scrum-definition-of-ready"))
					boardField("estimateSource", tr(lang, "scrum-estimate-source"))
					boardField("estimateCustomFieldId", tr(lang, "custom-fields"))
					boardField("estimateUnit", tr(lang, "scrum-estimate-unit"))
					boardField("completionPolicy", tr(lang, "scrum-completion-policy"))
					boardField("productOwnerId", tr(lang, "scrum-product-owner"))
					boardField("scrumMasterId", tr(lang, "scrum-master"))
					boardField("developerIds", tr(lang, "scrum-developers"))
					boardField("workingDays", tr(lang, "scrum-working-days"))
					boardField("standupTimer", tr(lang, "feature-standup-timer"))
					boardField("standupMinutes", tr(lang, "standup-minutes"))
					boardField("retrospectiveBoard", tr(lang, "retrospective-board"))
					boardField("visibility.cardSprint", tr(lang, "visibility")+" / "+tr(lang, "card")+" / "+tr(lang, "scrum-sprint"))
					boardField("visibility.cardPastSprints", tr(lang, "visibility")+" / "+tr(lang, "card")+" / "+tr(lang, "scrum-past-sprints"))
					boardField("visibility.cardRelease", tr(lang, "visibility")+" / "+tr(lang, "card")+" / "+tr(lang, "scrum-release"))
					boardField("visibility.cardIssueType", tr(lang, "visibility")+" / "+tr(lang, "card")+" / "+tr(lang, "scrum-issue-type"))
					boardField("visibility.cardAcceptanceCriteria", tr(lang, "visibility")+" / "+tr(lang, "card")+" / "+tr(lang, "scrum-acceptance-criteria"))
					boardField("visibility.cardBacklogRank", tr(lang, "visibility")+" / "+tr(lang, "card")+" / "+tr(lang, "scrum-backlog-rank"))
					boardField("visibility.listCategory", tr(lang, "visibility")+" / "+tr(lang, "list")+" / "+tr(lang, "scrum-list-category"))
					boardField("visibility.swimlaneSprint", tr(lang, "visibility")+" / "+tr(lang, "swimlane")+" / "+tr(lang, "scrum-sprint"))
					boardField("visibility.swimlaneRelease", tr(lang, "visibility")+" / "+tr(lang, "swimlane")+" / "+tr(lang, "scrum-release"))
					boardField("visibility.swimlanePurpose", tr(lang, "visibility")+" / "+tr(lang, "swimlane")+" / "+tr(lang, "scrum-swimlane-purpose"))
					boardField("visibility.minicardSprint", tr(lang, "visibility")+" / "+tr(lang, "minicard-settings")+" / "+tr(lang, "scrum-sprint"))
					boardField("visibility.minicardPastSprints", tr(lang, "visibility")+" / "+tr(lang, "minicard-settings")+" / "+tr(lang, "scrum-past-sprints"))
					boardField("visibility.minicardRelease", tr(lang, "visibility")+" / "+tr(lang, "minicard-settings")+" / "+tr(lang, "scrum-release"))
					boardField("visibility.minicardIssueType", tr(lang, "visibility")+" / "+tr(lang, "minicard-settings")+" / "+tr(lang, "scrum-issue-type"))
					boardField("visibility.minicardAcceptanceCriteria", tr(lang, "visibility")+" / "+tr(lang, "minicard-settings")+" / "+tr(lang, "scrum-acceptance-criteria"))
					boardField("visibility.minicardBacklogRank", tr(lang, "visibility")+" / "+tr(lang, "minicard-settings")+" / "+tr(lang, "scrum-backlog-rank"))
				case "list":
					appendMetadata("category", msg("scrum-list-category"))
				case "swimlane":
					appendMetadata("purpose", msg("scrum-swimlane-purpose"))
					appendMetadata("sprintId", msg("scrum-sprint"))
					appendMetadata("releaseId", msg("scrum-release"))
				case "card":
					for _, def := range scrumFieldDefs["card"] {
						appendMetadata(def[1], def[2])
					}
				}
			} else if sc, ok := doc["scrum"]; ok && sc != nil {
				if raw, err := json.Marshal(plain(sc)); err == nil {
					bits = append(bits, string(raw))
				}
			}
			parts = append(parts, strings.Join(bits, " — "))
		}
		return strings.Join(parts, "; ")
	}
	// A rule row: its title, trigger, action and whether it is on.
	if docString(row, "entityType") == "rule" {
		before, _ := row["previousContent"].(map[string]any)
		describe := func(state map[string]any, removed bool) string {
			rule, _ := state["rule"].(map[string]any)
			key := msg("r-rule-enabled")
			if removed {
				key = msg("history-change-removed")
			} else if rule["enabled"] == false {
				key = msg("r-rule-disabled")
			}
			var bits []string
			add := func(text string) {
				if text != "" {
					bits = append(bits, text)
				}
			}
			addDescription := func(value any, typeKey string) {
				document, _ := value.(map[string]any)
				add(orDefault(docString(document, "desc"), docString(document, typeKey)))
			}
			add(docString(rule, "title"))
			addDescription(state["trigger"], "activityType")
			if extras, ok := state["extraTriggers"].([]any); ok {
				for _, extra := range extras {
					addDescription(extra, "activityType")
				}
			}
			addDescription(state["action"], "actionType")
			if extras, ok := state["extraActions"].([]any); ok {
				for _, extra := range extras {
					addDescription(extra, "actionType")
				}
			}
			add(tr(lang, key))
			return strings.Join(bits, " — ")
		}
		if content["rule"] == nil {
			return describe(before, true)
		}
		current := describe(content, false)
		if before["rule"] != nil {
			if old := describe(before, false); old != current {
				return old + " → " + current
			}
		}
		return current
	}
	if field == "vote.end" || field == "poker.end" || (entity == "card" && docString(row, "group") == "dates") ||
		(field == "dueAt" && (entity == "checklist" || entity == "checklistItem")) ||
		(docString(row, "group") == "lifecycle" && field == "deletedAt" && (entity == "card" || entity == "list" || entity == "swimlane")) {
		switch field {
		case "receivedAt", "startAt", "dueAt", "endAt", "deletedAt", "vote.end", "poker.end":
			before, _ := row["previousContent"].(map[string]any)
			after, _ := row["newContent"].(map[string]any)
			if before == nil && after == nil {
				break
			}
			dateText := func(snapshot map[string]any, missingKind string) string {
				if snapshot == nil && row["changeType"] == missingKind {
					return "—"
				}
				if docString(snapshot, "field") != field {
					return ""
				}
				if v, present := snapshot["value"]; present && v == nil {
					return "—"
				}
				if value, ok := historyValue(snapshot); ok {
					if date, ok := value.(time.Time); ok {
						return formatDateByUserPreference(date, dateFormat, true, "")
					}
				}
				return ""
			}
			previous, current := dateText(before, "added"), dateText(after, "removed")
			if previous == "" {
				return current
			}
			if current == "" {
				return previous
			}
			if previous != current {
				return previous + " → " + current
			}
			return current
		}
	}
	if entity == "card" && (field == "vote" || field == "poker") {
		question := field == "vote" || historyShowsPokerQuestion(row, content)
		display := func(snapshot map[string]any) string {
			settings, _ := snapshot["value"].(map[string]any)
			if !question {
				switch estimate := settings["estimation"].(type) {
				case float64, int32, int64, int:
					return jsonNumberOrBool(estimate)
				}
				return "—"
			}
			if enabled, ok := settings["question"].(bool); field == "poker" && ok {
				if enabled {
					return tr(lang, "yes")
				}
				return tr(lang, "no")
			}
			return orDefault(docString(settings, "question"), "—")
		}
		current := display(content)
		before, _ := row["previousContent"].(map[string]any)
		previous := ""
		if docString(before, "field") == field {
			previous = display(before)
			if row["newContent"] == nil && row["changeType"] == "removed" {
				current = "—"
			}
		} else if row["previousContent"] == nil && row["changeType"] == "added" {
			previous = "—"
		}
		if previous != "" && previous != current {
			current = previous + " → " + current
		}
		// Full WeKan snapshots can include ballots. Read only the explicit
		// policy flags shared by both sides, never a voter or a ballot count.
		if docString(before, "field") == field && row["newContent"] != nil {
			old, _ := before["value"].(map[string]any)
			next, _ := content["value"].(map[string]any)
			appendFlag := func(key, label string) {
				a, hasA := old[key].(bool)
				b, hasB := next[key].(bool)
				if !hasA || !hasB || a == b {
					return
				}
				from, to := tr(lang, "no"), tr(lang, "yes")
				if a {
					from, to = to, from
				}
				change := tr(lang, label) + " — " + from + " → " + to
				if current == "—" {
					current = change
				} else {
					current += " · " + change
				}
			}
			if field == "vote" {
				appendFlag("public", "vote-public")
			}
			appendFlag("allowNonBoardMembers", "allowNonBoardMembers")
		}
		return current
	}
	if entity == "list" && field == "wipLimit" {
		return historyFieldComparison(row, content, func(value any) string {
			limit, _ := value.(map[string]any)
			return historyWipSummary(lang, limit)
		})
	}
	if entity == "checklist" && field == checklistTextHistoryField {
		return historyListChange(row, content, func(entries []any) string { return checklistTextHistorySummary(lang, entries) })
	}
	v, has := content["value"]
	switch {
	case has && v == nil:
		return "—"
	case content["isDate"] == true:
		if value, ok := historyValue(content); ok {
			if date, ok := value.(time.Time); ok {
				return formatDateByUserPreference(date, dateFormat, true, "")
			}
		}
		return ""
	}
	switch x := v.(type) {
	case string:
		if content["field"] == "color" {
			key := "color-" + x
			if label := tr(lang, key); label != key {
				return label
			}
		}
		return x
	case bool:
		return jsonNumberOrBool(x)
	case []any:
		return historyNamedValues(x, func(id string) string { return id })
	case float64, int32, int64, int:
		return jsonNumberOrBool(x)
	}
	if docString(row, "group") == "position" {
		return historyMoveSummary(docString(content, "listId"), docString(content, "lastMoveReason"))
	}
	if doc, ok := content["document"].(map[string]any); ok {
		for _, key := range []string{"title", "text", "name", "description"} {
			if value := docString(doc, key); value != "" {
				return value
			}
		}
	}
	for _, key := range []string{"title", "description", "text", "name"} {
		if value := docString(content, key); value != "" {
			return value
		}
	}
	if d, ok := content["deleted"].(bool); ok {
		if d {
			return tr(lang, "history-change-removed")
		}
		return tr(lang, "history-change-restored")
	}
	return ""
}

func historyWipSummary(lang string, value map[string]any) string {
	var parts []string
	switch count := value["value"].(type) {
	case float64, int32, int64, int:
		parts = append(parts, jsonNumberOrBool(count))
	}
	for _, field := range []struct{ name, label string }{
		{"enabled", msg("enable-wip-limit")}, {"soft", msg("soft-wip-limit")},
	} {
		if setting, ok := value[field.name].(bool); ok {
			key := "no"
			if setting {
				key = "yes"
			}
			parts = append(parts, tr(lang, field.label)+": "+tr(lang, key))
		}
	}
	return strings.Join(parts, " · ")
}

func checklistTextHistorySummary(lang string, entries []any) string {
	parts := make([]string, 0, len(entries))
	for _, item := range entries {
		entry, _ := item.(map[string]any)
		title := docString(entry, "title")
		if title == "" {
			continue
		}
		value, _ := entry["value"].(map[string]any)
		prefix := "[ ]"
		if entry["lifecycle"] == true {
			key := "history-change-removed"
			if value != nil {
				key = "added"
			}
			prefix = tr(lang, key)
		} else if value["isFinished"] == true {
			prefix = "[x]"
		}
		parts = append(parts, prefix+" "+title)
	}
	return strings.Join(parts, ", ")
}

func historyDependencySummary(lang string, entries []any, titleOf func(string) string) string {
	if len(entries) == 0 {
		return "—"
	}
	parts := make([]string, 0, len(entries))
	for _, entry := range entries {
		if id, ok := entry.(string); ok {
			parts = append(parts, titleOf(id))
			continue
		}
		dep, _ := entry.(map[string]any)
		id := docString(dep, "cardId")
		if id == "" {
			continue
		}
		title := titleOf(id)
		if relation := docString(dep, "type"); relation != "" {
			key := "dependency-type-" + relation
			label := tr(lang, key)
			if label == key {
				label = relation
			}
			title = label + ": " + title
		}
		parts = append(parts, title)
	}
	return strings.Join(parts, "; ")
}

// Match fields by ID so an unrelated value or a reordered array does not
// appear in the summary of an edit.
func historyCustomFields(lang, dateFormat string, row map[string]any, definition func(string) map[string]any) string {
	var order []string
	seen := map[string]bool{}
	// An absent entry in a complete array is empty. A missing snapshot
	// or an entry without a value tells us nothing about that side.
	type fields struct {
		complete bool
		values   map[string]any
		unknown  map[string]bool
	}
	read := func(key, action string) fields {
		snapshot, _ := row[key].(map[string]any)
		out := fields{values: map[string]any{}, unknown: map[string]bool{}}
		if row[key] == nil {
			out.complete = row["changeType"] == action
			return out
		}
		raw, present := snapshot["value"]
		entries, ok := raw.([]any)
		if docString(snapshot, "field") != "customFields" || !present || (!ok && raw != nil) {
			return out
		}
		out.complete = true
		for _, raw := range entries {
			entry, _ := raw.(map[string]any)
			id := docString(entry, "_id")
			if id == "" {
				continue
			}
			if !seen[id] {
				order = append(order, id)
				seen[id] = true
			}
			value, has := entry["value"]
			if _, duplicate := out.values[id]; duplicate || !has {
				out.unknown[id] = true
			}
			out.values[id] = value
		}
		return out
	}
	before, after := read("previousContent", "added"), read("newContent", "removed")
	var changes []string
	for _, id := range order {
		oldKnown, newKnown := before.complete && !before.unknown[id], after.complete && !after.unknown[id]
		old, current := before.values[id], after.values[id]
		if (!oldKnown && !newKnown) || (oldKnown && newKnown && canonical(old) == canonical(current)) {
			continue
		}
		def := definition(id)
		if def == nil {
			continue
		}
		kind := docString(def, "type")
		settings, _ := def["settings"].(map[string]any)
		options := map[string]string{}
		if kind == "dropdown" || kind == "dropdownMultiSelect" {
			for _, raw := range asAnyList(settings["dropdownItems"]) {
				item, _ := raw.(map[string]any)
				if key := docString(item, "_id"); key != "" {
					options[key] = docString(item, "name")
				}
			}
		}
		display := func(v any) string {
			if v == nil {
				return "—"
			}
			switch kind {
			case "stringtemplate":
				if values, ok := v.([]any); ok {
					format := orDefault(docString(settings, "stringtemplateFormat"), "%{value}")
					separator, ok := settings["stringtemplateSeparator"].(string)
					if !ok {
						separator = " "
					}
					// History records the inputs, not the placement titles.
					return orDefault(formatStringTemplate(values, format, separator, nil), "—")
				}
			case "checkbox":
				if checked, ok := v.(bool); ok {
					if checked {
						return tr(lang, "yes")
					}
					return tr(lang, "no")
				}
			case "currency":
				if amount := formatFieldNumber(v); amount != "" {
					return strings.TrimSpace(amount + " " + docString(settings, "currencyCode"))
				}
			case "date":
				if text, ok := v.(string); ok {
					if date, err := time.Parse(time.RFC3339Nano, text); err == nil {
						return dueDateOf(date).Show(dateFormat)
					}
				}
				if value, ok := historyValue(map[string]any{"value": v, "isDate": true}); ok {
					return dueDateOf(value).Show(dateFormat)
				}
			}
			if text, ok := v.(string); ok {
				if kind == "dropdown" {
					text = orDefault(options[text], text)
				}
				return orDefault(text, "—")
			}
			if values, ok := v.([]any); ok && kind == "dropdownMultiSelect" {
				return orDefault(historyNamedValues(values, func(key string) string { return orDefault(options[key], key) }), "—")
			}
			return canonical(v)
		}
		var values []string
		if oldKnown {
			values = append(values, display(old))
		}
		if newKnown {
			values = append(values, display(current))
		}
		if kind == "stringtemplate" && len(values) == 2 && values[0] == values[1] {
			values = []string{canonical(old), canonical(current)}
		}
		changes = append(changes, orDefault(docString(def, "name"), id)+": "+strings.Join(values, " → "))
	}
	return strings.Join(changes, "; ")
}

// A missing snapshot implies an empty list only for an explicit add or
// removal. An incomplete edit shows the known side without guessing.
func historyListChange(row, content map[string]any, display func([]any) string) string {
	return historyFieldComparison(row, content, func(value any) string {
		entries, ok := value.([]any)
		if !ok {
			return ""
		}
		return orDefault(display(entries), "—")
	})
}

func historyFieldComparison(row, content map[string]any, display func(any) string) string {
	field := docString(content, "field")
	read := func(snapshot map[string]any) string {
		value, present := snapshot["value"]
		if !present || docString(snapshot, "field") != field || snapshot["isDate"] == true {
			return ""
		}
		if value == nil {
			return "—"
		}
		return display(value)
	}
	before, _ := row["previousContent"].(map[string]any)
	old, current := read(before), read(content)
	if row["changeType"] == "added" && row["previousContent"] == nil {
		old = "—"
	}
	if row["changeType"] == "removed" && row["newContent"] == nil && old != "" {
		current = "—"
	}
	if old != "" && current != "" && old != current {
		return old + " → " + current
	}
	return orDefault(current, old)
}

func historyNamedValues(values []any, nameOf func(string) string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		if id, ok := value.(string); ok {
			parts = append(parts, nameOf(id))
		} else {
			parts = append(parts, canonical(value))
		}
	}
	return strings.Join(parts, ", ")
}

func historyReorderSummary(before, after map[string]any) string {
	if docString(after, "listId") == "" {
		return ""
	}
	for _, key := range []string{"boardId", "listId", "swimlaneId"} {
		if docString(before, key) != docString(after, key) {
			return ""
		}
	}
	old, current := historyNumber(before["sort"]), historyNumber(after["sort"])
	if old == current || math.IsNaN(old) || math.IsNaN(current) || math.IsInf(old, 0) || math.IsInf(current, 0) {
		return ""
	}
	return jsNumber(old) + " → " + jsNumber(current)
}

func historyMoveSummary(destination, reason string) string {
	if destination == "" {
		return reason
	}
	if reason == "" {
		return destination
	}
	return destination + " — " + reason
}

// historyViewPage is GET /b/{board}/history[?card=]: the table.
func (s *Server) historyViewPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	req := historyPageRequest{Scope: "board", ScopeID: b.ID, Search: q.Get("q"), UserID: q.Get("user"), Group: q.Get("group")}
	back, backTitle := "/b/"+b.ID+"/"+b.Slug, b.Title
	cardID := q.Get("card")
	if cardID != "" {
		var c Card
		if !validID(cardID) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(cardID), "boardId": eq(b.ID)}).Decode(&c) != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		req.Scope, req.ScopeID = "card", c.ID
		back, backTitle = back+"/"+c.ID, c.Title
	}
	for _, scope := range []struct{ key, collection string }{{"list", "lists"}, {"swimlane", "swimlanes"}} {
		id := q.Get(scope.key)
		if id == "" {
			continue
		}
		if req.Scope != "board" {
			http.Error(w, "ambiguous history scope", http.StatusBadRequest)
			return
		}
		if !validID(id) || s.findDoc(r.Context(), scope.collection, bson.M{"_id": eq(id), "boardId": eq(b.ID)}) == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		req.Scope, req.ScopeID = scope.key, id
	}
	s.renderHistory(w, r, u, req, "/b/"+b.ID+"/history", "/b/"+b.ID+"/history/restore", back, backTitle, cardID, b)
}

// renderHistory draws the table for a request: base is its own address,
// restore where its form posts.
func (s *Server) renderHistory(w http.ResponseWriter, r *http.Request, u *User, req historyPageRequest, base, restore, back, backTitle, cardID string, b *Board) {
	lang := languageOf(r, u).Tag
	q := r.URL.Query()
	page, _ := strconv.ParseFloat(q.Get("page"), 64)
	req.Page = page
	res, err := s.historyPage(r, u, req)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	filters := url.Values{}
	if req.Search != "" {
		filters.Set("q", req.Search)
	}
	if req.Group != "" {
		filters.Set("group", req.Group)
	}
	if b != nil {
		for key, value := range map[string]string{
			"card": cardID, "list": q.Get("list"), "swimlane": q.Get("swimlane"), "user": req.UserID,
		} {
			if value != "" {
				filters.Set(key, value)
			}
		}
	}
	link := func(mod func(url.Values)) string {
		v := url.Values{}
		for key, values := range filters {
			v.Set(key, values[0])
		}
		mod(v)
		if len(v) == 0 {
			return base
		}
		return base + "?" + v.Encode()
	}
	var rows []historyViewRow
	boards := map[string]*Board{}
	if b != nil {
		boards[b.ID] = b
	}
	boardOf := func(id string) *Board {
		if board, ok := boards[id]; ok {
			return board
		}
		board, _ := s.boardFor(r.Context(), id, u)
		boards[id] = board
		return board
	}
	dateBoard := b
	if dateBoard == nil {
		dateBoard = &Board{}
	}
	dateFormat := boardDateFormat(u, dateBoard, s.siteDateFormat(r.Context()))
	userNames := map[string]string{}
	planningNames := map[[3]string]string{}
	fieldDefinitions := map[[2]string]map[string]any{}
	cardTitles := map[[2]string]string{}
	for _, row := range res["rows"].([]map[string]any) {
		id, changeType := docString(row, "_id"), docString(row, "changeType")
		when := ""
		if t, ok := row["createdAt"].(time.Time); ok {
			when = formatDateByUserPreference(t, dateFormat, true, "")
		}
		content := historyViewContent(row)
		memberName := func(id string) string {
			if !validID(id) {
				return id
			}
			board := boardOf(docString(row, "boardId"))
			if board == nil || !board.MemberOf(id) {
				return id
			}
			if name, ok := userNames[id]; ok {
				return name
			}
			var user User
			name := id
			if s.db.Collection("users").FindOne(r.Context(), bson.M{"_id": eq(id)}).Decode(&user) == nil &&
				user.Username != "" {
				name = user.Username
			}
			userNames[id] = name
			return name
		}
		boardID := docString(row, "boardId")
		fieldDefinition := func(id string) map[string]any {
			if id == "" || boardID == "" || boardOf(boardID) == nil {
				return nil
			}
			key := [2]string{boardID, id}
			if def, ok := fieldDefinitions[key]; ok {
				return def
			}
			def := s.findDoc(r.Context(), "customFields", bson.M{"_id": eq(id), "boardIds": eq(boardID)})
			fieldDefinitions[key] = def
			return def
		}
		planningName := func(collection, id string) string {
			if id == "" || boardID == "" || boardOf(boardID) == nil {
				return id
			}
			key := [3]string{boardID, collection, id}
			if name, ok := planningNames[key]; ok {
				return name
			}
			if collection == "customFields" {
				return orDefault(docString(fieldDefinition(id), "name"), id)
			}
			record := s.findDoc(r.Context(), collection, bson.M{"_id": eq(id), "boardId": eq(boardID)})
			name := orDefault(docString(record, "name"), id)
			planningNames[key] = name
			return name
		}
		titleOf := func(id string) string {
			board := boardOf(boardID)
			if board == nil || !validID(id) {
				return id
			}
			key := [2]string{boardID, id}
			if title, ok := cardTitles[key]; ok {
				return title
			}
			filter := bson.M{"_id": eq(id), "boardId": eq(boardID), "deletedAt": nil}
			if !u.IsAdmin && assignedOnlyOn(board, u) {
				filter["assignees"] = eq(u.ID)
			}
			title := orDefault(docString(s.findDoc(r.Context(), "cards", filter), "title"), id)
			cardTitles[key] = title
			return title
		}
		summary := historySummaryWithNames(lang, dateFormat, row, content, memberName, planningName, titleOf)
		if docString(row, "entityType") == "card" {
			field := docString(content, "field")
			switch field {
			case "customFields":
				summary = orDefault(historyCustomFields(lang, dateFormat, row, fieldDefinition), "—")
			case "cardDependencies":
				summary = historyListChange(row, content, func(values []any) string {
					return historyDependencySummary(lang, values, titleOf)
				})
			case "labelIds", "members", "assignees", "requesters", "assigners":
				board := boardOf(docString(row, "boardId"))
				if board != nil {
					nameOf := func(id string) string {
						if field == "labelIds" {
							for _, label := range board.Labels {
								if label.ID == id {
									if label.Name != "" {
										return label.Name
									}
									if label.Color != "" {
										return label.Color
									}
									break
								}
							}
						}
						if field != "labelIds" {
							return memberName(id)
						}
						return id
					}
					summary = historyListChange(row, content, func(values []any) string {
						return historyNamedValues(values, nameOf)
					})
				}
			}
		}
		if docString(row, "entityType") == "checklistItem" && docString(content, "field") == "assigneeId" {
			nameOf := func(snapshot map[string]any) string {
				id := docString(snapshot, "value")
				if id == "" {
					return tr(lang, "checklist-item-assignee-none")
				}
				return memberName(id)
			}
			summary = historyReferenceSummary(row, content, nameOf)
		}
		field := docString(content, "field")
		entity := docString(row, "entityType")
		background := entity == "board" && field == "backgroundImageURL"
		if docString(row, "group") == "attachments" && ((entity == "card" && field == "coverId") || background) {
			boardID, cardID := docString(row, "boardId"), docString(row, "entityId")
			nameOf := func(snapshot map[string]any) string {
				id := docString(snapshot, "value")
				if background {
					var ok bool
					id, ok = strings.CutPrefix(id, "/cdn/storage/attachments/")
					if !ok {
						return "—"
					}
				}
				if !validID(id) || !validID(boardID) || (!background && !validID(cardID)) {
					return "—"
				}
				filter := bson.M{"_id": eq(id), "meta.boardId": eq(boardID)}
				if !background {
					filter["meta.cardId"] = eq(cardID)
				}
				file := s.findDoc(r.Context(), "attachments", filter)
				return orDefault(docString(file, "name"), "—")
			}
			summary = historyReferenceSummary(row, content, nameOf)
		}
		if docString(row, "entityType") == "checklist" && docString(content, "field") == "checklistCard" {
			boardID := docString(row, "boardId")
			board := boardOf(boardID)
			nameOf := func(snapshot map[string]any) string {
				cardID := docString(snapshot, "value")
				if board == nil || !validID(cardID) {
					return "—"
				}
				filter := bson.M{"_id": eq(cardID), "boardId": eq(boardID), "deletedAt": nil}
				if !u.IsAdmin && assignedOnlyOn(board, u) {
					filter["assignees"] = eq(u.ID)
				}
				return orDefault(docString(s.findDoc(r.Context(), "cards", filter), "title"), "—")
			}
			summary = historyReferenceSummary(row, content, nameOf)
		}
		if docString(row, "entityType") == "checklistItem" && docString(content, "field") == "checklistPosition" {
			boardID := docString(row, "boardId")
			board := boardOf(boardID)
			nameOf := func(snapshot map[string]any) string {
				location, _ := snapshot["value"].(map[string]any)
				cardID, checklistID := docString(location, "cardId"), docString(location, "checklistId")
				if board == nil || !validID(cardID) || !validID(checklistID) {
					return "—"
				}
				filter := bson.M{"_id": eq(cardID), "boardId": eq(boardID), "deletedAt": nil}
				if !u.IsAdmin && assignedOnlyOn(board, u) {
					filter["assignees"] = eq(u.ID)
				}
				if s.findDoc(r.Context(), "cards", filter) == nil {
					return "—"
				}
				checklist := s.findDoc(r.Context(), "checklists", bson.M{"_id": eq(checklistID),
					"cardId": eq(cardID), "boardId": bson.M{"$in": bson.A{boardID, nil}}})
				return orDefault(docString(checklist, "title"), "—")
			}
			summary = historyReferenceSummary(row, content, nameOf)
		}
		if docString(row, "group") == "position" {
			boardID := docString(row, "boardId")
			nameOf := func(snapshot map[string]any, field, collection string) string {
				id, snapshotBoard := docString(snapshot, field), docString(snapshot, "boardId")
				if snapshotBoard == "" {
					snapshotBoard = boardID
				}
				if validID(id) && boardOf(snapshotBoard) != nil {
					container := s.findDoc(r.Context(), collection, bson.M{"_id": eq(id), "boardId": eq(snapshotBoard)})
					return orDefault(docString(container, "title"), id)
				}
				return id
			}
			before, _ := row["previousContent"].(map[string]any)
			source, destination := nameOf(before, "listId", "lists"), nameOf(content, "listId", "lists")
			listChanged := docString(before, "listId") != docString(content, "listId")
			oldLane, newLane := docString(before, "swimlaneId"), docString(content, "swimlaneId")
			if oldLane != "" && newLane != "" && oldLane != newLane {
				fromLane := nameOf(before, "swimlaneId", "swimlanes")
				toLane := nameOf(content, "swimlaneId", "swimlanes")
				if listChanged && source != "" && destination != "" {
					source, destination = fromLane+" / "+source, toLane+" / "+destination
				} else {
					source, destination = fromLane, toLane
				}
				listChanged = true
			}
			fromBoard, toBoard := docString(before, "boardId"), docString(content, "boardId")
			if fromBoard != "" && toBoard != "" && fromBoard != toBoard {
				if board := boardOf(fromBoard); board != nil && board.Title != "" && source != "" {
					source = board.Title + " / " + source
				}
				if board := boardOf(toBoard); board != nil && board.Title != "" && destination != "" {
					destination = board.Title + " / " + destination
				}
				listChanged = true
			}
			if listChanged && source != "" && destination != "" {
				destination = source + " → " + destination
			}
			if entity == "card" {
				if order := historyReorderSummary(before, content); order != "" {
					destination += " · " + order
				}
			}
			summary = historyMoveSummary(destination, docString(content, "lastMoveReason"))
		}
		selectable := true
		if listWipHistoryRow(row) {
			board := boardOf(docString(row, "boardId"))
			selectable = board != nil && board.AdminOf(u.ID)
		}
		author, source := "", ""
		if boardLabelHistoryWebSource(row) != "" {
			board := boardOf(docString(row, "boardId"))
			selectable = u.IsAdmin || (board != nil && board.AdminOf(u.ID))
			summary = historyBoardLabelSummary(lang, row)
		}
		switch docString(row, "source") {
		case "rest":
			source = "REST API"
		case "web":
			source = "Web / DDP"
		}
		if source != "" {
			id := docString(row, "userId")
			if name, ok := userNames[id]; ok {
				author = name
			} else if validID(id) {
				var user User
				if s.db.Collection("users").FindOne(r.Context(), bson.M{"_id": eq(id)}).Decode(&user) == nil {
					author = user.Username
					userNames[id] = author
				}
			}
		}
		if attachmentUploadHistoryRow(row) {
			selectable = selectable && row["undone"] == true
		}
		if docString(row, "entityType") == "board" && docString(content, "field") == "backgroundImageURL" {
			board := boardOf(docString(row, "boardId"))
			selectable = selectable && board != nil && board.AdminOf(u.ID)
		}
		typeKey := historyTypeKey(changeType)
		document, _ := content["document"].(map[string]any)
		if changeType == "moved" && docString(row, "entityType") == "checklist" &&
			docString(row, "group") == "checklists" && document != nil {
			if row["newContent"] == nil {
				typeKey = "r-moved-from"
			} else if row["previousContent"] == nil {
				typeKey = "r-moved-to"
			}
			selectable = false
		}
		rows = append(rows, historyViewRow{ID: id, Type: tr(lang, typeKey),
			Group: historyViewLabel(lang, row, content), Summary: summary, When: when, Author: author, Source: source, Selectable: selectable})
	}
	pageN, size, total := res["page"].(int64), res["pageSize"].(int64), res["total"].(int64)
	pages := max(1, (total+size-1)/size)
	type contributor struct {
		UserID, Name, Link string
		Count              int64
		Active             bool
	}
	var cs []contributor
	for _, c := range res["contributors"].([]map[string]any) {
		if b == nil {
			break // the Member view is one person already
		}
		id := c["userId"].(string)
		name := id
		var cu User
		if s.db.Collection("users").FindOne(r.Context(), bson.M{"_id": eq(id)}).Decode(&cu) == nil {
			name = cu.Name()
		}
		cs = append(cs, contributor{UserID: id, Name: name, Count: c["count"].(int64), Active: id == req.UserID,
			Link: link(func(v url.Values) { v.Set("user", id); v.Del("page") })})
	}
	groups := make([]string, 0, len(historyGroupKeys))
	for group := range historyGroupKeys {
		groups = append(groups, group)
	}
	sort.Strings(groups)
	options := make([]map[string]any, 0, len(groups))
	for _, group := range groups {
		options = append(options, map[string]any{"Value": group, "Label": tr(lang, historyGroupKeys[group]), "Selected": group == req.Group})
	}
	data := map[string]any{"Title": tr(lang, "history"), "User": u, "Rows": rows, "Search": req.Search, "CardID": cardID,
		"ListID": filters.Get("list"), "SwimlaneID": filters.Get("swimlane"), "Groups": options, "ActiveUser": filters.Get("user"), "Contributors": cs, "AllLink": link(func(v url.Values) { v.Del("user"); v.Del("page") }),
		"Page": pageN, "Pages": pages, "Action": base, "RestoreAction": restore,
		"Self": link(func(v url.Values) {
			if pageN > 1 {
				v.Set("page", strconv.FormatInt(pageN, 10))
			}
		}), "Back": back, "BackTitle": backTitle}
	if b != nil {
		data["Board"] = b
	}
	if pageN > 1 {
		data["Prev"] = link(func(v url.Values) { v.Set("page", strconv.FormatInt(pageN-1, 10)) })
	}
	if pageN < pages {
		data["Next"] = link(func(v url.Values) { v.Set("page", strconv.FormatInt(pageN+1, 10)) })
	}
	s.render(w, r, "history", http.StatusOK, data)
}

// historyRestorePage is the ticked rows' Restore.
func (s *Server) historyRestorePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	ids := r.PostForm["id"]
	returnTo := historyBack("/b/"+b.ID+"/history", r.PostForm.Get("back"), "q", "group", "page", "card", "list", "swimlane", "user")
	target, err := url.Parse(returnTo)
	if err != nil {
		http.Error(w, "bad history scope", http.StatusBadRequest)
		return
	}
	for _, id := range ids {
		filter := bson.M{"_id": eq(id), "boardId": eq(b.ID)}
		var scopes bson.A
		for _, scope := range []string{"card", "list", "swimlane"} {
			if value := target.Query().Get(scope); value != "" {
				scopes = append(scopes, historyScopeFilter(scope, value, b.ID))
			}
		}
		if len(scopes) != 0 {
			filter["$and"] = scopes
		}
		if !validID(id) || s.findDoc(r.Context(), "changeHistory", filter) == nil {
			http.Error(w, "history row outside scope", http.StatusForbidden)
			return
		}
	}
	raw, _ := jsonMarshalArgs(ids)
	if _, err := s.methodHistoryRestore(r, u, raw); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	http.Redirect(w, r, returnTo, http.StatusSeeOther)
}

// historyBack keeps the query from the restore form on the current History route.
func historyBack(page, back string, keys ...string) string {
	target, err := url.Parse(back)
	if err != nil || target.IsAbs() || target.Host != "" || target.Path != page {
		return page
	}
	query := target.Query()
	active := url.Values{}
	for _, key := range keys {
		if value := query.Get(key); value != "" {
			active.Set(key, value)
		}
	}
	if len(active) != 0 {
		return page + "?" + active.Encode()
	}
	return page
}

// memberHistoryPage is Member Settings' History: one's own changes, on the
// boards one sees now.
func (s *Server) memberHistoryPage(w http.ResponseWriter, r *http.Request, u *User) {
	req := historyPageRequest{UserID: u.ID, Search: r.URL.Query().Get("q")}
	req.Group = r.URL.Query().Get("group")
	s.renderHistory(w, r, u, req, "/profile/history", "/profile/history/restore", "/profile", tr(languageOf(r, u).Tag, "edit-profile"), "", nil)
}

func (s *Server) memberHistoryRestorePage(w http.ResponseWriter, r *http.Request, u *User) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	ids := r.PostForm["id"]
	for _, id := range ids {
		if !validID(id) || s.findDoc(r.Context(), "changeHistory", bson.M{"_id": eq(id), "userId": eq(u.ID)}) == nil {
			http.Error(w, "history row outside scope", http.StatusForbidden)
			return
		}
	}
	raw, _ := jsonMarshalArgs(ids)
	if _, err := s.methodHistoryRestore(r, u, raw); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	http.Redirect(w, r, historyBack("/profile/history", r.PostForm.Get("back"), "q", "group", "page"), http.StatusSeeOther)
}

func (s *Server) historyViewRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /b/{board}/history", s.page(s.historyViewPage))
	m.HandleFunc("POST /b/{board}/history/restore", s.page(s.historyRestorePage))
	m.HandleFunc("GET /profile/history", s.page(s.memberHistoryPage))
	m.HandleFunc("POST /profile/history/restore", s.page(s.memberHistoryRestorePage))
}

// jsonMarshalArgs is a method's arguments as JSON: here the one id list.
func jsonMarshalArgs(ids []string) ([]json.RawMessage, error) {
	b, err := json.Marshal(ids)
	return []json.RawMessage{b}, err
}
