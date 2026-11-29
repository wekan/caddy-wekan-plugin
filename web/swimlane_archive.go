package web

import (
	"context"
	"errors"
	"net/http"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

var errSwimlaneArchiveConflict = errors.New("another swimlane archive operation is pending")

func (s *Server) archiveSwimlanePage(w http.ResponseWriter, r *http.Request, u *User) {
	if b := s.editableBoard(w, r, u); b != nil {
		s.swimlaneArchiveResponse(w, r, u, b, r.PostFormValue("lane"), true)
	}
}

func (s *Server) swimlaneArchiveResponse(w http.ResponseWriter, r *http.Request, u *User, b *Board, id string, archive bool) {
	if !validID(id) {
		http.NotFound(w, r)
		return
	}
	switch err := s.changeSwimlaneArchive(r.Context(), u.ID, b.ID, id, archive); {
	case errors.Is(err, mongo.ErrNoDocuments):
		http.NotFound(w, r)
	case errors.Is(err, errSwimlaneArchiveConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	case err != nil:
		http.Error(w, "Could not change swimlane archive state", http.StatusInternalServerError)
	default:
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
	}
}

// Claim the operation on the lane before changing children. FerretDB can
// resume an interrupted cascade using the same batch and archive timestamp.
func (s *Server) changeSwimlaneArchive(ctx context.Context, userID, boardID, id string, archive bool) error {
	s.swimlaneArchiveMu.Lock()
	defer s.swimlaneArchiveMu.Unlock()

	lanes := s.db.Collection("swimlanes")
	scope := bson.M{"_id": eq(id), "boardId": eq(boardID), "deletedAt": nil}
	var lane struct {
		Type     string    `bson:"type"`
		Archived bool      `bson:"archived"`
		Pending  string    `bson:"swimlaneArchivePending"`
		Batch    string    `bson:"swimlaneArchiveBatch"`
		At       time.Time `bson:"swimlaneArchiveTime"`
	}
	if err := lanes.FindOne(ctx, scope).Decode(&lane); err != nil {
		return err
	}
	operation, kind := "restore", "restoredSwimlane"
	if archive {
		operation, kind = "archive", "archivedSwimlane"
	}
	if lane.Pending != "" && lane.Pending != operation {
		return errSwimlaneArchiveConflict
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if lane.Pending == "" {
		if lane.Archived == archive {
			return nil
		}
		if archive {
			lane.Batch, lane.At = randomID(), now
		}
		claim := bson.M{"_id": scope["_id"], "boardId": scope["boardId"], "deletedAt": nil,
			"archived": bson.M{"$ne": archive}, "swimlaneArchivePending": nil}
		res, err := lanes.UpdateOne(ctx, claim, bson.M{"$set": bson.M{
			"swimlaneArchivePending": operation, "swimlaneArchiveBatch": lane.Batch, "swimlaneArchiveTime": lane.At,
		}})
		if err != nil {
			return err
		}
		if res.MatchedCount == 0 {
			return errSwimlaneArchiveConflict
		}
	}
	if lane.Batch != "" {
		if err := s.changeSwimlaneChildrenArchive(ctx, boardID, id, lane.Type, lane.Batch, lane.At, now, archive); err != nil {
			return err
		}
	}
	scope["swimlaneArchivePending"] = operation
	scope["swimlaneArchiveBatch"] = lane.Batch
	update := archiveStateUpdate(archive, now)
	unset := bson.M{"swimlaneArchivePending": ""}
	if archive {
		update["$set"].(bson.M)["archivedAt"] = lane.At
	} else {
		unset["archivedAt"], unset["swimlaneArchiveTime"], unset["swimlaneArchiveBatch"] = "", "", ""
	}
	update["$unset"] = unset
	res, err := lanes.UpdateOne(ctx, scope, update)
	if err == nil && res.ModifiedCount > 0 {
		s.activity(ctx, userID, kind, bson.M{"boardId": boardID, "swimlaneId": id})
	}
	return err
}

func (s *Server) changeSwimlaneChildrenArchive(ctx context.Context, boardID, laneID, laneType, batch string, at, now time.Time, archive bool) error {
	update := archiveStateUpdate(archive, now)
	scope := bson.M{"boardId": eq(boardID), "deletedAt": nil, "swimlaneId": eq(laneID), "archived": bson.M{"$ne": archive}}
	if archive {
		update["$set"].(bson.M)["archivedAt"] = at
		update["$set"].(bson.M)["swimlaneArchiveBatch"] = batch
	} else {
		scope["swimlaneArchiveBatch"] = batch
		scope["archivedAt"] = at
		update["$unset"].(bson.M)["swimlaneArchiveBatch"] = ""
	}
	if _, err := s.db.Collection("cards").UpdateMany(ctx, scope, update); err != nil {
		return err
	}
	if laneType == "template-swimlane" {
		delete(scope, "swimlaneId")
		scope["$or"] = bson.A{bson.M{"swimlaneId": eq(laneID)}, bson.M{"swimlaneId": ""}, bson.M{"swimlaneId": nil}}
		_, err := s.db.Collection("lists").UpdateMany(ctx, scope, update)
		return err
	}
	return nil
}
