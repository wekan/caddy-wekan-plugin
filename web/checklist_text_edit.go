package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const checklistTextMaxLength = 256000

type checklistTextLine struct {
	title    string
	finished bool
}

type checklistTextItem struct {
	id string
	checklistTextLine
}

type checklistTextPlanLine struct {
	checklistTextLine
	itemID string
	sort   int
}

type checklistTextPlan struct {
	lines   []checklistTextPlanLine
	removed []checklistTextItem
}

// checklistTextTrim follows String.trim for the editor's pasted text.
func checklistTextTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return r == '\uFEFF' || r != '\u0085' && unicode.IsSpace(r)
	})
}

func parseChecklistText(text string) []checklistTextLine {
	var out []checklistTextLine
	for raw := range strings.SplitSeq(text, "\n") {
		line := checklistTextTrim(raw)
		finished := false
		if len(line) >= 3 && line[0] == '[' && line[2] == ']' &&
			(line[1] == ' ' || line[1] == 'x' || line[1] == 'X') {
			finished = line[1] != ' '
			line = checklistTextTrim(line[3:])
		}
		if line != "" {
			out = append(out, checklistTextLine{title: line, finished: finished})
		}
	}
	return out
}

func formatChecklistText(items []checklistTextItem) string {
	var text strings.Builder
	for i, item := range items {
		if i != 0 {
			text.WriteByte('\n')
		}
		if item.finished {
			text.WriteString("[x] ")
		} else {
			text.WriteString("[ ] ")
		}
		text.WriteString(item.title)
	}
	return text.String()
}

// Match duplicate titles in their existing display order. Kept items carry
// their original IDs so applying the plan can preserve item metadata.
func planChecklistText(items []checklistTextItem, lines []checklistTextLine) checklistTextPlan {
	matches := make(map[string][]int)
	for i, item := range items {
		matches[item.title] = append(matches[item.title], i)
	}
	used := make([]bool, len(items))
	plan := checklistTextPlan{lines: make([]checklistTextPlanLine, 0, len(lines))}
	for i, line := range lines {
		entry := checklistTextPlanLine{checklistTextLine: line, sort: i}
		if queue := matches[line.title]; len(queue) > 0 {
			index := queue[0]
			matches[line.title] = queue[1:]
			used[index] = true
			entry.itemID = items[index].id
		}
		plan.lines = append(plan.lines, entry)
	}
	for i, item := range items {
		if !used[i] {
			plan.removed = append(plan.removed, item)
		}
	}
	return plan
}

func checklistTextEditWrites(plan checklistTextPlan, items []checklistTextItem, documents map[string]bson.M, boardID, cardID, checklistID string, now time.Time) ([]checklistTextWrite, []any, []any) {
	var writes []checklistTextWrite
	var before, after []any
	appendWrite := func(id, title string, lifecycle bool, previous, next bson.M) {
		snapshot := func(doc bson.M) map[string]any {
			var value any
			if actual := checklistTextValue(doc, lifecycle); actual != nil {
				value = actual
			}
			return map[string]any{"id": id, "title": title, "lifecycle": lifecycle, "value": value}
		}
		writes = append(writes, checklistTextWrite{previous, next})
		before = append(before, snapshot(previous))
		after = append(after, snapshot(next))
	}
	sameOrder := len(plan.lines) == len(items) && len(plan.removed) == 0
	if sameOrder {
		for i, line := range plan.lines {
			if line.itemID != items[i].id {
				sameOrder = false
				break
			}
		}
	}
	stamp := now.UTC().Truncate(time.Millisecond)
	for _, line := range plan.lines {
		if line.itemID == "" {
			id := randomID()
			next := bson.M{"_id": id, "boardId": boardID, "cardId": cardID, "checklistId": checklistID, // inserted, not a filter
				"sort": float64(line.sort), "isFinished": line.finished, "title": line.title, "createdAt": stamp, "modifiedAt": stamp}
			appendWrite(id, line.title, true, nil, next)
			continue
		}
		old := documents[line.itemID]
		next := maps.Clone(old)
		if !sameOrder {
			next["sort"] = float64(line.sort)
		}
		if historyNumber(old["sort"]) == historyNumber(next["sort"]) && (old["isFinished"] == true) == line.finished {
			continue
		}
		next["isFinished"], next["modifiedAt"] = line.finished, stamp
		appendWrite(line.itemID, line.title, false, old, next)
	}
	for _, item := range plan.removed {
		appendWrite(item.id, item.title, true, documents[item.id], nil)
	}
	return writes, before, after
}

