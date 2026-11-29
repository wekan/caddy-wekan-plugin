package web

import (
	"context"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestMinicardDependencyBadge(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	rb := newRESTBoard(t, w, login(t, w, "ann"), "Mini")
	setMember(t, w, rb.ID, Member{UserID: bob.ID, IsActive: true, IsReadAssignedOnly: true})
	cards := w.db.Collection("cards")
	target, linked := randomID(), randomID()
	base := func(id, title string) bson.M {
		return bson.M{"_id": id, "boardId": rb.ID, "listId": rb.List, "swimlaneId": rb.Swimlane, "title": title, "archived": false}
	}
	targetDoc, linkedDoc := base(target, "Target"), base(linked, "Linked")
	linkedDoc["type"], linkedDoc["linkedId"] = "cardType-linkedCard", rb.Card
	linkedDoc["assignees"] = bson.A{bob.ID}
	if _, err := cards.InsertMany(ctx, []bson.M{targetDoc, linkedDoc}); err != nil {
		t.Fatal(err)
	}
	if _, err := cards.UpdateOne(ctx, bson.M{"_id": rb.Card}, bson.M{"$set": bson.M{
		"assignees": bson.A{bob.ID}, "cardDependencies": bson.A{
			bson.M{"cardId": target, "color": "#123456", "icon": "chain"}, randomID(),
		},
	}}); err != nil {
		t.Fatal(err)
	}
	annClient, bobClient := w.client(t), w.client(t)
	body(t, w.signIn(t, annClient, "ann", "pw"))
	body(t, w.signIn(t, bobClient, "bob", "pw"))
	url := w.srv.URL + "/b/" + rb.ID + "/mini"
	_, html := get(t, annClient, url)
	if strings.Count(html, "minicard-dependencies") != 2 ||
		strings.Count(html, `style="color:#123456"`) != 2 ||
		strings.Count(html, `class="badge-text">1</span>`) < 2 ||
		strings.Count(html, "fa-chain") != 2 {
		t.Fatal("the local and linked minicards should show only their live dependency")
	}
	_, html = get(t, bobClient, url)
	if !strings.Contains(html, "Linked") || strings.Contains(html, "minicard-dependencies") {
		t.Fatal("the assigned-only member should see the link without its unassigned dependency")
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": rb.ID},
		bson.M{"$set": bson.M{"allowsDependenciesOnMinicard": false}}); err != nil {
		t.Fatal(err)
	}
	_, html = get(t, annClient, url)
	if strings.Contains(html, "minicard-dependencies") {
		t.Fatal("the board setting should hide both badges")
	}
}
