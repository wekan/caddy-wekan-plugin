package web

import (
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"net/http"
	"regexp"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var restRevisionTag = regexp.MustCompile(`^"[1-9][0-9]{0,77}"$`)

func restRevision(doc bson.M) string {
	data, _ := json.Marshal(plain(doc))
	digest := sha256.Sum256(data)
	return new(big.Int).SetBytes(digest[:]).String()
}

func writeRESTRevision(w http.ResponseWriter, doc, response bson.M) {
	revision := restRevision(doc)
	w.Header().Set("ETag", `"`+revision+`"`)
	response["revision"] = revision
	writeJSON(w, http.StatusOK, response)
}

func checkRESTRevision(w http.ResponseWriter, r *http.Request, doc bson.M) bool {
	values := r.Header.Values("If-Match")
	if len(values) == 0 {
		apiError(w, http.StatusPreconditionRequired, "Revision required")
		return false
	}
	if len(values) != 1 || !restRevisionTag.MatchString(values[0]) {
		apiError(w, http.StatusBadRequest, "If-Match must contain a quoted revision")
		return false
	}
	if values[0] != `"`+restRevision(doc)+`"` {
		apiError(w, http.StatusPreconditionFailed, "Revision no longer matches")
		return false
	}
	return true
}

// Match the fields from the same read as the revision, including absent fields
// that the requested update would introduce.
func restRevisionScope(doc, update bson.M) bson.M {
	scope := bson.M{"_id": doc["_id"]}
	for field, value := range doc {
		if field == "_id" || strings.Contains(field, ".") || strings.HasPrefix(field, "$") {
			continue
		}
		condition := bson.M{"$eq": value}
		if value == nil {
			condition["$exists"] = true
		}
		scope[field] = condition
	}
	for field := range update {
		key, _, _ := strings.Cut(field, ".")
		if _, exists := doc[key]; !exists {
			scope[key] = bson.M{"$exists": false}
		}
	}
	return scope
}
