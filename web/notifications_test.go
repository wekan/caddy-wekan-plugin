package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestNotificationsAsWeKan(t *testing.T) {
	w := newTestWeKan(t)
	ann := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	cid := w.seedUser(t, "cid", "pw")
	out := w.seedUser(t, "out", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, ann, "Notes")
	l, _ := w.s.AddList(ctx, b, "Todo")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, ann, l.ID, sw.ID, "Alpha")
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true})
	setMember(t, w, b.ID, Member{UserID: cid.ID, IsActive: true})
	count := func(u *User) int { return w.s.unreadNotifications(ctx, u.ID) }
	watchers := func(v bson.A) {
		_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"watchers": v}})
	}
	comment := func(by *User, text string) {
		var full Board
		_ = w.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&full)
		if _, err := w.s.AddComment(ctx, &full, by, c, text); err != nil {
			t.Fatal(err)
		}
	}

	// #6658: a board nobody watches notifies nobody - not even a mention.
	comment(ann, "@bob look")
	if count(bob) != 0 {
		t.Fatal("negative: a muted (not watching) member is not notified")
	}
	// An explicit list watcher is, on a board nobody watches.
	_, _ = w.db.Collection("lists").UpdateOne(ctx, bson.M{"_id": l.ID}, bson.M{"$set": bson.M{"watchers": bson.A{bob.ID, out.ID}}})
	comment(ann, "for the list")
	if count(bob) != 1 {
		t.Fatalf("a list watcher gets the comment: %d", count(bob))
	}
	if count(out) != 0 {
		t.Fatal("negative: a list watcher who is not on the board gets nothing")
	}
	// Watching the board: every activity; tracking: what one takes part in, or a mention.
	watchers(bson.A{bson.M{"userId": cid.ID, "level": "watching"}, bson.M{"userId": ann.ID, "level": "tracking"}})
	comment(bob, "anything")
	if count(cid) != 1 {
		t.Fatalf("a watching member gets every activity: %d", count(cid))
	}
	before := count(ann)
	comment(bob, "@ann needs attention")
	if count(ann) != before+1 {
		t.Fatal("a tracking member is notified of a mention")
	}
	comment(ann, "my own note")
	if count(ann) != before+1 {
		t.Fatal("negative: never of one's own activity")
	}
	comment(ann, "@ann remind me")
	if count(ann) != before+2 {
		t.Fatal("but of one's own mention of oneself, as WeKan")
	}
	// A muted member assigned to the card is not opted back in (#6658).
	watchers(bson.A{bson.M{"userId": bob.ID, "level": "muted"}})
	_, _ = w.db.Collection("lists").UpdateOne(ctx, bson.M{"_id": l.ID}, bson.M{"$set": bson.M{"watchers": bson.A{}}})
	b2 := count(bob)
	w.s.activity(ctx, ann.ID, "joinMember", bson.M{"boardId": b.ID, "cardId": c.ID, "memberId": bob.ID, "listId": l.ID})
	if count(bob) != b2 {
		t.Fatal("negative: assigning a muted member creates no notification")
	}
	// Each activity once, whatever the reasons to be told.
	var u struct {
		Profile struct {
			Notifications []bson.M `bson:"notifications"`
		} `bson:"profile"`
	}
	_ = w.db.Collection("users").FindOne(ctx, bson.M{"_id": cid.ID}).Decode(&u)
	seen := map[any]bool{}
	for _, n := range u.Profile.Notifications {
		if seen[n["activity"]] || n["read"] != nil {
			t.Fatalf("each activity once, unread: %v", u.Profile.Notifications)
		}
		seen[n["activity"]] = true
	}
}

