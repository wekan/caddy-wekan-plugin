package web

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var globalSearchOperators = [...]struct{ name, key string }{
	{"title", msg("operator-title")},
	{"due", msg("operator-due")},
	{"created", msg("operator-created")},
	{"modified", msg("operator-modified")},
	{"description", msg("operator-description")},
	{"number", msg("operator-number")},
}

var globalSearchScopedOperators = [...]struct{ name, key, collection, field string }{
	{"board", msg("operator-board"), "", ""},
	{"list", msg("operator-list"), "lists", "listId"},
	{"swimlane", msg("operator-swimlane"), "swimlanes", "swimlaneId"},
	{"label", msg("operator-label"), "", "labelIds"},
	{"org", msg("operator-org"), "org", ""},
	{"team", msg("operator-team"), "team", ""},
	{"has", msg("operator-has"), "", ""},
	{"customfield", msg("operator-customfield"), "", ""},
	{"comment", msg("operator-comment"), "card_comments", "_id"},
	{"attachment", msg("operator-attachment-text"), "attachments", "_id"},
	{"checklist", msg("operator-checklist-text"), "checklists", "_id"},
	{"user", msg("operator-user"), "users", ""},
	{"member", msg("operator-member"), "users", "members"},
	{"assignee", msg("operator-assignee"), "users", "assignees"},
	{"creator", msg("operator-creator"), "users", "userId"},
}

var globalSearchPeriods = [...]struct{ name, key string }{
	{"overdue", msg("predicate-overdue")},
	{"week", msg("predicate-week")},
	{"month", msg("predicate-month")},
	{"quarter", msg("predicate-quarter")},
	{"year", msg("predicate-year")},
}

var globalSearchSortFields = [...]struct{ name, key, field string }{
	{"due", msg("predicate-due"), "dueAt"},
	{"created", msg("predicate-created"), "createdAt"},
	{"modified", msg("predicate-modified"), "modifiedAt"},
}

var globalSearchPresenceFields = [...]struct{ name, key string }{
	{"description", msg("predicate-description")},
	{"start", msg("predicate-start")},
	{"due", msg("predicate-due")},
	{"end", msg("predicate-end")},
	{"attachment", msg("predicate-attachment")},
	{"checklist", msg("predicate-checklist")},
	{"assignee", msg("predicate-assignee")},
	{"member", msg("predicate-member")},
}

var globalSearchStatuses = [...]struct{ name, key string }{
	{"archived", msg("predicate-archived")},
	{"all", msg("predicate-all")},
	{"open", msg("predicate-open")},
	{"ended", msg("predicate-ended")},
	{"public", msg("predicate-public")},
	{"private", msg("predicate-private")},
}

var globalSearchDebugModes = [...]struct{ name, key string }{
	{"all", msg("predicate-all")},
	{"selector", msg("predicate-selector")},
	{"projection", msg("predicate-projection")},
}

type globalSearchQuery struct {
	debugMode     string
	parsedFilters []string
	text          string
	pageSize      int64
	statuses      []string
	sort          bson.D
	filters       bson.A
	scopedValues  [len(globalSearchScopedOperators)][]string
}