type checklistTextRemoved struct {
	Title         string `json:"title"`
	HasDue        bool   `json:"hasDue"`
	HasAssignee   bool   `json:"hasAssignee"`
	HasLinkedCard bool   `json:"hasLinkedCard"`
}

type checklistTextPreview struct {
	Token   string                 `json:"token"`
	Kept    int                    `json:"kept"`
	Added   int                    `json:"added"`
	Removed []checklistTextRemoved `json:"removed"`
}

type checklistTextResult struct {
	Preview *checklistTextPreview `json:"preview,omitempty"`
	Applied bool                  `json:"applied,omitempty"`
}

func (s *Server) checklistTextTarget(ctx context.Context, user *User, id string) (Card, bson.M, error) {
	var checklist bson.M
	var card Card
	if !validID(id) || s.db.Collection("checklists").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&checklist) != nil ||
		s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(docString(checklist, "cardId")), "archived": bson.M{"$ne": true}, "deletedAt": nil}).Decode(&card) != nil {
		return Card{}, nil, &methodError{"error-notAllowed", "This checklist cannot be edited."}
	}
	board, err := s.boardFor(ctx, card.BoardID, user)
	if err != nil || board.Archived || !board.WritableIn(ctx, s, user, "write", &card) {
		return Card{}, nil, &methodError{"error-notAllowed", "This checklist cannot be edited."}
	}
	return card, checklist, nil
}

