package web

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// More of WeKan's REST API, in WeKan's shapes and collections: swimlanes and
// lists one by one, custom fields, checklists and their items, card comments
// and logging out. WeKan's own tests/playwright/specs/23-rest-api-more.e2e.js
// runs these against Weddy.
func (s *Server) apiMoreRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /users/logout", s.api(s.apiLogout))
	m.HandleFunc("POST /api/boards/{board}/swimlanes", s.api(s.apiAddSwimlane))
	m.HandleFunc("GET /api/boards/{board}/swimlanes/{id}", s.api(s.apiGetOne("swimlanes")))
	m.HandleFunc("PUT /api/boards/{board}/swimlanes/{id}", s.api(s.apiRename("swimlanes")))
	m.HandleFunc("DELETE /api/boards/{board}/swimlanes/{id}", s.api(s.apiDelete("swimlanes")))
	m.HandleFunc("GET /api/boards/{board}/lists/{id}", s.api(s.apiGetOne("lists")))
	m.HandleFunc("PUT /api/boards/{board}/lists/{id}", s.api(s.apiRename("lists")))
	m.HandleFunc("DELETE /api/boards/{board}/lists/{id}", s.api(s.apiDelete("lists")))
	m.HandleFunc("GET /api/boards/{board}/custom-fields", s.api(s.apiCustomFields))
	m.HandleFunc("POST /api/boards/{board}/custom-fields", s.api(s.apiAddCustomField))
	m.HandleFunc("GET /api/boards/{board}/custom-fields/{id}", s.api(s.apiCustomField))
	m.HandleFunc("DELETE /api/boards/{board}/custom-fields/{id}", s.api(s.apiDeleteCustomField))
	m.HandleFunc("GET /api/boards/{board}/cards/{card}/checklists", s.api(s.apiChecklists))
	m.HandleFunc("POST /api/boards/{board}/cards/{card}/checklists", s.api(s.apiAddChecklist))
	m.HandleFunc("GET /api/boards/{board}/cards/{card}/checklists/{id}", s.api(s.apiChecklist))
	m.HandleFunc("PUT /api/boards/{board}/cards/{card}/checklists/{id}", s.api(s.apiEditChecklist))
	m.HandleFunc("DELETE /api/boards/{board}/cards/{card}/checklists/{id}", s.api(s.apiDeleteChecklist))
	m.HandleFunc("POST /api/boards/{board}/cards/{card}/checklists/{id}/items", s.api(s.apiAddChecklistItem))
	m.HandleFunc("GET /api/boards/{board}/cards/{card}/comments", s.api(s.apiComments))
	m.HandleFunc("POST /api/boards/{board}/cards/{card}/comments", s.api(s.apiAddComment))
}

// apiLogout ends the session of the presented token, as WeKan's #1437.
func (s *Server) apiLogout(w http.ResponseWriter, r *http.Request, u *User) {
	s.dropToken(r.Context(), strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")))
	writeJSON(w, http.StatusOK, map[string]string{"_id": u.ID})
}

func titleOf(w http.ResponseWriter, r *http.Request) (map[string]any, string, bool) {
	var req map[string]any
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return nil, "", false
	}
	title, _ := req["title"].(string)
	title = strings.TrimSpace(title)
	if title == "" || len(title) > 1000 {
		apiError(w, http.StatusBadRequest, "a title is needed")
		return nil, "", false
	}
	return req, title, true
}

func (s *Server) apiAddSwimlane(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	_, title, ok := titleOf(w, r)
	if !ok {
		return
	}
	now := time.Now().UTC()
	sw := bson.M{"_id": randomID(), "title": title, "boardId": b.ID, "archived": false, "type": "swimlane",
		"sort": s.nextSort(r.Context(), "swimlanes", bson.M{"boardId": b.ID}), "createdAt": now, "modifiedAt": now}
	if _, err := s.db.Collection("swimlanes").InsertOne(r.Context(), sw); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.activity(r.Context(), u.ID, "createSwimlane", bson.M{"boardId": b.ID, "swimlaneId": sw["_id"]})
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]any{"_id": sw["_id"]})
}