// Search words outside operators form the ordinary text query. Quoted values
// may contain whitespace, and repeated operators match any of their values.
func parseGlobalSearch(query, lang string, now time.Time) globalSearchQuery {
	var parsed globalSearchQuery
	var words []string
	var groups [len(globalSearchOperators)]bson.A
	for start := 0; start < len(query); {
		end, sepWidth, quoted := len(query), 0, false
		for i, ch := range query[start:] {
			if ch == '"' {
				quoted = !quoted
			} else if !quoted && unicode.IsSpace(ch) {
				end, sepWidth = start+i, utf8.RuneLen(ch)
				break
			}
		}
		token := query[start:end]
		start = end + sepWidth
		if token == "" {
			continue
		}
		original := token
		op, value, hasColon := strings.Cut(token, ":")
		for _, shortcut := range []struct{ operator, translated, fallback string }{
			{"label", tr(lang, msg("operator-label-abbrev")), "#"},
			{"user", tr(lang, msg("operator-user-abbrev")), "@"},
		} {
			prefix := shortcut.translated
			if prefix == "" || !strings.HasPrefix(token, prefix) {
				prefix = shortcut.fallback
			}
			if text, abbreviated := strings.CutPrefix(token, prefix); abbreviated {
				op, value, hasColon = shortcut.operator, text, true
				break
			}
		}
		if hasColon && !quoted {
			if strings.EqualFold(op, "attachment-text") {
				op = "attachment"
			}
			if strings.EqualFold(op, "checklist-text") {
				op = "checklist"
			}
			if strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) && len(value) >= 2 {
				value = value[1 : len(value)-1]
			}
			if strings.EqualFold(op, "limit") || strings.EqualFold(op, tr(lang, msg("operator-limit"))) {
				if size, err := strconv.ParseUint(value, 10, 32); err == nil && size > 0 {
					parsed.pageSize = int64(min(size, 500))
					continue
				}
			}
			if strings.EqualFold(op, "sort") || strings.EqualFold(op, tr(lang, msg("operator-sort"))) {
				if order := globalSearchSort(value, lang); len(order) != 0 {
					parsed.sort = order
					continue
				}
			}
			if strings.EqualFold(op, "debug") || strings.EqualFold(op, tr(lang, msg("operator-debug"))) {
				if mode := globalSearchDebugMode(value, lang); mode != "" {
					parsed.debugMode = mode
					continue
				}
			}
			if strings.EqualFold(op, "status") || strings.EqualFold(op, tr(lang, msg("operator-status"))) {
				status := globalSearchStatus(value, lang)
				if status != "" {
					parsed.statuses = append(parsed.statuses, status)
					parsed.parsedFilters = append(parsed.parsedFilters, original)
					continue
				}
			}
			if value != "" {
				for i, operator := range globalSearchOperators {
					name := operator.name
					if !strings.EqualFold(op, name) && !strings.EqualFold(op, tr(lang, operator.key)) {
						continue
					}
					filter := globalSearchCardFilter(name, value, lang, now)
					if filter != nil {
						groups[i] = append(groups[i], filter)
						token = ""
					}
					break
				}
				if token != "" {
					for i, place := range globalSearchScopedOperators {
						if strings.EqualFold(op, place.name) || strings.EqualFold(op, tr(lang, place.key)) {
							if place.name == "has" {
								value = globalSearchPresenceName(value, lang)
								if value == "" {
									break
								}
							}
							parsed.scopedValues[i] = append(parsed.scopedValues[i], value)
							token = ""
							break
						}
					}
				}
			}
		}
		if token != "" {
			words = append(words, token)
		} else {
			parsed.parsedFilters = append(parsed.parsedFilters, original)
		}
	}
	parsed.text = strings.Join(words, " ")
	for _, group := range groups {
		if len(group) == 1 {
			parsed.filters = append(parsed.filters, group[0])
		} else if len(group) > 1 {
			parsed.filters = append(parsed.filters, bson.M{"$or": group})
		}
	}
	if parsed.debugMode == "" && parsed.pageSize == 0 && len(parsed.sort) == 0 && len(parsed.statuses) == 0 && len(parsed.filters) == 0 && !slices.ContainsFunc(parsed.scopedValues[:], func(values []string) bool {
		return len(values) != 0
	}) {
		parsed.text = query
	}
	return parsed
}

func globalSearchDebugMode(value, lang string) string {
	for _, mode := range globalSearchDebugModes {
		if strings.EqualFold(value, mode.name) || strings.EqualFold(value, tr(lang, mode.key)) {
			return mode.name
		}
	}
	return ""
}

func globalSearchStatus(value, lang string) string {
	for _, status := range globalSearchStatuses {
		if strings.EqualFold(value, status.name) || strings.EqualFold(value, tr(lang, status.key)) {
			return status.name
		}
	}
	return ""
}

