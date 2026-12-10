package web

import (
	"context"
	"slices"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type globalSearchArchive struct {
	lists, swimlanes []string
}

func (s *Server) globalSearchArchiveOf(ctx context.Context, boardID string) (globalSearchArchive, error) {
	var archive globalSearchArchive
	for _, part := range []struct {
		collection string
		ids        *[]string
	}{{"lists", &archive.lists}, {"swimlanes", &archive.swimlanes}} {
		cur, err := s.db.Collection(part.collection).Find(ctx, bson.M{"boardId": eq(boardID), "archived": true},
			options.Find().SetProjection(bson.M{"_id": 1}))
		if err != nil {
			return archive, err
		}
		var rows []struct {
			ID string `bson:"_id"`
		}
		if err := cur.All(ctx, &rows); err != nil {
			return archive, err
		}
		for _, row := range rows {
			*part.ids = append(*part.ids, row.ID)
		}
	}
	return archive, nil
}

func (archive globalSearchArchive) matches(board *Board, card Card) bool {
	return board.Archived || card.Archived || slices.Contains(archive.lists, card.ListID) ||
		slices.Contains(archive.swimlanes, card.SwimlaneID)
}

func (query globalSearchQuery) statusFilters(board Board, archive globalSearchArchive) (bson.A, bool) {
	has := func(status string) bool { return slices.Contains(query.statuses, status) }
	public := board.Permission == "public"
	private := board.Permission == "" || board.Permission == "private"
	if (has("public") || has("private")) && !(has("public") && public || has("private") && private) {
		return nil, false
	}
	var out bson.A
	if has("open") != has("ended") {
		ended := bson.M{"endAt": bson.M{"$exists": true, "$nin": bson.A{nil, ""}}}
		if has("ended") {
			out = append(out, ended)
		} else {
			out = append(out, bson.M{"$nor": bson.A{ended}})
		}
	}
	if has("all") || board.Archived {
		return out, true
	}

	archived := bson.A{bson.M{"archived": true}}
	for _, container := range []struct {
		field string
		ids   []string
	}{{"listId", archive.lists}, {"swimlaneId", archive.swimlanes}} {
		if len(container.ids) == 0 {
			continue
		}
		ids := make(bson.A, 0, len(container.ids))
		for _, id := range container.ids {
			ids = append(ids, id)
		}
		archived = append(archived, bson.M{container.field: dbIn(ids)})
	}
	if has("archived") {
		return append(out, bson.M{"$or": archived}), true
	}
	return append(out, bson.M{"$nor": archived}), true
}
