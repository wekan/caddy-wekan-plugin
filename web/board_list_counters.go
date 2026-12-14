package web

import (
	"net/http"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func (s *Server) saveBoardListCounters(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	board, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil || !board.AdminOf(u.ID) {
		http.Error(w, "board administration required", http.StatusForbidden)
		return
	}
	filter := bson.M{"_id": eq(board.ID), "archived": false, "members": bson.M{"$elemMatch": bson.M{
		"userId": u.ID, "isActive": true, "isAdmin": true,
	}}}
	update := bson.M{"$set": bson.M{"allowsCardCounterList": r.FormValue("enabled") == "true"}}
	result, err := s.db.Collection("boards").UpdateOne(ctx, filter, update)
	if err != nil {
		http.Error(w, "could not save", http.StatusInternalServerError)
		return
	}
	if result.MatchedCount != 1 {
		http.Error(w, "board administration required", http.StatusForbidden)
		return
	}
	s.hub.publishFrom(board.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+board.ID+"/"+board.Slug, http.StatusSeeOther)
}