// oneOf is the document of coll with the path's id on the path's board.
func (s *Server) oneOf(w http.ResponseWriter, r *http.Request, b *Board, coll string) bson.M {
	id := r.PathValue("id")
	scope := bson.M{"_id": eq(id), "boardId": b.ID}
	if coll == "lists" {
		scope["deletedAt"] = nil
	}
	var doc bson.M
	if !validID(id) || s.db.Collection(coll).FindOne(r.Context(), scope).Decode(&doc) != nil {
		apiError(w, http.StatusNotFound, "not found")
		return nil
	}
	return doc
}

func (s *Server) apiGetOne(coll string) apiHandler {
	return func(w http.ResponseWriter, r *http.Request, u *User) {
		if b := s.apiBoardFor(w, r, u, false); b != nil {
			if doc := s.oneOf(w, r, b, coll); doc != nil {
				writeRESTRevision(w, doc, maps.Clone(doc))
			}
		}
	}
}

func (s *Server) restListLane(ctx context.Context, boardID string, req map[string]any) (string, bool, error) {
	raw, present := req["swimlaneId"]
	if raw == nil || raw == "" {
		return "", present, nil
	}
	lane, ok := raw.(string)
	if !ok || !validID(lane) || s.db.Collection("swimlanes").FindOne(ctx,
		bson.M{"_id": eq(lane), "boardId": boardID, "archived": false}).Err() != nil {
		return "", true, errors.New("swimlaneId must identify an active swimlane on this board")
	}
	return lane, true, nil
}

