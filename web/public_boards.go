package web

import (
	"encoding/json"
	"net/http"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Server) publicBoards(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	w.Header().Set("Cache-Control", "private, no-store")
	q := r.URL.Query().Get("q")
	boards := []Board{}
	if !s.tableSetting(ctx, "tableVisibilityMode-allowPrivateOnly") {
		permissions := bson.A{"public"}
		if u != nil {
			permissions = append(permissions, "instance")
		}
		cur, err := s.db.Collection("boards").Find(ctx, bson.M{"permission": bson.M{"$in": permissions}, "archived": false, "type": "board"}, options.Find().SetProjection(bson.M{"title": 1, "slug": 1}).SetSort(bson.D{{Key: "title", Value: 1}}))
		if err != nil {
			http.Error(w, "Search unavailable", 500)
			return
		}
		defer cur.Close(ctx)
		needle := strings.ToLower(q)
		for cur.Next(ctx) {
			var b Board
			if cur.Decode(&b) != nil {
				http.Error(w, "Search unavailable", 500)
				return
			}
			if len(b.Title) >= 2 && strings.HasPrefix(b.Title, "^") && strings.HasSuffix(b.Title, "^") {
				continue
			}
			if strings.Contains(strings.ToLower(b.Title), needle) {
				boards = append(boards, b)
			}
		}
		if cur.Err() != nil {
			http.Error(w, "Search unavailable", 500)
			return
		}
	}
	if r.URL.Path == "/_public-count" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(len(boards))
		return
	}
	s.render(w, r, "public", 200, map[string]any{"Title": tr(languageOf(r, u).Tag, "public-boards"), "User": u, "Boards": boards, "Query": q})
}

// Only return identifiers. Use the same card scope as board search.
func (s *Server) boardSnapshot(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	w.Header().Set("Cache-Control", "private, no-store")
	b, err := s.boardFor(ctx, r.URL.Query().Get("id"), u)
	if err != nil || b.Archived || (u == nil && b.Permission != "public") || ((b.Permission == "public" || b.Permission == "instance") && s.tableSetting(ctx, "tableVisibilityMode-allowPrivateOnly")) {
		http.NotFound(w, r)
		return
	}
	cur, err := s.db.Collection("cards").Find(ctx, s.searchCardsSelector(ctx, b, u, ""), options.Find().SetProjection(bson.M{"_id": 1}))
	var cards []struct {
		ID string `bson:"_id" json:"_id"`
	}
	if err != nil || cur.All(ctx, &cards) != nil {
		http.Error(w, "Board unavailable", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"_id": b.ID, "cards": cards})
}