func (s *Server) checklistTextDocuments(ctx context.Context, cardID, checklistID string) ([]bson.M, error) {
	cur, err := s.db.Collection("checklistItems").Find(ctx, bson.M{"cardId": eq(cardID), "checklistId": eq(checklistID)},
		options.Find().SetSort(bson.D{{Key: "sort", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var docs []bson.M
	err = cur.All(ctx, &docs)
	return docs, err
}

func (s *Server) editChecklistText(ctx context.Context, user *User, card Card, checklistID, text, token string) (checklistTextResult, error) {
	var result checklistTextResult
	if len(text) > 4*checklistTextMaxLength || len(utf16.Encode([]rune(text))) > checklistTextMaxLength || strings.ContainsRune(text, 0) {
		return result, &methodError{"error-undefined", "Invalid checklist text."}
	}
	if token != "" {
		if decoded, err := hex.DecodeString(token); err != nil || len(decoded) != sha256.Size || token != strings.ToLower(token) {
			return result, checklistTextConflict()
		}
	}
	docs, err := s.checklistTextDocuments(ctx, card.ID, checklistID)
	if err != nil {
		return result, err
	}
	items := make([]checklistTextItem, 0, len(docs))
	documents := make(map[string]bson.M, len(docs))
	revisionDocs := make([]any, 0, len(docs))
	for _, doc := range docs {
		id := docString(doc, "_id")
		items = append(items, checklistTextItem{id, checklistTextLine{docString(doc, "title"), doc["isFinished"] == true}})
		documents[id] = doc
		revisionDocs = append(revisionDocs, doc)
	}
	scope := map[string]any{"boardId": card.BoardID, "cardId": card.ID, "listId": card.ListID, "swimlaneId": card.SwimlaneID, "checklistId": checklistID}
	hash := sha256.Sum256([]byte(canonical(map[string]any{"userId": user.ID, "scope": scope, "text": text, "items": revisionDocs})))
	revision := hex.EncodeToString(hash[:])
	unchanged := text == formatChecklistText(items)
	plan := planChecklistText(items, parseChecklistText(text))
	if token != revision {
		preview := &checklistTextPreview{Token: revision, Removed: []checklistTextRemoved{}}
		if unchanged {
			preview.Kept = len(items)
		} else {
			for _, line := range plan.lines {
				if line.itemID != "" {
					preview.Kept++
				} else {
					preview.Added++
				}
			}
			for _, item := range plan.removed {
				doc := documents[item.id]
				preview.Removed = append(preview.Removed, checklistTextRemoved{item.title,
					doc["dueAt"] != nil && doc["dueAt"] != "", docString(doc, "assigneeId") != "", docString(doc, "linkedCardId") != ""})
			}
		}
		return checklistTextResult{Preview: preview}, nil
	}
	if unchanged {
		return checklistTextResult{Applied: true}, nil
	}
	writes, before, after := checklistTextEditWrites(plan, items, documents, card.BoardID, card.ID, checklistID, time.Now())
	if len(writes) == 0 {
		return checklistTextResult{Applied: true}, nil
	}
	expected := maps.Clone(documents)
	for _, change := range writes {
		if change.after == nil {
			delete(expected, docString(change.before, "_id"))
		} else {
			expected[docString(change.after, "_id")] = change.after
		}
	}
	finish := func() error {
		current, _, err := s.checklistTextTarget(ctx, user, checklistID)
		if err != nil {
			return err
		}
		if current.ID != card.ID || current.BoardID != card.BoardID || current.ListID != card.ListID || current.SwimlaneID != card.SwimlaneID {
			return checklistTextConflict()
		}
		live, err := s.checklistTextDocuments(ctx, card.ID, checklistID)
		if err != nil {
			return err
		}
		if len(live) != len(expected) {
			return checklistTextConflict()
		}
		for _, item := range live {
			if canonical(item) != canonical(expected[docString(item, "_id")]) {
				return checklistTextConflict()
			}
		}
		id := s.recordHistory(ctx, historyChange{BoardID: card.BoardID, CardID: card.ID, ListID: card.ListID, SwimlaneID: card.SwimlaneID,
			EntityType: "checklist", EntityID: checklistID, Group: "checklists", ChangeType: "edited", UserID: user.ID,
			PreviousContent: historyContent(checklistTextHistoryField, before, true), NewContent: historyContent(checklistTextHistoryField, after, true)})
		if id == "" {
			return &methodError{"error-undefined", "Checklist history could not be saved."}
		}
		return nil
	}
	if err := s.applyChecklistTextWrites(ctx, writes, finish); err != nil {
		return result, err
	}
	s.hub.publish(card.BoardID, "board-changed")
	return checklistTextResult{Applied: true}, nil
}

func (s *Server) methodChecklistText(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	id, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	text, err := stringArg(args, 1)
	if err != nil {
		return nil, err
	}
	var token string
	if len(args) > 2 {
		token, err = stringArg(args, 2)
		if err != nil {
			return nil, err
		}
	}
	card, _, err := s.checklistTextTarget(r.Context(), u, id)
	if err != nil {
		return nil, err
	}
	return s.editChecklistText(r.Context(), u, card, id, text, token)
}

func (s *Server) checklistTextPage(w http.ResponseWriter, r *http.Request, u *User) {
	id := r.PathValue("checklist")
	card, checklist, err := s.checklistTextTarget(r.Context(), u, id)
	if err != nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if card.ID != r.PathValue("card") || card.BoardID != r.PathValue("board") {
		http.NotFound(w, r)
		return
	}
	board, err := s.boardFor(r.Context(), card.BoardID, u)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := "/b/" + board.ID + "/" + board.Slug + "/" + card.ID
	data := map[string]any{"User": u, "Title": docString(checklist, "title"), "URL": r.URL.Path, "Back": back}
	if r.Method == http.MethodGet {
		docs, err := s.checklistTextDocuments(r.Context(), card.ID, id)
		if err != nil {
			http.Error(w, "Unable to load checklist", http.StatusInternalServerError)
			return
		}
		items := make([]checklistTextItem, 0, len(docs))
		for _, doc := range docs {
			items = append(items, checklistTextItem{docString(doc, "_id"), checklistTextLine{docString(doc, "title"), doc["isFinished"] == true}})
		}
		data["Text"] = formatChecklistText(items)
		s.render(w, r, "checklisttext", http.StatusOK, data)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 12*checklistTextMaxLength+4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid checklist text", http.StatusBadRequest)
		return
	}
	value := strings.ReplaceAll(r.PostForm.Get("text"), "\r\n", "\n")
	data["Text"] = value
	if r.PostForm.Get("step") == "back" {
		s.render(w, r, "checklisttext", http.StatusOK, data)
		return
	}
	token := r.PostForm.Get("token")
	result, err := s.editChecklistText(r.Context(), u, card, id, value, token)
	if err != nil {
		status := http.StatusInternalServerError
		if method, ok := err.(*methodError); ok {
			status = http.StatusBadRequest
			if method.Code == "history-conflict" {
				status = http.StatusConflict
			}
			if method.Code == "error-notAllowed" {
				status = http.StatusForbidden
			}
		}
		http.Error(w, http.StatusText(status), status)
		return
	}
	if result.Applied {
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	data["Preview"] = result.Preview
	if token != "" {
		data["Changed"] = true
	}
	s.render(w, r, "checklisttext", http.StatusOK, data)
}
