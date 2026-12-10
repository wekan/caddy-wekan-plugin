package web

import (
	"context"
	"regexp"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Server) globalSearchBoardsByGroup(ctx context.Context, boards []Board, query globalSearchQuery) ([]Board, error) {
	for i, values := range query.scopedValues {
		group := globalSearchScopedOperators[i].name
		if len(boards) == 0 || len(values) == 0 || (group != "org" && group != "team") {
			continue
		}
		names := make(bson.A, 0, len(values)*2)
		for _, value := range values {
			pattern := bson.Regex{Pattern: queryText("^" + regexp.QuoteMeta(value) + "$"), Options: "i"}
			names = append(names, bson.M{group + "ShortName": pattern}, bson.M{group + "DisplayName": pattern})
		}
		cur, err := s.db.Collection(group).Find(ctx, bson.M{"$or": names}, options.Find().SetProjection(bson.M{"_id": 1}))
		if err != nil {
			return nil, err
		}
		var groups []struct {
			ID string `bson:"_id"`
		}
		if err := cur.All(ctx, &groups); err != nil {
			return nil, err
		}
		ids := make(map[string]bool, len(groups))
		for _, group := range groups {
			ids[group.ID] = true
		}
		matches := func(id, name string) bool {
			return ids[id] || slices.Contains(values, id) ||
				slices.ContainsFunc(values, func(value string) bool { return strings.EqualFold(value, name) })
		}
		boards = slices.DeleteFunc(boards, func(board Board) bool {
			if group == "team" {
				return !slices.ContainsFunc(board.Teams, func(team boardTeam) bool {
					return team.IsActive && matches(team.TeamID, team.TeamDisplayName)
				})
			}
			return !slices.ContainsFunc(board.Orgs, func(org boardOrg) bool {
				return org.IsActive && matches(org.OrgID, org.OrgDisplayName)
			})
		})
	}
	return boards, nil
}
