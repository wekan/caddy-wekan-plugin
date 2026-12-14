package web

import (
	"context"
	"net/http"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The card's four dates in its details, as WeKan's cardDetails.jade and
// cardDate.js draw and write them: Received, Start, Due and End, each shown
// when the board allows it, as a badge or - for whoever may change the card,
// but not a Worker - a "+" opening the date picker (editCard*DatePopup), and
// a date set writes WeKan's a-<field> activity with its old value.

type cardDateKind struct{ Kind, Field, Allows, Icon, Label, Title, DefaultTime string }

var cardDateKinds = []cardDateKind{
	{"received", "receivedAt", "allowsReceivedDate", "fa-sign-out", msg("card-received"), msg("editCardReceivedDatePopup-title"), "now"},
	{"start", "startAt", "allowsStartDate", "fa-hourglass-start", msg("card-start"), msg("editCardStartDatePopup-title"), "now"},
	{"due", "dueAt", "allowsDueDate", "fa-clock-o", msg("card-due"), msg("editCardDueDatePopup-title"), "17:00"},
	{"end", "endAt", "allowsEndDate", "fa-hourglass-end", msg("card-end"), msg("editCardEndDatePopup-title"), "now"},
}

// cardDateRow is one of them on the opened card.
type cardDateRow struct {
	cardDateKind
	Date                     dueDate
	ForecastP50, ForecastP85 string
	Risk                     []minicardRiskReason
}

// cardDates are the card's dates its board allows, in WeKan's order.
func (s *Server) cardDates(ctx context.Context, boardID string, card bson.M) []cardDateRow {
	var board bson.M
	_ = s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(boardID)}).Decode(&board)
	var out []cardDateRow
	for _, k := range cardDateKinds {
		if board[k.Allows] == false {
			continue
		}
		out = append(out, cardDateRow{cardDateKind: k, Date: dueDateOf(card[k.Field])})
	}
	return out
}

// canSetBoardDates is canSetCardDates for the board as a whole: whoever may
// change its cards but a Worker. A minicard's date opens the date picker for
// them (WeKan's minicard dates), and the picker is on the page for them.
func canSetBoardDates(b *Board, u *User) bool {
	m := b.member(u.ID)
	return b.Writable(u, "write", nil) && (m == nil || !m.IsWorker)
}

// canSetCardDates is canModifyCard, unless the member is a Worker.
func (s *Server) canSetCardDates(ctx context.Context, b *Board, u *User, c *Card) bool {
	m := b.member(u.ID)
	return b.WritableIn(ctx, s, u, "write", c) && (m == nil || !m.IsWorker)
}

func (s *Server) cardDateRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /b/{board}/cards/{card}/dates/{kind}", s.page(s.cardDatePage))
	m.HandleFunc("POST /b/{board}/cards/{card}/description", s.page(s.cardDescriptionPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/flow/{part}", s.page(s.cardBlockedPage))
}

// rawBoardAllows is a board document's allows* setting: on unless false.
func rawBoardAllows(board bson.M, field string) bool { return board[field] != false }

// cardDescriptionPage is descriptionForm's save: the card's description, by
// whoever may change the card but a Worker, unless the board hides the
// description's text; a change writes WeKan's a-changedDescription.
func (s *Server) cardDescriptionPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, _, ok := s.checklistTarget(w, r, u, false)
	if !ok {
		return
	}
	if !s.canSetCardDates(r.Context(), b, u, c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	if !s.boardAllows(r.Context(), b.ID, "allowsDescriptionText") {
		http.Error(w, "this board does not use card descriptions", http.StatusForbidden)
		return
	}
	desc := strings.TrimRight(r.FormValue("description"), " \t\r\n")
	if len(desc) > 100000 {
		http.Error(w, "the description is too long", http.StatusBadRequest)
		return
	}
	if desc != c.Description {
		set := bson.M{"description": desc}
		if _, err := s.cardsUpdateOne(r.Context(), u.ID, bson.M{"_id": eq(c.ID), "boardId": eq(b.ID)},
			bson.M{"$set": bson.M{"description": desc, "modifiedAt": time.Now().UTC()}}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.cardTextActivities(r.Context(), u, c, set)
	}
	s.backToCard(w, r, b, c)
}

// cardDatePage is setReceived/setStart/setDue/setEnd and their unset.
func (s *Server) cardDatePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, _, ok := s.checklistTarget(w, r, u, false)
	if !ok {
		return
	}
	var kind *cardDateKind
	for i := range cardDateKinds {
		if cardDateKinds[i].Kind == r.PathValue("kind") {
			kind = &cardDateKinds[i]
		}
	}
	if kind == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !s.canSetCardDates(r.Context(), b, u, c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	if !s.boardAllows(r.Context(), b.ID, kind.Allows) {
		http.Error(w, "this board does not use this date", http.StatusForbidden)
		return
	}
	at, del, why := datePickerValue(r)
	if why != "" {
		http.Error(w, why, http.StatusBadRequest)
		return
	}
	var before bson.M
	_ = s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(c.ID)}).Decode(&before)
	update := bson.M{"$unset": bson.M{kind.Field: ""}, "$set": bson.M{"modifiedAt": time.Now().UTC()}}
	if !del {
		update = bson.M{"$set": bson.M{kind.Field: *at, "modifiedAt": time.Now().UTC()}}
	}
	if _, err := s.cardsUpdateOne(r.Context(), u.ID, bson.M{"_id": eq(c.ID), "boardId": eq(b.ID)}, update); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var value any
	if !del {
		value = *at
	}
	s.cardDateActivity(r.Context(), u, before, kind.Field, value)
	if query := r.URL.Query(); query.Get("returnBoard") == "1" {
		query.Del("returnBoard")
		back := "/b/" + b.ID + "/" + b.Slug
		if len(query) > 0 {
			back += "?" + query.Encode()
		}
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	s.backToCard(w, r, b, c)
}

// A clear carries the old date alone. Clearing an absent date produces no activity.
func (s *Server) cardDateActivity(ctx context.Context, u *User, before bson.M, field string, value any) {
	old := before[field]
	if value == nil && (old == nil || old == "") {
		return
	}
	if old == nil {
		old = ""
	}
	act := bson.M{"username": u.Username, "boardId": before["boardId"], "cardId": before["_id"], // document, not a filter
		"cardTitle": before["title"], "timeKey": field, "timeOldValue": old,
		"listId": before["listId"], "swimlaneId": before["swimlaneId"]}
	if value != nil {
		act["timeValue"] = value
	}
	s.activity(ctx, u.ID, "a-"+field, act)
}

// isTimingClear is server/lib/timingChangeActivity.js isTimingClear: an
// a-<date> activity without a timeValue - a card date cleared.
func isTimingClear(a bson.M) bool {
	switch docString(a, "activityType") {
	case "a-receivedAt", "a-startAt", "a-dueAt", "a-endAt":
		v, ok := a["timeValue"]
		return !ok || v == nil || v == ""
	}
	return false
}
