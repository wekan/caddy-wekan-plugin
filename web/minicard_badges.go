package web

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// What WeKan's minicard shows beside its title (minicard.jade, minicard.js):
// the card's assignees as avatars, when the board shows them on minicards
// (getMinicardFlag: allowsAssigneeOnMinicard, else allowsAssignee, else on),
// and - when the board allows comments on minicards - the newest three
// comments, each cut at 140 characters, on lines of their own below them.

type minicardPerson struct {
	ID, Name, Fullname, Initials, Avatar string
	Disabled                             bool
}

const (
	minicardMaxComments = 3
	minicardMaxLength   = 140
)

// minicardFlag is getMinicardFlag.
func (s *Server) siteMinicardFields(ctx context.Context) bson.M {
	var site bson.M
	_ = s.db.Collection("settings").FindOne(ctx, bson.M{},
		options.FindOne().SetProjection(bson.M{"cardFieldStates": 1})).Decode(&site)
	return asM(site["cardFieldStates"])
}

func minicardFlag(board bson.M, onMinicard, legacy string, def bool) bool {
	if v, ok := board[onMinicard].(bool); ok {
		return v
	}
	if v, ok := board[legacy].(bool); ok {
		return v
	}
	return def
}

func initialsOf(name string) string {
	var out []rune
	for _, w := range strings.Fields(name) {
		r, _ := utf8.DecodeRuneInString(w)
		out = append(out, r)
		if len(out) == 2 {
			break
		}
	}
	return strings.ToUpper(string(out))
}

