package web

import (
	"context"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type jiraWorklog struct {
	hours                   float64
	day, author, name, note string
}

func jiraWorklogs(fields any, markdown bool) ([]jiraWorklog, int) {
	page := jsGet(fields, "worklog")
	rows, _ := jsGet(page, "worklogs").([]any)
	var logs []jiraWorklog
	for _, row := range rows {
		seconds, ok := scrumSafeInt(jsGet(row, "timeSpentSeconds"))
		if !ok || seconds <= 0 || seconds > 3600000 {
			continue
		}
		person := jsGet(row, "author")
		author := jsTrim(strOf(jsOr(jsGet(person, "accountId"), jsGet(person, "name"), jsGet(person, "emailAddress"))))
		name := strOf(jsOr(jsGet(person, "displayName"), jsGet(person, "name")))
		day := strOf(jsGet(row, "started"))
		if len(day) >= 10 && linearDay.MatchString(day[:10]) {
			day = day[:10]
		} else {
			day = ""
		}
		logs = append(logs, jiraWorklog{seconds / 3600, day, author, name, jiraDescription(jsGet(row, "comment"), markdown)})
	}
	total, ok := scrumSafeInt(jsGet(page, "total"))
	if !ok {
		return logs, 0
	}
	if total <= float64(len(logs)) {
		return logs, 0
	}
	return logs, int(min(total-float64(len(logs)), float64(2147483647)))
}

func roundJiraHours(hours float64) float64 {
	return jsRound(hours*10000) / 10000
}

func (s *Server) storeJiraWorklogs(ctx context.Context, boardID, cardID string, logs []jiraWorklog, total float64, members map[string]string) error {
	if len(logs) == 0 {
		return nil
	}
	entries := make([]any, 0, len(logs)+1)
	sum := 0.0
	for _, log := range logs {
		hours := roundJiraHours(log.hours)
		sum += hours
		row := bson.M{"_id": randomID(), "boardId": boardID, "cardId": cardID, "hours": hours, "date": nil, "source": "manual"} // document, not a filter
		if log.day != "" {
			row["date"] = log.day
		}
		note := log.note
		if id := members[log.author]; id != "" {
			row["userId"] = id
		} else if who := strOf(jsOr(log.name, log.author)); who != "" {
			note = who + ": " + note
		}
		if note = strings.TrimSpace(jsSlice16(note, 500)); note != "" {
			row["note"] = note
		}
		entries = append(entries, row)
	}
	if rest := roundJiraHours(total - sum); rest > 0.0001 {
		entries = append(entries, bson.M{"_id": randomID(), "boardId": boardID, "cardId": cardID, "hours": rest, "date": nil, "source": "legacy"}) // document, not a filter
	}
	_, err := s.db.Collection("timeEntries").InsertMany(ctx, entries)
	return err
}

func jiraWorklogLoss(index, count int) jsObject {
	return importUnsupportedObj("/issues/"+strconv.Itoa(index)+"/fields/worklog",
		strconv.Itoa(count)+" worklog entries are absent or unusable; the issue's total time spent is kept when available")
}
