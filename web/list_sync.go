package web

import (
	"net/http"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Invalidate the credential pointer in the same write that removes the source.
// The credential sweeper can reclaim the detached version independently.
func (s *Server) stopListSync(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil || b.Archived || !b.AdminOf(u.ID) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	id, revision := r.PostFormValue("list"), r.PostFormValue("revision")
	if id == "" || revision == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	filter := bson.M{"_id": eq(id), "boardId": eq(b.ID), "syncRevision": eq(revision),
		"archived": bson.M{"$ne": true}, "syncSource.type": bson.M{"$exists": true}}
	change := bson.M{"$unset": bson.M{"syncSource": ""}, "$set": bson.M{"syncRevision": randomID()}}
	result, err := s.db.Collection("lists").UpdateOne(r.Context(), filter, change)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if result.MatchedCount != 1 {
		w.WriteHeader(http.StatusConflict)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	w.WriteHeader(http.StatusNoContent)
}
