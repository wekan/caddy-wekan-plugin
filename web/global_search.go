package web

import (
	"context"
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
		cards, err := s.globalSearchCards(ctx, u, boards, query, skip, pageSize+1)
		if err != nil {
			http.Error(w, "Search unavailable", http.StatusInternalServerError)
			return
		}
		results = s.globalSearchResults(r, u, boards, cards)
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
		"Title": tr(lang, "globalSearch-title"), "User": u, "Query": term, "Instructions": globalSearchInstructions(lang), "Page": page, "Results": results, "Previous": previous, "Next": next,
	})
}

func (s *Server) globalSearchCards(ctx context.Context, u *User, boards []Board, query globalSearchQuery, skip, limit int64) ([]Card, error) {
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
		selector := s.searchCardsSelector(ctx, &board, u, query.text)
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
		SetProjection(bson.M{"title": 1, "listId": 1, "swimlaneId": 1, "boardId": 1}).
		SetSort(order).SetLimit(limit))
	if err != nil {
		return nil, err
	}
	var cards []Card
	err = cursor.All(ctx, &cards)
	return cards, err
}

func (s *Server) globalSearchResults(r *http.Request, u *User, boards []Board, cards []Card) []globalSearchResult {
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
		lists, loaded := listsByBoard[board.ID]
		if !loaded {
			if board.Writable(u, "write", nil) {
				lists, _ = s.boardPlaces(r, board.ID)
			}
			listsByBoard[board.ID] = lists
		}
		link := "/b/" + url.PathEscape(board.ID) + "/" + url.PathEscape(board.Slug) + "/" + url.PathEscape(card.ID)
		result := globalSearchResult{Card: card, URL: link, BoardTitle: board.Title}
		if len(lists) > 1 {
			result.Lists = lists
		}
		results = append(results, result)
	}
	return results
}

func globalSearchInstructions(lang string) []string {
	replacements := []string{
		"__operator_limit__", tr(lang, "operator-limit"),
		"__operator_sort__", tr(lang, "operator-sort"),
		"has:-due", tr(lang, "operator-has") + ":-" + tr(lang, "predicate-due"),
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
	expand := strings.NewReplacer(replacements...)
	instructions := []string{
		"`" + tr(lang, "operator-title") + `:"Alpha Card"` + "`",
		"`" + tr(lang, "operator-description") + `:"Alpha Card"` + "`",
		"`" + tr(lang, "operator-checklist-text") + `:"Release review"` + "`",
		"`" + tr(lang, "operator-attachment-text") + `:"release notes.pdf"` + "`",
		"`" + tr(lang, "operator-customfield") + `:"Release candidate"` + "`",
	}
	for _, key := range []string{
		msg("globalSearch-instructions-operator-board"), msg("globalSearch-instructions-operator-list"),
		msg("globalSearch-instructions-operator-swimlane"), msg("globalSearch-instructions-operator-has"), msg("globalSearch-instructions-operator-comment"), msg("globalSearch-instructions-operator-label"),
		msg("globalSearch-instructions-operator-hash"), msg("globalSearch-instructions-operator-user"),
		msg("globalSearch-instructions-operator-at"), msg("globalSearch-instructions-operator-member"),
		msg("globalSearch-instructions-operator-assignee"), msg("globalSearch-instructions-operator-creator"), msg("globalSearch-instructions-operator-limit"), msg("globalSearch-instructions-operator-sort"), msg("globalSearch-instructions-operator-number"), msg("globalSearch-instructions-operator-due"), msg("globalSearch-instructions-operator-created"),
		msg("globalSearch-instructions-operator-modified"), msg("globalSearch-instructions-notes-3-2"),
		msg("globalSearch-instructions-notes-4"), msg("globalSearch-instructions-notes-5"),
	} {
		instructions = append(instructions, expand.Replace(tr(lang, key)))
	}
	return instructions
}