func TestNotificationRecipientsIgnoreWatchersOnAnotherBoard(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	actor := w.seedUser(t, "actor", "pw")
	watcher := w.seedUser(t, "watcher", "pw")
	board, err := w.s.CreateBoard(ctx, actor, "Destination")
	if err != nil {
		t.Fatal(err)
	}
	setMember(t, w, board.ID, Member{UserID: watcher.ID, IsActive: true})
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": board.ID}, bson.M{
		"$set": bson.M{"watchers": bson.A{bson.M{"userId": watcher.ID, "level": "tracking"}}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, source := range []struct{ collection, field string }{
		{"lists", "oldListId"}, {"cards", "cardId"}, {"swimlanes", "oldSwimlaneId"},
	} {
		t.Run(source.field, func(t *testing.T) {
			for _, boardID := range []string{"foreign", board.ID} {
				id := "watched-" + boardID
				if _, err := w.db.Collection(source.collection).InsertOne(ctx, bson.M{
					"_id": id, "boardId": boardID, "watchers": bson.A{watcher.ID},
				}); err != nil {
					t.Fatal(err)
				}
				recipients := w.s.notificationRecipients(ctx, actor.ID, bson.M{
					"boardId": board.ID, source.field: id, "activityType": "moveCard",
				}, nil)
				if boardID == board.ID {
					if len(recipients) != 1 || recipients[0] != watcher.ID {
						t.Fatalf("same-board recipients: %v", recipients)
					}
				} else if len(recipients) != 0 {
					t.Fatalf("foreign-board recipients: %v", recipients)
				}
			}
		})
	}
}

func TestNotificationRecipientsRespectAssignmentOptOut(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	actor := w.seedUser(t, "actor", "pw")
	assignee := w.seedUser(t, "assignee", "pw")
	board, err := w.s.CreateBoard(ctx, actor, "Assignments")
	if err != nil {
		t.Fatal(err)
	}
	setMember(t, w, board.ID, Member{UserID: assignee.ID, IsActive: true})
	_, err = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": board.ID}, bson.M{
		"$set": bson.M{"watchers": bson.A{bson.M{"userId": assignee.ID, "level": "tracking"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	activity := bson.M{"boardId": board.ID, "activityType": "joinAssignee", "assigneeId": assignee.ID}
	t.Setenv("NOTIFY_ON_ASSIGN", "true")
	if recipients := w.s.notificationRecipients(ctx, actor.ID, activity, nil); len(recipients) != 1 || recipients[0] != assignee.ID {
		t.Fatalf("assignment notification recipients: %v", recipients)
	}
	t.Setenv("NOTIFY_ON_ASSIGN", "false")
	if recipients := w.s.notificationRecipients(ctx, actor.ID, activity, nil); len(recipients) != 0 {
		t.Fatalf("assignment opted out but returned recipients: %v", recipients)
	}
	t.Setenv("NOTIFY_ON_ASSIGN", "true")
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": board.ID}, bson.M{
		"$set": bson.M{"watchers": bson.A{bson.M{"userId": assignee.ID, "level": "muted"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if recipients := w.s.notificationRecipients(ctx, actor.ID, activity, nil); len(recipients) != 0 {
		t.Fatalf("muted assignment returned recipients: %v", recipients)
	}
	if _, err := w.db.Collection("cards").InsertOne(ctx, bson.M{
		"_id": "watched", "boardId": board.ID, "watchers": bson.A{assignee.ID},
	}); err != nil {
		t.Fatal(err)
	}
	activity["cardId"] = "watched"
	if recipients := w.s.notificationRecipients(ctx, actor.ID, activity, nil); len(recipients) != 1 || recipients[0] != assignee.ID {
		t.Fatalf("explicit card watcher recipients: %v", recipients)
	}
}

func TestNotificationRecipientsBigEventPattern(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	actor := w.seedUser(t, "actor", "pw")
	tracking := w.seedUser(t, "tracking", "pw")
	muted := w.seedUser(t, "muted", "pw")
	board, err := w.s.CreateBoard(ctx, actor, "Events")
	if err != nil {
		t.Fatal(err)
	}
	for _, userID := range []string{tracking.ID, muted.ID} {
		setMember(t, w, board.ID, Member{UserID: userID, IsActive: true})
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": board.ID}, bson.M{
		"$set": bson.M{"watchers": bson.A{
			bson.M{"userId": tracking.ID, "level": "tracking"},
			bson.M{"userId": muted.ID, "level": "muted"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	activity := bson.M{"boardId": board.ID, "activityType": "moveCard"}
	for _, pattern := range []string{"^moveCard$", "^move$", "[", ""} {
		t.Setenv("BIGEVENTS_PATTERN", pattern)
		var want []string
		if pattern == "^moveCard$" {
			want = []string{tracking.ID}
		}
		if recipients := w.s.notificationRecipients(ctx, actor.ID, activity, nil); !slices.Equal(recipients, want) {
			t.Fatalf("pattern %q: recipients %v, want %v", pattern, recipients, want)
		}
	}
}

func TestNotificationRecipientsPreferDirectAssignee(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	t.Setenv("NOTIFY_ON_ASSIGN", "true")
	actor := w.seedUser(t, "actor", "pw")
	member := w.seedUser(t, "member", "pw")
	assignee := w.seedUser(t, "assignee", "pw")
	board, err := w.s.CreateBoard(ctx, actor, "Assignments")
	if err != nil {
		t.Fatal(err)
	}
	for _, userID := range []string{member.ID, assignee.ID} {
		setMember(t, w, board.ID, Member{UserID: userID, IsActive: true})
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": board.ID}, bson.M{
		"$set": bson.M{"watchers": bson.A{
			bson.M{"userId": member.ID, "level": "tracking"},
			bson.M{"userId": assignee.ID, "level": "tracking"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("card_comments").InsertOne(ctx, bson.M{
		"_id": "mention", "boardId": board.ID, "cardId": "target", "text": "@card_assignees",
	}); err != nil {
		t.Fatal(err)
	}
	activity := bson.M{
		"boardId": board.ID, "cardId": "target", "activityType": "joinAssignee",
		"memberId": member.ID, "assigneeId": assignee.ID,
	}
	if recipients := w.s.notificationRecipients(ctx, actor.ID, activity, nil); !slices.Equal(recipients, []string{member.ID, assignee.ID}) {
		t.Fatalf("ordinary tracking and direct assignment: %v", recipients)
	}
	activity["commentId"] = "mention"
	if recipients := w.s.notificationRecipients(ctx, actor.ID, activity, nil); !slices.Equal(recipients, []string{member.ID, assignee.ID}) {
		t.Fatalf("assignment with a mention of an empty card group: %v", recipients)
	}
}

func TestCommentMentions(t *testing.T) {
	got := commentMentions(`mail@example.invalid @"board_members!" @"one two"@three @""@board_members`)
	want := []string{"one two", "three", "board_members"}
	if !slices.Equal(got, want) {
		t.Fatalf("mentions: %q, want %q", got, want)
	}
}

func TestNotificationRecipientsScopeCommentMentions(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	actor := w.seedUser(t, "actor", "pw")
	watcher := w.seedUser(t, "watcher", "pw")
	board, err := w.s.CreateBoard(ctx, actor, "Mentions")
	if err != nil {
		t.Fatal(err)
	}
	setMember(t, w, board.ID, Member{UserID: watcher.ID, IsActive: true})
	_, err = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": board.ID}, bson.M{
		"$set": bson.M{"watchers": bson.A{bson.M{"userId": watcher.ID, "level": "watching"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, cardID := range []string{"target", "other"} {
		if _, err := w.db.Collection("card_comments").InsertOne(ctx, bson.M{
			"_id": cardID, "boardId": board.ID, "cardId": cardID, "text": "@actor",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.db.Collection("card_comments").InsertOne(ctx, bson.M{
		"_id": "group", "boardId": board.ID, "cardId": "target", "text": "@board_members",
	}); err != nil {
		t.Fatal(err)
	}
	for _, commentID := range []string{"target", "other", "group"} {
		recipients := w.s.notificationRecipients(ctx, watcher.ID, bson.M{
			"boardId": board.ID, "cardId": "target", "commentId": commentID,
		}, nil)
		if got := slices.Contains(recipients, watcher.ID); got != (commentID == "group") {
			t.Fatalf("comment %s: dispatch user in recipients %v", commentID, recipients)
		}
	}
	if _, err := w.db.Collection("card_comments").InsertOne(ctx, bson.M{
		"_id": "foreign", "boardId": "foreign-board", "cardId": "target", "text": "@actor",
	}); err != nil {
		t.Fatal(err)
	}
	// A named mention of the actor suppresses ordinary board-watch delivery
	// only when that mention belongs to the activity board and card.
	for _, commentID := range []string{"target", "other", "foreign"} {
		recipients := w.s.notificationRecipients(ctx, actor.ID, bson.M{
			"boardId": board.ID, "cardId": "target", "commentId": commentID,
		}, nil)
		gotWatcher := slices.Contains(recipients, watcher.ID)
		if gotWatcher != (commentID != "target") {
			t.Fatalf("comment %s: recipients %v", commentID, recipients)
		}
	}
}

func TestNotificationIndicator(t *testing.T) {
	w := newTestWeKan(t)
	ann := w.seedUser(t, "ann", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "ann", "pw"))
	_, html := get(t, c, w.srv.URL+"/")
	hasAlert := func(html string) bool {
		m := regexp.MustCompile(`class="([^"]*notifications-drawer-toggle[^"]*)"`).FindStringSubmatch(html)
		return m != nil && slices.Contains(strings.Fields(m[1]), "alert")
	}
	if !strings.Contains(html, "notifications-drawer-toggle") || hasAlert(html) {
		t.Fatal("the indicator, without alert when nothing is unread")
	}
	_, _ = w.db.Collection("users").UpdateOne(context.Background(), bson.M{"_id": ann.ID},
		bson.M{"$set": bson.M{"profile.notifications": bson.A{bson.M{"activity": "act000000000001", "read": nil}}}})
	if _, html = get(t, c, w.srv.URL+"/"); !hasAlert(html) {
		t.Fatal("alert while something is unread")
	}
	var unread map[string]int
	res, _ := c.Get(w.srv.URL + "/notifications/unread")
	_ = json.NewDecoder(res.Body).Decode(&unread)
	res.Body.Close()
	if unread["unread"] != 1 {
		t.Fatalf("unread: %v", unread)
	}
}

func TestNotificationTrayRejectsClientReplacement(t *testing.T) {
	w := newTestWeKan(t)
	user := w.seedUser(t, "ann", "pw")
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	ctx := context.Background()
	users := w.db.Collection("users")
	selector := bson.M{"_id": user.ID}
	if _, err := users.UpdateOne(ctx, selector, bson.M{"$set": bson.M{
		"profile.notifications": bson.A{bson.M{"activity": "act000000000001", "read": nil}},
	}}); err != nil {
		t.Fatal(err)
	}
	requestBody, err := json.Marshal([]any{selector, bson.M{"$set": bson.M{"profile.notifications": bson.A{}}}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Post(w.srv.URL+"/_methods/"+url.PathEscape("/users/update"), "application/json", strings.NewReader(string(requestBody)))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var result struct{ Error int }
	if err := json.NewDecoder(res.Body).Decode(&result); err != nil || res.StatusCode != http.StatusBadRequest || result.Error != http.StatusForbidden {
		t.Fatalf("tray replacement must be denied: status %d, response %+v, decode error %v", res.StatusCode, result, err)
	}
	var stored struct {
		Profile struct{ Notifications []bson.M }
	}
	if err := users.FindOne(ctx, selector).Decode(&stored); err != nil || len(stored.Profile.Notifications) != 1 {
		t.Fatalf("expected the original notification: %v, %v", stored.Profile.Notifications, err)
	}
	if err := w.db.Collection("eventlog").FindOne(ctx, bson.M{"bleed": "TrayBleed", "source": "ddp:user-notifications"}).Err(); err != nil {
		t.Fatalf("expected a recorded tray denial: %v", err)
	}
}
