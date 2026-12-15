package web

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The minicard's assignees, as the board shows them, and - when it allows
// comments on minicards - the newest three comments, cut at 140 characters,
// of that card only.
func TestMinicardAssigneesAndComments(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	ctx := context.Background()
	_, _ = w.db.Collection("users").UpdateOne(ctx, bson.M{"_id": bob.ID}, bson.M{"$set": bson.M{"profile.fullname": "Bob Builder"}})
	b, _ := w.s.CreateBoard(ctx, u, "Mini")
	other, _ := w.s.CreateBoard(ctx, u, "Other")
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"members": bson.M{"userId": bob.ID, "isActive": true}}})
	l, _ := w.s.AddList(ctx, b, "L")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "Card")
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{"assignees": bson.A{bob.ID}}})
	long := strings.Repeat("w", 150)
	for i, text := range []string{"oldest", "second", "third", long} {
		_, _ = w.db.Collection("card_comments").InsertOne(ctx, bson.M{"_id": "cm" + string(rune('a'+i)) + "0000001", "boardId": b.ID, "cardId": c.ID,
			"userId": u.ID, "text": text, "createdAt": time.Now().Add(time.Duration(i) * time.Minute)})
	}
	_, _ = w.db.Collection("card_comments").InsertOne(ctx, bson.M{"_id": "cmforeign01", "boardId": other.ID, "cardId": c.ID, "userId": u.ID, "text": "foreign", "createdAt": time.Now().Add(time.Hour)})
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID},
		bson.M{"$set": bson.M{"members": bson.A{bob.ID}}}); err != nil {
		t.Fatal(err)
	}
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	boardURL := w.srv.URL + "/b/" + b.ID + "/" + b.Slug
	_, html := get(t, ann, boardURL)
	for _, settings := range []struct {
		fields bson.M
		shown  bool
	}{
		{bson.M{"allowsMembers": false}, false},
		{bson.M{"allowsMembersOnMinicard": true}, true},
		{bson.M{"allowsMembers": true, "allowsMembersOnMinicard": false}, false},
	} {
		if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID},
			bson.M{"$set": settings.fields}); err != nil {
			t.Fatal(err)
		}
		_, html = get(t, ann, boardURL)
		if strings.Contains(html, `minicard-members js-minicard-members" role="group" aria-label="Members"`) != settings.shown {
			t.Fatalf("minicard member visibility for %v", settings.fields)
		}
	}
	if strings.Contains(html, "check-list-sort") {
		t.Error("sorting number is off by default")
	}
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{"sort": 12.5}})
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsCardSortingByNumberOnMinicard": true}})
	_, html = get(t, ann, boardURL)
	if !strings.Contains(html, `check-list-sort">12.5</span>`) {
		t.Error("expected the stored sorting number")
	}
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsCardSortingByNumber": false}})
	_, html = get(t, ann, boardURL)
	if strings.Contains(html, "check-list-sort") {
		t.Error("the board-wide sorting setting should hide the badge")
	}
	if !strings.Contains(html, `minicard-assignees js-minicard-assignees" role="group" aria-label="Assignees"`) || !strings.Contains(html, `role="img" aria-label="Bob Builder">BB<`) {
		t.Error("the assignee's avatar, by default")
	}
	if !strings.Contains(html, `minicard-comment-count" role="img" aria-label="Comments: 4"`) || !strings.Contains(html, " 4</span>") {
		t.Error("the default count includes all four local comments")
	}
	if _, err := w.db.Collection("card_comments").DeleteMany(ctx, bson.M{"boardId": b.ID,
		"_id": bson.M{"$ne": "cma0000001"}}); err != nil {
		t.Fatal(err)
	}
	if _, page := get(t, ann, boardURL); !strings.Contains(page, `aria-label="Comments: 1" title="oldest" aria-description="oldest"`) {
		t.Error("the single comment preview should be an accessible description")
	}
	for i, text := range []string{"second", "third", long} {
		if _, err := w.db.Collection("card_comments").InsertOne(ctx, bson.M{"_id": "cm" + string(rune('b'+i)) + "0000001", "boardId": b.ID, "cardId": c.ID,
			"userId": u.ID, "text": text, "createdAt": time.Now().Add(time.Duration(i+1) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(html, "minicard-comment-text") {
		t.Error("negative: no comments until the board allows them on minicards")
	}
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsCommentsOnMinicard": true, "allowsCommentCountOnMinicard": false, "allowsAssigneeOnMinicard": false}})
	_, html = get(t, ann, boardURL)
	if strings.Contains(html, "minicard-assignees") {
		t.Error("negative: the board turned the assignees off")
	}
	if strings.Contains(html, "minicard-comment-count") {
		t.Error("the count can be disabled independently")
	}
	if n := strings.Count(html, "minicard-comment-text"); n != 3 {
		t.Errorf("the newest three: %d", n)
	}
	if !strings.Contains(html, strings.Repeat("w", 140)+"…") || strings.Contains(html, strings.Repeat("w", 141)) {
		t.Error("cut at 140 characters")
	}
	if strings.Contains(html, ">oldest<") || strings.Contains(html, "foreign") {
		t.Error("negative: not the oldest, and not another board's comment")
	}
}

func TestMinicardLabels(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	ann := w.seedUser(t, "ann", "pw")
	rb := newRESTBoard(t, w, login(t, w, "ann"), "Mini")
	set := func(collection, id string, fields bson.M) {
		t.Helper()
		if _, err := w.db.Collection(collection).UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": fields}); err != nil {
			t.Fatal(err)
		}
	}
	set("boards", rb.ID, bson.M{"labels": bson.A{bson.M{"_id": "testlabel", "name": "Needs review", "color": "sky"}}})
	set("cards", rb.Card, bson.M{"labelIds": bson.A{"testlabel"}})
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	url := w.srv.URL + "/b/" + rb.ID + "/mini"
	_, html := get(t, client, url)
	label := func(html string) int { return strings.Index(html, `class="minicard-labels"`) }
	title := func(html string) int { return strings.Index(html, `class="minicard-title"`) }
	if label(html) <= title(html) || !strings.Contains(html, `title="Needs review">Needs review</span>`) {
		t.Fatal("default minicard labels should show text below the title")
	}
	set("boards", rb.ID, bson.M{"labelsAboveTitleOnMinicard": true})
	set("users", ann.ID, bson.M{"profile.showLabelTextOverride": false})
	_, html = get(t, client, url)
	if label(html) < 0 || label(html) >= title(html) || !strings.Contains(html, `title="Needs review" role="img" aria-label="Needs review"></span>`) {
		t.Fatal("minicard settings should put labels above the title and honor the personal text override")
	}
	set("boards", rb.ID, bson.M{"allowsLabelsOnMinicard": false})
	_, html = get(t, client, url)
	if label(html) >= 0 {
		t.Fatal("the minicard setting should hide labels")
	}
}

func TestMinicardCoverSetting(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	rb := newRESTBoard(t, w, login(t, w, "ann"), "Mini")
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": rb.Card},
		bson.M{"$set": bson.M{"coverId": "testcover"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("attachments").InsertOne(ctx, bson.M{
		"_id": "testcover", "name": "cover.png", "type": "image/png",
		"meta": bson.M{"boardId": rb.ID, "cardId": rb.Card},
	}); err != nil {
		t.Fatal(err)
	}
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	url := w.srv.URL + "/b/" + rb.ID + "/mini"
	_, html := get(t, client, url)
	if !strings.Contains(html, `src="/cdn/storage/attachments/testcover"`) {
		t.Fatal("the cover should show by default")
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": rb.ID},
		bson.M{"$set": bson.M{"allowsCoverAttachmentOnMinicard": false}}); err != nil {
		t.Fatal(err)
	}
	_, html = get(t, client, url)
	if strings.Contains(html, "minicard-cover") {
		t.Fatal("the Minicard setting should hide the cover")
	}
}

func TestOpenedCardCoverSetting(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	rb := newRESTBoard(t, w, login(t, w, "ann"), "Mini")
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": rb.Card},
		bson.M{"$set": bson.M{"coverId": "testcover"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("attachments").InsertOne(ctx, bson.M{
		"_id": "testcover", "name": "cover.png", "type": "image/png",
		"meta": bson.M{"boardId": rb.ID, "cardId": rb.Card},
	}); err != nil {
		t.Fatal(err)
	}
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	url := w.srv.URL + "/b/" + rb.ID + "/mini/" + rb.Card
	_, html := get(t, client, url)
	if !strings.Contains(html, "card-details-cover-image") || !strings.Contains(html, "testcover/thumbnail") {
		t.Fatal("the opened card should show the cover thumbnail by default")
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": rb.ID},
		bson.M{"$set": bson.M{"allowsCoverAttachmentOnCard": false}}); err != nil {
		t.Fatal(err)
	}
	_, html = get(t, client, url)
	if strings.Contains(html, "card-details-cover-image") || !strings.Contains(html, "minicard-cover") {
		t.Fatal("the opened-card setting should hide its cover and preserve the minicard cover")
	}
}

func TestMinicardCustomFields(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	rb := newRESTBoard(t, w, login(t, w, "ann"), "Mini")
	field, empty := randomID(), randomID()
	if _, err := w.db.Collection("customFields").InsertMany(ctx, []bson.M{
		{"_id": field, "boardIds": bson.A{rb.ID}, "name": "Preview name", "type": "text", "showOnCard": true, "showLabelOnMiniCard": true},
		{"_id": empty, "boardIds": bson.A{rb.ID}, "name": "Empty field", "type": "text", "showOnCard": true, "showLabelOnMiniCard": true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": rb.Card}, bson.M{"$set": bson.M{"customFields": bson.A{
		bson.M{"_id": field, "value": "Filled value"}, bson.M{"_id": empty, "value": ""},
	}}}); err != nil {
		t.Fatal(err)
	}
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	url := w.srv.URL + "/b/" + rb.ID + "/mini"
	_, html := get(t, client, url)
	if strings.Contains(html, "minicard-custom-fields") {
		t.Fatal("custom fields are disabled by default")
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": rb.ID},
		bson.M{"$set": bson.M{"allowsCustomFieldsOnMinicard": true}}); err != nil {
		t.Fatal(err)
	}
	_, html = get(t, client, url)
	at := strings.Index(html, `class="minicard-custom-fields"`)
	if at < 0 {
		t.Fatal("missing custom fields block")
	}
	preview := html[at:]
	preview = strings.SplitN(preview, `class="minicard-wrapper`, 2)[0]
	if !strings.Contains(preview, "Filled value") || !strings.Contains(preview, "Preview name") ||
		strings.Contains(preview, `class="minicard-custom-field-item">Empty field`) {
		t.Fatal("only the filled custom field and its requested label should appear")
	}
}

func TestMinicardPokerEstimate(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	raw := bson.M{"question": "Size it", "estimation": int32(13), "five": bson.A{"voter"}}
	for _, end := range []time.Time{now.Add(time.Hour), now.Add(-time.Hour)} {
		raw["end"] = bson.NewDateTimeFromTime(end)
		got := minicardPokerOf(raw, "voter", now)
		if got == nil || !got.Voted || (got.Estimate == "13") != end.Before(now) {
			t.Fatalf("estimate for end %v: %+v", end, got)
		}
	}
}

func TestMinicardTimerAccessibleLabels(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	board := newRESTBoard(t, w, login(t, w, "ann"), "Timers")
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": board.ID},
		bson.M{"$set": bson.M{"allowsFlowtimeOnMinicard": true, "allowsPomodoroOnMinicard": true}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": board.Card}, bson.M{"$set": bson.M{
		"flowStartAt": now, "flowInterruptions": 2, "pomodoroStartAt": now, "pomodoroPhase": "work", "pomodoroCount": 3,
	}}); err != nil {
		t.Fatal(err)
	}
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	_, html := get(t, client, w.srv.URL+"/b/"+board.ID+"/timers")
	for _, label := range []string{
		`minicard-flowtime" role="img" aria-label="Flowtime: 2 interruptions"`,
		`minicard-pomodoro" role="img" aria-label="Pomodoro: 3 completed"`,
	} {
		if !strings.Contains(html, label) {
			t.Errorf("missing timer badge %s", label)
		}
	}
}

func TestMinicardTextNotesAccessibleCount(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	w.seedUser(t, "ann", "pw")
	board := newRESTBoard(t, w, login(t, w, "ann"), "Notes")
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": board.ID},
		bson.M{"$set": bson.M{"allowsTextNotesOnMinicard": true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Collection("card_text_notes").InsertOne(ctx,
		bson.M{"_id": randomID(), "boardId": board.ID, "cardId": board.Card}); err != nil {
		t.Fatal(err)
	}
	client := w.client(t)
	body(t, w.signIn(t, client, "ann", "pw"))
	_, html := get(t, client, w.srv.URL+"/b/"+board.ID+"/notes")
	if !strings.Contains(html, `minicard-text-notes" role="img" aria-label="Text Notes: 1"`) {
		t.Fatal("expected the accessible text note count")
	}
}
