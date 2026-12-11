package web

import (
	"errors"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// A checklist item and a comment one by one, at WeKan's addresses
// (server/models/checklistItems.js, server/models/cardComments.js).
func (s *Server) apiItemRoutes(m *http.ServeMux) {
	item := "/api/boards/{board}/cards/{card}/checklists/{checklist}/items/{item}"
	m.HandleFunc("GET "+item, s.api(s.apiChecklistItem))
	m.HandleFunc("PUT "+item, s.api(s.apiEditChecklistItem))
	m.HandleFunc("DELETE "+item, s.api(s.apiDeleteChecklistItem))
	m.HandleFunc("GET /api/boards/{board}/comments", s.api(s.apiBoardComments))
	comment := "/api/boards/{board}/cards/{card}/comments/{comment}"
	m.HandleFunc("GET "+comment, s.api(s.apiComment))
	m.HandleFunc("PUT "+comment, s.api(s.apiEditComment))
	m.HandleFunc("DELETE "+comment, s.api(s.apiDeleteComment))
	card := "/api/boards/{board}/lists/{list}/cards/{card}"
	m.HandleFunc("POST "+card+"/archive", s.api(s.apiArchiveCard(true)))
	m.HandleFunc("POST "+card+"/unarchive", s.api(s.apiArchiveCard(false)))
	m.HandleFunc("POST "+card+"/customFields/{field}", s.api(s.apiSetCardField))
	m.HandleFunc("GET /api/boards/{board}/cardsByCustomField/{field}/{value}", s.api(s.apiCardsByField))
	m.HandleFunc("GET /api/boards/{board}/swimlanes/{swimlane}/cards", s.api(s.apiSwimlaneCards))
	m.HandleFunc("GET /api/cards/{card}", s.api(s.apiCardByID))
}

// itemOf is the request's checklist item, when it is of that checklist, of that
// card, of that board - or 404.
func (s *Server) itemOf(w http.ResponseWriter, r *http.Request, b *Board) bson.M {
	card, cl, id := r.PathValue("card"), r.PathValue("checklist"), r.PathValue("item")
	var it bson.M
	var c Card
	if !validID(card) || !validID(cl) || !validID(id) ||
		s.db.Collection("checklistItems").FindOne(r.Context(), bson.M{"_id": eq(id), "cardId": eq(card), "checklistId": eq(cl)}).Decode(&it) != nil ||
		s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(card), "boardId": b.ID}).Decode(&c) != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{})
		return nil
	}
	return it
}

func (s *Server) apiChecklistItem(w http.ResponseWriter, r *http.Request, u *User) {
	if b := s.apiBoardFor(w, r, u, false); b != nil {
		if it := s.itemOf(w, r, b); it != nil {
			writeJSON(w, http.StatusOK, it)
		}
	}
}

