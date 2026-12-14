package web

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func (s *Server) flowCardSource(ctx context.Context, card *Card, raw bson.M, viewer *User) (*Card, bson.M, *Board) {
	if card.Type == "cardType-linkedCard" {
		id := docString(raw, "linkedId")
		raw = nil
		if !validID(id) || s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(id), "deletedAt": nil}).Decode(&raw) != nil {
			return nil, nil, nil
		}
		card = &Card{}
		encoded, err := bson.Marshal(raw)
		if err != nil || bson.Unmarshal(encoded, card) != nil {
			return nil, nil, nil
		}
	}
	if card.Archived || raw["deletedAt"] != nil || (card.Type != "" && card.Type != "cardType-card") {
		return nil, nil, nil
	}
	board, err := s.boardFor(ctx, card.BoardID, viewer)
	if err != nil || board.Archived || (viewer != nil && !viewer.IsAdmin &&
		assignedOnlyOn(board, viewer) && !slices.Contains(card.Assignees, viewer.ID)) {
		return nil, nil, nil
	}
	return card, raw, board
}

var classOfServiceChoices = []string{"standard", "fixed-date", "expedite", "intangible"}

var moscowChoices = []string{"must", "should", "could", "wont"}

var wsjfParts = []struct{ Key, Label string }{
	{"businessValue", "wsjf-business-value"},
	{"timeCriticality", "wsjf-time-criticality"},
	{"riskReduction", "wsjf-risk-reduction"},
	{"jobSize", "wsjf-job-size"},
}
var wsjfScale = []int{1, 2, 3, 5, 8, 13, 20}

func wsjfPoints(raw any) int {
	value, ok := jsToNumber(raw)
	if !ok {
		value = historyNumber(raw)
	}
	for _, points := range wsjfScale {
		if value == float64(points) {
			return points
		}
	}
	return 0
}

func wsjfUpdate(part, value string) bson.M {
	for _, choice := range wsjfParts {
		if part != choice.Key {
			continue
		}
		path := "flow.wsjf." + choice.Key
		if value == "" {
			return bson.M{"$unset": bson.M{path: ""}}
		}
		if points, err := strconv.Atoi(value); err == nil && slices.Contains(wsjfScale, points) {
			return bson.M{"$set": bson.M{path: points}}
		}
	}
	return nil
}

func (s *Server) cardFlowPage(w http.ResponseWriter, r *http.Request, u *User) {
	board, card, _, ok := s.checklistTarget(w, r, u, false)
	if !ok {
		return
	}
	ctx := r.Context()
	var raw, settings bson.M
	_ = s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(card.ID), "boardId": board.ID}).Decode(&raw)
	_ = s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(board.ID)}).Decode(&settings)
	target, targetRaw, source := s.flowCardSource(ctx, card, raw, u)
	field, flag := "blocked", "allowsBlockedOnCard"
	if r.PathValue("part") == "moscow" {
		field, flag = "moscow", "allowsMoscowOnCard"
	} else if r.PathValue("part") == "wsjf" {
		field, flag = "wsjf", "allowsWsjfOnCard"
	} else if r.PathValue("part") == "class" {
		field, flag = "classOfService", "allowsClassOfServiceOnCard"
	}
	if target == nil || !boardFlag(settings, flag, false) ||
		!boardFlag(s.siteMinicardFields(ctx), field, true) || !source.WritableIn(ctx, s, u, "write", target) {
		http.Error(w, "card access forbidden", http.StatusForbidden)
		return
	}
	filter := bson.M{"_id": eq(target.ID), "boardId": eq(source.ID), "archived": bson.M{"$ne": true}, "deletedAt": nil}
	var update bson.M
	switch r.PathValue("part") {
	case "blocked":
		switch r.FormValue("blocked") {
		case "on":
			filter["flow.blocked"] = bson.M{"$ne": true}
			update = bson.M{"$set": bson.M{"flow.blocked": true, "flow.blockedAt": time.Now().UTC(), "flow.blockedBy": u.ID}}
		case "":
			update = bson.M{"$unset": bson.M{"flow.blocked": "", "flow.blockedAt": "", "flow.blockedBy": "", "flow.blockedReason": ""}}
		}
	case "class":
		value := r.FormValue("class")
		if value != "" && !slices.Contains(classOfServiceChoices, value) {
			break
		}
		s.classOfServiceMu.Lock()
		defer s.classOfServiceMu.Unlock()
		if value == "" {
			update = bson.M{"$unset": bson.M{"flow.classOfService": ""}}
		} else {
			if value == "expedite" && docString(asM(targetRaw["flow"]), "classOfService") != value {
				other := bson.M{"boardId": eq(source.ID), "_id": bson.M{"$ne": target.ID},
					"archived": bson.M{"$ne": true}, "dueComplete": bson.M{"$ne": true},
					"deletedAt": nil, "flow.classOfService": value}
				count, err := s.db.Collection("cards").CountDocuments(ctx, other)
				if err != nil {
					http.Error(w, "could not check Expedite limit", http.StatusInternalServerError)
					return
				}
				if count != 0 {
					http.Error(w, "expedite-limit", http.StatusConflict)
					return
				}
			}
			update = bson.M{"$set": bson.M{"flow.classOfService": value}}
		}
	case "moscow":
		value := r.FormValue("moscow")
		if value == "" {
			update = bson.M{"$unset": bson.M{"flow.moscow": ""}}
		} else if slices.Contains(moscowChoices, value) {
			update = bson.M{"$set": bson.M{"flow.moscow": value}}
		}
	case "wsjf":
		update = wsjfUpdate(r.FormValue("component"), r.FormValue("wsjf"))
	case "reason":
		reason := r.FormValue("reason")
		if len(utf16.Encode([]rune(reason))) <= 1000 && !strings.ContainsRune(reason, 0) {
			filter["flow.blocked"] = true
			update = bson.M{"$set": bson.M{"flow.blockedReason": strings.TrimSpace(reason)}}
		}
	}
	if update == nil {
		http.Error(w, "invalid Flow field value", http.StatusBadRequest)
		return
	}
	if _, err := s.cardsUpdateOne(ctx, u.ID, filter, update); err != nil {
		http.Error(w, "could not save Flow field", http.StatusInternalServerError)
		return
	}
	if source.ID != board.ID {
		s.hub.publishFrom(source.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	s.backToCard(w, r, board, card)
}
