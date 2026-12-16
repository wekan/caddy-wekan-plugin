package web

import (
	"context"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Server) runSyncCredentialCleanup(stop <-chan struct{}) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	after := ""
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		s.cleanupSyncCredentials(ctx, &after)
		cancel()
	}
}

// Snapshot immutable IDs before checking list existence or fencing concurrent
// saves. Never read a token, or delete credentials by list ID alone.
func (s *Server) cleanupSyncCredentials(ctx context.Context, after *string) {
	credentials := s.db.Collection("listSyncCredentials")
	filter := bson.M{}
	if *after != "" {
		filter["_id"] = bson.M{"$gt": *after}
	}
	cur, err := credentials.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(500).SetProjection(bson.M{"listId": 1, "configurationId": 1, "incarnation": 1}))
	if err != nil {
		return
	}
	var rows []bson.M
	if cur.All(ctx, &rows) != nil {
		return
	}
	lists := s.db.Collection("lists")
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		id, _ := row["_id"].(string)
		listID, _ := row["listId"].(string)
		*after = id
		if id == "" || listID == "" {
			continue
		}
		exact := bson.M{"_id": eq(id), "listId": eq(listID)}
		if !matchCredentialFields(row, exact, "configurationId", "incarnation") {
			continue
		}
		var list bson.M
		err := lists.FindOne(ctx, bson.M{"_id": eq(listID)}, options.FindOne().SetProjection(bson.M{"syncRevision": 1, "syncSource": 1, "syncCredentialGeneration": 1, "syncCredentialFence": 1, "syncCredentialIncarnation": 1})).Decode(&list)
		if err == mongo.ErrNoDocuments {
			_, _ = credentials.DeleteOne(ctx, exact)
			continue
		}
		if err != nil {
			continue
		}
		guard := bson.M{"_id": eq(listID)}
		if !matchCredentialFields(list, guard, "syncRevision", "syncCredentialIncarnation", "syncCredentialFence") {
			continue
		}
		_, source := list["syncSource"]
		guard["syncSource"] = bson.M{"$exists": source}
		if source {
			revision, versioned := list["syncRevision"]
			_, staged := row["configurationId"]
			if revision == id || (!versioned && !staged) {
				continue
			}
		}
		var generation int64
		if value, present := list["syncCredentialGeneration"]; present {
			switch n := value.(type) {
			case int32:
				generation = int64(n)
			case int64:
				generation = n
			case float64:
				if float64(int64(n)) != n {
					continue
				}
				generation = int64(n)
			default:
				continue
			}
			guard["syncCredentialGeneration"] = value
		} else {
			guard["syncCredentialGeneration"] = bson.M{"$exists": false}
		}
		if generation < 0 || generation >= 9007199254740991 {
			generation = -1
		}
		result, err := lists.UpdateOne(ctx, guard, bson.M{"$set": bson.M{"syncCredentialGeneration": generation + 1, "syncCredentialFence": randomID()}})
		if err == nil && result.MatchedCount == 1 {
			_, _ = credentials.DeleteOne(ctx, exact)
		}
	}
	if len(rows) < 500 {
		*after = ""
	}
}

func matchCredentialFields(doc, filter bson.M, keys ...string) bool {
	for _, key := range keys {
		value, found := doc[key]
		if !found {
			filter[key] = bson.M{"$exists": false}
			continue
		}
		text, ok := value.(string)
		if !ok || text == "" {
			return false
		}
		filter[key] = eq(text)
	}
	return true
}
