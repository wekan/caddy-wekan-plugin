package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Server) methodCardTitleDraft(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	if len(args) < 4 || len(args) > 6 {
		return nil, &methodError{"Match.Error", "Invalid draft arguments"}
	}
	values := make([]string, len(args))
	for i, arg := range args {
		if len(arg) == 0 || arg[0] != '"' || json.Unmarshal(arg, &values[i]) != nil {
			return nil, &methodError{"Match.Error", "Invalid draft arguments"}
		}
	}
	if values[0] != u.ID {
		return nil, &methodError{"403", "Account changed"}
	}
	values = values[1:]
	list, lane, position := values[0], values[1], values[2]
	if !validID(list) || !validID(lane) || (position != "top" && position != "bottom") {
		return nil, &methodError{"Match.Error", "Invalid composer"}
	}
	field := "newCardTitle:" + lane + ":" + position
	ctx := r.Context()
	drafts := s.db.Collection("unsaved-edits")
	filter := bson.M{"userId": u.ID, "docId": list, "fieldName": field}
	if len(values) == 3 {
		var draft struct{ Value string }
		err := drafts.FindOne(ctx, filter).Decode(&draft)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return "", nil
		}
		return draft.Value, err
	}
	value := values[3]
	if len(value) > 1<<20 || (len(values) == 5 && value != "") {
		return nil, &methodError{"Match.Error", "Invalid draft value"}
	}
	if len(values) == 5 {
		filter["value"] = values[4]
	}
	if strings.TrimSpace(value) == "" {
		_, err := drafts.DeleteMany(ctx, filter)
		return true, err
	}
	sum := sha256.Sum256([]byte(u.ID + "\x00" + list + "\x00" + field))
	now := time.Now()
	_, err := drafts.UpdateOne(ctx, filter, bson.M{
		"$set":         bson.M{"value": value, "modifiedAt": now},
		"$setOnInsert": bson.M{"_id": hex.EncodeToString(sum[:]), "createdAt": now},
	}, options.UpdateOne().SetUpsert(true))
	return true, err
}
