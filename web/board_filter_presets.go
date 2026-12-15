package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf16"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func presetStringLength(value string) int {
	return len(utf16.Encode([]rune(value)))
}

func savedCardFilterState(query url.Values) bson.M {
	sets := bson.M{}
	fields := map[string]string{
		"labelIds": "labels", "excludedLabelIds": "xlabels",
		"members": "member", "assignees": "assignee", "userId": "creator",
		"parentId": "parent", "archive": "", "hideEmpty": "", "customFields": "", "cardDependencies": "",
	}
	for field, param := range fields {
		values := bson.A{}
		seen := map[string]bool{}
		if param != "" {
			for _, value := range strings.Split(query.Get(param), ",") {
				if value == "" || seen[value] {
					continue
				}
				if presetStringLength(value) > 256 || len(values) == 500 {
					return nil
				}
				seen[value] = true
				if value == "__none__" {
					values = append(values, nil)
				} else {
					values = append(values, value)
				}
			}
		}
		sets[field] = values
	}
	columnList := query.Get("columnAgeList")
	days := 7
	if columnList != "" {
		days = columnAgeDays(query.Get("columnAgeDays"))
		if !validID(columnList) || days == 0 {
			return nil
		}
	}
	text := query.Get("text")
	if presetStringLength(text) > 512 {
		return nil
	}
	labelMode := "or"
	if query.Get("labelMode") == "and" {
		labelMode = "and"
	}
	var due any
	switch preset := query.Get("duePreset"); preset {
	case "":
	case "past", "today", "tomorrow", "thisweek", "nextweek", "previousweek", "nextmonth", "noDate":
		due = preset
	default:
		return nil
	}
	dateField := query.Get("dateField")
	if dateField == "" {
		dateField = "createdAt"
	}
	switch dateField {
	case "createdAt", "modifiedAt", "receivedAt", "startAt", "dueAt", "endAt", "listEnteredAt":
	default:
		return nil
	}
	dateRange := func(field, from, to string, includeMissing bool) bson.M {
		for _, day := range []string{from, to} {
			if day != "" {
				if _, err := time.Parse(time.DateOnly, day); err != nil {
					return nil
				}
			}
		}
		if to != "" && from > to {
			return nil
		}
		return bson.M{"field": field, "from": from, "to": to, "includeMissing": includeMissing}
	}
	dates := dateRange(dateField, query.Get("dateFrom"), query.Get("dateTo"), query.Get("dateMissing") == "1")
	movement := dateRange("createdAt", query.Get("movementFrom"), query.Get("movementTo"), false)
	if dates == nil || movement == nil {
		return nil
	}
	recency := bson.M{"createdAt": query.Get("createdRecency"), "modifiedAt": query.Get("modifiedRecency")}
	for _, value := range recency {
		switch value {
		case "", "day", "week", "month", "older":
		default:
			return nil
		}
	}
	return bson.M{
		"version": 1, "sets": sets, "texts": bson.M{"title": "", "text": text, "lists": "", "advanced": query.Get("advanced")},
		"labelMode": labelMode, "due": due, "dateRange": dates, "movementDate": movement,
		"dateRecency": recency, "columnAge": bson.M{"listId": columnList, "days": days}, // document, not a filter
	}
}

func savedCardFilterID(owner, board, name string) (string, error) {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode([]string{owner, board, name}); err != nil {
		return "", err
	}
	// JSON.stringify leaves these two characters unescaped. Replace only actual
	// escapes, preserving literal backslashes in preset names.
	source := strings.TrimSuffix(encoded.String(), "\n")
	var canonical strings.Builder
	for i := 0; i < len(source); i++ {
		switch {
		case strings.HasPrefix(source[i:], `\\`):
			canonical.WriteString(`\\`)
			i++
		case strings.HasPrefix(source[i:], `\u2028`):
			canonical.WriteRune(0x2028)
			i += 5
		case strings.HasPrefix(source[i:], `\u2029`):
			canonical.WriteRune(0x2029)
			i += 5
		default:
			canonical.WriteByte(source[i])
		}
	}
	sum := sha256.Sum256([]byte(canonical.String()))
	return hex.EncodeToString(sum[:]), nil
}

func (s *Server) boardFilterPresets(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	coll := s.db.Collection("boardFilterPresets")
	scope := bson.M{"boardId": b.ID, "ownerId": u.ID}
	switch r.Method {
	case http.MethodGet:
		type presetRow struct {
			ID    string `bson:"_id" json:"id"`
			Name  string `bson:"name" json:"name"`
			Query string `bson:"query" json:"query"`
			State bson.M `bson:"state" json:"state,omitempty"`
		}
		rows := []presetRow{}
		for _, collection := range []string{"boardFilterPresets", "savedCardFilters"} {
			var batch []presetRow
			cursor, err := s.db.Collection(collection).Find(r.Context(), scope, options.Find().SetSort(bson.D{{Key: "name", Value: 1}}))
			if err != nil || cursor.All(r.Context(), &batch) != nil {
				http.Error(w, "Could not read filters", http.StatusInternalServerError)
				return
			}
			if collection == "savedCardFilters" {
				for i := range batch {
					batch[i].ID = "wekan:" + batch[i].ID
				}
			}
			rows = append(rows, batch...)
		}
		writeJSON(w, http.StatusOK, rows)
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 65536)
		if r.ParseForm() != nil {
			http.Error(w, "Invalid preset", http.StatusBadRequest)
			return
		}
		if r.PostFormValue("operation") == "delete" {
			id := r.PostFormValue("id")
			if imported, ok := strings.CutPrefix(id, "wekan:"); ok {
				coll = s.db.Collection("savedCardFilters")
				id = imported
			}
			scope["_id"] = eq(id)
			result, err := coll.DeleteOne(r.Context(), scope)
			if err != nil {
				http.Error(w, "Could not delete filter", http.StatusInternalServerError)
			} else if result.DeletedCount == 0 {
				http.NotFound(w, r)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
			return
		}
		validateOnly := r.PostFormValue("operation") == "validate"
		name := strings.TrimSpace(r.PostFormValue("name"))
		query := r.PostFormValue("query")
		parsed, err := url.ParseQuery(query)
		advanced := parsed.Get("advanced")
		var advancedErr error
		if advanced != "" && len(advanced) <= 2000 {
			_, advancedErr = s.boardAdvancedFilter(r.Context(), b.ID).selector(advanced)
		}
		if (!validateOnly && (name == "" || presetStringLength(name) > 80 || strings.ContainsRune(name, 0))) ||
			err != nil || len(query) > 16384 || (advanced != "" && (len(advanced) > 2000 || advancedErr != nil)) {
			http.Error(w, "Invalid preset", http.StatusBadRequest)
			return
		}
		if validateOnly {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		state := savedCardFilterState(parsed)
		if state == nil {
			http.Error(w, "Invalid preset", http.StatusBadRequest)
			return
		}
		id, err := savedCardFilterID(u.ID, b.ID, name)
		if err != nil {
			http.Error(w, "Could not encode filter identity", http.StatusInternalServerError)
			return
		}
		scope["_id"] = id
		_, err = s.db.Collection("savedCardFilters").UpdateOne(r.Context(), scope,
			bson.M{"$set": bson.M{"name": name, "state": state, "updatedAt": time.Now()}},
			options.UpdateOne().SetUpsert(true))
		if err != nil {
			http.Error(w, "Could not save filter", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