// annotateMinicards puts what each minicard shows on the lanes' cards: one
// query for the people, one for the comments.
func (s *Server) annotateMinicards(ctx context.Context, b *Board, viewer *User, lanes []lane, dateFormat string) {
	var board bson.M
	_ = s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(b.ID)}).Decode(&board)
	showNames := boardFlag(board, "showMinicardAvatarFullNames", s.siteDateFormat(ctx).MinicardAvatarNames)
	showAssignees := minicardFlag(board, "allowsAssigneeOnMinicard", "allowsAssignee", true)
	showComments := board["allowsCommentsOnMinicard"] == true
	showIssueType := board["allowsIssueTypeOnMinicard"] != false
	showMembers := minicardFlag(board, "allowsMembersOnMinicard", "allowsMembers", true)
	showFlow := boardFlag(board, "allowsFlowtimeOnMinicard", false)
	showPomodoro := boardFlag(board, "allowsPomodoroOnMinicard", false)
	parts := minicardParts(board)
	fields := s.siteMinicardFields(ctx)
	showLists := boardFlag(board, "allowsShowListsOnMinicard", false)
	allowIndividualList := boardFlag(fields, "listTitle", true)
	allowMenu := boardFlag(fields, "minicardMenu", true) && boardFlag(board, "allowsMinicardMenu", true)
	allowCollapse := boardFlag(fields, "collapse", true) && boardFlag(board, "allowsMinicardCollapse", true)
	showCover := boardFlag(board, "allowsCoverAttachmentOnMinicard", true)
	showSort := boardFlag(board, "allowsCardSortingByNumber", true) && boardFlag(board, "allowsCardSortingByNumberOnMinicard", false)
	// No early return when neither shows: the checklists shown on minicards
	// are their own checklists' choice (showChecklistAtMinicard).
	cardIDs := bson.A{}
	coverIDs := bson.A{}
	people := map[string]bool{}
	for _, l := range lanes {
		for _, ll := range l.Lists {
			for _, c := range ll.Cards {
				cardIDs = append(cardIDs, c.ID)
				if showCover && validID(c.CoverID) {
					coverIDs = append(coverIDs, c.CoverID)
				}
				for _, a := range c.Assignees {
					people[a] = true
				}
				for _, m := range c.Members {
					people[m] = true
				}
			}
		}
	}
	var all []*Card
	for i := range lanes {
		for j := range lanes[i].Lists {
			for k := range lanes[i].Lists[j].Cards {
				all = append(all, &lanes[i].Lists[j].Cards[k])
			}
		}
	}
	s.fillCardsExtras(ctx, all)
	show := minicardSourceSettings{
		subtasks:        minicardFlag(board, "allowsSubtasksOnMinicard", "allowsSubtasks", true),
		stickers:        boardFlag(board, "allowsStickersOnMinicard", true),
		poker:           viewer != nil && boardFlag(board, "allowsPokerOnMinicard", true),
		vote:            viewer != nil && boardFlag(board, "allowsVoteOnMinicard", true),
		customFields:    viewer != nil && boardFlag(board, "allowsCustomFieldsOnMinicard", false),
		dateFormat:      dateFormat,
		linkedCard:      boardFlag(board, "allowsLinkedCardOnMinicard", true),
		labels:          minicardFlag(board, "allowsLabelsOnMinicard", "allowsLabels", true),
		labelsAbove:     boardFlag(board, "labelsAboveTitleOnMinicard", false),
		labelText:       labelTextShown(nil, board["showLabelText"]),
		swimlaneName:    boardFlag(board, "allowsSwimlaneNameOnMinicard", false),
		commentCount:    boardFlag(board, "allowsCommentCountOnMinicard", true),
		classOfService:  boardFlag(board, "allowsClassOfServiceOnMinicard", false) && boardFlag(fields, "classOfService", true),
		moscow:          boardFlag(board, "allowsMoscowOnMinicard", false) && boardFlag(fields, "moscow", true),
		wsjf:            boardFlag(board, "allowsWsjfOnMinicard", false) && boardFlag(fields, "wsjf", true),
		blocked:         boardFlag(board, "allowsBlockedOnMinicard", false) && boardFlag(fields, "blocked", true),
		dependencies:    boardFlag(board, "allowsDependenciesOnMinicard", true),
		number:          minicardFlag(board, "allowsCardNumberOnMinicard", "allowsCardNumber", false),
		creator:         boardFlag(board, "allowsCreatorOnMinicard", false),
		attachmentCount: boardFlag(board, "allowsBadgeAttachmentOnMinicard", false),
		attachments:     boardFlag(board, "allowsAttachmentListOnMinicard", false),
		requestedBy:     boardFlag(board, "allowsRequestedByOnMinicard", true),
		assignedBy:      boardFlag(board, "allowsAssignedByOnMinicard", true),
		spentTime:       minicardFlag(board, "allowsSpentTimeOnMinicard", "allowsSpentTime", true),
	}
	if viewer != nil {
		show.labelText = labelTextShown(viewer.Profile.ShowLabelTextOverride, board["showLabelText"])
	}
	if boardFlag(board, "allowsParentCardOnMinicard", true) {
		switch mode := docString(board, "presentParentTask"); mode {
		case "prefix-with-full-path", "prefix-with-parent", "subtext-with-full-path", "subtext-with-parent":
			show.parentMode = mode
		}
	}
	s.annotateMinicardSources(ctx, b, viewer, all, show)
	if show.creator || show.assignedBy || show.requestedBy {
		for _, card := range all {
			if card.minicardCreatorID != "" {
				people[card.minicardCreatorID] = true
			}
			for _, group := range [][]string{card.minicardAssignerIDs, card.minicardRequesterIDs} {
				for _, id := range group {
					people[id] = true
				}
			}
		}
	}
	names := map[string]minicardPerson{}
	if (showAssignees || showMembers || show.creator || show.assignedBy || show.requestedBy) && len(people) > 0 {
		ids := bson.A{}
		for id := range people {
			ids = append(ids, id)
		}
		cur, err := s.db.Collection("users").Find(ctx, bson.M{"_id": dbIn(ids)}, options.Find().SetProjection(bson.M{"username": 1, "profile.fullname": 1, "profile.initials": 1, "profile.avatarUrl": 1, "loginDisabled": 1}))
		if err == nil {
			var us []User
			_ = cur.All(ctx, &us)
			for _, u := range us {
				name := u.Profile.Fullname
				if name == "" {
					name = u.Username
				}
				ini := u.Profile.Initials
				if ini == "" {
					ini = initialsOf(name)
				}
				names[u.ID] = minicardPerson{ID: u.ID, Name: name, Fullname: strings.TrimSpace(u.Profile.Fullname), Initials: ini, Avatar: avatarDisplayURL(u.Profile.AvatarURL), Disabled: u.LoginDisabled}
			}
		}
	}
	comments := map[string][]string{}
	more := map[string]bool{}
	commentCounts := map[minicardCardSource]int{}
	commentTexts := map[minicardCardSource]string{}
	commentIDs := append(bson.A{}, cardIDs...)
	for _, card := range all {
		source := card.minicardCommentSource
		if source.CardID != "" && source.CardID != card.ID {
			commentIDs = append(commentIDs, source.CardID)
		}
	}
	if (showComments || show.commentCount) && len(commentIDs) > 0 {
		projection := bson.M{"cardId": 1, "boardId": 1}
		projection["text"] = 1
		cur, err := s.db.Collection("card_comments").Find(ctx, bson.M{"cardId": dbIn(commentIDs)},
			options.Find().SetSort(bson.D{{Key: "createdAt", Value: -1}}).SetProjection(projection))
		if err == nil {
			var docs []bson.M
			_ = cur.All(ctx, &docs)
			for _, d := range docs {
				id := docString(d, "cardId")
				boardID := docString(d, "boardId")
				if show.commentCount {
					source := minicardCardSource{BoardID: boardID, CardID: id}
					commentCounts[source]++
					switch commentCounts[source] {
					case 1:
						commentTexts[source] = docString(d, "text")
					case 2:
						delete(commentTexts, source)
					}
				}
				if !showComments || boardID != b.ID {
					continue
				}
				if len(comments[id]) >= minicardMaxComments {
					more[id] = true
					continue
				}
				text := docString(d, "text")
				if utf8.RuneCountInString(text) > minicardMaxLength {
					text = string([]rune(text)[:minicardMaxLength]) + "…"
					more[id] = true
				}
				comments[id] = append(comments[id], text)
			}
		}
	}
	noteCounts := make(map[string]int)
	if boardFlag(board, "allowsTextNotesOnMinicard", false) && len(cardIDs) > 0 {
		filter := bson.M{"boardId": eq(b.ID), "cardId": dbIn(cardIDs), "deletedAt": nil}
		if cur, err := s.db.Collection("card_text_notes").Find(ctx, filter,
			options.Find().SetProjection(bson.M{"cardId": 1})); err == nil {
			var notes []struct {
				CardID string `bson:"cardId"`
			}
			if cur.All(ctx, &notes) == nil {
				for _, note := range notes {
					noteCounts[note.CardID]++
				}
			}
		}
	}
	covers := map[string]string{}
	if len(coverIDs) > 0 {
		cursor, err := s.db.Collection("attachments").Find(ctx, bson.M{
			"_id": dbIn(coverIDs), "meta.boardId": eq(b.ID), "deletedAt": nil,
		})
		if err == nil {
			var attachments []Attachment
			if cursor.All(ctx, &attachments) == nil {
				for _, attachment := range attachments {
					if attachment.PreviewKind() == "image" {
						covers[attachment.ID] = attachment.Meta.CardID
					}
				}
			}
		}
	}
	showChecklistTitle := boardFlag(board, "allowsChecklistTitleOnMinicard", true)
	checklistDateFormat := ""
	if boardFlag(board, "allowsChecklistDueDateOnMinicard", false) {
		checklistDateFormat = dateFormat
		if checklistDateFormat == "" {
			checklistDateFormat = "YYYY-MM-DD"
		}
	}
	showCount := boardFlag(board, "allowsChecklistCountBadgeOnMinicard", false)
	allowChecklistDrag := boardFlag(board, "allowsChecklistItemDragging", true)
	checklistIDs := make(bson.A, 0, len(all))
	for _, card := range all {
		if card.minicardChecklistSource != "" {
			checklistIDs = append(checklistIDs, card.minicardChecklistSource)
		}
	}
	checklists := s.minicardChecklists(ctx, checklistIDs, showCount, checklistDateFormat)
	var risk map[string][]minicardRiskReason
	var forecasts map[string]cardForecast
	now := time.Now()
	for _, part := range parts {
		if part.Key != "dates" {
			continue
		}
		if boardFlag(board, "allowsAtRiskOnMinicard", true) {
			risk = s.cardRisks(ctx, b, viewer, all, now, false)
		}
		if boardFlag(fields, "forecast", true) && boardFlag(board, "allowsForecastOnMinicard", false) {
			forecasts = s.cardForecasts(ctx, b, viewer, all, now)
		}
		break
	}
	for i := range lanes {
		for j := range lanes[i].Lists {
			for k := range lanes[i].Lists[j].Cards {
				c := &lanes[i].Lists[j].Cards[k]
				c.MinicardChecklistTitle = showChecklistTitle
				checklist := checklists[c.minicardChecklistSource]
				c.MinicardChecklists = slices.Clone(checklist.shown)
				if len(c.MinicardChecklists) > 0 {
					directCard := c.Type != "cardType-linkedCard"
					canWrite := directCard && b.WritableIn(ctx, s, viewer, "write", c)
					var member *Member
					if viewer != nil {
						member = b.member(viewer.ID)
					}
					canCheck := directCard && (canWrite || (member != nil && member.IsActive && member.IsWorker))
					for i := range c.MinicardChecklists {
						cl := &c.MinicardChecklists[i]
						cl.CanCheck = canCheck
						cl.Sortable = cl.Sortable && allowChecklistDrag && canWrite
					}
				}
				c.MinicardChecklistCount = checklist.count
				if showLists || (allowIndividualList && c.minicardListRequested) {
					c.MinicardListName = lanes[i].Lists[j].Title
				}
				c.MinicardSides = sidesOfMinicard(board, c, dateFormat)
				if p, ok := names[c.minicardCreatorID]; ok {
					if id := c.minicardPeoplePublicBoard; id != "" && strings.HasPrefix(p.Avatar, "/cdn/storage/avatars/") {
						p.Avatar += "?boardId=" + id
					}
					c.MinicardCreator = &p
				}
				c.MinicardAssigners = minicardPickedPeople(names, c.minicardAssignerIDs, c.minicardPeoplePublicBoard)
				c.MinicardRequesters = minicardPickedPeople(names, c.minicardRequesterIDs, c.minicardPeoplePublicBoard)
				c.MinicardParts = parts
				_, flowStarted := customFieldSummaryDate(c.FlowStartAt)
				_, pomodoroStarted := customFieldSummaryDate(c.PomodoroStartAt)
				phase, _ := c.PomodoroPhase.(string)
				c.MinicardFlowActive = showFlow && flowStarted
				c.MinicardPomodoroActive = showPomodoro && pomodoroStarted && phase != ""
				c.MinicardFlowCount = intOf(c.FlowInterruptions)
				c.MinicardPomodoroCount = intOf(c.PomodoroCount)
				c.MinicardShowSort = showSort
				c.MinicardShowCover = showCover && covers[c.CoverID] == c.ID
				c.MinicardCanCollapse = allowCollapse
				c.MinicardShowRuleButtons = b.AllowsCardButtonsOnMinicard && b.Writable(viewer, "write", c)
				c.MinicardCanShowMenu = allowMenu && b.Writable(viewer, "write", c)
				c.MinicardCanMove = b.Writable(viewer, "moveCard", c) && !s.listRefuses(ctx, b, c.ListID, viewer.ID, "moveCard")
				c.MinicardDates = minicardDatesOf(board, c, dateFormat, risk[c.ID], forecasts[c.ID])
				if showMembers {
					for _, m := range c.Members {
						if p, ok := names[m]; ok {
							if !showNames {
								p.Fullname = ""
							}
							c.MinicardMembers = append(c.MinicardMembers, p)
						}
					}
				}
				if showIssueType {
					c.MinicardIssueType = issueTypeBadge(c.Scrum["issueType"])
				}
				if showAssignees {
					for _, a := range c.Assignees {
						if p, ok := names[a]; ok {
							c.MinicardAssignees = append(c.MinicardAssignees, p)
						}
					}
				}
				c.MinicardTextNoteCount = noteCounts[c.ID]
				c.MinicardCommentCount = commentCounts[c.minicardCommentSource]
				c.minicardCommentText = commentTexts[c.minicardCommentSource]
				c.MinicardComments, c.MinicardMoreComments = comments[c.ID], more[c.ID]
			}
		}
	}
}