func (s *Server) apiRename(coll string) apiHandler {
	return func(w http.ResponseWriter, r *http.Request, u *User) {
		b := s.apiBoardFor(w, r, u, true)
		if b == nil {
			return
		}
		doc := s.oneOf(w, r, b, coll)
		if doc == nil {
			return
		}
		if !checkRESTRevision(w, r, doc) {
			return
		}
		var req map[string]any
		if err := decodeJSON(r, &req); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		set := bson.M{}
		lane := ""
		if coll == "lists" {
			var specified bool
			var err error
			lane, specified, err = s.restListLane(r.Context(), b.ID, req)
			if err != nil {
				apiError(w, http.StatusBadRequest, err.Error())
				return
			}
			if specified {
				set["swimlaneId"] = lane
			}
		}
		if raw, present := req["title"]; present && (coll != "lists" || (raw != nil && raw != "")) {
			title, _ := raw.(string)
			title = strings.TrimSpace(title)
			if title == "" || len(title) > 1000 {
				apiError(w, http.StatusBadRequest, "a title is needed")
				return
			}
			set["title"] = title
		}
		if raw := req["color"]; coll == "lists" && raw != nil && raw != "" {
			color, ok := raw.(string)
			if !ok || (!cardColors[color] && !hexColor.MatchString(color)) {
				apiError(w, http.StatusBadRequest, "Invalid list color")
				return
			}
			set["color"] = color
		}
		if raw, present := req["starred"]; coll == "lists" && present {
			switch raw {
			case true, "true":
				set["starred"] = true
			case false, "false":
				set["starred"] = false
			default:
				apiError(w, http.StatusBadRequest, "Invalid starred value")
				return
			}
		}
		if raw := req["wipLimit"]; coll == "lists" && raw != nil {
			if !b.AdminOf(u.ID) {
				apiError(w, http.StatusForbidden, "Board administration required")
				return
			}
			limit, ok := raw.(map[string]any)
			if !ok {
				apiError(w, http.StatusBadRequest, "Invalid WIP limit")
				return
			}
			value := float64(1)
			if rawValue, present := limit["value"]; present {
				value, ok = rawValue.(float64)
				if !ok || math.Abs(value) > 9007199254740991 || value != math.Trunc(value) {
					apiError(w, http.StatusBadRequest, "Invalid WIP limit")
					return
				}
			}
			set["wipLimit.value"] = value
			for _, flag := range []string{"enabled", "soft"} {
				value := false
				if rawFlag, present := limit[flag]; present {
					value, ok = rawFlag.(bool)
					if !ok {
						apiError(w, http.StatusBadRequest, "Invalid WIP "+flag+" flag")
						return
					}
				}
				set["wipLimit."+flag] = value
			}
		}
		if len(set) == 0 {
			if coll == "lists" {
				writeJSON(w, http.StatusNotFound, map[string]string{"message": "Error"})
				return
			}
			apiError(w, http.StatusBadRequest, "a title is needed")
			return
		}
		set["modifiedAt"] = time.Now().UTC()
		ctx := r.Context()
		store := s.db.Collection(coll)
		result, err := store.UpdateOne(ctx, restRevisionScope(doc, set), bson.M{"$set": set})
		if err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if result.MatchedCount == 0 {
			apiError(w, http.StatusPreconditionFailed, "Revision no longer matches")
			return
		}
		if result.ModifiedCount != 0 {
			var after bson.M
			if store.FindOne(ctx, bson.M{"_id": doc["_id"]}).Decode(&after) == nil {
				s.recordEntityUpdate(ctx, u.ID, strings.TrimSuffix(coll, "s"), doc, after, bson.M{"$set": set})
			}
		}
		if lane != "" && lane != docString(doc, "swimlaneId") {
			if _, err := s.db.Collection("cards").UpdateMany(r.Context(),
				bson.M{"boardId": b.ID, "listId": doc["_id"], "swimlaneId": bson.M{"$ne": lane}},
				bson.M{"$set": bson.M{"swimlaneId": lane, "modifiedAt": set["modifiedAt"]}}); err != nil {
				apiError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		writeJSON(w, http.StatusOK, map[string]any{"_id": doc["_id"]})
	}
}

// apiDelete removes a swimlane or a list - and its cards, as WeKan does.
func (s *Server) apiDelete(coll string) apiHandler {
	return func(w http.ResponseWriter, r *http.Request, u *User) {
		b := s.apiBoardFor(w, r, u, true)
		if b == nil {
			return
		}
		id := r.PathValue("id")
		ctx := r.Context()
		message := "Swimlane not found"
		if coll == "lists" {
			message = "List not found"
		}
		notFound := func() {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": message})
		}
		if !validID(id) {
			notFound()
			return
		}
		scope := bson.M{"_id": eq(id), "boardId": b.ID}
		var doc bson.M
		err := s.db.Collection(coll).FindOne(ctx, scope).Decode(&doc)
		if errors.Is(err, mongo.ErrNoDocuments) {
			notFound()
			return
		}
		if err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if coll == "lists" {
			if doc["deletedAt"] != nil {
				notFound()
				return
			}
			if s.refuseInList(ctx, b, id, u, "write", "rest:list-delete") {
				apiError(w, http.StatusForbidden, "Forbidden")
				return
			}
			_, removed, err := s.softRemoveList(ctx, u, doc)
			if err != nil {
				apiError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if !removed {
				notFound()
				return
			}
		} else {
			for _, list := range s.swimlaneLists(ctx, b, id) {
				if s.refuseInList(ctx, b, docString(list, "_id"), u, "write", "rest:swimlane-delete") {
					apiError(w, http.StatusForbidden, "Forbidden")
					return
				}
			}
			res, err := s.db.Collection(coll).DeleteOne(ctx, scope)
			if err != nil {
				apiError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if res.DeletedCount == 0 {
				notFound()
				return
			}
			if _, err := s.db.Collection("cards").DeleteMany(ctx, bson.M{"boardId": b.ID, "swimlaneId": eq(id)}); err != nil {
				apiError(w, http.StatusInternalServerError, err.Error())
				return
			}
			s.activity(ctx, u.ID, "removeSwimlane", bson.M{"boardId": b.ID, "swimlaneId": id, "title": doc["title"]})
			s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		}
		writeJSON(w, http.StatusOK, map[string]string{"_id": id})
	}
}

var customFieldTypes = map[string]bool{"text": true, "number": true, "date": true, "dropdown": true, "currency": true,
	"checkbox": true, "stringtemplate": true}

func (s *Server) apiCustomFields(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, false)
	if b == nil {
		return
	}
	cur, err := s.db.Collection("customFields").Find(r.Context(), bson.M{"boardIds": b.ID})
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	docs := []bson.M{}
	_ = cur.All(r.Context(), &docs)
	out := make([]map[string]any, 0, len(docs))
	for _, d := range docs {
		out = append(out, map[string]any{"_id": d["_id"], "name": d["name"], "type": d["type"]})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiAddCustomField(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	var req struct {
		Name     string          `json:"name"`
		Type     string          `json:"type"`
		Settings json.RawMessage `json:"settings"`

		ShowOnCard          bool `json:"showOnCard"`
		AutomaticallyOnCard bool `json:"automaticallyOnCard"`
		ShowLabelOnMiniCard bool `json:"showLabelOnMiniCard"`
		ShowSumAtTopOfList  bool `json:"showSumAtTopOfList"`
	}
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 200 || !customFieldTypes[req.Type] {
		apiError(w, http.StatusBadRequest, "a name and a known type are needed")
		return
	}
	settings := map[string]any{}
	if req.Settings != nil {
		var value any
		if err := json.Unmarshal(req.Settings, &value); err != nil {
			apiError(w, http.StatusBadRequest, "settings is an object")
			return
		}
		var ok bool
		settings, ok = customFieldSettingsObject(r, value)
		if !ok {
			apiError(w, http.StatusBadRequest, "settings is an object")
			return
		}
	}
	if !validCustomFieldImportSettings(settings) {
		apiError(w, http.StatusBadRequest, "Invalid Jira or OpenProject custom-field settings")
		return
	}
	doc := bson.M{"_id": randomID(), "name": req.Name, "type": req.Type, "settings": cleanImported(settings, ""), // never an operator or a path
		"showOnCard": req.ShowOnCard, "automaticallyOnCard": req.AutomaticallyOnCard,
		"showLabelOnMiniCard": req.ShowLabelOnMiniCard, "showSumAtTopOfList": req.ShowSumAtTopOfList,
		"boardIds": []string{b.ID}, "createdAt": time.Now().UTC()}
	if _, err := s.db.Collection("customFields").InsertOne(r.Context(), doc); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.activity(r.Context(), u.ID, "createCustomField", bson.M{"boardId": b.ID, "customFieldId": doc["_id"], "customFieldName": req.Name})
	writeJSON(w, http.StatusOK, map[string]any{"_id": doc["_id"]})
}

func (s *Server) customFieldOf(w http.ResponseWriter, r *http.Request, b *Board) bson.M {
	id := r.PathValue("id")
	var doc bson.M
	if !validID(id) || s.db.Collection("customFields").FindOne(r.Context(), bson.M{"_id": eq(id), "boardIds": b.ID}).Decode(&doc) != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Custom field not found"})
		return nil
	}
	return doc
}

func (s *Server) apiCustomField(w http.ResponseWriter, r *http.Request, u *User) {
	if b := s.apiBoardFor(w, r, u, false); b != nil {
		if doc := s.customFieldOf(w, r, b); doc != nil {
			writeJSON(w, http.StatusOK, doc)
		}
	}
}

func (s *Server) apiDeleteCustomField(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	doc := s.customFieldOf(w, r, b)
	if doc == nil {
		return
	}
	result, err := s.db.Collection("customFields").DeleteOne(r.Context(), bson.M{"_id": doc["_id"], "boardIds": b.ID})
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if result.DeletedCount == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Custom field not found"})
		return
	}
	boards := bson.A{b.ID}
	if ids, ok := doc["boardIds"].(bson.A); ok && len(ids) > 0 {
		boards = ids
	}
	s.removeCustomFieldValues(r, u, b.ID, doc, boards)
	writeJSON(w, http.StatusOK, map[string]any{"_id": doc["_id"]})
}

// Remove values through the card hooks so each change is recorded in History.
func (s *Server) removeCustomFieldValues(r *http.Request, u *User, boardID string, doc bson.M, boards bson.A) {
	cur, err := s.db.Collection("cards").Find(r.Context(), bson.M{"boardId": dbIn(boards), "customFields._id": doc["_id"]},
		options.Find().SetProjection(bson.M{"_id": 1, "boardId": 1}))
	if err == nil {
		var cards []bson.M
		_ = cur.All(r.Context(), &cards)
		for _, c := range cards {
			cardBoardID := docString(c, "boardId")
			if !validID(cardBoardID) {
				continue
			}
			_, _ = s.cardsUpdateOne(r.Context(), u.ID, bson.M{"_id": c["_id"], "boardId": eq(cardBoardID)},
				bson.M{"$pull": bson.M{"customFields": bson.M{"_id": doc["_id"]}}})
		}
	}
	s.activity(r.Context(), u.ID, "deleteCustomField", bson.M{"boardId": boardID, "customFieldId": doc["_id"], "customFieldName": doc["name"]}) // document, not a filter
}

// cardOnBoard is the path's card, on the path's board.
func (s *Server) cardOnBoard(w http.ResponseWriter, r *http.Request, b *Board) *Card {
	id := r.PathValue("card")
	var c Card
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&c) != nil {
		apiError(w, http.StatusNotFound, "Card not found or does not belong to the specified board")
		return nil
	}
	return &c
}

func (s *Server) checklistWithItems(r *http.Request, cl bson.M) bson.M {
	cur, err := s.db.Collection("checklistItems").Find(r.Context(), bson.M{"checklistId": cl["_id"]},
		options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	items := []bson.M{}
	if err == nil {
		_ = cur.All(r.Context(), &items)
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{"_id": it["_id"], "title": it["title"], "isFinished": it["isFinished"]})
	}
	cl["items"] = out
	return cl
}

func (s *Server) apiChecklists(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, false)
	if b == nil {
		return
	}
	c := s.cardOnBoard(w, r, b)
	if c == nil {
		return
	}
	cur, err := s.db.Collection("checklists").Find(r.Context(), bson.M{"cardId": c.ID}, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	docs := []bson.M{}
	_ = cur.All(r.Context(), &docs)
	for i := range docs {
		docs[i] = s.checklistWithItems(r, docs[i])
	}
	writeJSON(w, http.StatusOK, docs)
}

func (s *Server) checklistOf(w http.ResponseWriter, r *http.Request, c *Card) bson.M {
	id := r.PathValue("id")
	var doc bson.M
	if !validID(id) || s.db.Collection("checklists").FindOne(r.Context(), bson.M{"_id": eq(id), "cardId": c.ID}).Decode(&doc) != nil {
		apiError(w, http.StatusNotFound, "Checklist not found or does not belong to the specified card")
		return nil
	}
	return doc
}

func (s *Server) apiChecklist(w http.ResponseWriter, r *http.Request, u *User) {
	if b := s.apiBoardFor(w, r, u, false); b != nil {
		if c := s.cardOnBoard(w, r, b); c != nil {
			if cl := s.checklistOf(w, r, c); cl != nil {
				writeJSON(w, http.StatusOK, s.checklistWithItems(r, cl))
			}
		}
	}
}

func (s *Server) insertItem(r *http.Request, u *User, c *Card, checklistID any, title string, sort int) (any, error) {
	id := randomID()
	_, err := s.insertRecorded(r.Context(), u.ID, "checklistItem", bson.M{"_id": id, "cardId": c.ID,
		"checklistId": checklistID, "title": title, "sort": sort, "isFinished": false, "createdAt": time.Now().UTC()})
	if err == nil {
		s.activity(r.Context(), u.ID, "addChecklistItem", bson.M{"boardId": c.BoardID, "cardId": c.ID,
			"checklistId": checklistID, "checklistItemId": id, "checklistItemName": title,
			"listId": c.ListID, "swimlaneId": c.SwimlaneID})
	}
	return id, err
}

func (s *Server) apiAddChecklist(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	c := s.cardOnBoard(w, r, b)
	if c == nil {
		return
	}
	// A list that refuses the caller's role refuses the API too.
	if s.refuseInList(r.Context(), b, c.ListID, u, "write", "rest:checklist") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	req, title, ok := titleOf(w, r)
	if !ok {
		return
	}
	var items []string
	switch v := req["items"].(type) {
	case string:
		if v != "" {
			items = []string{v}
		}
	case []any:
		for _, it := range v {
			if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
				items = append(items, s)
			}
		}
	}
	if len(items) > 500 {
		apiError(w, http.StatusBadRequest, "at most 500 items")
		return
	}
	id := randomID()
	if _, err := s.insertRecorded(r.Context(), u.ID, "checklist", bson.M{"_id": id, "cardId": c.ID, "title": title,
		"sort": 0, "createdAt": time.Now().UTC()}); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.activity(r.Context(), u.ID, "addChecklist", bson.M{"boardId": b.ID, "cardId": c.ID, "checklistId": id,
		"checklistName": title, "listId": c.ListID, "swimlaneId": c.SwimlaneID})
	for i, it := range items {
		if _, err := s.insertItem(r, u, c, id, it, i); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]any{"_id": id})
}

