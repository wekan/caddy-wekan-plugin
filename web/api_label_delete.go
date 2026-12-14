package web

import (
	"net/http"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Server) apiDeleteLabel(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardAdmin(w, r, u)
	if b == nil {
		return
	}
	doc := s.boardDoc(r, b)
	if doc == nil {
		apiError(w, http.StatusNotFound, "Board not found")
		return
	}
	if !checkRESTRevision(w, r, doc) {
		return
	}
	id := r.PathValue("label")
	labels, _ := doc["labels"].(bson.A)
	index := -1
	var label map[string]any
	for i, raw := range labels {
		candidate, _ := plain(raw).(map[string]any)
		if candidate["_id"] == id {
			index, label = i, candidate
			break
		}
	}
	if index < 0 {
		apiError(w, http.StatusNotFound, "Label not found on this board")
		return
	}

	ctx := r.Context()
	cards := s.db.Collection("cards")
	cardScope := bson.M{"boardId": eq(b.ID), "labelIds": eq(id)}
	cursor, err := cards.Find(ctx, cardScope, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetProjection(bson.M{"_id": 1}))
	if err != nil {
		apiError(w, http.StatusInternalServerError, "Could not read label assignments")
		return
	}
	var assignments []struct {
		ID string `bson:"_id"`
	}
	if err := cursor.All(ctx, &assignments); err != nil {
		apiError(w, http.StatusInternalServerError, "Could not read label assignments")
		return
	}
	cardIDs := make([]string, 0, len(assignments))
	for _, card := range assignments {
		cardIDs = append(cardIDs, card.ID)
	}
	res, err := s.db.Collection("boards").UpdateOne(ctx, restRevisionScope(doc, bson.M{"labels": nil}),
		bson.M{"$pull": bson.M{"labels": bson.M{"_id": eq(id)}}})
	if err != nil {
		apiError(w, http.StatusInternalServerError, "Could not delete label")
		return
	}
	if res.MatchedCount != 1 {
		apiError(w, http.StatusPreconditionFailed, "Revision no longer matches")
		return
	}
	if _, err := cards.UpdateMany(ctx, cardScope, bson.M{"$pull": bson.M{"labelIds": id}}); err != nil {
		apiError(w, http.StatusInternalServerError, "Could not clear label assignments")
		return
	}
	s.recordHistory(ctx, historyChange{
		BoardID: b.ID, EntityType: "board", EntityID: id, Group: "labels", ChangeType: "removed", UserID: u.ID, Source: "rest",
		PreviousContent: bson.M{"label": label, "index": index, "cardIds": cardIDs},
	})
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, bson.M{"_id": id}) // document, not a filter
}
