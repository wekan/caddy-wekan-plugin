package web

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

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
			scope["_id"] = id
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
		name := strings.TrimSpace(r.PostFormValue("name"))
		query := r.PostFormValue("query")
		parsed, err := url.ParseQuery(query)
		advanced := parsed.Get("advanced")
		var advancedErr error
		if advanced != "" && len(advanced) <= 2000 {
			_, advancedErr = s.boardAdvancedFilter(r.Context(), b.ID).selector(advanced)
		}
		if name == "" || utf8.RuneCountInString(name) > 80 || strings.ContainsRune(name, 0) ||
			err != nil || len(query) > 16384 || (advanced != "" && (len(advanced) > 2000 || advancedErr != nil)) {
			http.Error(w, "Invalid preset", http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256([]byte(u.ID + "\x00" + b.ID + "\x00" + name))
		scope["_id"] = hex.EncodeToString(sum[:])
		_, err = coll.UpdateOne(r.Context(), scope, bson.M{"$set": bson.M{"name": name, "query": query}}, options.UpdateOne().SetUpsert(true))
		if err != nil {
			http.Error(w, "Could not save filter", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
