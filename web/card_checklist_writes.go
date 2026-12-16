package web

import (
	"context"
	"net/http"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The card details' checklist writes, as WeKan's checklists.js makes them
// through Checklists and ChecklistItems and their server hooks
// (server/models/checklists.js, checklistItems.js): a checklist added after
// the last one, an item after the last of its checklist, an item checked
// or unchecked - by whoever may change the card, or a Worker, who may tick
// a box and nothing more (#3307, workerChecklistItemToggle.js) - and a
// checklist deleted with its items (#6816). Each writes WeKan's activity:
// addChecklist, addChecklistItem, checkedItem / uncheckedItem with
// completeChecklist or uncompleteChecklist, and removeChecklist.

func (s *Server) registerChecklistWrites(m *http.ServeMux) {
	m.HandleFunc("GET /b/{board}/cards/{card}/checklists/{checklist}/items/text", s.page(s.checklistTextPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/items/text", s.page(s.checklistTextPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists", s.page(s.addChecklistPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/subtasks", s.page(s.addSubtaskPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/items", s.page(s.addChecklistItemPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/items/{item}/toggle", s.page(s.toggleChecklistItemPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/delete", s.page(s.deleteChecklistPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/reset-interval", s.page(s.checklistResetIntervalPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/visibility", s.page(s.checklistVisibilityPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/title", s.page(s.renameChecklistPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/items/{item}/title", s.page(s.checklistItemTitlePage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/items/{item}/delete", s.page(s.deleteChecklistItemPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/items/{item}/assignee", s.page(s.checklistItemAssigneePage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/items/sort", s.page(s.sortChecklistItemsPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/due", s.page(s.checklistDuePage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/items/{item}/due", s.page(s.checklistDuePage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/move-to", s.page(s.moveChecklistPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/checklists/{checklist}/copy-to", s.page(s.copyChecklistPage))
}

// canCheckChecklistItem is Utils.canCheckChecklistItem: canModifyCard, or a
// Worker of the board.
func (s *Server) canCheckChecklistItem(ctx context.Context, b *Board, u *User, c *Card) bool {
	if b.WritableIn(ctx, s, u, "write", c) {
		return true
	}
	m := b.member(u.ID)
	return m != nil && m.IsActive && m.IsWorker
}

// checklistTarget is the path's board, card and - when named - checklist,
// or the answer already written.
func (s *Server) checklistTarget(w http.ResponseWriter, r *http.Request, u *User, withChecklist bool) (*Board, *Card, bson.M, bool) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return nil, nil, nil, false
	}
	id := r.PathValue("card")
	var c Card
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&c) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return nil, nil, nil, false
	}
	var cl bson.M
	if withChecklist {
		cid := r.PathValue("checklist")
		if !validID(cid) || s.db.Collection("checklists").FindOne(r.Context(), bson.M{"_id": eq(cid), "cardId": eq(c.ID)}).Decode(&cl) != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return nil, nil, nil, false
		}
	}
	return b, &c, cl, true
}

func (s *Server) backToCard(w http.ResponseWriter, r *http.Request, b *Board, c *Card) {
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

func checklistTitleOf(w http.ResponseWriter, r *http.Request) (string, bool) {
	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" || len(title) > 10000 {
		http.Error(w, "a title is needed", http.StatusBadRequest)
		return "", false
	}
	return title, true
}

func (s *Server) addChecklistPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, _, ok := s.checklistTarget(w, r, u, false)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	title, ok := checklistTitleOf(w, r)
	if !ok {
		return
	}
	id := randomID()
	now := time.Now().UTC()
	if _, err := s.insertRecorded(r.Context(), u.ID, "checklist", bson.M{"_id": id, "cardId": c.ID, "boardId": b.ID, "title": title,
		"sort": s.nextSort(r.Context(), "checklists", bson.M{"cardId": eq(c.ID)}), "createdAt": now, "modifiedAt": now}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.activity(r.Context(), u.ID, "addChecklist", bson.M{"cardId": c.ID, "boardId": b.ID, "checklistId": id, "checklistName": title,
		"listId": c.ListID, "swimlaneId": c.SwimlaneID})
	s.backToCard(w, r, b, c)
}

func (s *Server) addChecklistItemPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	title, ok := checklistTitleOf(w, r)
	if !ok {
		return
	}
	clID := docString(cl, "_id")
	id := randomID()
	now := time.Now().UTC()
	if _, err := s.insertRecorded(r.Context(), u.ID, "checklistItem", bson.M{"_id": id, "cardId": c.ID, "boardId": b.ID, "checklistId": clID,
		"title": title, "sort": s.nextSort(r.Context(), "checklistItems", bson.M{"checklistId": eq(clID)}), "isFinished": false,
		"createdAt": now, "modifiedAt": now}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.activity(r.Context(), u.ID, "addChecklistItem", bson.M{"cardId": c.ID, "boardId": b.ID, "checklistId": clID, "checklistItemId": id,
		"checklistItemName": title, "listId": c.ListID, "swimlaneId": c.SwimlaneID})
	s.backToCard(w, r, b, c)
}

// checklistFinished is publishChekListCompleted's isChecklistFinished.
func (s *Server) checklistFinished(ctx context.Context, cl bson.M) bool {
	if cl["hideAllChecklistItems"] == true {
		return true
	}
	id := docString(cl, "_id")
	all, _ := s.db.Collection("checklistItems").CountDocuments(ctx, bson.M{"checklistId": eq(id)})
	done, _ := s.db.Collection("checklistItems").CountDocuments(ctx, bson.M{"checklistId": eq(id), "isFinished": true})
	return all > 0 && all == done
}

func (s *Server) toggleChecklistItemPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !s.canCheckChecklistItem(r.Context(), b, u, c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	clID := docString(cl, "_id")
	it, ok := s.checklistItemOf(w, r, c, cl)
	if !ok {
		return
	}
	itemID := docString(it, "_id")
	finished, _ := it["isFinished"].(bool)
	place := bson.M{"cardId": c.ID, "boardId": b.ID, "checklistId": clID, "listId": c.ListID, "swimlaneId": c.SwimlaneID}
	with := func(extra bson.M) bson.M {
		out := bson.M{}
		for k, v := range place {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	// ChecklistItems.before.update: a finished checklist is uncompleted.
	wasFinished := s.checklistFinished(r.Context(), cl)
	if _, err := s.entityUpdateOne(r.Context(), u.ID, "checklistItem", bson.M{"_id": eq(itemID)},
		bson.M{"$set": bson.M{"isFinished": !finished, "modifiedAt": time.Now().UTC()}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if wasFinished {
		s.activity(r.Context(), u.ID, "uncompleteChecklist", with(bson.M{"checklistName": docString(cl, "title")}))
	}
	kind := "checkedItem"
	if finished {
		kind = "uncheckedItem"
	}
	s.activity(r.Context(), u.ID, kind, with(bson.M{"checklistItemId": itemID, "checklistItemName": docString(it, "title"), "checklistName": docString(cl, "title")}))
	if s.checklistFinished(r.Context(), cl) {
		s.activity(r.Context(), u.ID, "completeChecklist", with(bson.M{"checklistName": docString(cl, "title")}))
	}
	if r.PostForm.Get("returnBoard") == "1" {
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
		return
	}
	s.backToCard(w, r, b, c)
}

func (s *Server) deleteChecklistPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	clID := docString(cl, "_id")
	s.activity(r.Context(), u.ID, "removeChecklist", bson.M{"cardId": c.ID, "boardId": b.ID, "checklistId": clID,
		"checklistName": docString(cl, "title"), "listId": c.ListID, "swimlaneId": c.SwimlaneID})
	if _, err := s.deleteChecklist(r.Context(), u.ID, c, cl); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.backToCard(w, r, b, c)
}

func (s *Server) deleteChecklist(ctx context.Context, actorID string, card *Card, checklist bson.M) (*mongo.DeleteResult, error) {
	id := docString(checklist, "_id")
	itemsScope := bson.M{"checklistId": eq(id), "cardId": eq(card.ID), "boardId": bson.M{"$in": bson.A{card.BoardID, nil}}}
	itemsCollection := s.db.Collection("checklistItems")
	cursor, err := itemsCollection.Find(ctx, itemsScope, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	items := []bson.M{}
	if err := cursor.All(ctx, &items); err != nil {
		return nil, err
	}
	result, err := s.db.Collection("checklists").DeleteOne(ctx, bson.M{"_id": eq(id), "cardId": eq(card.ID)})
	if err != nil || result.DeletedCount == 0 {
		return result, err
	}
	snapshot := plain(checklist).(map[string]any)
	savedItems := make([]any, 0, len(items))
	for _, item := range items {
		savedItems = append(savedItems, plain(item))
	}
	snapshot["items"] = savedItems
	s.recordLifecycle(ctx, actorID, "checklist", snapshot, "removed")
	_, err = itemsCollection.DeleteMany(ctx, itemsScope)
	return result, err
}

// renameChecklistPage is editChecklistForm's checklist.setTitle.
func (s *Server) renameChecklistPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	title, ok := checklistTitleOf(w, r)
	if !ok {
		return
	}
	if _, err := s.entityUpdateOne(r.Context(), u.ID, "checklist", bson.M{"_id": eq(docString(cl, "_id")), "cardId": eq(c.ID)},
		bson.M{"$set": bson.M{"title": title, "modifiedAt": time.Now().UTC()}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.backToCard(w, r, b, c)
}

func (s *Server) checklistVisibilityPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	set := bson.M{}
	for _, field := range []string{"hideCheckedChecklistItems", "hideAllChecklistItems", "showChecklistAtMinicard"} {
		switch r.PostFormValue(field) {
		case "true":
			set[field] = true
		case "false":
			set[field] = false
		}
	}
	if len(set) != 1 {
		http.Error(w, "invalid checklist visibility", http.StatusBadRequest)
		return
	}
	set["modifiedAt"] = time.Now().UTC()
	if _, err := s.entityUpdateOne(r.Context(), u.ID, "checklist",
		bson.M{"_id": eq(docString(cl, "_id")), "cardId": eq(c.ID)}, bson.M{"$set": set}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.backToCard(w, r, b, c)
}

// checklistItemOf is the path's item, of the path's checklist and card.
func (s *Server) checklistItemOf(w http.ResponseWriter, r *http.Request, c *Card, cl bson.M) (bson.M, bool) {
	id := r.PathValue("item")
	var it bson.M
	if !validID(id) || s.db.Collection("checklistItems").FindOne(r.Context(), bson.M{"_id": eq(id), "checklistId": eq(docString(cl, "_id")), "cardId": eq(c.ID)}).Decode(&it) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return nil, false
	}
	return it, true
}

// checklistItemTitlePage is editChecklistItemForm's item.setTitle. WeKan's
// after.update hook writes a checkedItem/uncheckedItem activity on every
// update, a title edit too; an edit is not a check, so none is written.
func (s *Server) checklistItemTitlePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	it, ok := s.checklistItemOf(w, r, c, cl)
	if !ok {
		return
	}
	title, ok := checklistTitleOf(w, r)
	if !ok {
		return
	}
	if _, err := s.entityUpdateOne(r.Context(), u.ID, "checklistItem", bson.M{"_id": eq(docString(it, "_id"))},
		bson.M{"$set": bson.M{"title": title, "modifiedAt": time.Now().UTC()}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.backToCard(w, r, b, c)
}

// deleteChecklistItemPage is checklistItemDeletePopup's ChecklistItems.remove:
// with the removedChecklistItem activity, preserving the checked trail.
func (s *Server) deleteChecklistItemPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	it, ok := s.checklistItemOf(w, r, c, cl)
	if !ok {
		return
	}
	if err := s.deleteChecklistItem(r.Context(), u.ID, c, it); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.backToCard(w, r, b, c)
}

func (s *Server) deleteChecklistItem(ctx context.Context, actorID string, c *Card, item bson.M) error {
	itemID, checklistID := docString(item, "_id"), docString(item, "checklistId")
	result, err := s.deleteOneRecorded(ctx, actorID, "checklistItem", bson.M{
		"_id": eq(itemID), "cardId": eq(c.ID), "checklistId": eq(checklistID),
	})
	if err == nil && result.DeletedCount > 0 {
		s.activity(ctx, actorID, "removedChecklistItem", bson.M{"boardId": c.BoardID, "cardId": c.ID,
			"listId": c.ListID, "swimlaneId": c.SwimlaneID, "checklistId": checklistID,
			"checklistItemId": itemID, "checklistItemName": docString(item, "title")})
	}
	return err
}

// checklistDestination is copyAndMoveChecklist's choice: a card the user may
// change, on a board they belong to - or the answer already written.
func (s *Server) checklistDestination(w http.ResponseWriter, r *http.Request, u *User) (*Board, *Card, bool) {
	tb, err := s.boardFor(r.Context(), r.FormValue("boardId"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return nil, nil, false
	}
	id := r.FormValue("cardId")
	var tc Card
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": tb.ID}).Decode(&tc) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return nil, nil, false
	}
	// Both cards change: the caller may edit each (GHSA-r4gm-mjj9-g3x8).
	if !tb.WritableIn(r.Context(), s, u, "write", &tc) {
		http.Error(w, "your role on that board cannot change it", http.StatusForbidden)
		return nil, nil, false
	}
	return tb, &tc, true
}

// moveChecklistPage is WeKan's moveChecklist: the checklist, its items and
// its activities to another card.
func (s *Server) moveChecklistPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	tb, tc, ok := s.checklistDestination(w, r, u)
	if !ok {
		return
	}
	clID := docString(cl, "_id")
	moved, err := s.transferChecklist(r.Context(), clID, b.ID, c.ID, tb.ID, tc.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if moved && tb.ID == b.ID {
		row := s.historyLocate(r.Context(), "checklist", map[string]any{"cardId": tc.ID})
		row.EntityType, row.EntityID, row.Group, row.ChangeType, row.UserID = "checklist", clID, "checklists", "moved", u.ID
		row.PreviousContent = historyContent("checklistCard", c.ID, true)
		row.NewContent = historyContent("checklistCard", tc.ID, true)
		s.recordHistory(r.Context(), row)
	}
	if moved && tb.ID != b.ID {
		title := docString(cl, "title")
		for _, endpoint := range []struct {
			card      *Card
			departure bool
		}{{c, true}, {tc, false}} {
			row := s.historyLocate(r.Context(), "checklist", map[string]any{"cardId": endpoint.card.ID})
			row.EntityType, row.EntityID, row.Group, row.ChangeType, row.UserID = "checklist", clID, "checklists", "moved", u.ID
			content := map[string]any{"document": map[string]any{"title": title}}
			if endpoint.departure {
				row.PreviousContent = content
			} else {
				row.NewContent = content
			}
			s.recordHistory(r.Context(), row)
		}
	}
	if tb.ID != b.ID {
		s.hub.publishFrom(tb.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	s.backToCard(w, r, b, c)
}

func (s *Server) transferChecklist(ctx context.Context, id, sourceBoard, sourceCard, targetBoard, targetCard string) (bool, error) {
	if sourceCard == targetCard {
		return false, nil
	}
	scope := bson.M{"_id": eq(id), "cardId": eq(sourceCard), "boardId": bson.M{"$in": bson.A{queryText(sourceBoard), nil}}}
	now := time.Now().UTC()
	target := bson.M{"cardId": targetCard, "boardId": targetBoard, "modifiedAt": now} // document, not a filter
	result, err := s.db.Collection("checklists").UpdateOne(ctx, scope, bson.M{"$set": target})
	if err != nil || result.ModifiedCount != 1 {
		return false, err
	}
	_, err = s.db.Collection("checklistItems").UpdateMany(ctx, bson.M{"checklistId": eq(id), "cardId": eq(sourceCard),
		"boardId": bson.M{"$in": bson.A{queryText(sourceBoard), nil}}}, bson.M{"$set": target})
	if err == nil {
		_, err = s.db.Collection("activities").UpdateMany(ctx, bson.M{"checklistId": eq(id), "cardId": eq(sourceCard)},
			bson.M{"$set": bson.M{"cardId": targetCard}})
	}
	if err != nil {
		recovery := context.WithoutCancel(ctx)
		original := bson.M{"cardId": sourceCard, "boardId": sourceBoard, "modifiedAt": now} // document, not a filter
		_, _ = s.db.Collection("checklistItems").UpdateMany(recovery, bson.M{"checklistId": eq(id), "cardId": eq(targetCard), "boardId": eq(targetBoard)},
			bson.M{"$set": original})
		_, _ = s.db.Collection("checklists").UpdateOne(recovery, bson.M{"_id": eq(id), "cardId": eq(targetCard), "boardId": eq(targetBoard)},
			bson.M{"$set": original})
		return false, err
	}
	return true, nil
}

// copyChecklistPage is checklist.copy: the checklist and its items, as they
// are, on another card - without an activity per item (#5688).
func (s *Server) copyChecklistPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	tb, tc, ok := s.checklistDestination(w, r, u)
	if !ok {
		return
	}
	clID := docString(cl, "_id")
	cur, err := s.db.Collection("checklistItems").Find(r.Context(), bson.M{"checklistId": eq(clID)})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var items []bson.M
	_ = cur.All(r.Context(), &items)
	now := time.Now().UTC()
	copyID := randomID()
	doc := bson.M{}
	for k, v := range cl {
		doc[k] = v
	}
	doc["_id"], doc["cardId"], doc["boardId"], doc["createdAt"], doc["modifiedAt"] = copyID, tc.ID, tb.ID, now, now
	if _, err := s.insertRecorded(r.Context(), u.ID, "checklist", doc); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for _, it := range items {
		it["_id"], it["checklistId"], it["cardId"], it["boardId"] = randomID(), copyID, tc.ID, tb.ID
		_, _ = s.insertRecorded(r.Context(), u.ID, "checklistItem", it)
	}
	if tb.ID != b.ID {
		s.hub.publishFrom(tb.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	s.backToCard(w, r, b, c)
}

// checklistItemAssigneePage is checklistItemAssigneePopup's setAssignee: an
// active member of the board responsible for the item, or nobody (#1618).
// WeKan's popup offers only the board's active members; the server holds
// to the same.
func (s *Server) checklistItemAssigneePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	it, ok := s.checklistItemOf(w, r, c, cl)
	if !ok {
		return
	}
	who := r.FormValue("userId")
	update := bson.M{"$unset": bson.M{"assigneeId": ""}, "$set": bson.M{"modifiedAt": time.Now().UTC()}}
	if who != "" {
		m := b.member(who)
		if !validID(who) || m == nil || !m.IsActive {
			http.Error(w, "not an active member of this board", http.StatusBadRequest)
			return
		}
		update = bson.M{"$set": bson.M{"assigneeId": who, "modifiedAt": time.Now().UTC()}}
	}
	if _, err := s.entityUpdateOne(r.Context(), u.ID, "checklistItem", bson.M{"_id": eq(docString(it, "_id"))}, update); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.backToCard(w, r, b, c)
}

// sortChecklistItemsPage is checklistSortableItems' drop: the checklist's
// items in the order given, which must be exactly its items.
func (s *Server) sortChecklistItemsPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	clID := docString(cl, "_id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if !s.boardAllows(r.Context(), b.ID, "allowsChecklistItemDragging") {
		http.Error(w, "checklist item dragging is disabled", http.StatusForbidden)
		return
	}
	sourceID, movedID := r.PostForm.Get("from"), r.PostForm.Get("moved")
	sourceCardID := c.ID
	if fromCard := r.PostForm.Get("fromCard"); fromCard != "" && fromCard != c.ID {
		var source Card
		if sourceID == "" || movedID == "" || !validID(fromCard) ||
			s.db.Collection("cards").FindOne(r.Context(), bson.M{
				"_id": eq(fromCard), "boardId": b.ID, "archived": bson.M{"$ne": true}, "deletedAt": nil,
			}).Decode(&source) != nil || c.Archived || source.Type == "cardType-linkedCard" || c.Type == "cardType-linkedCard" {
			http.Error(w, "not a movable source card on this board", http.StatusBadRequest)
			return
		}
		if !b.WritableIn(r.Context(), s, u, "write", &source) {
			http.Error(w, "your role cannot change the source card", http.StatusForbidden)
			return
		}
		sourceCardID = source.ID
	}
	var moved bson.M
	if sourceID != "" || movedID != "" {
		if !validID(sourceID) || !validID(movedID) || sourceID == clID ||
			s.db.Collection("checklists").FindOne(r.Context(), bson.M{"_id": eq(sourceID), "cardId": eq(sourceCardID)}).Err() != nil ||
			s.db.Collection("checklistItems").FindOne(r.Context(),
				bson.M{"_id": eq(movedID), "checklistId": eq(sourceID), "cardId": eq(sourceCardID)}).Decode(&moved) != nil {
			http.Error(w, "not this card's checklist item", http.StatusBadRequest)
			return
		}
	}
	order := r.PostForm["item"]
	cur, err := s.db.Collection("checklistItems").Find(r.Context(), bson.M{"checklistId": eq(clID), "cardId": eq(c.ID)})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var items []bson.M
	_ = cur.All(r.Context(), &items)
	have := map[string]bool{}
	for _, it := range items {
		have[docString(it, "_id")] = true
	}
	if movedID != "" {
		have[movedID] = true
	}
	seen := map[string]bool{}
	for _, id := range order {
		if !have[id] || seen[id] {
			http.Error(w, "not this checklist's items", http.StatusBadRequest)
			return
		}
		seen[id] = true
	}
	if len(seen) != len(have) {
		http.Error(w, "not this checklist's items", http.StatusBadRequest)
		return
	}
	now := time.Now().UTC()
	moveIndex := -1
	for i, id := range order {
		if id == movedID {
			moveIndex = i
			continue
		}
		if _, err := s.entityUpdateOne(r.Context(), u.ID, "checklistItem",
			bson.M{"_id": eq(id), "checklistId": eq(clID), "cardId": eq(c.ID)},
			bson.M{"$set": bson.M{"sort": float64(i), "modifiedAt": now}}); err != nil {
			http.Error(w, "could not sort checklist items", http.StatusInternalServerError)
			return
		}
	}
	if moveIndex >= 0 {
		result, err := s.moveChecklistItemRecorded(r.Context(), u.ID, moved, c.ID, clID, moveIndex, now)
		if err != nil || result.MatchedCount != 1 {
			http.Error(w, "checklist item changed before the drop", http.StatusConflict)
			return
		}
	}
	// The page that dropped the item shows the order already: other pages
	// refresh, it does not - a refresh mid-interaction replaced the items.
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) moveChecklistItemRecorded(ctx context.Context, userID string, item bson.M, cardID, checklistID string, sort int, now time.Time) (*mongo.UpdateResult, error) {
	before := map[string]any{"cardId": item["cardId"], "checklistId": item["checklistId"], "sort": item["sort"]}
	after := map[string]any{"cardId": cardID, "checklistId": checklistID, "sort": sort}
	filter := bson.M{"_id": eq(docString(item, "_id")), "cardId": eq(docString(item, "cardId")),
		"checklistId": eq(docString(item, "checklistId")), "sort": item["sort"]}
	result, err := s.db.Collection("checklistItems").UpdateOne(ctx, filter, bson.M{"$set": bson.M{
		"cardId": cardID, "checklistId": checklistID, "sort": sort, "modifiedAt": now,
	}})
	if err == nil && result.ModifiedCount == 1 {
		row := s.historyLocate(ctx, "checklistItem", after)
		row.EntityType, row.EntityID, row.Group, row.ChangeType, row.UserID = "checklistItem", docString(item, "_id"), "checklists", "moved", userID
		row.PreviousContent = map[string]any{"field": "checklistPosition", "value": before}
		row.NewContent = map[string]any{"field": "checklistPosition", "value": after}
		s.recordHistory(ctx, row)
	}
	return result, err
}

// datePickerValue is editDateForm's submit: the time the browser made of the
// date and time picked (RFC 3339), or a delete. A year outside
// 1000-9999 is refused, as the date picker refuses a two-digit one.
func datePickerValue(r *http.Request) (at *time.Time, del bool, why string) {
	if r.FormValue("delete") == "1" {
		return nil, true, ""
	}
	t, err := time.Parse(time.RFC3339, r.FormValue("at"))
	if err != nil {
		return nil, false, "invalid-date"
	}
	if y := t.Year(); y < 1000 || y > 9999 {
		return nil, false, "invalid-year"
	}
	t = t.UTC()
	return &t, false, ""
}

// checklistDuePage is editChecklistDueDatePopup and
// editChecklistItemDueDatePopup (#4755): setDue or unsetDue of the
// checklist, or of its item, by whoever may change the card - unless the
// board has turned checklist due dates off (allowsChecklistDueDate).
func (s *Server) checklistDuePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, cl, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	if !s.boardAllows(r.Context(), b.ID, "allowsChecklistDueDate") {
		http.Error(w, "this board does not use checklist due dates", http.StatusForbidden)
		return
	}
	entity, filter := "checklist", bson.M{"_id": eq(docString(cl, "_id")), "cardId": eq(c.ID)}
	if r.PathValue("item") != "" {
		it, ok := s.checklistItemOf(w, r, c, cl)
		if !ok {
			return
		}
		entity, filter = "checklistItem", bson.M{"_id": eq(docString(it, "_id"))}
	}
	at, del, why := datePickerValue(r)
	if why != "" {
		http.Error(w, why, http.StatusBadRequest)
		return
	}
	update := bson.M{"$unset": bson.M{"dueAt": ""}}
	if !del {
		update = bson.M{"$set": bson.M{"dueAt": *at}}
	}
	if _, err := s.entityUpdateOne(r.Context(), u.ID, entity, filter, update); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.backToCard(w, r, b, c)
}

// boardAllows is a board's allows* setting: on unless it is false.
func (s *Server) boardAllows(ctx context.Context, boardID, field string) bool {
	var d bson.M
	if s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(boardID)}, options.FindOne().SetProjection(bson.M{field: 1})).Decode(&d) != nil {
		return true
	}
	return d[field] != false
}

func validChecklistResetInterval(interval string) bool {
	switch interval {
	case "none", "daily", "weekly", "monthly":
		return true
	}
	return false
}

func (s *Server) checklistResetIntervalPage(w http.ResponseWriter, r *http.Request, u *User) {
	board, card, checklist, ok := s.checklistTarget(w, r, u, true)
	if !ok {
		return
	}
	if !board.WritableIn(r.Context(), s, u, "write", card) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	interval := r.PostFormValue("resetInterval")
	if !validChecklistResetInterval(interval) {
		http.Error(w, "invalid checklist reset interval", http.StatusBadRequest)
		return
	}
	filter := bson.M{"_id": eq(docString(checklist, "_id")), "cardId": eq(card.ID), "resetInterval": bson.M{"$ne": interval}}
	update := bson.M{"$set": bson.M{"resetInterval": interval, "modifiedAt": time.Now().UTC()}}
	if _, err := s.db.Collection("checklists").UpdateOne(r.Context(), filter, update); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.backToCard(w, r, board, card)
}