func minicardPickedPeople(names map[string]minicardPerson, ids []string, boardID string) []minicardPerson {
	var out []minicardPerson
	for _, id := range ids {
		if p, ok := names[id]; ok && !p.Disabled {
			if boardID != "" && strings.HasPrefix(p.Avatar, "/cdn/storage/avatars/") {
				p.Avatar += "?boardId=" + boardID
			}
			out = append(out, p)
		}
	}
	return out
}

// minicardChecklist is one checklist on its card's minicard (WeKan's
// minicardChecklist): its title and its items, done or not.
type minicardChecklist struct {
	ID, Title, Due     string
	Percent, ItemCount int
	Sortable           bool
	CanCheck           bool
	Items              []minicardChecklistItem
	// Collapsed: folded by the user, on the minicard and the card alike (#1591).
	Collapsed bool
}

type minicardChecklistItem struct {
	ID, Title  string
	IsFinished bool
}

type minicardChecklistCount struct {
	Total, Finished int
}

type minicardChecklistSummary struct {
	shown []minicardChecklist
	count *minicardChecklistCount
}

// minicardChecklists returns expanded previews and counts using the same item
// read. The count includes checklists and items hidden in the preview.
func (s *Server) minicardChecklists(ctx context.Context, cardIDs bson.A, count bool, dueFormat string) map[string]minicardChecklistSummary {
	out := make(map[string]minicardChecklistSummary)
	if len(cardIDs) == 0 {
		return out
	}
	var lists []struct {
		ID          string `bson:"_id"`
		DueAt       any    `bson:"dueAt"`
		CardID      string `bson:"cardId"`
		Title       string `bson:"title"`
		Shown       bool   `bson:"showChecklistAtMinicard"`
		HideChecked bool   `bson:"hideCheckedChecklistItems"`
		HideAll     bool   `bson:"hideAllChecklistItems"`
	}
	filter := bson.M{"cardId": dbIn(cardIDs)}
	if !count {
		filter["showChecklistAtMinicard"] = true
	}
	if cur, err := s.db.Collection("checklists").Find(ctx, filter,
		options.Find().SetSort(bson.D{{Key: "sort", Value: 1}})); err == nil {
		_ = cur.All(ctx, &lists)
	}
	ids := bson.A{}
	owners := make(map[string]string, len(lists))
	preview := make(map[string]bool, len(lists))
	for _, l := range lists {
		if count {
			entry := out[l.CardID]
			if entry.count == nil {
				entry.count = &minicardChecklistCount{}
				out[l.CardID] = entry
			}
			owners[l.ID] = l.CardID
		}
		if l.Shown && !l.HideAll {
			preview[l.ID] = l.HideChecked
		}
		if count || l.Shown {
			ids = append(ids, l.ID)
		}
	}
	var items []struct {
		ID          string `bson:"_id"`
		ChecklistID string `bson:"checklistId"`
		Title       string `bson:"title"`
		IsFinished  bool   `bson:"isFinished"`
	}
	if len(ids) > 0 {
		if cur, err := s.db.Collection("checklistItems").Find(ctx, bson.M{"checklistId": dbIn(ids)},
			options.Find().SetSort(bson.D{{Key: "sort", Value: 1}})); err == nil {
			_ = cur.All(ctx, &items)
		}
	}
	byList := map[string][]minicardChecklistItem{}
	progress := map[string]minicardChecklistCount{}
	for _, it := range items {
		tally := progress[it.ChecklistID]
		tally.Total++
		if it.IsFinished {
			tally.Finished++
		}
		progress[it.ChecklistID] = tally
		if owner, ok := owners[it.ChecklistID]; ok {
			total := out[owner].count
			total.Total++
			if it.IsFinished {
				total.Finished++
			}
		}
		if hideChecked, shown := preview[it.ChecklistID]; shown && !(hideChecked && it.IsFinished) {
			byList[it.ChecklistID] = append(byList[it.ChecklistID], minicardChecklistItem{it.ID, it.Title, it.IsFinished})
		}
	}
	for _, l := range lists {
		if l.Shown {
			entry := out[l.CardID]
			tally := progress[l.ID]
			item := minicardChecklist{
				ID: l.ID, Title: l.Title, Items: byList[l.ID],
				Percent:   checklistPercent(tally.Finished, tally.Total),
				ItemCount: tally.Total,
				Sortable:  !l.HideAll && !l.HideChecked,
			}
			if due := dueDateOf(l.DueAt).At; dueFormat != "" && due != nil {
				item.Due = formatDateByUserPreference(*due, dueFormat, true, "")
			}
			entry.shown = append(entry.shown, item)
			out[l.CardID] = entry
		}
	}
	return out
}

func (c Card) MinicardCommentTitle(lang string) string {
	if c.MinicardCommentCount == 1 && strings.TrimSpace(c.minicardCommentText) != "" {
		return c.minicardCommentText
	}
	return strings.Replace(tr(lang, "card-comments-title"), "%s", strconv.Itoa(c.MinicardCommentCount), 1)
}
