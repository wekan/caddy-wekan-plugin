package web

import (
	"context"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type minicardPokerBadge struct {
	Question, Estimate string
	Voted, Enabled     bool
}

func minicardPokerOf(raw any, viewerID string, now time.Time) *minicardPokerBadge {
	data := asM(raw)
	question := docString(data, "question")
	enabled := data["question"] == true
	if question == "" && !enabled {
		return nil
	}
	badge := &minicardPokerBadge{Question: question, Enabled: enabled}
	for _, field := range pokerFields {
		if slices.Contains(stringsOf(data[field[0]]), viewerID) {
			badge.Voted = true
			break
		}
	}
	if end := dueDateOf(data["end"]).At; end != nil && end.Before(now) {
		badge.Estimate = formatFieldNumber(data["estimation"])
	}
	return badge
}

type minicardDependencyBadge struct {
	Count       int
	Color, Icon string
}

type minicardDependencyCard struct {
	ID           string   `bson:"_id"`
	LabelIDs     []string `bson:"labelIds"`
	ShowList     bool     `bson:"showListOnMinicard"`
	SwimlaneID   string   `bson:"swimlaneId"`
	BoardID      string   `bson:"boardId"`
	Assignees    []string `bson:"assignees"`
	CreatorID    string   `bson:"userId"`
	CardNumber   int64    `bson:"cardNumber"`
	RequestedBy  any      `bson:"requestedBy"`
	Requesters   any      `bson:"requesters"`
	AssignedBy   any      `bson:"assignedBy"`
	Assigners    any      `bson:"assigners"`
	SpentHours   any      `bson:"spentTime"`
	Overtime     any      `bson:"isOvertime"`
	Stickers     any      `bson:"stickers"`
	Poker        any      `bson:"poker"`
	Vote         any      `bson:"vote"`
	Flow         any      `bson:"flow"`
	Dependencies any      `bson:"cardDependencies"`
}

func (c minicardDependencyCard) readable(board *Board, viewer *User) bool {
	return board != nil && !board.Archived && c.BoardID == board.ID &&
		(viewer == nil || viewer.IsAdmin || !assignedOnlyOn(board, viewer) || slices.Contains(c.Assignees, viewer.ID))
}

func dependencyBadge(deps []dependency, visible func(string) bool) minicardDependencyBadge {
	var badge minicardDependencyBadge
	for _, dep := range deps {
		if !visible(dep.CardID) {
			continue
		}
		if badge.Count == 0 {
			badge.Color, badge.Icon = dep.Color, dep.Icon
			if !dependencyColor.MatchString(badge.Color) {
				badge.Color = defaultDependencyColor
			}
			if !dependencyIcon.MatchString(badge.Icon) {
				badge.Icon = defaultDependencyIcon
			}
		}
		badge.Count++
	}
	return badge
}

func (s *Server) minicardDependencyCards(ctx context.Context, ids bson.A) map[string]minicardDependencyCard {
	cards := make(map[string]minicardDependencyCard)
	if len(ids) == 0 {
		return cards
	}
	cur, err := s.db.Collection("cards").Find(ctx, bson.M{"_id": dbIn(ids), "archived": bson.M{"$ne": true}, "deletedAt": nil},
		options.Find().SetProjection(bson.M{"boardId": 1, "swimlaneId": 1, "showListOnMinicard": 1, "labelIds": 1, "assignees": 1, "cardNumber": 1, "userId": 1, "requestedBy": 1, "requesters": 1, "assignedBy": 1, "assigners": 1, "spentTime": 1, "isOvertime": 1, "vote": 1, "poker": 1, "stickers": 1, "cardDependencies": 1, "flow": 1}))
	if err != nil {
		return cards
	}
	var rows []minicardDependencyCard
	if cur.All(ctx, &rows) == nil {
		for _, row := range rows {
			cards[row.ID] = row
		}
	}
	return cards
}

var minicardBoardKey = regexp.MustCompile(`^[A-Z][A-Z0-9]{1,9}$`)

func displayMinicardKey(board *Board, number int64) string {
	if number == 0 {
		return ""
	}
	text := strconv.FormatInt(number, 10)
	if key, ok := board.Key.(string); ok && minicardBoardKey.MatchString(key) {
		return key + "-" + text
	}
	return "#" + text
}

func minicardBoardPeople(board *Board, value any) []string {
	ids, _ := plain(value).([]any)
	var people []string
	for _, raw := range ids {
		id, ok := raw.(string)
		if ok && board.member(id) != nil && !slices.Contains(people, id) {
			people = append(people, id)
		}
	}
	return people
}

type minicardSourceSettings struct {
	dependencies, number, creator, attachments, attachmentCount, spentTime, assignedBy, requestedBy, commentCount, swimlaneName bool
	linkedCard, labels, labelsAbove, labelText, customFields, vote, poker, stickers, subtasks                                   bool
	blocked, classOfService, moscow, wsjf                                                                                       bool
	dateFormat, parentMode                                                                                                      string
}

func (s *Server) annotateMinicardSources(ctx context.Context, board *Board, viewer *User, cards []*Card, show minicardSourceSettings) {
	linkedIDs := bson.A{}
	for _, card := range cards {
		if card.Type == "cardType-linkedCard" && validID(card.minicardLinkedID) {
			linkedIDs = append(linkedIDs, card.minicardLinkedID)
		}
	}
	sources := s.minicardDependencyCards(ctx, linkedIDs)
	boards := map[string]*Board{board.ID: board}
	for _, source := range sources {
		if _, seen := boards[source.BoardID]; !seen {
			boards[source.BoardID], _ = s.boardFor(ctx, source.BoardID, viewer)
		}
	}

	type cardDeps struct {
		board *Board
		deps  []dependency
	}
	inputs := make(map[*Card]cardDeps)
	targetIDs := bson.A{}
	laneSources := make(map[minicardCardSource][]*Card)
	subtaskParents := make(map[string][]*Card)
	attachmentSources := make(map[minicardCardSource][]*Card)
	for _, card := range cards {
		if show.parentMode != "" && card.ParentID != "" {
			card.MinicardParentPrefix = strings.HasPrefix(show.parentMode, "prefix-")
			card.MinicardParentPath = s.minicardParentPath(ctx, viewer, boards, card, strings.HasSuffix(show.parentMode, "-full-path"))
		}
		input := cardDeps{board, card.minicardDepsRaw}
		flow := card.minicardFlow
		number := card.CardNumber
		creator := card.UserID
		vote, poker, stickers := card.minicardVoteRaw, card.minicardPokerRaw, card.minicardStickersRaw
		requestedBy, requesters := card.RequestedBy, card.minicardRequestersRaw
		assignedBy, assigners := card.minicardAssignedByRaw, card.minicardAssignersRaw
		sourceID := card.ID
		laneID := card.SwimlaneID
		labelIDs := card.LabelIDs
		hours, overtime := card.minicardHours, card.MinicardOvertime
		if card.Type == "cardType-linkedCard" {
			source := sources[card.minicardLinkedID]
			card.minicardListRequested = false
			sourceBoard := boards[source.BoardID]
			if !source.readable(sourceBoard, viewer) {
				continue
			}
			if show.linkedCard {
				card.MinicardLinkURL = "/b/" + url.PathEscape(sourceBoard.ID) + "/" + url.PathEscape(sourceBoard.Slug) + "/" + url.PathEscape(source.ID)
				card.MinicardLinkIcon = "fa-id-card"
			}
			input = cardDeps{sourceBoard, normalizeDependencies(source.Dependencies)}
			flow = source.Flow
			number = source.CardNumber
			creator = source.CreatorID
			vote, poker, stickers = source.Vote, source.Poker, source.Stickers
			assignedBy, _ = source.AssignedBy.(string)
			assigners = source.Assigners
			requestedBy, _ = source.RequestedBy.(string)
			requesters = source.Requesters
			sourceID = source.ID
			laneID = source.SwimlaneID
			card.minicardListRequested = source.ShowList
			labelIDs = source.LabelIDs
			hours, overtime = source.SpentHours, source.Overtime == true
		}
		if show.linkedCard && card.Type == "cardType-linkedBoard" && validID(card.minicardLinkedID) {
			id := card.minicardLinkedID
			if _, seen := boards[id]; !seen {
				boards[id], _ = s.boardFor(ctx, id, viewer)
			}
			if target := boards[id]; target != nil && !target.Archived {
				card.MinicardLinkURL = "/b/" + url.PathEscape(target.ID) + "/" + url.PathEscape(target.Slug)
				card.MinicardLinkIcon = "fa-folder"
			}
		}
		fields := asM(flow)
		if show.blocked {
			card.MinicardBlocked, _ = fields["blocked"].(bool)
			card.MinicardBlockedReason, _ = fields["blockedReason"].(string)
		}
		if show.classOfService {
			switch value := docString(fields, "classOfService"); value {
			case "standard", "fixed-date", "expedite", "intangible":
				card.MinicardClass = value
			}
		}
		if show.moscow {
			switch value := docString(fields, "moscow"); value {
			case "must", "should", "could", "wont":
				card.MinicardMoscow = value
			}
		}
		if show.wsjf {
			card.MinicardWSJF = minicardWSJF(asM(fields["wsjf"]))
		}
		if show.spentTime {
			card.MinicardSpent = minicardSpentDuration(hours)
			card.MinicardOvertime = overtime
		}
		if show.number {
			card.MinicardKey = displayMinicardKey(input.board, number)
		}
		if show.creator {
			card.minicardCreatorID = creator
		}
		if input.board.Permission == "public" {
			card.minicardPeoplePublicBoard = input.board.ID
		}
		if show.assignedBy {
			card.MinicardAssignedBy = assignedBy
			card.minicardAssignerIDs = minicardBoardPeople(input.board, assigners)
		}
		if show.requestedBy {
			card.MinicardRequestedBy = requestedBy
			card.minicardRequesterIDs = minicardBoardPeople(input.board, requesters)
		}
		if show.stickers {
			card.MinicardStickers = minicardStickersOf(stickers)
		}
		if show.poker {
			card.MinicardPoker = minicardPokerOf(poker, viewer.ID, time.Now())
		}
		if show.vote {
			data := asM(vote)
			if question := docString(data, "question"); question != "" {
				positive, negative := stringsOf(data["positive"]), stringsOf(data["negative"])
				card.MinicardVote = &voteView{Question: question, Positive: len(positive), Negative: len(negative),
					For: slices.Contains(positive, viewer.ID), Against: slices.Contains(negative, viewer.ID)}
			}
		}
		if show.customFields {
			var raw bson.M
			filter := bson.M{"_id": eq(sourceID), "boardId": input.board.ID}
			if s.db.Collection("cards").FindOne(ctx, filter).Decode(&raw) == nil {
				if values, ok := raw["customFields"].(bson.A); ok && len(values) > 0 {
					onCard, _ := s.cardCustomFields(ctx, input.board, viewer, raw, show.dateFormat, false)
					for _, field := range onCard {
						if field.ShowOnMinicard && field.Set && (field.Type == "checkbox" || strings.TrimSpace(field.Text) != "") {
							card.MinicardFields = append(card.MinicardFields, field)
						}
					}
				}
			}
		}
		if show.labels {
			card.MinicardLabelsAbove, card.MinicardLabelText = show.labelsAbove, show.labelText
			for _, label := range input.board.Labels {
				if slices.Contains(labelIDs, label.ID) {
					card.MinicardLabels = append(card.MinicardLabels, label)
				}
			}
		}
		if show.swimlaneName && laneID != "" {
			key := minicardCardSource{BoardID: input.board.ID, CardID: laneID}
			laneSources[key] = append(laneSources[key], card)
		}
		card.minicardChecklistSource = sourceID
		if show.subtasks {
			subtaskParents[sourceID] = append(subtaskParents[sourceID], card)
		}
		if show.commentCount {
			card.minicardCommentSource = minicardCardSource{BoardID: input.board.ID, CardID: sourceID}
		}
		if show.attachments || show.attachmentCount {
			key := minicardCardSource{BoardID: input.board.ID, CardID: sourceID}
			attachmentSources[key] = append(attachmentSources[key], card)
		}
		if !show.dependencies {
			continue
		}
		inputs[card] = input
		for _, dep := range input.deps {
			if validID(dep.CardID) {
				targetIDs = append(targetIDs, dep.CardID)
			}
		}
	}
	s.annotateMinicardSubtasks(ctx, viewer, boards, subtaskParents)
	s.annotateMinicardSwimlanes(ctx, laneSources)
	s.annotateMinicardAttachments(ctx, attachmentSources, show.attachments, show.attachmentCount)
	targets := s.minicardDependencyCards(ctx, targetIDs)
	for card, input := range inputs {
		card.MinicardDeps = dependencyBadge(input.deps, func(id string) bool {
			return targets[id].readable(input.board, viewer)
		})
	}
}

func (s *Server) annotateMinicardSwimlanes(ctx context.Context, sources map[minicardCardSource][]*Card) {
	if len(sources) == 0 {
		return
	}
	ids := bson.A{}
	for source := range sources {
		ids = append(ids, source.CardID)
	}
	cur, err := s.db.Collection("swimlanes").Find(ctx,
		bson.M{"_id": dbIn(ids), "archived": bson.M{"$ne": true}, "deletedAt": nil},
		options.Find().SetProjection(bson.M{"boardId": 1, "title": 1}))
	if err != nil {
		return
	}
	var lanes []Swimlane
	if cur.All(ctx, &lanes) != nil {
		return
	}
	for _, lane := range lanes {
		for _, card := range sources[minicardCardSource{BoardID: lane.BoardID, CardID: lane.ID}] {
			card.MinicardSwimlaneName = lane.Title
		}
	}
}

type minicardSticker struct {
	Icon, Name, Highlight string
}

func minicardStickersOf(raw any) []minicardSticker {
	items, _ := raw.(bson.A)
	var out []minicardSticker
	for _, item := range items {
		fields := asM(item)
		icon := docString(fields, "icon")
		if !dependencyIcon.MatchString(icon) {
			continue
		}
		sticker := minicardSticker{Icon: icon, Name: docString(fields, "name")}
		if sticker.Name == "" {
			sticker.Name = icon
		}
		if highlight := docString(fields, "highlight"); dependencyIcon.MatchString(highlight) {
			sticker.Highlight = highlight
		}
		out = append(out, sticker)
	}
	return out
}

func (s *Server) annotateMinicardSubtasks(ctx context.Context, viewer *User, boards map[string]*Board, parents map[string][]*Card) {
	if len(parents) == 0 {
		return
	}
	ids := bson.A{}
	for id := range parents {
		ids = append(ids, id)
	}
	cur, err := s.db.Collection("cards").Find(ctx, bson.M{"deletedAt": nil,
		"$or": bson.A{bson.M{"parentId": dbIn(ids)}, bson.M{"parentIds": dbIn(ids)}}},
		options.Find().SetProjection(bson.M{"boardId": 1, "parentId": 1, "parentIds": 1, "assignees": 1, "archived": 1, "dueComplete": 1}))
	if err != nil {
		return
	}
	defer cur.Close(ctx)
	type progress struct{ done, total int }
	counts := map[string]progress{}
	for cur.Next(ctx) {
		var child bson.M
		if cur.Decode(&child) != nil {
			continue
		}
		boardID := docString(child, "boardId")
		if _, seen := boards[boardID]; !seen {
			boards[boardID], _ = s.boardFor(ctx, boardID, viewer)
		}
		row := minicardDependencyCard{BoardID: boardID, Assignees: stringsOf(child["assignees"])}
		if !row.readable(boards[boardID], viewer) {
			continue
		}
		childParents := map[string]bool{docString(child, "parentId"): true}
		for _, id := range stringsOf(child["parentIds"]) {
			childParents[id] = true
		}
		for id := range childParents {
			if len(parents[id]) == 0 {
				continue
			}
			count := counts[id]
			count.total++
			if child["archived"] == true || child["dueComplete"] == true {
				count.done++
			}
			counts[id] = count
		}
	}
	for id, count := range counts {
		for _, card := range parents[id] {
			card.MinicardSubtaskProgress = strconv.Itoa(count.done) + "/" + strconv.Itoa(count.total)
		}
	}
}

func (s *Server) minicardParentPath(ctx context.Context, viewer *User, boards map[string]*Board, card *Card, fullPath bool) string {
	seen := map[string]bool{card.ID: true}
	var titles []string
	for id := card.ParentID; validID(id) && !seen[id]; {
		seen[id] = true
		var parent Card
		if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(id), "deletedAt": nil},
			options.FindOne().SetProjection(bson.M{"boardId": 1, "title": 1, "parentId": 1, "assignees": 1})).Decode(&parent) != nil {
			break
		}
		if _, seen := boards[parent.BoardID]; !seen {
			boards[parent.BoardID], _ = s.boardFor(ctx, parent.BoardID, viewer)
		}
		row := minicardDependencyCard{BoardID: parent.BoardID, Assignees: parent.Assignees}
		if !row.readable(boards[parent.BoardID], viewer) {
			break
		}
		titles = append(titles, parent.Title)
		if !fullPath {
			break
		}
		id = parent.ParentID
	}
	slices.Reverse(titles)
	return strings.Join(titles, " > ")
}

func minicardWSJF(fields bson.M) string {
	points := [4]int{}
	for i, key := range []string{"businessValue", "timeCriticality", "riskReduction", "jobSize"} {
		value, ok := jsToNumber(fields[key])
		if !ok {
			value = historyNumber(fields[key])
		}
		switch value {
		case 1, 2, 3, 5, 8, 13, 20:
			points[i] = int(value)
		default:
			return ""
		}
	}
	sum, size := points[0]+points[1]+points[2], points[3]
	tenths := (20*sum + size) / (2 * size)
	return formatFieldNumber(float64(tenths) / 10)
}