func (s *Server) apiDeleteChecklist(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	c := s.cardOnBoard(w, r, b)
	if c == nil {
		return
	}
	// A list that refuses the caller's role refuses the API too.
	if s.refuseInList(r.Context(), b, c.ListID, u, "write", "rest:checklist") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	cl := s.checklistOf(w, r, c)
	if cl == nil {
		return
	}
	_, _ = s.db.Collection("checklistItems").DeleteMany(r.Context(), bson.M{"checklistId": cl["_id"]})
	result, err := s.deleteOneRecorded(r.Context(), u.ID, "checklist", bson.M{"_id": cl["_id"], "cardId": eq(c.ID)})
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if result.DeletedCount > 0 {
		s.activity(r.Context(), u.ID, "removeChecklist", bson.M{"boardId": b.ID, "cardId": c.ID,
			"checklistId": cl["_id"], "checklistName": cl["title"], "listId": c.ListID, "swimlaneId": c.SwimlaneID})
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]any{"_id": cl["_id"]})
}

// apiEditChecklist is WeKan's PUT of a checklist (#1037): its title, its due
// date (null clears it), or both - the other per-checklist settings are not
// on the REST API in WeKan either.
func (s *Server) apiEditChecklist(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	c := s.cardOnBoard(w, r, b)
	if c == nil {
		return
	}
	// A list that refuses the caller's role refuses the API too.
	if s.refuseInList(r.Context(), b, c.ListID, u, "write", "rest:checklist") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	cl := s.checklistOf(w, r, c)
	if cl == nil {
		return
	}
	var req map[string]any
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	hasDue, due, err := parseDueAt(req)
	rawTitle, hasTitle := req["title"]
	title, isString := rawTitle.(string)
	if err != nil || (hasTitle && (!isString || strings.TrimSpace(title) == "")) || (!hasTitle && !hasDue) {
		msg := "title or dueAt is required"
		if err != nil {
			msg = err.Error()
		}
		apiError(w, http.StatusBadRequest, msg)
		return
	}
	set, update := bson.M{}, bson.M{}
	if hasTitle {
		set["title"] = title
	}
	if hasDue {
		if due == nil {
			update["$unset"] = bson.M{"dueAt": ""}
		} else {
			set["dueAt"] = *due
		}
	}
	if len(set) > 0 {
		update["$set"] = set
	}
	if _, err := s.entityUpdateOne(r.Context(), u.ID, "checklist", bson.M{"_id": cl["_id"], "cardId": eq(c.ID)}, update); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]any{"_id": cl["_id"]})
}

