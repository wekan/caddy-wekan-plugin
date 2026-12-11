package web

import (
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The minicard draws its parts in the Minicard pane's order (WeKan's
// orderedMinicardSections): the sections in minicardSettingsSectionOrder,
// none Card Settings hides on the minicard, each section's fields in
// minicardFieldOrder. minicardParts are the parts Weddy's minicard draws, in
// that order, each once: a field key, or the part a key stands for (the Scrum
// fields are one line, the dates another).

// minicardPartOf is the part a field of MINICARD_LAYOUT is drawn as.
var minicardPartOf = map[string]string{
	"scrumSprint": "scrum", "scrumPastSprints": "scrum", "scrumRelease": "scrum", "scrumAcceptanceCriteria": "scrum",
	"scrumBacklogRank": "scrum", "scrumIssueType": "issueType",
	"receivedDate": "dates", "startDate": "dates", "dueDate": "dates", "endDate": "dates", "atRisk": "dates", "forecast": "dates",
	"cardButtons": "cardButtons", "showLists": "showLists", "swimlaneName": "swimlaneName", "customFields": "customFields", "labels": "labels", "location": "location", "assignee": "assignee", "members": "members", "requestedBy": "requestedBy", "assignedBy": "assignedBy",
	"spentTime": "spentTime", "flowtime": "flowtime", "pomodoro": "pomodoro", "textNotes": "textNotes", "attachments": "attachments", "attachmentCount": "attachmentCount", "creator": "creator", "dependencies": "dependencies", "blocked": "blocked", "classOfService": "classOfService", "moscow": "moscow", "wsjf": "wsjf", "cardSortingByNumber": "cardSortingByNumber", "subtasks": "subtasks", "checklists": "checklists", "checklistCount": "checklistCount", "stickers": "stickers", "poker": "poker", "vote": "vote", "commentCount": "commentCount", "comments": "comments", "activities": "activities", "descriptionText": "descriptionBadge",
}

// minicardPart is one part of the minicard, by its key.
type minicardPart struct{ Key string }

func minicardParts(board bson.M) []minicardPart {
	flat := sideFieldOrder(board, "minicard")
	hidden, _ := plain(board[cardSettingsHiddenField["minicard"]]).([]any)
	var out []minicardPart
	for _, id := range sectionOrderOf(board[cardSettingsOrderField["minicard"]], "minicard") {
		if slices.Contains(hidden, any(id)) {
			continue
		}
		sec := minicardLayout.sectionByKey(id)
		if sec == nil {
			continue
		}
		if id == "scrum" {
			out = append(out, minicardPart{"cardKind"})
		}
		for _, f := range flat {
			if !slices.Contains(sec.Fields, f) {
				continue
			}
			if p := minicardPartOf[f]; p != "" && !slices.Contains(out, minicardPart{p}) {
				out = append(out, minicardPart{p})
			}
		}
	}
	return out
}

func (l *fieldLayout) sectionByKey(key string) *cardSection {
	for i := range l.Sections {
		if l.Sections[i].Key == key {
			return &l.Sections[i]
		}
	}
	return nil
}

// minicardDate is one date on the minicard's dates line.
type minicardDate struct {
	Kind, Icon, Title, Text, ISO, DefaultTime, PopupTitle string
	Risk                                                  []minicardRiskReason
	ForecastP50                                           string
}

// minicardDatesOf are the card's dates the board shows on minicards, in the
// minicard's field order.
func minicardDatesOf(board bson.M, c *Card, dateFormat string, risk []minicardRiskReason, forecast cardForecast) []minicardDate {
	if dateFormat == "" {
		dateFormat = "YYYY-MM-DD"
	}
	at := map[string]*time.Time{"receivedDate": c.ReceivedAt, "startDate": c.StartAt, "dueDate": c.DueAt, "endDate": c.EndAt}
	kinds := map[string]cardDateKind{}
	for _, k := range cardDateKinds {
		kinds[dateFieldKeys[k.Kind]] = k
	}
	var out []minicardDate
	for _, f := range sideFieldOrder(board, "minicard") {
		if f == "atRisk" && len(risk) != 0 && boardFlag(board, "allowsAtRiskOnMinicard", true) {
			out = append(out, minicardDate{Risk: risk})
			continue
		}
		if f == "forecast" && !forecast.p85.IsZero() {
			out = append(out, minicardDate{ForecastP50: formatDateByUserPreference(forecast.p50, dateFormat, false, ""), Text: formatDateByUserPreference(forecast.p85, dateFormat, false, "")})
			continue
		}
		k, ok := kinds[f]
		if !ok || at[f] == nil || at[f].IsZero() {
			continue
		}
		row := cardSettingsRowOf(f)
		if row == nil || row.Minicard == nil || row.Card == nil || !minicardFlag(board, row.Minicard.Field, row.Card.Field, row.Minicard.Default) {
			continue
		}
		out = append(out, minicardDate{Kind: k.Kind, Icon: k.Icon, Title: k.Label,
			Text: formatDateByUserPreference(*at[f], dateFormat, true, ""), ISO: jsISO(*at[f]),
			DefaultTime: k.DefaultTime, PopupTitle: k.Title})
	}
	return out
}
