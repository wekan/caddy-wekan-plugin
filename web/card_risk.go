package web

import (
	"context"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type minicardRiskReason struct {
	key   string
	value string
}

type minicardRiskInput struct {
	now, due, lastActivity        time.Time
	complete, middleList          bool
	checklistDone, checklistTotal int
	backMoves                     int
	openBlockers                  []string
}

// minicardRisk follows WeKan's models/lib/cardRisk.js. Move history is only
// part of the opened card's score.
func minicardRisk(input minicardRiskInput) []minicardRiskReason {
	if input.complete {
		return nil
	}
	const day = 24 * time.Hour
	var reasons []minicardRiskReason
	score := 0
	if !input.due.IsZero() {
		untilDue := input.due.Sub(input.now)
		if untilDue < 0 {
			reasons = append(reasons, minicardRiskReason{key: "at-risk-reason-overdue"})
			score += 3
		} else if untilDue <= 2*day && input.checklistDone < input.checklistTotal-input.checklistDone {
			reasons = append(reasons, minicardRiskReason{key: "at-risk-reason-due-soon"})
			score += 2
		}
	}
	if len(input.openBlockers) > 0 {
		reasons = append(reasons, minicardRiskReason{"at-risk-reason-blocked", strings.Join(input.openBlockers, ", ")})
		score += 2
	}
	if !input.lastActivity.IsZero() && input.middleList {
		idleDays := int(input.now.Sub(input.lastActivity) / day)
		if idleDays >= 14 {
			reasons = append(reasons, minicardRiskReason{"at-risk-reason-idle", strconv.Itoa(idleDays)})
			score += 2
		}
	}
	if input.backMoves >= 2 {
		reasons = append(reasons, minicardRiskReason{"at-risk-reason-sent-back", strconv.Itoa(input.backMoves)})
		score++
	}
	if score < 3 {
		return nil
	}
	return reasons
}

func riskText(lang string, reasons []minicardRiskReason) string {
	text := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		var label string
		switch reason.key {
		case "at-risk-reason-overdue":
			label = tr(lang, "at-risk-reason-overdue")
		case "at-risk-reason-due-soon":
			label = tr(lang, "at-risk-reason-due-soon")
		case "at-risk-reason-blocked":
			label = strings.ReplaceAll(tr(lang, "at-risk-reason-blocked"), "__card__", reason.value)
		case "at-risk-reason-sent-back":
			label = strings.ReplaceAll(tr(lang, "at-risk-reason-sent-back"), "__count__", reason.value)
		case "at-risk-reason-idle":
			label = strings.ReplaceAll(tr(lang, "at-risk-reason-idle"), "__days__", reason.value)
		}
		text = append(text, label)
	}
	return strings.Join(text, "; ")
}

type riskCard struct {
	ID           string   `bson:"_id"`
	BoardID      string   `bson:"boardId"`
	Assignees    []string `bson:"assignees"`
	Dependencies any      `bson:"cardDependencies"`
	Title        string   `bson:"title"`
	ListID       string   `bson:"listId"`
	DueAt        any      `bson:"dueAt"`
	EndAt        any      `bson:"endAt"`
	LastActivity any      `bson:"dateLastActivity"`
	ModifiedAt   any      `bson:"modifiedAt"`
	DueComplete  bool     `bson:"dueComplete"`
}

func (s *Server) riskCards(ctx context.Context, ids bson.A) map[string]riskCard {
	out := map[string]riskCard{}
	if len(ids) == 0 {
		return out
	}
	cur, err := s.db.Collection("cards").Find(ctx, bson.M{"_id": dbIn(ids), "archived": bson.M{"$ne": true}, "deletedAt": nil},
		options.Find().SetProjection(bson.M{"boardId": 1, "listId": 1, "title": 1, "assignees": 1, "dueAt": 1, "endAt": 1, "dueComplete": 1, "dateLastActivity": 1, "modifiedAt": 1, "cardDependencies": 1}))
	if err != nil {
		return out
	}
	var docs []riskCard
	if cur.All(ctx, &docs) == nil {
		for _, doc := range docs {
			out[doc.ID] = doc
		}
	}
	return out
}