func (query globalSearchQuery) includesArchive() bool {
	return slices.Contains(query.statuses, "archived") || slices.Contains(query.statuses, "all")
}

func globalSearchSort(value, lang string) bson.D {
	value, descending := strings.CutPrefix(value, "-")
	direction := 1
	if descending {
		direction = -1
	}
	for _, field := range globalSearchSortFields {
		if strings.EqualFold(value, field.name) || strings.EqualFold(value, tr(lang, field.key)) {
			return bson.D{{Key: field.field, Value: direction}, {Key: "_id", Value: 1}}
		}
	}
	return nil
}

func globalSearchCardFilter(name, value, lang string, now time.Time) bson.M {
	switch name {
	case "title", "description":
		return bson.M{name: bson.Regex{Pattern: queryText(regexp.QuoteMeta(value)), Options: "i"}}
	case "number":
		if strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' }) == -1 {
			if number, err := strconv.ParseInt(value, 10, 64); err == nil && number > 0 {
				return bson.M{"cardNumber": number}
			}
		}
		return nil
	default:
		return globalSearchDate(name, value, lang, now)
	}
}

func globalSearchDate(field, value, lang string, now time.Time) bson.M {
	is := func(name string) bool {
		for _, period := range globalSearchPeriods {
			if period.name == name {
				return strings.EqualFold(value, name) || strings.EqualFold(value, tr(lang, period.key))
			}
		}
		return false
	}
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	column := field + "At"
	switch {
	case field == "due" && is("overdue"):
		return bson.M{column: bson.M{"$lt": now}}
	case is("week"):
		days := (8 - int(today.Weekday())) % 7
		if days == 0 {
			days = 7
		}
		return bson.M{column: bson.M{"$lt": today.AddDate(0, 0, days)}}
	case is("month"):
		return bson.M{column: bson.M{"$lt": time.Date(y, m+1, 1, 0, 0, 0, 0, now.Location())}}
	case is("quarter"):
		end := time.Month((int(m)-1)/3*3 + 4)
		return bson.M{column: bson.M{"$lt": time.Date(y, end, 1, 0, 0, 0, 0, now.Location())}}
	case is("year"):
		return bson.M{column: bson.M{"$lt": time.Date(y+1, 1, 1, 0, 0, 0, 0, now.Location())}}
	}
	days, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		return nil
	}
	if field == "due" {
		return bson.M{column: bson.M{"$lt": today.AddDate(0, 0, int(days+2))}}
	}
	return bson.M{column: bson.M{"$gte": today.AddDate(0, 0, int(-days))}}
}

// Resolve usernames once before applying the existing board and card scope.
func (s *Server) globalSearchPeopleFilters(ctx context.Context, userID string, query globalSearchQuery) (bson.A, bool, error) {
	out := slices.Clone(query.filters)
	for i, values := range query.scopedValues {
		operator := globalSearchScopedOperators[i]
		if operator.collection != "users" || len(values) == 0 {
			continue
		}
		var ids, usernames bson.A
		for _, value := range values {
			if strings.EqualFold(value, "me") {
				ids = append(ids, userID)
			} else {
				usernames = append(usernames, bson.M{"username": bson.Regex{Pattern: queryText("^" + regexp.QuoteMeta(value) + "$"), Options: "i"}})
			}
		}
		if len(usernames) > 0 {
			cur, err := s.db.Collection("users").Find(ctx, bson.M{"$or": usernames},
				options.Find().SetProjection(bson.M{"_id": 1}))
			if err != nil {
				return nil, false, err
			}
			var matches []struct {
				ID string `bson:"_id"`
			}
			if err = cur.All(ctx, &matches); err != nil {
				return nil, false, err
			}
			for _, person := range matches {
				ids = append(ids, person.ID)
			}
		}
		if len(ids) == 0 {
			return nil, false, nil
		}
		if operator.name == "user" {
			out = append(out, bson.M{"$or": bson.A{bson.M{"members": dbIn(ids)}, bson.M{"assignees": dbIn(ids)}}})
		} else {
			out = append(out, bson.M{operator.field: dbIn(ids)})
		}
	}
	return out, true, nil
}

