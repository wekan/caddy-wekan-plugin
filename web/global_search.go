package web

import (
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
		for _, board := range boards {
			filters, matches, err := s.globalSearchPlaceFilters(ctx, board, query)
			if err != nil {
				http.Error(w, "Search unavailable", http.StatusInternalServerError)
				return
			}
			if !matches {
				continue
			}
			selector := s.searchCardsSelector(ctx, &board, u, query.text)
			if len(filters) > 0 {
				selector["$and"] = filters
			}
			cardsCollection := s.db.Collection("cards")
			if skip > 0 {
				count, err := cardsCollection.CountDocuments(ctx, selector)
				if err != nil {
					http.Error(w, "Search unavailable", http.StatusInternalServerError)
					return
				}
				if skip >= count {
					skip -= count
					continue
				}
			}
			cur, err := cardsCollection.Find(ctx, selector, options.Find().SetSkip(skip).
				SetProjection(bson.M{"title": 1, "listId": 1, "swimlaneId": 1}).
				SetSort(bson.D{{Key: "sort", Value: 1}, {Key: "_id", Value: 1}}).
				SetLimit(pageSize+1-int64(len(results))))
			var cards []Card
			if err != nil || cur.All(ctx, &cards) != nil {
				http.Error(w, "Search unavailable", http.StatusInternalServerError)
				return
			}
			var lists []placeOption
			if len(cards) != 0 && board.Writable(u, "write", nil) {
				lists, _ = s.boardPlaces(r, board.ID)
			}
			for _, card := range cards {
				card.BoardID = board.ID
				link := "/b/" + url.PathEscape(board.ID) + "/" + url.PathEscape(board.Slug) + "/" + url.PathEscape(card.ID)
				result := globalSearchResult{Card: card, URL: link, BoardTitle: board.Title}
				if len(lists) > 1 {
					result.Lists = lists
				}
				results = append(results, result)
			}
			skip = 0
			if int64(len(results)) > pageSize {
				break
			}
		}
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

func globalSearchInstructions(lang string) []string {
	replacements := []string{"__operator_limit__", tr(lang, "operator-limit")}
	for _, op := range globalSearchOperators {
		replacements = append(replacements, "__operator_"+op.name+"__", tr(lang, op.key))
	}
	for _, place := range globalSearchPlaces {
		replacements = append(replacements, "__operator_"+place.name+"__", tr(lang, place.key))
	}
	for _, period := range globalSearchPeriods {
		replacements = append(replacements, "__predicate_"+period.name+"__", tr(lang, period.key))
	}
	expand := strings.NewReplacer(replacements...)
	instructions := []string{
		"`" + tr(lang, "operator-title") + `:"Alpha Card"` + "`",
		"`" + tr(lang, "operator-description") + `:"Alpha Card"` + "`",
	}
	for _, key := range []string{
		msg("globalSearch-instructions-operator-board"), msg("globalSearch-instructions-operator-list"),
		msg("globalSearch-instructions-operator-swimlane"), msg("globalSearch-instructions-operator-limit"), msg("globalSearch-instructions-operator-number"), msg("globalSearch-instructions-operator-due"), msg("globalSearch-instructions-operator-created"),
		msg("globalSearch-instructions-operator-modified"), msg("globalSearch-instructions-notes-3-2"),
		msg("globalSearch-instructions-notes-4"), msg("globalSearch-instructions-notes-5"),
	} {
		instructions = append(instructions, expand.Replace(tr(lang, key)))
	}
	return instructions
}
