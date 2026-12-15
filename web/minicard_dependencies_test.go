package web

import (
	"context"
	"strings"
	"testing"
	"time"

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
	if strings.Count(html, `minicard-dependencies" role="img" aria-label="Dependencies: 1"`) != 2 ||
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

func TestMinicardParentAccessibleName(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	rb := newRESTBoard(t, w, login(t, w, "ann"), "Parents")
	parent := newRESTBoard(t, w, login(t, w, "ann"), "Parent")
	for _, update := range []struct {
		collection, id string
		fields         bson.M
	}{
		{"cards", parent.Card, bson.M{"title": "Plan <review>"}},
		{"cards", rb.Card, bson.M{"parentId": parent.Card}},
	} {
		if _, err := w.db.Collection(update.collection).UpdateOne(ctx, bson.M{"_id": update.id}, bson.M{"$set": update.fields}); err != nil {
			t.Fatal(err)
		}
	}
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	for _, mode := range []string{"prefix", "subtext"} {
		if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": rb.ID},
			bson.M{"$set": bson.M{"presentParentTask": mode + "-with-parent"}}); err != nil {
			t.Fatal(err)
		}
		_, page := get(t, client, w.srv.URL+"/b/"+rb.ID+"/parents")
		if !strings.Contains(page, `class="parent-`+mode+`" role="img" aria-label="Parent card: Plan &lt;review&gt;"`) {
			t.Fatalf("missing accessible parent name for %s", mode)
		}
	}
}