// Resolve board-scoped filters. Multiple values of one kind match any value.
func (s *Server) globalSearchBoardFilters(ctx context.Context, b Board, u *User, query globalSearchQuery) (bson.A, bool, error) {
	out := slices.Clone(query.filters)
	for i, values := range query.scopedValues {
		if len(values) == 0 {
			continue
		}
		place := globalSearchScopedOperators[i]
		if place.collection == "users" || place.name == "org" || place.name == "team" {
			continue
		}
		if place.name == "board" {
			title := strings.ToLower(b.Title)
			if !slices.ContainsFunc(values, func(value string) bool { return strings.Contains(title, strings.ToLower(value)) }) {
				return nil, false, nil
			}
			continue
		}
		if place.name == "label" {
			ids := make(bson.A, 0)
			for _, label := range b.Labels {
				name, color := strings.ToLower(label.Name), strings.ToLower(label.Color)
				if slices.ContainsFunc(values, func(value string) bool {
					value = strings.ToLower(value)
					return strings.Contains(name, value) || strings.Contains(color, value)
				}) {
					ids = append(ids, label.ID)
				}
			}
			if len(ids) == 0 {
				return nil, false, nil
			}
			out = append(out, bson.M{place.field: dbIn(ids)})
			continue
		}
		if place.name == "has" {
			filter, err := s.globalSearchPresenceFilter(ctx, b.ID, values)
			if err != nil {
				return nil, false, err
			}
			out = append(out, filter)
			continue
		}
		if place.name == "customfield" {
			reader := s.fieldReaderFor(ctx, &b, u)
			var matches bson.A
			for _, value := range values {
				matches = append(matches, reader.searchMatches(value)...)
			}
			if len(matches) == 0 {
				return nil, false, nil
			}
			out = append(out, bson.M{"$or": matches})
			continue
		}
		textField, idField := "title", "_id"
		boardScope := eq(b.ID)
		scoped := bson.M{"boardId": boardScope}
		if place.name == "comment" || place.name == "checklist" {
			idField = "cardId"
			scoped = bson.M{"$or": bson.A{bson.M{"boardId": boardScope}, bson.M{"boardId": nil}}}
		}
		switch place.name {
		case "comment":
			textField = "text"
		case "attachment":
			textField, idField = "name", "meta.cardId"
			scoped = bson.M{"meta.boardId": boardScope, "deletedAt": nil}
		}
		textMatches := make(bson.A, 0, len(values))
		for _, value := range values {
			textMatches = append(textMatches, bson.M{textField: bson.Regex{Pattern: queryText(regexp.QuoteMeta(value)), Options: "i"}})
		}
		cursor, err := s.db.Collection(place.collection).Find(ctx,
			bson.M{"$and": bson.A{scoped, bson.M{"$or": textMatches}}},
			options.Find().SetProjection(bson.M{idField: 1}))
		if err != nil {
			return nil, false, err
		}
		var rows []bson.M
		if err := cursor.All(ctx, &rows); err != nil {
			return nil, false, err
		}
		ids := make(bson.A, 0, len(rows))
		for _, row := range rows {
			if id, ok := nestedField(row, strings.Split(idField, ".")...).(string); ok {
				ids = append(ids, id)
			}
		}
		if place.name == "checklist" {
			itemCards, err := s.globalSearchChecklistItemCards(ctx, scoped, textMatches)
			if err != nil {
				return nil, false, err
			}
			ids = append(ids, itemCards...)
		}
		if len(ids) == 0 {
			return nil, false, nil
		}
		out = append(out, bson.M{place.field: dbIn(ids)})
	}
	return out, true, nil
}