func (s *Server) cardRisks(ctx context.Context, board *Board, viewer *User, cards []*Card, now time.Time, withMoves bool) map[string][]minicardRiskReason {
	ids := bson.A{}
	sourceFor := map[string]string{}
	for _, card := range cards {
		id := card.ID
		if card.Type == "cardType-linkedCard" {
			id = card.minicardLinkedID
		}
		sourceFor[card.ID] = id
		ids = append(ids, id)
	}
	sources := s.riskCards(ctx, ids)
	boards := map[string]*Board{board.ID: board}
	readable := func(card riskCard) bool {
		if card.ID == "" {
			return false
		}
		if _, ok := boards[card.BoardID]; !ok {
			boards[card.BoardID], _ = s.boardFor(ctx, card.BoardID, viewer)
		}
		return (minicardDependencyCard{BoardID: card.BoardID, Assignees: card.Assignees}).readable(boards[card.BoardID], viewer)
	}
	blockerIDs, checklistIDs, boardIDs := bson.A{}, bson.A{}, bson.A{}
	for id, card := range sources {
		if !readable(card) || card.DueComplete || card.EndAt != nil && card.EndAt != "" {
			delete(sources, id)
			continue
		}
		boardIDs = append(boardIDs, card.BoardID)
		if due := dueDateOf(card.DueAt).At; due != nil && !due.Before(now) && due.Sub(now) <= 48*time.Hour {
			checklistIDs = append(checklistIDs, id)
		}
		for _, dep := range normalizeDependencies(card.Dependencies) {
			if dep.Type == "is-blocked-by" {
				blockerIDs = append(blockerIDs, dep.CardID)
			}
		}
	}
	blockers := s.riskCards(ctx, blockerIDs)
	checklists := s.minicardChecklists(ctx, checklistIDs, true, "")
	type listGroup struct{ board, swimlane string }
	groups := map[listGroup][]string{}
	positions := map[string]int{}
	if len(boardIDs) != 0 {
		cur, err := s.db.Collection("lists").Find(ctx, bson.M{"boardId": dbIn(boardIDs), "archived": false},
			options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}).SetProjection(bson.M{"boardId": 1, "swimlaneId": 1}))
		if err == nil {
			var lists []List
			if cur.All(ctx, &lists) == nil {
				for i, list := range lists {
					positions[list.ID] = i
					group := listGroup{list.BoardID, list.SwimlaneID}
					groups[group] = append(groups[group], list.ID)
				}
			}
		}
	}
	middle := map[string]bool{}
	for _, lists := range groups {
		for i := 1; i < len(lists)-1; i++ {
			middle[lists[i]] = true
		}
	}
	out := map[string][]minicardRiskReason{}
	for id, source := range sourceFor {
		card, ok := sources[source]
		if !ok {
			continue
		}
		input := minicardRiskInput{now: now, middleList: middle[card.ListID]}
		if withMoves {
			moves := s.findDocs(ctx, "activities", bson.M{"cardId": eq(source), "boardId": eq(card.BoardID), "activityType": "moveCard"},
				options.Find().SetProjection(bson.M{"oldListId": 1, "listId": 1}))
			for _, move := range moves {
				from, hasFrom := positions[docString(move, "oldListId")]
				to, hasTo := positions[docString(move, "listId")]
				if hasFrom && hasTo && to < from {
					input.backMoves++
				}
			}
		}
		if due := dueDateOf(card.DueAt).At; due != nil {
			input.due = *due
		}
		last := dueDateOf(card.LastActivity).At
		if last == nil {
			last = dueDateOf(card.ModifiedAt).At
		}
		if last != nil {
			input.lastActivity = *last
		}
		if count := checklists[source].count; count != nil {
			input.checklistDone, input.checklistTotal = count.Finished, count.Total
		}
		for _, dep := range normalizeDependencies(card.Dependencies) {
			blocker := blockers[dep.CardID]
			if dep.Type == "is-blocked-by" && readable(blocker) && !blocker.DueComplete && (blocker.EndAt == nil || blocker.EndAt == "") {
				input.openBlockers = append(input.openBlockers, blocker.Title)
			}
		}
		out[id] = minicardRisk(input)
	}
	return out
}
