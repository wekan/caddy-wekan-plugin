package web

import (
	"net/http"
	"net/url"
	"strconv"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type globalSearchResult struct {
	Card
	URL, BoardTitle string
	Lists           []placeOption
}

func (s *Server) globalSearch(w http.ResponseWriter, r *http.Request, u *User) {
	const pageSize = 50
	ctx := r.Context()
	term := boardSearchText(r.URL.Query().Get("q"))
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
			selector := s.searchCardsSelector(ctx, &board, u, term)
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
				SetLimit(int64(pageSize+1-len(results))))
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
			if len(results) > pageSize {
				break
			}
		}
	}
	var previous, next int64
	if term != "" && page > 1 {
		previous = page - 1
	}
	if len(results) > pageSize {
		next = page + 1
		results = results[:pageSize]
	}
	w.Header().Set("Cache-Control", "private, no-store")
	s.render(w, r, "global_search", http.StatusOK, map[string]any{
		"Title": tr(languageOf(r, u).Tag, "globalSearch-title"), "User": u, "Query": term, "Page": page, "Results": results, "Previous": previous, "Next": next,
	})
}
