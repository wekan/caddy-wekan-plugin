package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type bulkCardFieldsKey struct{}

type bulkCardField struct {
	ID    string
	Value any
}

type bulkCardResponse struct {
	headers http.Header
	status  int
	body    bytes.Buffer
}

func (r *bulkCardResponse) Header() http.Header            { return r.headers }
func (r *bulkCardResponse) WriteHeader(status int)         { r.status = status }
func (r *bulkCardResponse) Write(data []byte) (int, error) { return r.body.Write(data) }

func (s *Server) apiBulkEditCards(w http.ResponseWriter, r *http.Request, u *User) {
	board := s.apiBoardFor(w, r, u, true)
	if board == nil {
		return
	}
	var input json.RawMessage
	if decodeJSON(r, &input) != nil {
		apiError(w, 400, "Invalid card updates")
		return
	}
	var entries []json.RawMessage
	if strings.HasPrefix(strings.TrimSpace(string(input)), "[") {
		_ = json.Unmarshal(input, &entries)
	} else {
		var wrapped struct{ Cards []json.RawMessage }
		if json.Unmarshal(input, &wrapped) == nil {
			entries = wrapped.Cards
		}
	}
	if len(entries) < 1 || len(entries) > 500 {
		apiError(w, 400, "Provide 1 to 500 card updates")
		return
	}
	seen := map[string]bool{}
	results := make([]bson.M, 0, len(entries))
	for _, entry := range entries {
		results = append(results, s.bulkCardEdit(r, u, board.ID, entry, seen))
	}
	writeJSON(w, http.StatusOK, bson.M{"results": results})
}

func (s *Server) bulkCardEdit(r *http.Request, u *User, boardID string, entry json.RawMessage, seen map[string]bool) bson.M {
	var input struct {
		CardID       string
		Revision     json.RawMessage
		Fields       json.RawMessage
		CustomFields json.RawMessage
	}
	parseErr := json.Unmarshal(entry, &input)
	result := bson.M{"cardId": nil, "status": 400, "updated": false}
	if input.CardID != "" {
		result["cardId"] = input.CardID
	}
	if parseErr != nil || !validID(input.CardID) || seen[input.CardID] {
		return result
	}
	fields := map[string]any{}
	if len(input.Fields) != 0 && (json.Unmarshal(input.Fields, &fields) != nil || fields == nil) {
		return result
	}
	if _, exists := fields["customFields"]; exists {
		return result
	}
	var values []map[string]any
	if len(input.CustomFields) != 0 && (json.Unmarshal(input.CustomFields, &values) != nil || values == nil) {
		return result
	}
	updates := make([]bulkCardField, 0, len(values))
	fieldIDs := map[string]bool{}
	for _, value := range values {
		id := docString(value, "_id")
		content, exists := value["value"]
		if !validID(id) || !exists || fieldIDs[id] {
			return result
		}
		fieldIDs[id] = true
		updates = append(updates, bulkCardField{id, content})
	}
	seen[input.CardID] = true
	card := s.findDoc(r.Context(), "cards", bson.M{"_id": eq(input.CardID), "boardId": eq(boardID), "deletedAt": nil})
	if card == nil {
		result["status"] = 404
		return result
	}
	ctx := context.WithValue(r.Context(), bulkCardFieldsKey{}, updates)
	req := r.Clone(ctx)
	req.SetPathValue("card", input.CardID)
	req.SetPathValue("list", docString(card, "listId"))
	req.Header.Del("If-Match")
	req.Header.Set("Content-Type", "application/json")
	if len(input.Revision) > 0 && string(input.Revision) != "null" {
		req.Header.Set("If-Match", string(input.Revision))
	}
	body, _ := json.Marshal(fields)
	req.Body = io.NopCloser(bytes.NewReader(body))
	response := &bulkCardResponse{headers: make(http.Header), status: http.StatusOK}
	s.apiEditCard(response, req, u)
	result["status"], result["updated"] = response.status, response.status == 200
	if response.status == 412 {
		result["code"] = "revision-conflict"
	}
	if response.status != 200 {
		var data map[string]any
		if json.Unmarshal(response.body.Bytes(), &data) == nil {
			result["reason"] = data["error"]
		}
	}
	return result
}
