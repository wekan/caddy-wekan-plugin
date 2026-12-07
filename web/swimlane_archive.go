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

type swimlaneArchiveSelection struct {
	Cards []string `bson:"cards"`
	Lists []string `bson:"lists"`
}

type swimlaneArchiveReplay struct {
	key       string
	selection swimlaneArchiveSelection
}

// Claim the operation on the lane before changing children. FerretDB can
// resume an interrupted cascade using the same batch and archive timestamp.
func (s *Server) changeSwimlaneArchive(ctx context.Context, userID, boardID, id string, archive bool) error {
	return s.runSwimlaneArchive(ctx, userID, boardID, id, archive, nil)
}

func (s *Server) runSwimlaneArchive(ctx context.Context, userID, boardID, id string, archive bool, replay *swimlaneArchiveReplay) error {
	s.swimlaneArchiveMu.Lock()
	defer s.swimlaneArchiveMu.Unlock()

	lanes := s.db.Collection("swimlanes")
	scope := bson.M{"_id": eq(id), "boardId": eq(boardID), "deletedAt": nil}
	var lane struct {
		Type      string                    `bson:"type"`
		Archived  bool                      `bson:"archived"`
		Pending   string                    `bson:"swimlaneArchivePending"`
		Batch     string                    `bson:"swimlaneArchiveBatch"`
		At        time.Time                 `bson:"swimlaneArchiveTime"`
		Selection *swimlaneArchiveSelection `bson:"swimlaneArchiveSelection"`
		Replay    string                    `bson:"swimlaneArchiveReplay"`
	}
	if err := lanes.FindOne(ctx, scope).Decode(&lane); err != nil {
		return err
	}
	operation, kind := "restore", "restoredSwimlane"
	if archive {
		operation, kind = "archive", "archivedSwimlane"
	}
	replayKey := ""
	if replay != nil {
		replayKey = replay.key
	}
	if lane.Pending != "" && (lane.Pending != operation || lane.Replay != replayKey) {
		return errSwimlaneArchiveConflict
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if lane.Pending == "" {
		if lane.Archived == archive {
			if replay != nil {
				return errSwimlaneArchiveConflict
			}
			return nil
		}
		if archive {
			lane.Batch, lane.At = randomID(), now
		}
		selection, err := s.swimlaneArchiveChildren(ctx, boardID, id, lane.Type, lane.Batch, lane.At, archive)
		if err != nil {
			return err
		}
		if replay != nil {
			for _, group := range [][2][]string{{selection.Cards, replay.selection.Cards}, {selection.Lists, replay.selection.Lists}} {
				if !archive && len(group[0]) != len(group[1]) {
					return errSwimlaneArchiveConflict
				}
				eligible := make(map[string]bool, len(group[0]))
				for _, id := range group[0] {
					eligible[id] = true
				}
				for _, id := range group[1] {
					if !eligible[id] {
						return errSwimlaneArchiveConflict
					}
				}
			}
			selection = replay.selection
		}
		lane.Selection = &selection
		claim := bson.M{"_id": eq(id), "boardId": eq(boardID), "deletedAt": nil,
			"archived": bson.M{"$ne": archive}, "swimlaneArchivePending": nil}
		res, err := lanes.UpdateOne(ctx, claim, bson.M{"$set": bson.M{
			"swimlaneArchivePending": operation, "swimlaneArchiveBatch": lane.Batch, "swimlaneArchiveTime": lane.At,
			"swimlaneArchiveSelection": lane.Selection, "swimlaneArchiveReplay": replayKey,
		}})
		if err != nil {
			return err
		}
		if res.MatchedCount == 0 {
			return errSwimlaneArchiveConflict
		}
	}
	if lane.Batch != "" {
		if err := s.changeSwimlaneChildrenArchive(ctx, boardID, id, lane.Type, lane.Batch, lane.At, now, archive, lane.Selection); err != nil {
			return err
		}
	}
	scope["swimlaneArchivePending"] = operation
	scope["swimlaneArchiveBatch"] = lane.Batch
	update := archiveStateUpdate(archive, now)
	unset := bson.M{"swimlaneArchivePending": "", "swimlaneArchiveSelection": "", "swimlaneArchiveReplay": ""}
	if archive {
		asM(update["$set"])["archivedAt"] = lane.At
	} else {
		unset["archivedAt"], unset["swimlaneArchiveTime"], unset["swimlaneArchiveBatch"] = "", "", ""
	}
	update["$unset"] = unset
	res, err := lanes.UpdateOne(ctx, scope, update)
	if err == nil && res.ModifiedCount > 0 && replay == nil {
		if lane.Selection != nil {
			s.recordHistory(ctx, historyChange{BoardID: boardID, SwimlaneID: id, EntityType: "swimlane",
				EntityID: id, Group: "lifecycle", ChangeType: "edited", UserID: userID,
				PreviousContent: bson.M{"field": "archived", "value": !archive},
				NewContent: bson.M{"field": "archived", "value": archive,
					"swimlaneArchiveCards": lane.Selection.Cards, "swimlaneArchiveLists": lane.Selection.Lists}})
		}
		s.activity(ctx, userID, kind, bson.M{"boardId": boardID, "swimlaneId": id}) // document, not a filter
	}
	return err
}

func swimlaneChildArchiveScope(boardID, laneID, collection, batch string, at time.Time, archive bool) bson.M {
	scope := bson.M{"boardId": eq(boardID), "deletedAt": nil, "archived": bson.M{"$ne": archive}}
	if collection == "cards" {
		scope["swimlaneId"] = eq(laneID)
	} else {
		scope["$or"] = bson.A{bson.M{"swimlaneId": eq(laneID)}, bson.M{"swimlaneId": eq("")}, bson.M{"swimlaneId": bson.M{"$eq": nil}}}
	}
	if !archive {
		scope["swimlaneArchiveBatch"], scope["archivedAt"] = batch, at
	}
	return scope
}

func (s *Server) swimlaneArchiveChildren(ctx context.Context, boardID, laneID, laneType, batch string, at time.Time, archive bool) (swimlaneArchiveSelection, error) {
	out := swimlaneArchiveSelection{Cards: []string{}, Lists: []string{}}
	if !archive && batch == "" {
		return out, nil
	}
	for _, group := range []struct {
		collection string
		ids        *[]string
	}{{"cards", &out.Cards}, {"lists", &out.Lists}} {
		if group.collection == "lists" && laneType != "template-swimlane" {
			continue
		}
		cur, err := s.db.Collection(group.collection).Find(ctx, swimlaneChildArchiveScope(boardID, laneID, group.collection, batch, at, archive))
		if err != nil {
			return out, err
		}
		var docs []struct {
			ID string `bson:"_id"`
		}
		if err := cur.All(ctx, &docs); err != nil {
			return out, err
		}
		for _, doc := range docs {
			*group.ids = append(*group.ids, doc.ID)
		}
	}
	return out, nil
}

func (s *Server) changeSwimlaneChildrenArchive(ctx context.Context, boardID, laneID, laneType, batch string, at, now time.Time, archive bool, selection *swimlaneArchiveSelection) error {
	update := archiveStateUpdate(archive, now)
	if archive {
		asM(update["$set"])["archivedAt"] = at
		asM(update["$set"])["swimlaneArchiveBatch"] = batch
	} else {
		asM(update["$unset"])["swimlaneArchiveBatch"] = ""
	}
	for _, group := range []string{"cards", "lists"} {
		if group == "lists" && laneType != "template-swimlane" {
			continue
		}
		scope := swimlaneChildArchiveScope(boardID, laneID, group, batch, at, archive)
		var ids []string
		if selection != nil {
			ids = selection.Cards
			if group == "lists" {
				ids = selection.Lists
			}
			if len(ids) == 0 {
				continue
			}
			scope["_id"] = bson.M{"$in": ids}
		}
		coll := s.db.Collection(group)
		if _, err := coll.UpdateMany(ctx, scope, update); err != nil {
			return err
		}
		if selection != nil {
			finished := swimlaneChildArchiveScope(boardID, laneID, group, batch, at, true)
			finished["_id"], finished["archived"] = scope["_id"], archive
			if archive {
				finished["swimlaneArchiveBatch"], finished["archivedAt"] = batch, at
			}
			n, err := coll.CountDocuments(ctx, finished)
			if err != nil {
				return err
			}
			if n != int64(len(ids)) {
				return errSwimlaneArchiveConflict
			}
		}
	}
	return nil
}
