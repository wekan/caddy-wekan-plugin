package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type globalSearchResult struct {
	Card
	URL, BoardTitle string
	Lists           []placeOption
}

func (s *Server) globalSearch(w http.ResponseWriter, r *http.Request, u *User) {
	const defaultPageSize = 50
	ctx := r.Context()
	term := boardSearchText(r.URL.Query().Get("q"))
	lang := languageOf(r, u).Tag
	query := parseGlobalSearch(term, lang, time.Now())
	pageSize := query.pageSize
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	page, _ := strconv.ParseInt(r.URL.Query().Get("page"), 10, 32)
	page = max(1, page)
	skip := (page - 1) * pageSize
	results := make([]globalSearchResult, 0, pageSize+1)
	if term != "" {
		boards, err := s.boardsOf(ctx, u.ID)
		if err != nil {
			http.Error(w, "Search unavailable", http.StatusInternalServerError)
			return
		}
		if query.includesArchive() {
			archived, err := s.archivedBoardsOf(ctx, u.ID)
			if err != nil {
				http.Error(w, "Search unavailable", http.StatusInternalServerError)
				return
			}
			for _, board := range archived {
				if board.Type != "template-board" && board.Type != "template-container" {
					boards = append(boards, board)
				}
			}
		}
		boards, err = s.globalSearchBoardsByGroup(ctx, boards, query)
		if err != nil {
			http.Error(w, "Search unavailable", http.StatusInternalServerError)
			return
		}
		archives := make(map[string]globalSearchArchive)
		cards, err := s.globalSearchCards(ctx, u, boards, archives, query, skip, pageSize+1)
		if err != nil {
			http.Error(w, "Search unavailable", http.StatusInternalServerError)
			return
		}
		results = s.globalSearchResults(r, u, boards, archives, cards)
	}
	var previous, next int64
	if term != "" && page > 1 {
		previous = page - 1
	}
	if int64(len(results)) > pageSize {
		next = page + 1
		results = results[:pageSize]
	}
	w.Header().Set("Cache-Control", "private, no-store")
	s.render(w, r, "global_search", http.StatusOK, map[string]any{
		"Title": tr(lang, "globalSearch-title"), "User": u, "Query": term, "Instructions": globalSearchInstructions(lang), "Debug": query.debugJSON(page, pageSize), "Page": page, "Results": results, "Previous": previous, "Next": next,
	})
}

func (s *Server) globalSearchCards(ctx context.Context, u *User, boards []Board, archives map[string]globalSearchArchive, query globalSearchQuery, skip, limit int64) ([]Card, error) {
	filters, matches, err := s.globalSearchPeopleFilters(ctx, u.ID, query)
	if err != nil || !matches {
		return nil, err
	}
	query.filters = filters
	collection := s.db.Collection("cards")
	var cards []Card
	var selectors bson.A
	for _, board := range boards {
		filters, matches, err := s.globalSearchBoardFilters(ctx, board, u, query)
		if err != nil {
			return nil, err
		}
		if !matches {
			continue
		}
		archive, err := s.globalSearchArchiveOf(ctx, board.ID)
		if err != nil {
			return nil, err
		}
		archives[board.ID] = archive
		statusFilters, matches := query.statusFilters(board, archive)
		if !matches {
			continue
		}
		selector := s.searchCardsSelector(ctx, &board, u, query.text)
		delete(selector, "archived")
		filters = append(filters, statusFilters...)
		if len(filters) > 0 {
			selector["$and"] = filters
		}
		if len(query.sort) != 0 {
			selectors = append(selectors, selector)
			continue
		}
		if skip > 0 {
			count, err := collection.CountDocuments(ctx, selector)
			if err != nil {
				return nil, err
			}
			if skip >= count {
				skip -= count
				continue
			}
		}
		rows, err := s.findGlobalSearchCards(ctx, selector, bson.D{{Key: "sort", Value: 1}, {Key: "_id", Value: 1}}, skip, limit-int64(len(cards)))
		if err != nil {
			return nil, err
		}
		cards = append(cards, rows...)
		skip = 0
		if int64(len(cards)) >= limit {
			break
		}
	}
	if len(selectors) != 0 {
		return s.findGlobalSearchCards(ctx, bson.M{"$or": selectors}, query.sort, skip, limit)
	}
	return cards, nil
}

func (s *Server) findGlobalSearchCards(ctx context.Context, selector bson.M, order bson.D, skip, limit int64) ([]Card, error) {
	cursor, err := s.db.Collection("cards").Find(ctx, selector, options.Find().SetSkip(skip).
		SetProjection(bson.M{"title": 1, "listId": 1, "swimlaneId": 1, "boardId": 1, "archived": 1}).
		SetSort(order).SetLimit(limit))
	if err != nil {
		return nil, err
	}
	var cards []Card
	err = cursor.All(ctx, &cards)
	return cards, err
}

func (s *Server) globalSearchResults(r *http.Request, u *User, boards []Board, archives map[string]globalSearchArchive, cards []Card) []globalSearchResult {
	byID := make(map[string]*Board, len(boards))
	for i := range boards {
		byID[boards[i].ID] = &boards[i]
	}
	listsByBoard := make(map[string][]placeOption)
	results := make([]globalSearchResult, 0, len(cards))
	for _, card := range cards {
		board := byID[card.BoardID]
		if board == nil {
			continue
		}
		card.Archived = archives[board.ID].matches(board, card)
		lists, loaded := listsByBoard[board.ID]
		if !loaded {
			if board.Writable(u, "write", nil) {
				lists, _ = s.boardPlaces(r, board.ID)
			}
			listsByBoard[board.ID] = lists
		}
		link := "/b/" + url.PathEscape(board.ID) + "/" + url.PathEscape(board.Slug) + "/" + url.PathEscape(card.ID)
		result := globalSearchResult{Card: card, URL: link, BoardTitle: board.Title}
		if len(lists) > 1 && !card.Archived {
			result.Lists = lists
		}
		results = append(results, result)
	}
	return results
}