func TestMinicardNumberUsesReadableSource(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	token := login(t, w, "ann")
	inbox := newRESTBoard(t, w, token, "Inbox")
	source := newRESTBoard(t, w, token, "Source")
	setMember(t, w, inbox.ID, Member{UserID: bob.ID, IsActive: true, IsReadOnly: true})
	set := func(collection, id string, fields bson.M) {
		t.Helper()
		if _, err := w.db.Collection(collection).UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": fields}); err != nil {
			t.Fatal(err)
		}
	}
	set("boards", inbox.ID, bson.M{"allowsCardNumber": true, "allowsDependenciesOnMinicard": false,
		"allowsBlockedOnMinicard": true, "allowsClassOfServiceOnMinicard": true,
		"allowsMoscowOnMinicard": true, "allowsWsjfOnMinicard": true, "allowsCardSortingByNumberOnMinicard": true})
	set("boards", source.ID, bson.M{"key": "SRC"})
	set("swimlanes", source.Swimlane, bson.M{"title": "Source lane"})
	set("swimlanes", inbox.Swimlane, bson.M{"title": "Local lane"})
	set("lists", inbox.List, bson.M{"title": "Queue & review"})
	set("cards", source.Card, bson.M{"flow": bson.M{"blocked": true, "blockedReason": "Await review", "classOfService": "expedite", "moscow": "must",
		"wsjf": bson.M{"businessValue": 5, "timeCriticality": 3, "riskReduction": 2, "jobSize": 2}}, "title": "Source <card>", "poker": bson.M{"question": "Source sizing", "end": time.Now().Add(-time.Hour), "estimation": 13, "five": bson.A{ann.ID}}, "stickers": bson.A{bson.M{"icon": "star", "name": "<Review>", "highlight": "green"}, bson.M{"icon": "bad icon", "name": "Invalid sticker"}}, "vote": bson.M{"question": "Source vote", "positive": bson.A{ann.ID}, "negative": bson.A{bob.ID}}, "requestedBy": "Source requester", "requesters": bson.A{ann.ID, bob.ID, ann.ID}, "assignedBy": "Source assigner", "assigners": bson.A{ann.ID, bob.ID, ann.ID}, "cardNumber": 8, "userId": bob.ID, "spentTime": 25.5, "isOvertime": true})
	set("cards", inbox.Card, bson.M{"requestedBy": "<Local requester>", "assignedBy": "<Local assigner>", "cardNumber": 21, "userId": ann.ID, "spentTime": 0.5})
	set("users", bob.ID, bson.M{"profile.avatarUrl": "/cdn/storage/avatars/test.png"})
	linked := randomID()
	if _, err := w.db.Collection("cards").InsertOne(ctx, bson.M{
		"_id": linked, "boardId": inbox.ID, "listId": inbox.List, "swimlaneId": inbox.Swimlane,
		"title": "Linked", "archived": false, "type": "cardType-linkedCard", "linkedId": source.Card,
		"cardNumber": 99,
	}); err != nil {
		t.Fatal(err)
	}
	annClient, bobClient := w.client(t), w.client(t)
	body(t, w.signIn(t, annClient, "ann", "pw"))
	body(t, w.signIn(t, bobClient, "bob", "pw"))
	url := w.srv.URL + "/b/" + inbox.ID + "/inbox"
	_, html := get(t, annClient, url)
	if !strings.Contains(html, `class="js-linked-link" href="/b/`+source.ID+`/source/`+source.Card+`" title="Linked card: Source &lt;card&gt;" aria-label="Linked card: Source &lt;card&gt;"`) {
		t.Fatal("the linked minicard should link to the readable source")
	}
	if !strings.Contains(html, `minicard-sticker" role="img" aria-label="&lt;Review&gt;" title="&lt;Review&gt;"`) ||
		!strings.Contains(html, "fa-star sticker-green") || strings.Contains(html, "Invalid sticker") {
		t.Fatal("expected only the valid sticker from the readable source")
	}
	for _, label := range []string{"Blocked: Await review", "Class of service: Expedite", "MoSCoW priority: Must have", "WSJF score: 5"} {
		if !strings.Contains(html, `aria-label="`+label+`"`) {
			t.Errorf("missing accessible label %q", label)
		}
	}
	if !strings.Contains(html, `minicard-poker" role="img" aria-label="Planning Poker: Source sizing: 13 (Votes: Me)"`) {
		t.Fatal("expected the accessible Planning Poker estimate from the readable source")
	}
	if !strings.Contains(html, `minicard-vote" role="img" aria-label="Source vote: 1 for it (Me), 1 against" title="Source vote"`) ||
		!strings.Contains(html, `badge-icon text-green"><i class="fa fa-thumbs-up"`) {
		t.Fatal("expected the readable source vote and the viewer's selection")
	}
	if !strings.Contains(html, `class="card-number" role="img" aria-label="Card number: SRC-8">SRC-8`) || !strings.Contains(html, `class="card-number" role="img" aria-label="Card number: #21">#21`) {
		t.Fatal("the legacy flag should show the source key and the local number")
	}
	if !strings.Contains(html, `role="img" aria-label="Card sorting by number: `) ||
		!strings.Contains(html, `class="fa fa-sort-numeric-asc" aria-hidden="true"`) {
		t.Fatal("expected an accessible sorting number badge")
	}
	if !strings.Contains(html, `card-time card-label-red" role="img" aria-label="Overtime: 1d1h30m"`) ||
		!strings.Contains(html, "card-time card-label-green") || !strings.Contains(html, "30m") {
		t.Fatal("expected the local and source durations with their overtime colors")
	}
	if strings.Count(html, `minicard-assigned-by" role="group" aria-label="Assigned By"`) != 2 ||
		!strings.Contains(html, `role="img" aria-label="ANN"`) ||
		strings.Count(html, "minicard-assigner") != 1 ||
		!strings.Contains(html, "Source assigner") || !strings.Contains(html, "&lt;Local assigner&gt;") {
		t.Fatal("expected both text values and only the active source board assigner once")
	}
	if strings.Count(html, `minicard-requested-by" role="group" aria-label="Requested By"`) != 2 || strings.Count(html, "minicard-requester") != 1 ||
		!strings.Contains(html, "Source requester") || !strings.Contains(html, "&lt;Local requester&gt;") {
		t.Fatal("expected both requester values and only the active source board requester once")
	}
	if strings.Contains(html, "minicard-creator") {
		t.Fatal("creator should be hidden by default")
	}
	for i, name := range []string{"oldest.txt", "second.txt", "third.txt", "fourth.txt", "fifth.txt", "<source-file>.txt", "removed.txt", "wrong-board.txt"} {
		meta := bson.M{"cardId": source.Card, "boardId": source.ID}
		doc := bson.M{"_id": randomID(), "name": name, "uploadedAt": i, "meta": meta}
		if name == "removed.txt" {
			doc["deletedAt"], doc["uploadedAt"] = true, -1
		}
		if name == "wrong-board.txt" {
			meta["boardId"], doc["uploadedAt"] = inbox.ID, -1
		}
		if _, err := w.db.Collection("attachments").InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	_, html = get(t, annClient, url)
	if strings.Contains(html, "minicard-attachment-name") || strings.Contains(html, "minicard-attachment-count") {
		t.Fatal("attachment names should be hidden by default")
	}
	set("boards", inbox.ID, bson.M{"allowsCreatorOnMinicard": true, "allowsAttachmentListOnMinicard": true, "allowsBadgeAttachmentOnMinicard": true, "allowsSwimlaneNameOnMinicard": true, "allowsShowListsOnMinicard": true})
	_, html = get(t, annClient, url)
	if strings.Count(html, "minicard-swimlane-name") != 2 || !strings.Contains(html, `aria-label="Swimlane: Source lane"`) ||
		!strings.Contains(html, `aria-label="List: Queue &amp; review"`) {
		t.Fatal("expected both swimlane badges and the accessible swimlane and list labels")
	}
	if strings.Count(html, `minicard-creator" role="group" aria-label="Creator"`) != 2 ||
		!strings.Contains(html, `creator-avatar" title="ANN"`) ||
		!strings.Contains(html, `src="/cdn/storage/avatars/test.png" alt="BOB"`) {
		t.Fatal("the local and linked minicards should show their creators' initials or image")
	}
	if strings.Count(html, `minicard-attachment-count" role="img" aria-label="Count of attachments: 6"`) != 1 || !strings.Contains(html, `class="badge-text">6</span>`) ||
		strings.Count(html, "minicard-attachment-name") != 5 ||
		!strings.Contains(html, `aria-label="Attachments: &lt;source-file&gt;.txt"`) || !strings.Contains(html, "fifth.txt") ||
		strings.Contains(html, "oldest.txt") || strings.Contains(html, "removed.txt") || strings.Contains(html, "wrong-board.txt") {
		t.Fatal("the link should show the newest five live source attachment names as escaped text")
	}
	_, html = get(t, bobClient, url)
	if strings.Contains(html, "minicard-stickers") {
		t.Fatal("a private source should not expose stickers")
	}
	if strings.Contains(html, "minicard-vote") {
		t.Fatal("a private source should not expose its vote")
	}
	if strings.Contains(html, `class="js-linked-link"`) {
		t.Fatal("a private source should not expose a direct link")
	}
	if strings.Count(html, "minicard-swimlane-name") != 1 || strings.Contains(html, "Source lane") {
		t.Fatal("a private source should not reveal its swimlane name")
	}
	if strings.Count(html, "minicard-requested-by") != 1 || strings.Contains(html, "Source requester") {
		t.Fatal("a private linked source should not reveal its requesters")
	}
	if strings.Count(html, "minicard-assigned-by") != 1 || strings.Contains(html, "Source assigner") {
		t.Fatal("a private linked source should not reveal its assigner")
	}
	if strings.Contains(html, "1d1h30m") || strings.Contains(html, "card-time card-label-red") {
		t.Fatal("a private linked source should not reveal its spent time")
	}
	if strings.Contains(html, "minicard-attachment-name") || strings.Contains(html, "minicard-attachment-count") {
		t.Fatal("a private linked source should not reveal its attachments")
	}
	if strings.Count(html, "minicard-creator") != 1 || strings.Contains(html, `alt="BOB"`) {
		t.Fatal("a private linked source should not reveal its creator")
	}
	if !strings.Contains(html, `class="card-number" role="img" aria-label="Card number: #21">#21`) || strings.Contains(html, "SRC-8") || strings.Contains(html, "#99") {
		t.Fatal("a private source and the linked card's local number should stay hidden")
	}
	set("boards", inbox.ID, bson.M{"allowsLinkedCardOnMinicard": false, "allowsVoteOnMinicard": false, "allowsStickersOnMinicard": false, "allowsCardNumberOnMinicard": false, "allowsSpentTimeOnMinicard": false, "allowsAssignedByOnMinicard": false, "allowsRequestedByOnMinicard": false})
	_, html = get(t, annClient, url)
	if strings.Contains(html, "minicard-stickers") || strings.Contains(html, "minicard-vote") || strings.Contains(html, `class="js-linked-link"`) || strings.Contains(html, `class="card-number"`) || strings.Contains(html, "card-time card-label-") || strings.Contains(html, "minicard-assigned-by") || strings.Contains(html, "minicard-requested-by") {
		t.Fatal("the minicard setting should override the legacy flag")
	}
	if _, err := w.db.Collection("cards").InsertOne(ctx, bson.M{
		"_id": randomID(), "boardId": inbox.ID, "listId": inbox.List, "swimlaneId": inbox.Swimlane,
		"title": "Linked board", "archived": false, "type": "cardType-linkedBoard", "linkedId": source.ID,
	}); err != nil {
		t.Fatal(err)
	}
	set("boards", inbox.ID, bson.M{"allowsLinkedCardOnMinicard": true})
	_, html = get(t, annClient, url)
	if !strings.Contains(html, `class="js-linked-link" href="/b/`+source.ID+`/source" title="Board: Source" aria-label="Board: Source"`) || !strings.Contains(html, `class="fa fa-folder" aria-hidden="true"`) {
		t.Fatal("the linked board minicard should link to the readable board")
	}
	_, html = get(t, bobClient, url)
	if strings.Contains(html, `class="js-linked-link"`) || !strings.Contains(html, "Linked board") {
		t.Fatal("the wrapper is visible but a private source board should stay hidden")
	}
}

