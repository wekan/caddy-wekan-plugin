package web

import (
	"fmt"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestGlobalSearchPagination(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "ann", "pw")
	client := w.client(t)
	w.signIn(t, client, "ann", "pw")
	token := login(t, w, "ann")
	for boardIndex, size := range []int{50, 2} {
		board := newRESTBoard(t, w, token, fmt.Sprintf("Board %d", boardIndex))
		if _, err := w.db.Collection("boards").UpdateOne(t.Context(), bson.M{"_id": board.ID},
			bson.M{"$set": bson.M{"permission": "public"}}); err != nil {
			t.Fatal(err)
		}
		for i := range size {
			id := fmt.Sprintf("search-%d-%02d", boardIndex, i)
			if _, err := w.db.Collection("cards").InsertOne(t.Context(), bson.M{
				"_id": id, "boardId": board.ID, "listId": board.List, "swimlaneId": board.Swimlane,
				"title": "Needle " + id, "archived": false, "sort": i,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	base := w.srv.URL + "/global-search?q=Needle"
	res, first := get(t, client, base)
	if res.StatusCode != 200 || strings.Count(first, "result-card-wrapper") != 50 || !strings.Contains(first, "js-next-page") {
		t.Fatalf("first page must contain 50 results and a next link, got HTTP %d", res.StatusCode)
	}
	res, second := get(t, client, base+"&page=2")
	if res.StatusCode != 200 || strings.Count(second, "result-card-wrapper") != 2 || !strings.Contains(second, "js-prev-page") || strings.Contains(second, "js-next-page") {
		t.Fatalf("second page must contain 2 results and a previous link, got HTTP %d", res.StatusCode)
	}
	w.seedUser(t, "rob", "pw")
	outsider := w.client(t)
	w.signIn(t, outsider, "rob", "pw")
	res, outside := get(t, outsider, base)
	if res.StatusCode != 200 || strings.Contains(outside, "result-card-wrapper") {
		t.Fatalf("global search must exclude public boards the caller has not joined, got HTTP %d", res.StatusCode)
	}
}
