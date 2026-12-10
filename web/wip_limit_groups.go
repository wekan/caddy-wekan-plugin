package web

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type wipLimitGroup struct {
	ID      string   `bson:"_id"`
	Name    string   `bson:"name"`
	Limit   float64  `bson:"limit"`
	ListIDs []string `bson:"listIds"`
	Enabled *bool    `bson:"enabled"`
}

func (g wipLimitGroup) Includes(id string) bool {
	for _, listID := range g.ListIDs {
		if listID == id {
			return true
		}
	}
	return false
}
func (g wipLimitGroup) Disabled() bool { return g.Enabled != nil && !*g.Enabled }

type wipGroupBadge struct {
	Name     string
	Count    int
	Limit    float64
	Exceeded bool
}

func annotateWipGroupBadges(board *Board, viewer *User, lanes []lane) {
	if len(board.WipLimitGroups) == 0 {
		return
	}
	active := map[string]bool{}
	cards := map[string]map[string]bool{}
	restricted := viewer != nil && !viewer.IsAdmin && assignedOnlyOn(board, viewer)
	for _, lane := range lanes {
		for _, list := range lane.Lists {
			active[list.ID] = true
			if cards[list.ID] == nil {
				cards[list.ID] = map[string]bool{}
			}
			for _, card := range list.Cards {
				if !restricted || slices.Contains(card.Assignees, viewer.ID) {
					cards[list.ID][card.ID] = true
				}
			}
		}
	}
	badges := map[string][]wipGroupBadge{}
	for _, group := range board.WipLimitGroups {
		if group.Disabled() || group.Limit <= 0 {
			continue
		}
		count := 0
		members := map[string]bool{}
		for _, id := range group.ListIDs {
			if active[id] && !members[id] {
				members[id] = true
				count += len(cards[id])
			}
		}
		for id := range members {
			badges[id] = append(badges[id], wipGroupBadge{group.Name, count, group.Limit, float64(count) > group.Limit})
		}
	}
	for i := range lanes {
		for j := range lanes[i].Lists {
			list := &lanes[i].Lists[j]
			list.WipGroups = badges[list.ID]
			list.WipExceeded = slices.ContainsFunc(list.WipGroups, func(badge wipGroupBadge) bool { return badge.Exceeded })
		}
	}
}

func (s *Server) methodWipLimitGroup(action string) methodFunc {
	return func(r *http.Request, u *User, args []json.RawMessage) (any, error) {
		invalid := &methodError{"match-error", "Invalid WIP limit group arguments"}
		if (action == "remove" && len(args) != 2) || (action != "remove" && len(args) != 3) {
			return nil, invalid
		}
		boardID, err := stringArg(args, 0)
		if err != nil || !validID(boardID) {
			return nil, invalid
		}
		var groupID string
		if json.Unmarshal(args[1], &groupID) != nil || (action != "add" && !validID(groupID)) {
			return nil, invalid
		}

		ctx := r.Context()
		boards := s.db.Collection("boards")
		filter := bson.M{"_id": eq(boardID), "archived": bson.M{"$ne": true}, "members": bson.M{"$elemMatch": bson.M{
			"userId": eq(u.ID), "isActive": true, "isAdmin": true,
		}}}
		var stored bson.M
		if err := boards.FindOne(ctx, filter).Decode(&stored); err != nil {
			return nil, &methodError{"not-authorized", "Board administration required"}
		}
		fields := map[string]any{}
		if action != "remove" && (json.Unmarshal(args[2], &fields) != nil || fields == nil) {
			return nil, invalid
		}
		if action == "add" && (fields["listIds"] == nil || fields["limit"] == nil) {
			return nil, invalid
		}
		for key, val := range fields {
			switch key {
			case "name":
				name, ok := val.(string)
				if !ok || strings.ContainsRune(name, 0) {
					return nil, invalid
				}
			case "enabled":
				if _, ok := val.(bool); !ok {
					return nil, invalid
				}
			case "limit":
				if limit, ok := val.(float64); !ok || limit < 1 {
					return nil, &methodError{"invalid-limit", "Expected a limit of at least one"}
				}
			case "listIds":
				badLists := &methodError{"invalid-lists", "Select at least two distinct active lists on this board"}
				values, ok := val.([]any)
				if !ok || len(values) < 2 {
					return nil, badLists
				}
				ids := make([]string, 0, len(values))
				seen := map[string]bool{}
				for _, value := range values {
					id, ok := value.(string)
					if !ok || !validID(id) || seen[id] {
						return nil, badLists
					}
					seen[id] = true
					ids = append(ids, id)
				}
				count, err := s.db.Collection("lists").CountDocuments(ctx, bson.M{"_id": bson.M{"$in": ids},
					"boardId": eq(boardID), "archived": bson.M{"$ne": true}, "deletedAt": nil})
				if err != nil {
					return nil, err
				}
				if count != int64(len(ids)) {
					return nil, badLists
				}
			default:
				return nil, invalid
			}
		}

		current := stored["wipLimitGroups"]
		groups, _ := plain(current).([]any)
		index := -1
		for i, entry := range groups {
			if group, ok := entry.(map[string]any); ok && docString(group, "_id") == groupID {
				index = i
				break
			}
		}
		if action == "add" {
			group := map[string]any{"_id": randomID(), "name": "", "enabled": true}
			for key, val := range fields {
				group[key] = val
			}
			groups = append(groups, group)
		} else {
			if index < 0 {
				return nil, &methodError{"group-not-found", "WIP limit group not found"}
			}
			if action == "remove" {
				groups = append(groups[:index], groups[index+1:]...)
			} else {
				for key, val := range fields {
					groups[index].(map[string]any)[key] = val
				}
			}
		}
		filter["wipLimitGroups"] = bson.M{"$eq": current}
		result, err := boards.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"wipLimitGroups": groups, "modifiedAt": time.Now().UTC()}})
		if err != nil {
			return nil, err
		}
		if result.MatchedCount != 1 {
			return nil, &methodError{"conflict", "WIP limit groups changed"}
		}
		s.hub.publish(boardID, "board-changed")
		return nil, nil
	}
}