func TestMinicardChecklistCountIncludesHiddenItems(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	rb := newRESTBoard(t, w, login(t, w, "ann"), "Mini")
	list := randomID()
	unfinished := randomID()
	if _, err := w.db.Collection("checklists").InsertOne(ctx, bson.M{
		"_id": list, "cardId": rb.Card, "title": "Hidden checklist",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("checklistItems").InsertMany(ctx, []bson.M{
		{"_id": randomID(), "checklistId": list, "cardId": rb.Card, "isFinished": true},
		{"_id": unfinished, "checklistId": list, "cardId": rb.Card},
	}); err != nil {
		t.Fatal(err)
	}
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	url := w.srv.URL + "/b/" + rb.ID + "/mini"
	_, html := get(t, client, url)
	if strings.Contains(html, "check-list-text") {
		t.Fatal("expected the count badge to be hidden by default")
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": rb.ID},
		bson.M{"$set": bson.M{"allowsChecklistCountBadgeOnMinicard": true}}); err != nil {
		t.Fatal(err)
	}
	_, html = get(t, client, url)
	if !strings.Contains(html, `check-list-text">1/2</span>`) || strings.Contains(html, "Hidden checklist") {
		t.Fatal("expected the count to include the hidden checklist without showing its preview")
	}
	if _, err := w.db.Collection("checklistItems").UpdateOne(ctx, bson.M{"_id": unfinished},
		bson.M{"$set": bson.M{"isFinished": true}}); err != nil {
		t.Fatal(err)
	}
	_, html = get(t, client, url)
	if !strings.Contains(html, `check-list-text">2/2</span>`) || !strings.Contains(html, `class="badge is-finished" role="img" aria-label="Checklists: 2/2"`) {
		t.Fatal("expected the completed count badge")
	}
}