func (s *Server) globalSearchChecklistItemCards(ctx context.Context, checklistScope bson.M, textMatches bson.A) (bson.A, error) {
	cursor, err := s.db.Collection("checklistItems").Find(ctx, bson.M{"$or": textMatches},
		options.Find().SetProjection(bson.M{"checklistId": 1, "cardId": 1}))
	if err != nil {
		return nil, err
	}
	var items []struct {
		ChecklistID string `bson:"checklistId"`
		CardID      string `bson:"cardId"`
	}
	if err = cursor.All(ctx, &items); err != nil || len(items) == 0 {
		return nil, err
	}
	checklists := make(bson.A, 0, len(items))
	for _, item := range items {
		checklists = append(checklists, item.ChecklistID)
	}
	cursor, err = s.db.Collection("checklists").Find(ctx,
		bson.M{"$and": bson.A{checklistScope, bson.M{"_id": dbIn(checklists)}}},
		options.Find().SetProjection(bson.M{"cardId": 1}))
	if err != nil {
		return nil, err
	}
	var parents []struct {
		ID     string `bson:"_id"`
		CardID string `bson:"cardId"`
	}
	if err = cursor.All(ctx, &parents); err != nil {
		return nil, err
	}
	parentCards := make(map[string]string, len(parents))
	for _, parent := range parents {
		parentCards[parent.ID] = parent.CardID
	}
	var ids bson.A
	for _, item := range items {
		if cardID := parentCards[item.ChecklistID]; cardID != "" && cardID == item.CardID {
			ids = append(ids, cardID)
		}
	}
	return ids, nil
}

func globalSearchPresenceName(value, lang string) string {
	name, absent := strings.CutPrefix(value, "-")
	for _, field := range globalSearchPresenceFields {
		if strings.EqualFold(name, field.name) || strings.EqualFold(name, tr(lang, field.key)) {
			if absent {
				return "-" + field.name
			}
			return field.name
		}
	}
	return ""
}

func (s *Server) globalSearchPresenceFilter(ctx context.Context, boardID string, values []string) (bson.M, error) {
	matches := make(bson.A, 0, len(values))
	related := make(map[string]bson.A)
	for _, value := range values {
		name, absent := strings.CutPrefix(value, "-")
		var filter bson.M
		switch name {
		case "description":
			filter = bson.M{"description": bson.Regex{Pattern: `\S`}}
		case "start", "due", "end":
			filter = bson.M{name + "At": bson.M{"$type": "date"}}
		case "member", "assignee":
			filter = bson.M{name + "s.0": bson.M{"$exists": true}}
		case "attachment", "checklist":
			ids, loaded := related[name]
			if !loaded {
				var err error
				ids, err = s.globalSearchPresenceCardIDs(ctx, boardID, name)
				if err != nil {
					return nil, err
				}
				related[name] = ids
			}
			filter = bson.M{"_id": dbIn(ids)}
		}
		if absent {
			filter = bson.M{"$nor": bson.A{filter}}
		}
		matches = append(matches, filter)
	}
	return bson.M{"$or": matches}, nil
}

func (s *Server) globalSearchPresenceCardIDs(ctx context.Context, boardID, name string) (bson.A, error) {
	collection, field := "checklists", "cardId"
	scope := bson.M{"$or": bson.A{bson.M{"boardId": eq(boardID)}, bson.M{"boardId": nil}}}
	if name == "attachment" {
		collection, field = "attachments", "meta.cardId"
		scope = bson.M{"meta.boardId": eq(boardID), "deletedAt": nil}
	}
	cursor, err := s.db.Collection(collection).Find(ctx, scope, options.Find().SetProjection(bson.M{field: 1}))
	if err != nil {
		return nil, err
	}
	var rows []bson.M
	if err = cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	path := strings.Split(field, ".")
	ids := make(bson.A, 0, len(rows))
	for _, row := range rows {
		if id, ok := nestedField(row, path...).(string); ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}