func (query globalSearchQuery) debugJSON(page, limit int64) string {
	if query.debugMode == "" {
		return ""
	}
	info := make(map[string]any)
	if query.debugMode != "projection" {
		sort := "board, sort ascending"
		if len(query.sort) > 0 {
			direction := " ascending"
			if query.sort[0].Value == -1 {
				direction = " descending"
			}
			sort = query.sort[0].Key + direction
		}
		info["text"] = query.text
		info["filters"] = append([]string{}, query.parsedFilters...)
		info["includeArchive"] = query.includesArchive()
		info["sort"] = sort
	}
	if query.debugMode != "selector" {
		info["fields"] = []string{"id", "title", "boardId", "swimlaneId", "listId", "archived"}
		info["page"] = page
		info["limit"] = limit
	}
	data, _ := json.MarshalIndent(info, "", "  ")
	return string(data)
}

type globalSearchHelp struct {
	Intro     string
	Operators []string
	Notes     []string
}

func globalSearchInstructions(lang string) globalSearchHelp {
	replacements := []string{
		"__operator_limit__", tr(lang, "operator-limit"),
		"__operator_sort__", tr(lang, "operator-sort"),
		"__operator_status__", tr(lang, "operator-status"),
		"__operator_label_abbrev__", tr(lang, "operator-label-abbrev"),
		"__operator_user_abbrev__", tr(lang, "operator-user-abbrev"),
	}
	for _, field := range globalSearchSortFields {
		replacements = append(replacements, "__predicate_"+field.name+"__", tr(lang, field.key))
	}
	for _, op := range globalSearchOperators {
		replacements = append(replacements, "__operator_"+op.name+"__", tr(lang, op.key))
	}
	for _, place := range globalSearchScopedOperators {
		replacements = append(replacements, "__operator_"+place.name+"__", tr(lang, place.key))
	}
	for _, period := range globalSearchPeriods {
		replacements = append(replacements, "__predicate_"+period.name+"__", tr(lang, period.key))
	}
	for _, field := range globalSearchPresenceFields {
		replacements = append(replacements, "__predicate_"+field.name+"__", tr(lang, field.key))
	}
	for _, status := range globalSearchStatuses {
		replacements = append(replacements, "__predicate_"+status.name+"__", tr(lang, status.key))
	}
	expand := strings.NewReplacer(replacements...)
	markdownPlaceholders := strings.NewReplacer("*<", "`<", ">*", ">`")
	instruction := func(key string) string {
		return markdownPlaceholders.Replace(expand.Replace(tr(lang, key)))
	}
	help := globalSearchHelp{
		Intro: instruction(msg("globalSearch-instructions-description")),
		Operators: []string{
			"`" + tr(lang, "operator-title") + `:"Alpha Card"` + "`",
			"`" + tr(lang, "operator-description") + `:"Alpha Card"` + "`",
			"`" + tr(lang, "operator-checklist-text") + `:"Release review"` + "`",
			"`" + tr(lang, "operator-attachment-text") + `:"release notes.pdf"` + "`",
			"`" + tr(lang, "operator-customfield") + `:"Release candidate"` + "`",
		},
	}
	for _, key := range []string{
		msg("globalSearch-instructions-operator-board"), msg("globalSearch-instructions-operator-list"),
		msg("globalSearch-instructions-operator-swimlane"), msg("globalSearch-instructions-operator-org"),
		msg("globalSearch-instructions-operator-team"), msg("globalSearch-instructions-operator-status"),
		msg("globalSearch-instructions-status-archived"), msg("globalSearch-instructions-status-all"),
		msg("globalSearch-instructions-status-ended"), msg("globalSearch-instructions-status-public"),
		msg("globalSearch-instructions-status-private"), msg("globalSearch-instructions-operator-has"), msg("globalSearch-instructions-operator-comment"), msg("globalSearch-instructions-operator-label"),
		msg("globalSearch-instructions-operator-hash"), msg("globalSearch-instructions-operator-user"),
		msg("globalSearch-instructions-operator-at"), msg("globalSearch-instructions-operator-member"),
		msg("globalSearch-instructions-operator-assignee"), msg("globalSearch-instructions-operator-creator"), msg("globalSearch-instructions-operator-limit"), msg("globalSearch-instructions-operator-sort"), msg("globalSearch-instructions-operator-number"), msg("globalSearch-instructions-operator-due"), msg("globalSearch-instructions-operator-created"),
		msg("globalSearch-instructions-operator-modified"),
	} {
		help.Operators = append(help.Operators, instruction(key))
	}
	help.Operators = append(help.Operators, "`"+tr(lang, "operator-status")+":"+tr(lang, "predicate-open")+"`")
	for _, key := range []string{
		msg("globalSearch-instructions-notes-1"), msg("globalSearch-instructions-notes-2"),
		msg("globalSearch-instructions-notes-3"), msg("globalSearch-instructions-notes-3-2"),
		msg("globalSearch-instructions-notes-4"), msg("globalSearch-instructions-notes-5"),
	} {
		help.Notes = append(help.Notes, instruction(key))
	}
	var debugExamples []string
	for _, mode := range globalSearchDebugModes {
		debugExamples = append(debugExamples, "`"+tr(lang, "operator-debug")+":"+tr(lang, mode.key)+"`")
	}
	help.Operators = append(help.Operators, strings.Join(debugExamples, ", "))
	return help
}