var isoDateTime = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,3})?(?:Z|[+-]\d{2}:\d{2})$`)

// parseDueAt is WeKan's server/lib/checklistDeadlines.js: absent, null, or an
// ISO 8601 date-time with its time zone.
func parseDueAt(req map[string]any) (set bool, due *time.Time, err error) {
	v, ok := req["dueAt"]
	if !ok {
		return false, nil, nil
	}
	if v == nil {
		return true, nil, nil
	}
	str, isString := v.(string)
	if !isString || !isoDateTime.MatchString(str) {
		return false, nil, errors.New("dueAt must be an ISO 8601 date-time with timezone, or null")
	}
	t, perr := time.Parse(time.RFC3339Nano, str)
	if perr != nil {
		return false, nil, errors.New("dueAt is not a valid date-time")
	}
	t = t.UTC()
	return true, &t, nil
}

// isTrue is WeKan's: the text "true", or a true boolean.
func isTrue(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	str, _ := v.(string)
	return strings.ToLower(str) == "true"
}

func (s *Server) apiEditChecklistItem(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	it := s.itemOf(w, r, b)
	if it == nil {
		return
	}
	var card Card
	if s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(docString(it, "cardId")), "boardId": b.ID, "deletedAt": nil}).Decode(&card) != nil {
		apiError(w, http.StatusNotFound, "Card not found")
		return
	}
	if s.refuseInList(r.Context(), b, card.ListID, u, "write", "rest:checklist-item") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	var req map[string]any
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	update := bson.M{}
	set := bson.M{}
	hasDue, due, err := parseDueAt(req)
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if hasDue && due == nil {
		update["$unset"] = bson.M{"dueAt": ""}
	} else if hasDue {
		set["dueAt"] = *due
	}
	if v, ok := req["isFinished"]; ok {
		set["isFinished"] = isTrue(v)
	}
	if v, ok := req["title"]; ok {
		t, isString := v.(string)
		if !isString || strings.TrimSpace(t) == "" || len(t) > 10000 {
			apiError(w, http.StatusBadRequest, "a checklist item needs a title")
			return
		}
		set["title"] = t
	}
	if len(set) > 0 {
		update["$set"] = set
	}
	if len(update) > 0 {
		ctx := r.Context()
		filter := bson.M{"_id": it["_id"], "cardId": eq(card.ID), "checklistId": it["checklistId"]}
		var checklist bson.M
		wasFinished, _ := it["isFinished"].(bool)
		isFinished, hasCompletion := set["isFinished"].(bool)
		changing := hasCompletion && wasFinished != isFinished
		wasComplete := false
		if hasCompletion {
			filter["isFinished"] = bson.M{"$ne": true}
			if wasFinished {
				filter["isFinished"] = true
			}
		}
		if changing && s.db.Collection("checklists").FindOne(ctx, bson.M{"_id": eq(docString(it, "checklistId")), "cardId": eq(card.ID)}).Decode(&checklist) == nil {
			wasComplete = s.checklistFinished(ctx, checklist)
		}
		result, err := s.entityUpdateOne(ctx, u.ID, "checklistItem", filter, update)
		if err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if result.MatchedCount == 0 {
			apiError(w, http.StatusConflict, "Checklist item changed")
			return
		}
		if changing && result.ModifiedCount > 0 {
			kind := "uncheckedItem"
			if isFinished {
				kind = "checkedItem"
			}
			place := func() bson.M {
				return bson.M{"boardId": b.ID, "cardId": card.ID, "listId": card.ListID,
					"swimlaneId": card.SwimlaneID, "checklistId": it["checklistId"]}
			}
			checklistActivity := func(kind string) {
				fields := place()
				fields["checklistName"] = checklist["title"]
				s.activity(ctx, u.ID, kind, fields)
			}
			if wasComplete {
				checklistActivity("uncompleteChecklist")
			}
			fields := place()
			fields["checklistItemId"], fields["checklistItemName"] = it["_id"], it["title"]
			fields["checklistName"] = checklist["title"]
			if title, ok := set["title"]; ok {
				fields["checklistItemName"] = title
			}
			s.activity(ctx, u.ID, kind, fields)
			if checklist != nil && s.checklistFinished(ctx, checklist) {
				checklistActivity("completeChecklist")
			}
		}
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"_id": it["_id"]})
}

func (s *Server) apiDeleteChecklistItem(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	it := s.itemOf(w, r, b)
	if it == nil {
		return
	}
	var card Card
	if s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(docString(it, "cardId")), "boardId": b.ID, "deletedAt": nil}).Decode(&card) != nil {
		apiError(w, http.StatusNotFound, "Card not found")
		return
	}
	if s.refuseInList(r.Context(), b, card.ListID, u, "write", "rest:checklist-item") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if err := s.deleteChecklistItem(r.Context(), u.ID, &card, it); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]any{"_id": it["_id"]})
}

func (s *Server) commentOf(w http.ResponseWriter, r *http.Request, b *Board) bson.M {
	card, id := r.PathValue("card"), r.PathValue("comment")
	var cm bson.M
	if !validID(card) || !validID(id) ||
		s.db.Collection("card_comments").FindOne(r.Context(), bson.M{"_id": eq(id), "cardId": eq(card), "boardId": b.ID}).Decode(&cm) != nil {
		apiError(w, http.StatusNotFound, "Comment not found")
		return nil
	}
	return cm
}

func (s *Server) apiComment(w http.ResponseWriter, r *http.Request, u *User) {
	if b := s.apiBoardFor(w, r, u, false); b != nil {
		if cm := s.commentOf(w, r, b); cm != nil {
			writeJSON(w, http.StatusOK, cm)
		}
	}
}

// mayChangeComment is WeKan's assertCanMutateComment: the author always; a
// board admin unless the board restricts comment editing (GHSA-pqr4-rxgp-hv2m).
// Trying another's comment is a canary (CommentBleed), never a disabled account.
func (s *Server) mayChangeComment(w http.ResponseWriter, r *http.Request, u *User, b *Board, cm bson.M, verb string) bool {
	author, _ := cm["userId"].(string)
	if author == "" || author == u.ID {
		return true
	}
	var raw bson.M
	_ = s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": b.ID}).Decode(&raw)
	if b.AdminOf(u.ID) && raw["restrictCommentEditing"] != true {
		return true
	}
	s.recordSecurity(r, securityEvent{Key: "authz.comment", Action: "detected", Source: "canary:comment.foreign-" + verb, UserID: u.ID,
		Detail: "tried to " + verb + " another user's comment over the REST API"})
	apiError(w, http.StatusForbidden, "You are not allowed to edit or delete another user's comment on this board.")
	return false
}

func (s *Server) apiEditComment(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, false)
	if b == nil {
		return
	}
	cm := s.commentOf(w, r, b)
	if cm == nil {
		return
	}
	var req struct {
		Comment string `json:"comment"`
	}
	_ = decodeJSON(r, &req)
	text := strings.TrimSpace(req.Comment)
	if text == "" || len(text) > 100000 {
		apiError(w, http.StatusBadRequest, "Missing required parameter: comment")
		return
	}
	if !s.mayChangeComment(w, r, u, b, cm, "edit") {
		return
	}
	if err := s.saveCommentEdit(r, b, u, cm, text); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"_id": cm["_id"]})
}

func (s *Server) saveCommentEdit(r *http.Request, b *Board, u *User, cm bson.M, text string) error {
	result, err := s.entityUpdateOne(r.Context(), u.ID, "comment", bson.M{"_id": cm["_id"], "boardId": b.ID, "cardId": cm["cardId"], "text": bson.M{"$ne": text}},
		bson.M{"$set": bson.M{"text": text, "modifiedAt": time.Now().UTC()}})
	if err != nil {
		return err
	}
	if result.ModifiedCount > 0 {
		s.commentChangeActivity(r, b, u, cm, "editComment", text)
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return nil
}

func (s *Server) commentChangeActivity(r *http.Request, b *Board, u *User, cm bson.M, kind, text string) {
	var c Card
	if s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(docString(cm, "cardId")), "boardId": b.ID}).Decode(&c) != nil {
		return
	}
	s.activity(r.Context(), u.ID, kind, bson.M{"boardId": b.ID, "cardId": c.ID, "commentId": cm["_id"],
		"commentText": text, "listId": c.ListID, "swimlaneId": c.SwimlaneID})
}

func (s *Server) editCommentPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cm := s.commentOf(w, r, b)
	if cm == nil {
		return
	}
	var c Card
	if s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(idString(cm["cardId"])), "boardId": b.ID, "deletedAt": nil}).Decode(&c) != nil {
		http.NotFound(w, r)
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", &c) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if !s.mayChangeComment(w, r, u, b, cm, "edit") {
		return
	}
	text := strings.TrimSpace(r.PostFormValue("comment"))
	if text == "" || len(text) > 100000 || strings.ContainsRune(text, 0) {
		http.Error(w, "Invalid comment", http.StatusBadRequest)
		return
	}
	if err := s.saveCommentEdit(r, b, u, cm, text); err != nil {
		http.Error(w, "Could not edit comment", http.StatusInternalServerError)
		return
	}
	s.backToCard(w, r, b, &c)
}

func (s *Server) apiDeleteComment(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, false)
	if b == nil {
		return
	}
	cm := s.commentOf(w, r, b)
	if cm == nil || !s.mayChangeComment(w, r, u, b, cm, "delete") {
		return
	}
	if !s.removeComment(w, r, b, u, cm) {
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]any{"_id": r.PathValue("card")}) // WeKan answers the card's id
}

func (s *Server) removeComment(w http.ResponseWriter, r *http.Request, b *Board, u *User, cm bson.M) bool {
	result, err := s.deleteOneRecorded(r.Context(), u.ID, "comment", bson.M{"_id": cm["_id"], "boardId": b.ID, "cardId": cm["cardId"], "text": cm["text"]})
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	if result.DeletedCount == 0 {
		apiError(w, http.StatusConflict, "Comment changed")
		return false
	}
	s.commentChangeActivity(r, b, u, cm, "deleteComment", docString(cm, "text"))
	return true
}

func (s *Server) deleteCommentPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	c := s.cardOnBoard(w, r, b)
	if c == nil {
		return
	}
	cm := s.commentOf(w, r, b)
	if cm == nil {
		return
	}
	if docString(cm, "userId") != u.ID || !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if s.removeComment(w, r, b, u, cm) {
		s.backToCard(w, r, b, c)
	}
}

// apiArchiveCard is WeKan's archive and unarchive of one card: write access,
// an open card archived, an archived one restored.
func (s *Server) apiArchiveCard(archive bool) apiHandler {
	return func(w http.ResponseWriter, r *http.Request, u *User) {
		b := s.apiBoardFor(w, r, u, true)
		if b == nil {
			return
		}
		card, list := r.PathValue("card"), r.PathValue("list")
		var c Card
		scope := bson.M{"_id": eq(card), "listId": eq(list), "boardId": b.ID, "archived": !archive, "deletedAt": nil}
		if !validID(card) || !validID(list) || s.db.Collection("cards").FindOne(r.Context(),
			scope).Decode(&c) != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "Card not found"})
			return
		}
		now := time.Now().UTC()
		update := bson.M{"$set": bson.M{"archived": true, "archivedAt": now, "modifiedAt": now}}
		answer := map[string]any{"_id": c.ID, "archived": true, "archivedAt": now}
		kind := "archivedCard"
		if !archive {
			update = bson.M{"$set": bson.M{"archived": false, "modifiedAt": now}, "$unset": bson.M{"archivedAt": ""}}
			answer, kind = map[string]any{"_id": c.ID, "archived": false}, "restoredCard"
		}
		result, err := s.cardsUpdateOne(r.Context(), u.ID, scope, update)
		if err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if result.MatchedCount == 0 {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "Card not found"})
			return
		}
		s.activity(r.Context(), u.ID, kind, bson.M{"boardId": b.ID, "cardId": c.ID, "listId": c.ListID, "swimlaneId": c.SwimlaneID})
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		writeJSON(w, http.StatusOK, answer)
	}
}

// apiSetCardField sets the value of one of the card's custom fields, as WeKan:
// only a field the card already has is changed.
func (s *Server) apiSetCardField(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	card, list, field := r.PathValue("card"), r.PathValue("list"), r.PathValue("field")
	var raw bson.M
	if !validID(card) || !validID(list) || s.db.Collection("cards").FindOne(r.Context(),
		bson.M{"_id": eq(card), "listId": eq(list), "boardId": b.ID, "archived": false, "deletedAt": nil}).Decode(&raw) != nil {
		apiError(w, http.StatusNotFound, "Card not found")
		return
	}
	var definition struct {
		AdminOnly bool `bson:"adminOnly"`
		ReadOnly  bool `bson:"readOnly"`
	}
	if !validID(field) || s.db.Collection("customFields").FindOne(r.Context(),
		bson.M{"_id": eq(field), "boardIds": b.ID}).Decode(&definition) != nil {
		apiError(w, http.StatusNotFound, "Custom field not found")
		return
	}
	member := b.member(u.ID)
	if definition.ReadOnly || (definition.AdminOnly && (member == nil || !member.IsAdmin)) {
		apiError(w, http.StatusForbidden, "Custom-field write forbidden")
		return
	}
	var req map[string]any
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	value := req["value"]
	if !ruleValue(value, true) { // text, a number, true or false, or a list of them
		apiError(w, http.StatusBadRequest, "a custom field's value is text, a number, true or false, or a list of them")
		return
	}
	attached, changed := false, false
	fields := bson.A{}
	arr, _ := raw["customFields"].(bson.A)
	for _, e := range arr {
		d, _ := e.(bson.D)
		m := docMap(d)
		if m["_id"] == field {
			attached = true
			changed = !sameFieldValue(m["value"], value)
			m = map[string]any{"_id": m["_id"], "value": value}
		}
		fields = append(fields, m)
	}
	if !attached {
		apiError(w, http.StatusConflict, "Custom field is not attached to this card")
		return
	}
	scope := bson.M{"_id": raw["_id"], "boardId": b.ID, "listId": eq(list), "archived": false, "deletedAt": nil}
	filter := bson.M{}
	for key, val := range scope {
		filter[key] = val
	}
	filter["customFields"] = arr
	result, err := s.cardsUpdateOne(r.Context(), u.ID, filter, bson.M{"$set": bson.M{"customFields": fields}})
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if result.MatchedCount == 0 {
		if err := s.db.Collection("cards").FindOne(r.Context(), scope).Err(); err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				apiError(w, http.StatusNotFound, "Card not found")
			} else {
				apiError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		apiError(w, http.StatusConflict, "Card custom fields changed")
		return
	}
	if changed && result.ModifiedCount > 0 {
		kind := "setCustomField"
		if value == nil {
			kind = "unsetCustomField"
		}
		s.activity(r.Context(), u.ID, kind, bson.M{"boardId": b.ID, "cardId": raw["_id"], "listId": list, // document, not a filter
			"swimlaneId": raw["swimlaneId"], "customFieldId": field, "value": value})
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]any{"_id": raw["_id"], "customFields": fields})
}

func (s *Server) findCards(w http.ResponseWriter, r *http.Request, filter bson.M) []bson.M {
	cur, err := s.db.Collection("cards").Find(r.Context(), filter, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return nil
	}
	cards := []bson.M{}
	if err := cur.All(r.Context(), &cards); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return nil
	}
	return cards
}

// apiCardsByField: the board's open cards whose custom field has the value.
func (s *Server) apiCardsByField(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, false)
	if b == nil {
		return
	}
	field := r.PathValue("field")
	if !validID(field) {
		writeJSON(w, http.StatusOK, []bson.M{})
		return
	}
	// AdminFieldBleed: a field whose value the caller may not read - an
	// admin-only one, or one not defined on this board - is 403, as in WeKan:
	// which cards hold a value would tell them the value.
	fr := s.fieldReaderFor(r.Context(), b, u)
	if !fr.mayRead(field) {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if cards := s.findCards(w, r, bson.M{"boardId": b.ID, "archived": false,
		"customFields": bson.M{"$elemMatch": bson.M{"_id": eq(field), "value": eq(r.PathValue("value"))}}}); cards != nil {
		for _, c := range cards {
			fr.redactCard(c)
		}
		writeJSON(w, http.StatusOK, cards)
	}
}

// apiSwimlaneCards: a swimlane's open cards, in WeKan's short form.
func (s *Server) apiSwimlaneCards(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, false)
	if b == nil {
		return
	}
	sw := r.PathValue("swimlane")
	if !validID(sw) {
		writeConditionalJSON(w, r, []bson.M{})
		return
	}
	cards := s.findCards(w, r, bson.M{"boardId": b.ID, "swimlaneId": eq(sw), "archived": false})
	if cards == nil {
		return
	}
	out := make([]map[string]any, 0, len(cards))
	reader := s.fieldReaderFor(r.Context(), b, u)
	for _, c := range cards {
		item := map[string]any{"_id": c["_id"], "title": c["title"], "description": c["description"], "listId": c["listId"],
			"receivedAt": c["receivedAt"], "startAt": c["startAt"], "dueAt": c["dueAt"], "endAt": c["endAt"],
			"assignees": c["assignees"], "sort": c["sort"]}
		addCardSyncFields(reader, c, item)
		out = append(out, item)
	}
	s.addCardRelatedCounts(r, b.ID, out)
	writeConditionalJSON(w, r, out)
}

func addCardSyncFields(reader *fieldReader, card bson.M, item map[string]any) {
	reader.redactCard(card)
	for _, key := range []string{"modifiedAt", "dateLastActivity", "labelIds", "members", "customFields"} {
		item[key] = card[key]
	}
}

func (s *Server) addCardRelatedCounts(r *http.Request, boardID string, cards []map[string]any) {
	const batchSize = 250
	for start := 0; start < len(cards); start += batchSize {
		batch := cards[start:min(start+batchSize, len(cards))]
		byID := make(map[string]map[string]any, len(batch))
		ids := make([]string, 0, len(batch))
		for _, card := range batch {
			id, _ := card["_id"].(string)
			byID[id] = card
			ids = append(ids, id)
			card["commentsCount"], card["lastCommentAt"] = 0, nil
			card["checklistItemsTotal"], card["checklistItemsFinished"], card["attachmentsCount"] = 0, 0, 0
		}
		ctx := r.Context()
		cardIDs := bson.M{"$in": ids}
		for _, comment := range s.findDocs(ctx, "card_comments", bson.M{"boardId": eq(boardID), "cardId": cardIDs},
			options.Find().SetProjection(bson.M{"cardId": 1, "createdAt": 1})) {
			id, _ := comment["cardId"].(string)
			if card := byID[id]; card != nil {
				card["commentsCount"] = card["commentsCount"].(int) + 1
				at, ok := timeOf(comment["createdAt"])
				last, hasLast := timeOf(card["lastCommentAt"])
				if ok && (!hasLast || at.After(last)) {
					card["lastCommentAt"] = at
				}
			}
		}
		for _, item := range s.findDocs(ctx, "checklistItems", bson.M{"cardId": cardIDs},
			options.Find().SetProjection(bson.M{"cardId": 1, "isFinished": 1})) {
			id, _ := item["cardId"].(string)
			if card := byID[id]; card != nil {
				card["checklistItemsTotal"] = card["checklistItemsTotal"].(int) + 1
				if done, _ := item["isFinished"].(bool); done {
					card["checklistItemsFinished"] = card["checklistItemsFinished"].(int) + 1
				}
			}
		}
		for _, attachment := range s.findDocs(ctx, "attachments",
			bson.M{"meta.boardId": eq(boardID), "meta.cardId": cardIDs, "deletedAt": nil},
			options.Find().SetProjection(bson.M{"meta.cardId": 1})) {
			meta, _ := attachment["meta"].(map[string]any)
			id, _ := meta["cardId"].(string)
			if card := byID[id]; card != nil {
				card["attachmentsCount"] = card["attachmentsCount"].(int) + 1
			}
		}
	}
}

// cardWithChecklists is WeKan's: the card, and its checklists with their items.
func (s *Server) cardWithChecklists(r *http.Request, b *Board, u *User, card bson.M) bson.M {
	// AdminFieldBleed: an admin-only field's value only for its board's admins.
	s.fieldReaderFor(r.Context(), b, u).redactCard(card)
	cur, err := s.db.Collection("checklists").Find(r.Context(), bson.M{"cardId": card["_id"]}, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	lists := []bson.M{}
	if err == nil {
		_ = cur.All(r.Context(), &lists)
	}
	out := make([]bson.M, 0, len(lists))
	for _, cl := range lists {
		ic, err := s.db.Collection("checklistItems").Find(r.Context(), bson.M{"checklistId": cl["_id"], "cardId": card["_id"]},
			options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
		items := []bson.M{}
		if err == nil {
			_ = ic.All(r.Context(), &items)
		}
		short := make([]bson.M, 0, len(items))
		for _, it := range items {
			short = append(short, bson.M{"_id": it["_id"], "title": it["title"], "isFinished": it["isFinished"], "dueAt": it["dueAt"]})
		}
		cl["items"] = short
		if cl["dueAt"] == nil {
			cl["dueAt"] = nil
		}
		out = append(out, cl)
	}
	for _, date := range cardDateKinds {
		switch value := card[date.Field].(type) {
		case bson.DateTime:
			card[date.Field] = value.Time().UTC().Format("2006-01-02T15:04:05.000Z")
		}
	}
	card["checklists"] = out
	return card
}

// apiCardByID: a card by its id alone, for whoever may read its board.
func (s *Server) apiCardByID(w http.ResponseWriter, r *http.Request, u *User) {
	id := r.PathValue("card")
	var card bson.M
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id)}).Decode(&card) != nil {
		apiError(w, http.StatusNotFound, "Card not found")
		return
	}
	boardID, _ := card["boardId"].(string)
	r.SetPathValue("board", boardID)
	if b := s.apiBoardFor(w, r, u, false); b != nil {
		writeRESTRevision(w, card, s.cardWithChecklists(r, b, u, maps.Clone(card)))
	}
}