func (s *Server) apiAddChecklistItem(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	c := s.cardOnBoard(w, r, b)
	if c == nil {
		return
	}
	// A list that refuses the caller's role refuses the API too.
	if s.refuseInList(r.Context(), b, c.ListID, u, "write", "rest:checklist-item") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	cl := s.checklistOf(w, r, c)
	if cl == nil {
		return
	}
	_, title, ok := titleOf(w, r)
	if !ok {
		return
	}
	n, _ := s.db.Collection("checklistItems").CountDocuments(r.Context(), bson.M{"checklistId": cl["_id"]})
	id, err := s.insertItem(r, u, c, cl["_id"], title, int(n))
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]any{"_id": id})
}

func (s *Server) apiComments(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, false)
	if b == nil {
		return
	}
	if c := s.cardOnBoard(w, r, b); c != nil {
		s.writeComments(w, r, bson.M{"cardId": c.ID}, false)
	}
}

func (s *Server) apiBoardComments(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, false)
	if b == nil {
		return
	}
	if !u.IsAdmin && b.member(u.ID) == nil {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	filter := bson.M{}
	if query := r.URL.Query(); query.Has("since") {
		value := query.Get("since")
		since, err := time.Parse(time.RFC3339Nano, value)
		if len(query["since"]) != 1 || err != nil || !boardCardTimestamp.MatchString(value) {
			apiError(w, http.StatusBadRequest, "since must be an ISO timestamp with a time zone")
			return
		}
		recent := bson.M{"$gte": since}
		filter["$or"] = bson.A{bson.M{"createdAt": recent}, bson.M{"modifiedAt": recent}}
	}
	var ids []string
	err := s.db.Collection("cards").Distinct(r.Context(), "_id", bson.M{"boardId": b.ID, "deletedAt": nil}).Decode(&ids)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(ids) == 0 {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	filter["cardId"] = bson.M{"$in": ids}
	s.writeComments(w, r, filter, true)
}

func (s *Server) writeComments(w http.ResponseWriter, r *http.Request, filter bson.M, includeCard bool) {
	dateField := "createdAt"
	if includeCard {
		dateField = "modifiedAt"
	}
	cur, err := s.db.Collection("card_comments").Find(r.Context(), filter,
		options.Find().SetSort(bson.D{{Key: dateField, Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var docs []bson.M
	if err := cur.All(r.Context(), &docs); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(docs))
	for _, doc := range docs {
		row := map[string]any{"_id": doc["_id"], "comment": doc["text"], "authorId": doc["userId"],
			"createdAt": doc["createdAt"], "modifiedAt": doc["modifiedAt"], "parentId": docString(doc, "parentId")}
		if includeCard {
			row["cardId"] = doc["cardId"]
		}
		out = append(out, row)
	}
	writeJSON(w, http.StatusOK, out)
}

// apiAddComment: the author is the caller (GHSA-6jr3-42jf-vhm5), never a body's authorId.
func (s *Server) apiAddComment(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardCan(w, r, u, "comment") // WeKan: the comment capability, not write
	if b == nil {
		return
	}
	c := s.cardOnBoard(w, r, b)
	if c == nil {
		return
	}
	// An assigned-only member comments only on their own cards (GHSA-r4gm-mjj9-g3x8):
	// another card answers as if it did not exist, and the attempt is recorded.
	if m := b.member(u.ID); m != nil && m.AssignedOnly() && !u.IsAdmin && !slices.Contains(c.Assignees, u.ID) {
		s.recordSecurity(r, securityEvent{Key: "authz.assigned", Action: "blocked", Source: "rest:comment-insert",
			UserID: u.ID, Detail: "Assigned-only member commented on a card not assigned to them."})
		apiError(w, http.StatusNotFound, "Card not found")
		return
	}
	// A list that refuses the caller's role a comment refuses the API too.
	if s.refuseInList(r.Context(), b, c.ListID, u, "comment", "rest:comment-insert") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	var req struct {
		Comment string          `json:"comment"`
		Parent  json.RawMessage `json:"parentId"`
	}
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Comment) == "" || len(req.Comment) > 100000 {
		apiError(w, http.StatusBadRequest, "a comment is needed")
		return
	}
	parent := ""
	if req.Parent != nil {
		if string(req.Parent) == "null" || json.Unmarshal(req.Parent, &parent) != nil {
			apiError(w, http.StatusBadRequest, "parentId must be a string")
			return
		}
	}
	if parent != "" {
		ctx := r.Context()
		var doc bson.M
		if !validID(parent) || s.db.Collection("card_comments").FindOne(ctx, bson.M{"_id": eq(parent), "cardId": c.ID}).Decode(&doc) != nil {
			apiError(w, http.StatusNotFound, "Parent comment not found")
			return
		}
		if root := docString(doc, "parentId"); root != "" {
			var rootDoc bson.M
			if s.db.Collection("card_comments").FindOne(ctx, bson.M{"_id": eq(root), "cardId": c.ID}).Decode(&rootDoc) != nil || docString(rootDoc, "parentId") != "" {
				apiError(w, http.StatusNotFound, "Parent comment not found")
				return
			}
			parent = root
		}
	}
	now := time.Now().UTC()
	id := randomID()
	if _, err := s.insertRecorded(r.Context(), u.ID, "comment", bson.M{"_id": id, "boardId": b.ID, "cardId": c.ID,
		"text": req.Comment, "userId": u.ID, "createdAt": now, "modifiedAt": now, "parentId": parent}); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.activity(r.Context(), u.ID, "addComment", bson.M{"boardId": b.ID, "cardId": c.ID, "commentId": id, "commentText": req.Comment,
		"listId": c.ListID, "swimlaneId": c.SwimlaneID})
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]any{"_id": id})
}
