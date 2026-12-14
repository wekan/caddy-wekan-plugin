package web

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"

	"github.com/wekan/caddy-ferretdb-plugin/store"
	"github.com/wekan/caddy-wekan-plugin/internal/i18nkeys"
)

// testWeKan is a Go WeKan over a fresh embedded FerretDB, served by httptest.
type testWeKan struct {
	s   *Server
	db  *mongo.Database
	srv *httptest.Server
}

func newTestWeKan(t *testing.T) *testWeKan {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	st, err := store.Open(ctx, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(st.DB, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(s) // HTTPS: the login cookie is Secure
	testClient = srv.Client()
	t.Cleanup(func() {
		srv.CloseClientConnections()
		_ = s.Close()
		srv.Close()
		_ = st.Close()
	})
	return &testWeKan{s: s, db: st.DB, srv: srv}
}

// seedUser inserts a user as Meteor's accounts-password writes one.
func (w *testWeKan) seedUser(t *testing.T, username, password string) *User {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(meteorPreHash(password)), 4)
	if err != nil {
		t.Fatal(err)
	}
	id := randomID()
	_, err = w.db.Collection("users").InsertOne(context.Background(), bson.M{
		"_id": id, "username": username, "createdAt": time.Now(),
		"emails":   []bson.M{{"address": username + "@example.invalid", "verified": true}},
		"profile":  bson.M{"fullname": strings.ToUpper(username)},
		"services": bson.M{"password": bson.M{"bcrypt": string(hash)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &User{ID: id, Username: username}
}

// testClient trusts the current test server's certificate.
var testClient *http.Client

// client is a browser: it keeps cookies and does not follow redirects.
func (w *testWeKan) client(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, Transport: w.srv.Client().Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (w *testWeKan) signIn(t *testing.T, c *http.Client, username, password string) *http.Response {
	t.Helper()
	res, err := c.PostForm(w.srv.URL+"/sign-in", url.Values{"username": {username}, "password": {password}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func body(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func get(t *testing.T, c *http.Client, u string) (*http.Response, string) {
	t.Helper()
	res, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	return res, body(t, res)
}

func TestMeteorPasswords(t *testing.T) {
	hash, _ := bcrypt.GenerateFromPassword([]byte(meteorPreHash("s3cret")), 4)
	u := &User{}
	u.Services.Password.Bcrypt = string(hash)
	if err := CheckPassword(u, "s3cret"); err != nil {
		t.Fatalf("bcrypt of the SHA-256 digest, as Meteor stores it: %v", err)
	}
	if CheckPassword(u, "wrong") == nil {
		t.Fatal("negative: a wrong password was accepted")
	}
	if CheckPassword(&User{}, "") == nil {
		t.Fatal("negative: a user with no password was accepted with an empty one")
	}

	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	key := argon2.IDKey([]byte(meteorPreHash("s3cret")), salt, 3, 4096, 1, 32)
	a := &User{}
	a.Services.Password.Argon2 = fmt.Sprintf("$argon2id$v=19$m=4096,t=3,p=1$%s$%s",
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
	if err := CheckPassword(a, "s3cret"); err != nil {
		t.Fatalf("argon2id PHC: %v", err)
	}
	if CheckPassword(a, "s3cre") == nil {
		t.Fatal("negative: argon2 accepted a wrong password")
	}
	a.Services.Password.Argon2 = "$argon2id$garbage"
	if CheckPassword(a, "s3cret") == nil {
		t.Fatal("negative: a malformed argon2 hash was accepted")
	}

	h, err := HashPassword("new")
	if err != nil || bcrypt.CompareHashAndPassword([]byte(h), []byte(meteorPreHash("new"))) != nil {
		t.Fatal("HashPassword must write what Meteor reads: bcrypt of the digest")
	}
}

func TestSignInAllBoardsAndLogout(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "alice", "pw-alice")
	c := w.client(t)

	res, _ := get(t, c, w.srv.URL+"/")
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/sign-in" {
		t.Fatalf("signed out, All Boards must send to sign-in: %d %s", res.StatusCode, res.Header.Get("Location"))
	}

	res = w.signIn(t, c, "alice", "wrong")
	if b := body(t, res); res.StatusCode != http.StatusUnauthorized || !strings.Contains(b, "js-login-error") {
		t.Fatalf("negative: a wrong password must show the error: %d", res.StatusCode)
	}
	if res = w.signIn(t, c, "nobody", "pw"); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("negative: an unknown user: %d", res.StatusCode)
	}

	res = w.signIn(t, c, "alice@example.invalid", "pw-alice")
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign in with the e-mail address: %d %s", res.StatusCode, body(t, res))
	}
	var tokenCookie *http.Cookie
	for _, ck := range res.Cookies() {
		if ck.Name == "meteor_login_token" {
			tokenCookie = ck
		}
	}
	if tokenCookie == nil || !tokenCookie.HttpOnly {
		t.Fatal("the login token must be an HttpOnly meteor_login_token cookie")
	}
	var raw struct {
		ID       string `bson:"_id"`
		Services struct {
			Resume struct {
				LoginTokens []struct {
					HashedToken string    `bson:"hashedToken"`
					When        time.Time `bson:"when"`
				} `bson:"loginTokens"`
			} `bson:"resume"`
		} `bson:"services"`
	}
	_ = w.db.Collection("users").FindOne(context.Background(), bson.M{"username": "alice"}).Decode(&raw)
	if tk := raw.Services.Resume.LoginTokens; len(tk) != 1 || tk[0].HashedToken != hashToken(tokenCookie.Value) || tk[0].When.IsZero() {
		t.Fatal("the user document keeps only the hashed token and its time, as Meteor does")
	}

	if _, err := w.s.CreateBoard(context.Background(), &User{ID: raw.ID}, "Roadmap 2027"); err != nil {
		t.Fatal(err)
	}
	res, page := get(t, c, w.srv.URL+"/")
	if res.StatusCode != 200 || !strings.Contains(page, "Roadmap 2027") || !strings.Contains(page, "board-list-item-name") {
		t.Fatalf("All Boards must list the board: %d", res.StatusCode)
	}

	req, _ := http.NewRequest("POST", w.srv.URL+"/logout", nil)
	if _, err := c.Do(req); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.userByToken(context.Background(), tokenCookie.Value); err == nil {
		t.Fatal("logging out must remove the token from the user document")
	}
	if res, _ := get(t, c, w.srv.URL+"/"); res.StatusCode != http.StatusSeeOther {
		t.Fatal("negative: after logging out All Boards is not shown")
	}
}

func TestSignInThrottle(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "bob", "pw-bob")
	c := w.client(t)
	for i := 0; i < loginFailures; i++ {
		body(t, w.signIn(t, c, "bob", "guess"))
	}
	res := w.signIn(t, c, "bob", "pw-bob")
	if res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("after %d failures even the right password waits: %d", loginFailures, res.StatusCode)
	}
}

func TestBoardListsCardsAndMultiDrag(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "carol", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "carol", "pw"))

	res, err := c.PostForm(w.srv.URL+"/boards", url.Values{"title": {"Sprint"}})
	if err != nil || res.StatusCode != http.StatusSeeOther {
		t.Fatalf("create board: %v %v", err, res.StatusCode)
	}
	boardURL := res.Header.Get("Location")
	m := regexp.MustCompile(`^/b/([^/]+)/sprint$`).FindStringSubmatch(boardURL)
	if m == nil {
		t.Fatalf("board address: %q", boardURL)
	}
	boardID := m[1]

	for _, title := range []string{"Todo", "Done"} {
		if res, _ := c.PostForm(w.srv.URL+"/b/"+boardID+"/lists", url.Values{"title": {title}}); res.StatusCode != http.StatusSeeOther {
			t.Fatalf("add list %s: %d", title, res.StatusCode)
		}
	}
	var lists []List
	cur, _ := w.db.Collection("lists").Find(context.Background(), bson.M{"boardId": boardID})
	_ = cur.All(context.Background(), &lists)
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(context.Background(), bson.M{"boardId": boardID}).Decode(&sw)
	if len(lists) != 2 || sw.ID == "" {
		t.Fatalf("lists %d, swimlane %q", len(lists), sw.ID)
	}
	todo, done := lists[0], lists[1]
	if todo.Title != "Todo" {
		todo, done = done, todo
	}

	for _, title := range []string{"One", "Two", "Three"} {
		res, _ := c.PostForm(w.srv.URL+"/b/"+boardID+"/cards", url.Values{"title": {title}, "listId": {todo.ID}, "swimlaneId": {sw.ID}})
		if res.StatusCode != http.StatusSeeOther {
			t.Fatalf("add card: %d", res.StatusCode)
		}
	}
	res, page := get(t, c, w.srv.URL+boardURL)
	if res.StatusCode != 200 || !strings.Contains(page, `id="js-list-`+todo.ID+`"`) || strings.Count(page, `class="minicard-title"`) != 3 {
		t.Fatalf("the board must show the lists and the three cards: %d", res.StatusCode)
	}

	var cards []Card
	cur, _ = w.db.Collection("cards").Find(context.Background(), bson.M{"boardId": boardID})
	_ = cur.All(context.Background(), &cards)
	if len(cards) != 3 {
		t.Fatalf("cards: %d", len(cards))
	}
	moves := []Move{{CardID: cards[0].ID, ListID: done.ID, SwimlaneID: sw.ID, Sort: 1}, {CardID: cards[1].ID, ListID: done.ID, SwimlaneID: sw.ID, Sort: 2}}
	moveURL := w.srv.URL + "/b/" + boardID + "/move"
	if _, err := w.db.Collection("boards").UpdateOne(context.Background(), bson.M{"_id": boardID},
		bson.M{"$set": bson.M{"allowsCardDragging": false}}); err != nil {
		t.Fatal(err)
	}
	drag, _ := json.Marshal(map[string]any{"moves": moves, "drag": true})
	res, err = c.Post(moveURL, "application/json", strings.NewReader(string(drag)))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("disabled drag returned %d, want 403", res.StatusCode)
	}
	if n, err := w.db.Collection("cards").CountDocuments(context.Background(), bson.M{"listId": done.ID}); err != nil || n != 0 {
		t.Fatalf("disabled drag moved %d cards: %v", n, err)
	}

	b, _ := json.Marshal(map[string]any{"moves": moves})
	res, err = c.Post(moveURL, "application/json", strings.NewReader(string(b)))
	if err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatalf("explicit move of two cards: %v %d", err, res.StatusCode)
	}
	if n, _ := w.db.Collection("cards").CountDocuments(context.Background(), bson.M{"listId": done.ID}); n != 2 {
		t.Fatalf("two cards must be in Done: %d", n)
	}

	// The card page opens the card details over the board.
	res, page = get(t, c, w.srv.URL+boardURL+"/"+cards[2].ID)
	if res.StatusCode != 200 || !strings.Contains(page, "js-card-details") || !strings.Contains(page, ">Three<") {
		t.Fatalf("card page: %d", res.StatusCode)
	}

	// Negative: a card cannot be moved to a list of another board.
	other, _ := w.s.CreateBoard(context.Background(), &User{ID: cards[0].UserID}, "Other")
	ol, _ := w.s.AddList(context.Background(), other, "Elsewhere")
	b, _ = json.Marshal(map[string]any{"moves": []Move{{CardID: cards[2].ID, ListID: ol.ID, SwimlaneID: sw.ID}}})
	res, _ = c.Post(w.srv.URL+"/b/"+boardID+"/move", "application/json", strings.NewReader(string(b)))
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("negative: moving to another board's list must be refused: %d", res.StatusCode)
	}
	var still Card
	_ = w.db.Collection("cards").FindOne(context.Background(), bson.M{"_id": cards[2].ID}).Decode(&still)
	if still.ListID != todo.ID {
		t.Fatal("negative: the refused move must not have changed the card")
	}
	// Negative: an empty title adds nothing.
	if res, _ := c.PostForm(w.srv.URL+"/b/"+boardID+"/cards", url.Values{"title": {"  "}, "listId": {todo.ID}, "swimlaneId": {sw.ID}}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("negative: a card without a title: %d", res.StatusCode)
	}
}

func TestUnknownFieldsAreKept(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "dora", "pw")
	b, _ := w.s.CreateBoard(context.Background(), u, "Keep")
	l, _ := w.s.AddList(context.Background(), b, "L")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(context.Background(), bson.M{"boardId": b.ID}).Decode(&sw)
	card, _ := w.s.AddCard(context.Background(), b, u, l.ID, sw.ID, "C")
	_, _ = w.db.Collection("cards").UpdateOne(context.Background(), bson.M{"_id": card.ID}, bson.M{"$set": bson.M{"labelIds": []string{"x"}, "dueAt": time.Now()}})
	if err := w.s.MoveCards(context.Background(), b, u, []Move{{CardID: card.ID, ListID: l.ID, SwimlaneID: sw.ID, Sort: 5}}); err != nil {
		t.Fatal(err)
	}
	var raw bson.M
	_ = w.db.Collection("cards").FindOne(context.Background(), bson.M{"_id": card.ID}).Decode(&raw)
	if raw["labelIds"] == nil || raw["dueAt"] == nil {
		t.Fatal("a field Go WeKan does not know yet must survive a change")
	}
}

func TestBoardVisibility(t *testing.T) {
	w := newTestWeKan(t)
	owner := w.seedUser(t, "erin", "pw")
	w.seedUser(t, "frank", "pw")
	b, _ := w.s.CreateBoard(context.Background(), owner, "Secret")
	l, _ := w.s.AddList(context.Background(), b, "L")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(context.Background(), bson.M{"boardId": b.ID}).Decode(&sw)

	c := w.client(t)
	body(t, w.signIn(t, c, "frank", "pw"))
	_, page := get(t, c, w.srv.URL+"/")
	if strings.Contains(page, "Secret") {
		t.Fatal("negative: All Boards lists only the user's own boards")
	}
	if res, page := get(t, c, w.srv.URL+"/b/"+b.ID+"/secret"); res.StatusCode != 404 || strings.Contains(page, `id="js-list-`+l.ID+`"`) || strings.Contains(page, "Secret") {
		t.Fatalf("negative: another's private board is not found: %d", res.StatusCode)
	}
	res, _ := c.PostForm(w.srv.URL+"/b/"+b.ID+"/cards", url.Values{"title": {"x"}, "listId": {l.ID}, "swimlaneId": {sw.ID}})
	if res.StatusCode != 404 {
		t.Fatalf("negative: no card on another's board: %d", res.StatusCode)
	}

	_, _ = w.db.Collection("boards").UpdateOne(context.Background(), bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"permission": "public"}})
	if res, page := get(t, c, w.srv.URL+"/b/"+b.ID+"/secret"); res.StatusCode != 200 || strings.Contains(page, "js-add-card") {
		t.Fatalf("a public board is readable, without the add buttons: %d", res.StatusCode)
	}
	// 403, not 404: the board is public, so it plainly exists; what is refused is
	// the write, by the same role rule as the REST API (Board.Writable).
	res, _ = c.PostForm(w.srv.URL+"/b/"+b.ID+"/cards", url.Values{"title": {"x"}, "listId": {l.ID}, "swimlaneId": {sw.ID}})
	if res.StatusCode != 403 {
		t.Fatalf("negative: a public board is not writable by a non-member: %d", res.StatusCode)
	}

	// A removed member (isActive false) sees it no longer.
	_, _ = w.db.Collection("boards").UpdateOne(context.Background(), bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"permission": "private", "members.0.isActive": false}})
	co := w.client(t)
	body(t, w.signIn(t, co, "erin", "pw"))
	if res, _ := get(t, co, w.srv.URL+"/b/"+b.ID+"/secret"); res.StatusCode != 404 {
		t.Fatalf("negative: an inactive member does not see the board: %d", res.StatusCode)
	}
}

func TestCrossSiteFormRefused(t *testing.T) {
	w := newTestWeKan(t)
	w.seedUser(t, "gina", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "gina", "pw"))
	req, _ := http.NewRequest("POST", w.srv.URL+"/boards", strings.NewReader("title=Evil"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	res, err := c.Do(req)
	if err != nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("negative: a form from another site is refused: %v %d", err, res.StatusCode)
	}
	if n, _ := w.db.Collection("boards").CountDocuments(context.Background(), bson.M{"title": "Evil"}); n != 0 {
		t.Fatal("negative: the refused form created a board")
	}
	req, _ = http.NewRequest("POST", w.srv.URL+"/boards", strings.NewReader("title=Fine"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", w.srv.URL)
	if res, _ := c.Do(req); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("the same site's form works: %d", res.StatusCode)
	}
}

func TestLiveBoardChanges(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "hugo", "pw")
	b, _ := w.s.CreateBoard(context.Background(), u, "Live")
	c := w.client(t)
	body(t, w.signIn(t, c, "hugo", "pw"))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", w.srv.URL+"/b/"+b.ID+"/live", nil)
	req.Header.Set("Accept", "text/event-stream")
	res, err := c.Do(req)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("live: %v", err)
	}
	defer res.Body.Close()
	r := bufio.NewReader(res.Body)
	if line, _ := r.ReadString('\n'); !strings.HasPrefix(line, ": connected") {
		t.Fatalf("first line %q", line)
	}
	go func() {
		other := w.client(t)
		w.signIn(t, other, "hugo", "pw").Body.Close()
		r, _ := other.PostForm(w.srv.URL+"/b/"+b.ID+"/lists", url.Values{"title": {"New"}})
		if r != nil {
			r.Body.Close()
		}
	}()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("no board-changed event: %v", err)
		}
		if strings.HasPrefix(line, "event: board-changed") {
			break
		}
	}

	// Negative: another user cannot listen to the board.
	w.seedUser(t, "ivy", "pw")
	o := w.client(t)
	body(t, w.signIn(t, o, "ivy", "pw"))
	if res, _ := get(t, o, w.srv.URL+"/b/"+b.ID+"/live"); res.StatusCode != 404 {
		t.Fatalf("negative: another user's live stream: %d", res.StatusCode)
	}
}

func TestTranslatedPages(t *testing.T) {
	w := newTestWeKan(t)
	req, _ := http.NewRequest("GET", w.srv.URL+"/sign-in", nil)
	req.Header.Set("Accept-Language", "fi-FI,fi;q=0.9,en;q=0.5")
	res, err := testClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if page := body(t, res); !strings.Contains(page, "Kirjaudu sisään") || !strings.Contains(page, `lang="fi"`) {
		t.Fatal("the sign-in page must be in Finnish for a Finnish browser")
	}
	req.Header.Set("Accept-Language", "ar")
	res, _ = testClient.Do(req)
	if page := body(t, res); !strings.Contains(page, `dir="rtl"`) {
		t.Fatal("Arabic is right to left")
	}
	req.Header.Set("Accept-Language", "xx-unknown")
	res, _ = testClient.Do(req)
	if page := body(t, res); !strings.Contains(page, "Log In") {
		t.Fatal("negative: an unknown language falls back to English")
	}

	u := w.seedUser(t, "jaana", "pw")
	_, _ = w.db.Collection("users").UpdateOne(context.Background(), bson.M{"_id": u.ID}, bson.M{"$set": bson.M{"profile.language": "fi"}})
	c := w.client(t)
	body(t, w.signIn(t, c, "jaana", "pw"))
	if _, page := get(t, c, w.srv.URL+"/"); !strings.Contains(page, "Kaikki taulut") {
		t.Fatal("the user's profile.language chooses the language")
	}
}

// Every translation key a page or the code uses is in the copied translations:
// cmd/sync-i18n was run after the last change.
func TestTranslationsAreSynced(t *testing.T) {
	keys, err := i18nkeys.UsedKeys(".")
	if err != nil {
		t.Fatal(err)
	}
	en := map[string]string{}
	b, err := os.ReadFile("i18n/en.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &en); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if _, ok := en[key]; !ok {
			t.Errorf("missing %q: run go run ./cmd/sync-i18n /path/to/wekan", key)
		}
	}
}

// wrapped hides http.Flusher behind Unwrap, as Caddy's ResponseWriter wrapper does.
type wrapped struct{ http.ResponseWriter }

func (w wrapped) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Inside Caddy the writer is a wrapper: live updates must stream through it - a
// w.(http.Flusher) check answered "streaming unsupported" there.
func TestLiveStreamsThroughAWrappedWriter(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "nina", "pw")
	b, _ := w.s.CreateBoard(context.Background(), u, "Wrapped")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.s.ServeHTTP(wrapped{rw}, r)
	}))
	defer srv.Close()
	c := w.client(t)
	c.Transport = srv.Client().Transport
	res, err := c.PostForm(srv.URL+"/sign-in", url.Values{"username": {"nina"}, "password": {"pw"}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/b/"+b.ID+"/live", nil)
	res, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	line, _ := bufio.NewReader(res.Body).ReadString('\n')
	if res.StatusCode != 200 || !strings.HasPrefix(line, ": connected") {
		t.Fatalf("negative: the stream must work through a wrapper: %d %q", res.StatusCode, line)
	}
}

func TestChangeLanguage(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "tove", "pw")
	c := w.client(t)
	body(t, w.signIn(t, c, "tove", "pw"))
	res, page := get(t, c, w.srv.URL+"/language")
	if res.StatusCode != 200 || !strings.Contains(page, ">Suomi<") || !strings.Contains(page, `dir="rtl"`) {
		t.Fatal("every language, named in itself, right-to-left ones too")
	}
	if res, _ := c.PostForm(w.srv.URL+"/language", url.Values{"language": {"fi"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("choosing Finnish: %d", res.StatusCode)
	}
	var raw struct {
		Profile struct{ Language string } `bson:"profile"`
	}
	_ = w.db.Collection("users").FindOne(context.Background(), bson.M{"_id": u.ID}).Decode(&raw)
	if raw.Profile.Language != "fi" {
		t.Fatalf("profile.language: %q", raw.Profile.Language)
	}
	if _, page := get(t, c, w.srv.URL+"/"); !strings.Contains(page, "Kaikki taulut") {
		t.Fatal("the pages are in Finnish after choosing it")
	}
	for _, bad := range []string{"", "xx", "<script>", "fi-NOPE-x"} {
		if res, _ := c.PostForm(w.srv.URL+"/language", url.Values{"language": {bad}}); res.StatusCode != http.StatusBadRequest {
			t.Errorf("negative: %q is no language: %d", bad, res.StatusCode)
		}
	}
}

// Changes are recorded as Node.js WeKan records them, so its activity feed,
// notifications and rules see them.
func TestActivities(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "yan", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Acts")
	l1, _ := w.s.AddList(ctx, b, "One")
	l2, _ := w.s.AddList(ctx, b, "Two")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, u, l1.ID, sw.ID, "Card")
	_ = w.s.MoveCards(ctx, b, u, []Move{{CardID: c.ID, ListID: l2.ID, SwimlaneID: sw.ID, Sort: 1}})
	_ = w.s.MoveCards(ctx, b, u, []Move{{CardID: c.ID, ListID: l2.ID, SwimlaneID: sw.ID, Sort: 2}})
	count := func(f bson.M) int64 {
		n, _ := w.db.Collection("activities").CountDocuments(ctx, f)
		return n
	}
	if count(bson.M{"activityType": "createBoard", "boardId": b.ID, "userId": u.ID}) != 1 {
		t.Error("createBoard")
	}
	if count(bson.M{"activityType": "createCard", "cardId": c.ID, "listName": "One", "cardTitle": "Card"}) != 1 {
		t.Error("createCard, with the list's name and the card's title")
	}
	if count(bson.M{"activityType": "moveCard", "cardId": c.ID, "oldListId": l1.ID, "listId": l2.ID, "listName": "Two"}) != 1 {
		t.Error("moveCard, from the old list to the new")
	}
	if count(bson.M{"activityType": "moveCard"}) != 1 {
		t.Error("negative: a move within the same list is no moveCard")
	}
}

// The board's sidebar, its menu and Export, with WeKan's class names: the menu
// for a member who is not comment-only or a worker, the export links for one
// who may export, never for an assigned-only member.
func TestBoardSidebarMenuAndExport(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	b, _ := w.s.CreateBoard(context.Background(), u, "Menu")
	page := func(name string) string {
		c := w.client(t)
		body(t, w.signIn(t, c, name, "pw"))
		_, html := get(t, c, w.srv.URL+"/b/"+b.ID+"/"+b.Slug)
		return html
	}
	html := page("ann")
	for _, want := range []string{"js-toggle-page-sidebar", "board-sidebar", "js-open-board-menu", "js-export-board",
		"export-board-pane-formats", `/api/boards/` + b.ID + `/export?attachments=false`, `/api/boards/` + b.ID + `/exportZip`} {
		if !strings.Contains(html, want) {
			t.Errorf("the board admin's page has %s", want)
		}
	}
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true, IsWorker: true})
	if html = page("bob"); strings.Contains(html, "js-open-board-menu") {
		t.Error("negative: a worker has no board menu")
	}
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true, IsNormalAssignedOnly: true})
	if html = page("bob"); !strings.Contains(html, "js-open-board-menu") || strings.Contains(html, "js-export-board") || strings.Contains(html, "/export?") {
		t.Error("negative: an assigned-only member gets the menu but no export")
	}
}

// Comments and activities in the pages: a comment from the card's form, the
// card's Activities in the reader's words, the board's activities for a board
// admin only; a role without comments gets no form, and a post is refused.
func TestCardCommentsAndActivitiesInThePages(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Talk")
	l, _ := w.s.AddList(ctx, b, "Todo")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "Alpha")
	w.s.activity(ctx, u.ID, "createCard", bson.M{"boardId": b.ID, "cardId": c.ID, "listId": l.ID})
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	cardURL := w.srv.URL + "/b/" + b.ID + "/" + b.Slug + "/" + c.ID
	res, _ := ann.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/comments", url.Values{"comment": {"Hello there"}})
	if res.StatusCode != http.StatusSeeOther { // back to the card, which Unpoly follows
		t.Fatalf("comment from the form: %d", res.StatusCode)
	}
	_, html := get(t, ann, cardURL)
	for _, want := range []string{"js-new-comment-form", `class="comment-text"`, "Hello there", `data-section="activities"`,
		"added Alpha to Todo", "js-toggle-show-activities", "<time"} {
		if !strings.Contains(html, want) {
			t.Errorf("the card page has %q", want)
		}
	}
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true, IsReadOnly: true})
	bc := w.client(t)
	body(t, w.signIn(t, bc, "bob", "pw"))
	_, html = get(t, bc, cardURL)
	if strings.Contains(html, "js-new-comment-form") || strings.Contains(html, "js-toggle-show-activities") {
		t.Error("negative: a read-only member gets no comment form and not the board's activities")
	}
	res, _ = bc.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/comments", url.Values{"comment": {"sneaky"}})
	if res.StatusCode != 403 {
		t.Fatalf("negative: a read-only member's comment is refused: %d", res.StatusCode)
	}
	if n, _ := w.db.Collection("card_comments").CountDocuments(ctx, bson.M{"text": "sneaky"}); n != 0 {
		t.Fatal("negative: and not stored")
	}
}

// The card's members from the pages: the pop-over's template lists the board's
// members, a choice adds and takes off; only a board member is added, and a
// role that cannot change the card cannot.
func TestCardMembersFromThePage(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	cid := w.seedUser(t, "cid", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Team")
	l, _ := w.s.AddList(ctx, b, "Todo")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "Alpha")
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true})
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	_, html := get(t, ann, w.srv.URL+"/b/"+b.ID+"/"+b.Slug+"/"+c.ID)
	if !strings.Contains(html, "js-add-members") || !strings.Contains(html, `data-pop="card-members"`) ||
		!strings.Contains(html, `data-user="`+bob.ID+`"`) || strings.Contains(html, `data-user="`+cid.ID+`"`) {
		t.Fatal("the pop-over's template lists the board's members, nobody else")
	}
	if strings.Count(html, `class="pop-over js-pop-over`) != 0 {
		t.Fatal("no pop-over is open until one is asked for: one .js-pop-over at a time, as in WeKan")
	}
	toggle := func(cl *http.Client, who string) int {
		res, _ := cl.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/members/"+who, url.Values{})
		return res.StatusCode
	}
	members := func() []string {
		var got Card
		_ = w.db.Collection("cards").FindOne(ctx, bson.M{"_id": c.ID}).Decode(&got)
		return got.Members
	}
	if code := toggle(ann, bob.ID); code != http.StatusSeeOther || !slices.Contains(members(), bob.ID) {
		t.Fatalf("added: %d %v", code, members())
	}
	if code := toggle(ann, bob.ID); code != http.StatusSeeOther || slices.Contains(members(), bob.ID) {
		t.Fatalf("taken off: %d %v", code, members())
	}
	if code := toggle(ann, cid.ID); code != 400 || slices.Contains(members(), cid.ID) {
		t.Fatalf("negative: somebody not on the board: %d", code)
	}
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true, IsReadOnly: true})
	bc := w.client(t)
	body(t, w.signIn(t, bc, "bob", "pw"))
	if code := toggle(bc, bob.ID); code != 403 {
		t.Fatalf("negative: a read-only member: %d", code)
	}
	if _, err := w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{
		"allowsLabels": false, "allowsMembers": false,
	}}); err != nil {
		t.Fatal(err)
	}
	_, html = get(t, ann, w.srv.URL+"/b/"+b.ID+"/"+b.Slug+"/"+c.ID)
	if strings.Contains(html, `data-card-section="labels"`) || strings.Contains(html, "card-details-item-members") ||
		!strings.Contains(html, `data-card-section="members"`) || !strings.Contains(html, "card-details-item-requested-by") {
		t.Fatal("hiding labels and members should preserve requested-by")
	}
}

// Votes and watching from the card details and the board header, as WeKan.
func TestVoteAndWatchFromThePages(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	bob := w.seedUser(t, "bob", "pw")
	w.seedUser(t, "cid", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Votes")
	l, _ := w.s.AddList(ctx, b, "Todo")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "Alpha")
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{"vote": bson.M{"question": "Ship it?", "public": true}}})
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	vote := func(cl *http.Client, side string) int {
		res, _ := cl.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/vote", url.Values{"vote": {side}})
		return res.StatusCode
	}
	votes := func() (pos, neg []string) {
		var d struct {
			Vote struct{ Positive, Negative []string } `bson:"vote"`
		}
		_ = w.db.Collection("cards").FindOne(ctx, bson.M{"_id": c.ID}).Decode(&d)
		return d.Vote.Positive, d.Vote.Negative
	}
	vote(ann, "positive")
	if p, n := votes(); len(p) != 1 || len(n) != 0 {
		t.Fatalf("for it: %v %v", p, n)
	}
	vote(ann, "negative")
	if p, n := votes(); len(p) != 0 || len(n) != 1 {
		t.Fatalf("the other side moves the vote: %v %v", p, n)
	}
	vote(ann, "negative")
	if p, n := votes(); len(p) != 0 || len(n) != 0 {
		t.Fatalf("one's own side again takes it back: %v %v", p, n)
	}
	cc := w.client(t)
	body(t, w.signIn(t, cc, "cid", "pw"))
	if code := vote(cc, "positive"); code != 404 {
		t.Fatalf("negative: not on the private board: %d", code)
	}
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{"vote.end": time.Now().Add(-time.Hour)}})
	if code := vote(ann, "positive"); code != 403 {
		t.Fatalf("negative: an ended vote: %d", code)
	}
	_, html := get(t, ann, w.srv.URL+"/b/"+b.ID+"/"+b.Slug+"/"+c.ID)
	if strings.Contains(html, "js-vote-positive") || !strings.Contains(html, "js-show-positive-votes") {
		t.Fatal("an ended vote shows its result, not its buttons")
	}

	// Watching: the board's level, the card on and off.
	res, _ := ann.PostForm(w.srv.URL+"/b/"+b.ID+"/watch", url.Values{"level": {"watching"}})
	if res.StatusCode != http.StatusSeeOther || w.s.watchLevel(ctx, b.ID, u.ID) != "watching" {
		t.Fatalf("watching: %d %s", res.StatusCode, w.s.watchLevel(ctx, b.ID, u.ID))
	}
	_, _ = ann.PostForm(w.srv.URL+"/b/"+b.ID+"/watch", url.Values{"level": {"muted"}})
	var brd struct {
		Watchers []boardWatcher `bson:"watchers"`
	}
	_ = w.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&brd)
	if len(brd.Watchers) != 0 {
		t.Fatalf("muted, the default, takes the entry away: %v", brd.Watchers)
	}
	if res, _ = ann.PostForm(w.srv.URL+"/b/"+b.ID+"/watch", url.Values{"level": {"loud"}}); res.StatusCode != 400 {
		t.Fatalf("negative: no such level: %d", res.StatusCode)
	}
	_, _ = ann.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/watch", url.Values{})
	if !slices.Contains(w.s.cardWatchers(ctx, c.ID), u.ID) {
		t.Fatal("the card is watched")
	}
	_, _ = ann.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/watch", url.Values{})
	if slices.Contains(w.s.cardWatchers(ctx, c.ID), u.ID) {
		t.Fatal("and not any more")
	}
	setMember(t, w, b.ID, Member{UserID: bob.ID, IsActive: true, IsReadAssignedOnly: true})
	bc := w.client(t)
	body(t, w.signIn(t, bc, "bob", "pw"))
	if res, _ = bc.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/watch", url.Values{}); res.StatusCode != 404 {
		t.Fatalf("negative: an assigned-only member watches only their own cards: %d", res.StatusCode)
	}
}

// Planning Poker in the card details, and as WeKan's cards.pokerVote method.
func TestPlanningPoker(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	w.seedUser(t, "cid", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Poker")
	l, _ := w.s.AddList(ctx, b, "Todo")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "Alpha")
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{"poker": bson.M{"question": "Size?"}}})
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	cardURL := w.srv.URL + "/b/" + b.ID + "/" + b.Slug + "/" + c.ID
	_, html := get(t, ann, cardURL)
	for _, cls := range []string{"js-poker-vote-one", "js-poker-vote-one-hundred", "js-poker-vote-unsure", `data-section="poker"`} {
		if !strings.Contains(html, cls) {
			t.Errorf("the deck has %s", cls)
		}
	}
	choice := func() []string {
		var d struct{ Poker bson.M }
		_ = w.db.Collection("cards").FindOne(ctx, bson.M{"_id": c.ID}).Decode(&d)
		var out []string
		for _, f := range pokerFields {
			if slices.Contains(stringsOf(d.Poker[f[0]]), u.ID) {
				out = append(out, f[0])
			}
		}
		return out
	}
	_, _ = ann.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/poker", url.Values{"state": {"five"}})
	_, _ = ann.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/poker", url.Values{"state": {"oneHundred"}})
	if got := choice(); len(got) != 1 || got[0] != "oneHundred" {
		t.Fatalf("one card at a time: %v", got)
	}
	req, _ := http.NewRequest("POST", w.srv.URL+"/_methods/cards.pokerVote", strings.NewReader(`["`+c.ID+`","eight"]`))
	req.Header.Set("Content-Type", "application/json")
	if res, err := ann.Do(req); err != nil || res.StatusCode != 200 || choice()[0] != "eight" {
		t.Fatalf("cards.pokerVote: %v %v", err, choice())
	}
	cc := w.client(t)
	body(t, w.signIn(t, cc, "cid", "pw"))
	if res, _ := cc.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/poker", url.Values{"state": {"one"}}); res.StatusCode != 404 {
		t.Fatalf("negative: not on the private board: %d", res.StatusCode)
	}
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsPoker": false}})
	if _, html = get(t, ann, cardURL); strings.Contains(html, "js-poker-vote-one") {
		t.Fatal("negative: a board that turned Planning Poker off shows none")
	}
}

// #6712: a folded list stays folded after a reload - per user, per swimlane.
func TestListCollapseState(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	w.seedUser(t, "cid", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Fold")
	l, _ := w.s.AddList(ctx, b, "Todo")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	call := func(c *http.Client, args string) int {
		req, _ := http.NewRequest("POST", w.srv.URL+"/_methods/setListCollapsedState", strings.NewReader(args))
		req.Header.Set("Content-Type", "application/json")
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	boardURL := w.srv.URL + "/b/" + b.ID + "/" + b.Slug
	if _, html := get(t, ann, boardURL); strings.Contains(html, "list-collapsed") || !strings.Contains(html, "js-collapse") {
		t.Fatal("unfolded, with its caret, at first")
	}
	if c := call(ann, `["`+b.ID+`","`+l.ID+`:`+sw.ID+`",true]`); c != 200 {
		t.Fatalf("setListCollapsedState: %d", c)
	}
	var doc bson.M
	_ = w.db.Collection("users").FindOne(ctx, bson.M{"_id": u.ID}).Decode(&doc)
	if got := w.s.collapsedLists(ctx, u.ID, b.ID)[l.ID+":"+sw.ID]; !got {
		t.Fatalf("kept as WeKan's profile.collapsedLists[board][list:swimlane]: %v", doc["profile"])
	}
	if _, html := get(t, ann, boardURL); !strings.Contains(html, "list-collapsed") || !strings.Contains(html, "fa-caret-right") {
		t.Fatal("folded after a reload")
	}
	cc := w.client(t)
	body(t, w.signIn(t, cc, "cid", "pw"))
	if c := call(cc, `["`+b.ID+`","`+l.ID+`",true]`); c != 400 {
		t.Fatalf("negative: not on the private board: %d", c)
	}
	// Ordinary bad input is refused and costs nothing...
	if c := call(ann, `["`+b.ID+`","a:b:c",true]`); c != 400 {
		t.Errorf("negative: a:b:c is no list id: %d", c)
	}
	if c := call(ann, `["`+b.ID+`","`+l.ID+`","yes"]`); c != 400 {
		t.Errorf("negative: collapsed is a boolean: %d", c)
	}
	// ...a key that would be a path or an operator is PrototypeBleed: refused,
	// recorded, and the account is disabled (security_attempts.go), so the
	// later ones are refused as signed out.
	for _, bad := range []string{`"x.y"`, `"$set"`, `"a:b.c"`} {
		if c := call(ann, `["`+b.ID+`",`+bad+`,true]`); c != 400 && c != 401 {
			t.Errorf("negative: %s is no list id: %d", bad, c)
		}
	}
	if n, _ := w.db.Collection("eventlog").CountDocuments(ctx, bson.M{"bleed": "PrototypeBleed", "source": "setListCollapsedState"}); n != 1 {
		t.Errorf("PrototypeBleed rows: %d", n)
	}
	if got := w.s.collapsedLists(ctx, u.ID, b.ID); len(got) != 1 {
		t.Errorf("only the real fold was kept: %v", got)
	}
	if _, html := get(t, w.client(t), boardURL); strings.Contains(html, "list-collapsed") {
		t.Fatal("negative: another user's fold is not shown")
	}
}

// #6713: a favorite survives a reload and is in Favorites - and a public one
// that turned private is no longer shown for its stale star.
func TestBoardStar(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	cid := w.seedUser(t, "cid", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Shared")
	priv, _ := w.s.CreateBoard(ctx, u, "Private")
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"permission": "public"}})
	cc := w.client(t)
	body(t, w.signIn(t, cc, "cid", "pw"))
	call := func(id string) int {
		req, _ := http.NewRequest("POST", w.srv.URL+"/_methods/toggleBoardStar", strings.NewReader(`["`+id+`"]`))
		req.Header.Set("Content-Type", "application/json")
		res, err := cc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	boardURL := w.srv.URL + "/b/" + b.ID + "/" + b.Slug
	if _, html := get(t, cc, boardURL); !strings.Contains(html, "js-star-board") || strings.Contains(html, "fa-star\"") {
		t.Fatal("the star, not yet given")
	}
	if c := call(b.ID); c != 200 {
		t.Fatalf("toggleBoardStar: %d", c)
	}
	var doc User
	_ = w.db.Collection("users").FindOne(ctx, bson.M{"_id": cid.ID}).Decode(&doc)
	if !slices.Contains(doc.Profile.StarredBoards, b.ID) {
		t.Fatalf("kept in profile.starredBoards: %v", doc.Profile.StarredBoards)
	}
	if _, html := get(t, cc, boardURL); !strings.Contains(html, "js-star-board is-active") {
		t.Fatal("given, after a reload")
	}
	if _, html := get(t, cc, w.srv.URL+"/allboards/starred"); !strings.Contains(html, `js-board `+b.ID+` starred"`) {
		t.Fatal("in Favorites")
	}
	if c := call(priv.ID); c != 400 {
		t.Fatalf("negative: no star for a private board of somebody else: %d", c)
	}
	if c := call("a.b"); c != 400 {
		t.Fatalf("negative: an id: %d", c)
	}
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"permission": "private"}})
	for _, page := range []string{"/allboards/starred", "/"} {
		if _, html := get(t, cc, w.srv.URL+page); strings.Contains(html, b.ID) {
			t.Fatalf("negative: a stale star does not show a board that turned private on %s", page)
		}
	}
	if c := call(b.ID); c != 200 {
		t.Fatalf("a stale star can be taken away: %d", c)
	}
}

// Requested By and Assigned By: Edit when given, Add when empty; saved by an
// editor, never by a read-only member or for a board that hides the field.
func TestCardRequestedAssignedBy(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	ro := w.seedUser(t, "rob", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "People")
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"members": bson.M{"userId": ro.ID, "isActive": true, "isReadOnly": true}}})
	l, _ := w.s.AddList(ctx, b, "Todo")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "Alpha")
	_, _ = w.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{"requestedBy": "Customer One"}})
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	cardURL := w.srv.URL + "/b/" + b.ID + "/" + b.Slug + "/" + c.ID
	_, html := get(t, ann, cardURL)
	req := html[strings.Index(html, "card-details-item-requested-by"):]
	if i := strings.Index(req, "card-details-item-assigned-by"); i < 0 || !strings.Contains(req[:i], `aria-label="Edit"`) || !strings.Contains(req[i:], `aria-label="Add"`) {
		t.Fatal("Requested By offers Edit, the empty Assigned By Add")
	}
	save := func(cl *http.Client, field, v string) int {
		res, err := cl.PostForm(w.srv.URL+"/b/"+b.ID+"/cards/"+c.ID+"/people", url.Values{"field": {field}, "value": {v}})
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := save(ann, "assignedBy", "Boss"); code != http.StatusSeeOther {
		t.Fatalf("saved: %d", code)
	}
	var doc bson.M
	_ = w.db.Collection("cards").FindOne(ctx, bson.M{"_id": c.ID}).Decode(&doc)
	if doc["assignedBy"] != "Boss" {
		t.Fatalf("assignedBy: %v", doc["assignedBy"])
	}
	rob := w.client(t)
	body(t, w.signIn(t, rob, "rob", "pw"))
	if _, html := get(t, rob, cardURL); strings.Contains(html, "card-details-person-controls") {
		t.Fatal("negative: a read-only member gets no Edit or Add")
	}
	if code := save(rob, "assignedBy", "Me"); code != 403 {
		t.Fatalf("negative: a read-only member cannot save: %d", code)
	}
	if code := save(ann, "title", "x"); code != 403 {
		t.Fatalf("negative: only these two fields: %d", code)
	}
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"allowsAssignedBy": false}})
	if code := save(ann, "assignedBy", "Hidden"); code != 403 {
		t.Fatalf("negative: not for a board that hides it: %d", code)
	}
	if _, html := get(t, ann, cardURL); strings.Contains(html, "card-details-item-assigned-by") {
		t.Fatal("negative: hidden when the board turns it off")
	}
}

// #6816: /checklists/remove takes the checklist's items with it, only its own.
func TestRemoveChecklistMethod(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	ro := w.seedUser(t, "rob", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Lists")
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"members": bson.M{"userId": ro.ID, "isActive": true, "isReadOnly": true}}})
	l, _ := w.s.AddList(ctx, b, "Todo")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "Alpha")
	for _, id := range []string{"clGone", "clKept"} {
		_, _ = w.db.Collection("checklists").InsertOne(ctx, bson.M{"_id": id, "cardId": c.ID, "boardId": b.ID, "title": id})
		for _, n := range []string{"1", "2"} {
			_, _ = w.db.Collection("checklistItems").InsertOne(ctx, bson.M{"_id": id + n, "checklistId": id, "cardId": c.ID, "boardId": b.ID, "title": n})
		}
	}
	call := func(cl *http.Client, args string) int {
		req, _ := http.NewRequest("POST", w.srv.URL+"/_methods/%2Fchecklists%2Fremove", strings.NewReader(args))
		req.Header.Set("Content-Type", "application/json")
		res, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	count := func(cl string) int64 {
		n, _ := w.db.Collection("checklistItems").CountDocuments(ctx, bson.M{"checklistId": cl})
		return n
	}
	rob := w.client(t)
	body(t, w.signIn(t, rob, "rob", "pw"))
	if code := call(rob, `[{"_id":"clGone"}]`); code != 400 || count("clGone") != 2 {
		t.Fatalf("negative: a read-only member cannot remove it: %d", code)
	}
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	if code := call(ann, `[{"_id":"clGone","cardId":"x"}]`); code != 400 {
		t.Fatalf("negative: by id only: %d", code)
	}
	if code := call(ann, `[{"_id":{"$ne":""}}]`); code != 400 || count("clKept") != 2 {
		t.Fatalf("negative: an operator is no id: %d", code)
	}
	if code := call(ann, `[{"_id":"clGone"}]`); code != 200 {
		t.Fatalf("removed: %d", code)
	}
	if count("clGone") != 0 || count("clKept") != 2 {
		t.Fatalf("its items go, the other checklist's stay: %d %d", count("clGone"), count("clKept"))
	}
}

// The site's settings document exists from the start, as WeKan makes it, and
// only once.
func TestSettingsAtStartup(t *testing.T) {
	w := newTestWeKan(t)
	ctx := context.Background()
	if n, _ := w.db.Collection("settings").CountDocuments(ctx, bson.M{}); n != 1 {
		t.Fatalf("one settings document: %d", n)
	}
	var doc bson.M
	_ = w.db.Collection("settings").FindOne(ctx, bson.M{}).Decode(&doc)
	if doc["disableRegistration"] != false || doc["displayAuthenticationMethod"] != true {
		t.Fatalf("WeKan's defaults: %v", doc)
	}
	_, _ = w.db.Collection("settings").UpdateOne(ctx, bson.M{}, bson.M{"$set": bson.M{"disableRegistration": true}})
	if err := w.s.ensureSettings(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := w.db.Collection("settings").CountDocuments(ctx, bson.M{}); n != 1 {
		t.Fatalf("negative: not a second one: %d", n)
	}
	_ = w.db.Collection("settings").FindOne(ctx, bson.M{}).Decode(&doc)
	if doc["disableRegistration"] != true {
		t.Fatal("negative: an existing setting is kept")
	}
}

// WeKan's swimlaneAddPopup: a swimlane below or above the chosen one.
func TestAddSwimlaneFromHeader(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	ro := w.seedUser(t, "rob", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Lanes")
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"members": bson.M{"userId": ro.ID, "isActive": true, "isReadOnly": true}}})
	var first Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&first)
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	if _, html := get(t, ann, w.srv.URL+"/b/"+b.ID+"/"+b.Slug); !strings.Contains(html, "js-open-add-swimlane-menu") || !strings.Contains(html, "swimlane-name-input") {
		t.Fatal("the header's + and its pop-over")
	}
	add := func(cl *http.Client, title, placement string) int {
		res, err := cl.PostForm(w.srv.URL+"/b/"+b.ID+"/swimlanes", url.Values{"title": {title}, "after": {first.ID}, "placement": {placement}})
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	add(ann, "Below", "below")
	add(ann, "Above", "above")
	add(ann, "Between", "below")
	cur, _ := w.db.Collection("swimlanes").Find(ctx, bson.M{"boardId": b.ID}, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	var lanes []Swimlane
	_ = cur.All(ctx, &lanes)
	var titles []string
	for _, l := range lanes {
		titles = append(titles, l.Title)
	}
	if strings.Join(titles, ",") != "Above,"+first.Title+",Between,Below" {
		t.Fatalf("order: %v", titles)
	}
	rob := w.client(t)
	body(t, w.signIn(t, rob, "rob", "pw"))
	if _, html := get(t, rob, w.srv.URL+"/b/"+b.ID+"/"+b.Slug); strings.Contains(html, "js-open-add-swimlane-menu") {
		t.Fatal("negative: no + for a read-only member")
	}
	if code := add(rob, "Mine", "below"); code == http.StatusSeeOther {
		t.Fatal("negative: a read-only member adds no swimlane")
	}
	if code := add(ann, "  ", "below"); code != 400 {
		t.Fatalf("negative: a title is needed: %d", code)
	}
	renamePath := w.srv.URL + "/b/" + b.ID + "/swimlanes/title"
	rename := func(cl *http.Client, lane, title string) int {
		res, err := cl.PostForm(renamePath, url.Values{"lane": {lane}, "title": {title}})
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := rename(rob, first.ID, "Denied"); code != http.StatusForbidden {
		t.Fatalf("reader rename status: %d", code)
	}
	if code := rename(ann, "missing", "Missing lane"); code != http.StatusNotFound {
		t.Fatalf("missing lane status: %d", code)
	}
	if code := rename(ann, first.ID, "  New lane  "); code != http.StatusSeeOther {
		t.Fatalf("rename status: %d", code)
	}
	_, html := get(t, ann, w.srv.URL+"/b/"+b.ID+"/"+b.Slug)
	if !strings.Contains(html, `class="swimlane-header-name title">New lane<`) || !strings.Contains(html, "/swimlanes/title") {
		t.Fatal("the new swimlane name and editor should render")
	}
	n, err := w.db.Collection("changeHistory").CountDocuments(ctx, bson.M{"boardId": b.ID, "entityId": first.ID, "entityType": "swimlane", "group": "title"})
	if err != nil || n != 1 {
		t.Fatalf("expected one swimlane title history row, got %d: %v", n, err)
	}
}

// #5462 / #5997: a read-only member cannot reorder lists, by updateListSort or
// /lists/update (WeKan's 403 "Access denied"); a member who may write can.
func TestListSortMethods(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	ro := w.seedUser(t, "rob", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Order")
	other, _ := w.s.CreateBoard(ctx, u, "Other")
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"members": bson.M{"userId": ro.ID, "isActive": true, "isReadOnly": true}}})
	l, _ := w.s.AddList(ctx, b, "Todo")
	call := func(cl *http.Client, name, args string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", w.srv.URL+"/_methods/"+url.PathEscape(name), strings.NewReader(args))
		req.Header.Set("Content-Type", "application/json")
		res, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	sortOf := func() float64 {
		var x List
		_ = w.db.Collection("lists").FindOne(ctx, bson.M{"_id": l.ID}).Decode(&x)
		return x.Sort
	}
	before := sortOf()
	rob := w.client(t)
	body(t, w.signIn(t, rob, "rob", "pw"))
	if code, out := call(rob, "updateListSort", `["`+l.ID+`","`+b.ID+`",{"sort":-999}]`); code != 400 || out["error"] != "permission-denied" {
		t.Fatalf("negative: read-only updateListSort: %d %v", code, out)
	}
	if code, out := call(rob, "/lists/update", `[{"_id":"`+l.ID+`"},{"$set":{"sort":-999}}]`); code != 400 || out["error"] != float64(403) || out["reason"] != "Access denied" {
		t.Fatalf("negative: read-only /lists/update is #5462's 403: %d %v", code, out)
	}
	if sortOf() != before {
		t.Fatal("negative: the order is unchanged")
	}
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	if code, out := call(ann, "updateListSort", `["`+l.ID+`","`+b.ID+`",{"sort":-3}]`); code != 200 || sortOf() != -3 {
		t.Fatalf("updateListSort: %d %v %v", code, out, sortOf())
	}
	if code, _ := call(ann, "/lists/update", `[{"_id":"`+l.ID+`"},{"$set":{"sort":7}}]`); code != 200 || sortOf() != 7 {
		t.Fatalf("/lists/update: %d %v", code, sortOf())
	}
	if code, out := call(ann, "updateListSort", `["`+l.ID+`","`+other.ID+`",{"sort":1}]`); code != 400 || out["error"] != "permission-denied" {
		t.Fatalf("negative: the list of another board: %v", out)
	}
	if code, out := call(ann, "updateListSort", `["`+l.ID+`","`+b.ID+`",{"boardId":"`+other.ID+`"}]`); code != 400 || out["error"] != "invalid-field" {
		t.Fatalf("negative: only sort and swimlane: %v", out)
	}
	if code, _ := call(ann, "/lists/update", `[{"_id":"`+l.ID+`"},{"$set":{"boardId":"`+other.ID+`"}}]`); code != 400 {
		t.Fatal("negative: no move to another board")
	}
	if code, _ := call(ann, "/lists/update", `[{"_id":"`+l.ID+`"},{"$unset":{"title":""}}]`); code != 400 {
		t.Fatal("negative: only $set")
	}
	if code, _ := call(ann, "/lists/update", `[{"boardId":"`+b.ID+`"},{"$set":{"sort":1}}]`); code != 400 {
		t.Fatal("negative: by id only")
	}
	if sortOf() != 7 {
		t.Fatal("negative: nothing refused was saved")
	}
}

// WeKan's moveList: by whoever may change both boards; a comment-only member
// gets not-authorized and nothing moves.
func TestMoveListMethod(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	co := w.seedUser(t, "cid", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "From")
	to, _ := w.s.CreateBoard(ctx, u, "To")
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"members": bson.M{"userId": co.ID, "isActive": true, "isCommentOnly": true}}})
	a, _ := w.s.AddList(ctx, b, "A")
	l, _ := w.s.AddList(ctx, b, "Todo")
	var sw Swimlane
	_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": b.ID}).Decode(&sw)
	c, _ := w.s.AddCard(ctx, b, u, l.ID, sw.ID, "Alpha")
	call := func(cl *http.Client, args string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", w.srv.URL+"/_methods/moveList", strings.NewReader(args))
		req.Header.Set("Content-Type", "application/json")
		res, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	cid := w.client(t)
	body(t, w.signIn(t, cid, "cid", "pw"))
	if code, out := call(cid, `["`+l.ID+`","`+b.ID+`","",null,null,null]`); code != 400 || out["error"] != "not-authorized" {
		t.Fatalf("negative: a comment-only member: %d %v", code, out)
	}
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	if code, out := call(ann, `["`+l.ID+`","`+b.ID+`","",null,null,null]`); code != 200 {
		t.Fatalf("within the board: %d %v", code, out)
	}
	if code, out := call(ann, `["`+l.ID+`","`+b.ID+`","",`+`"`+a.ID+`","before","Renamed"]`); code != 200 {
		t.Fatalf("before its neighbour, renamed: %d %v", code, out)
	}
	var x, y List
	_ = w.db.Collection("lists").FindOne(ctx, bson.M{"_id": l.ID}).Decode(&x)
	_ = w.db.Collection("lists").FindOne(ctx, bson.M{"_id": a.ID}).Decode(&y)
	if x.Title != "Renamed" || x.Sort >= y.Sort {
		t.Fatalf("placed and named: %+v %+v", x, y)
	}
	if code, out := call(ann, `["`+l.ID+`","`+b.ID+`","`+"nolane"+`",null,null,null]`); code != 400 || out["error"] != "swimlane-not-found" {
		t.Fatalf("negative: a swimlane of the board: %v", out)
	}
	if code, out := call(ann, `["`+l.ID+`","`+to.ID+`","",null,null,null]`); code != 200 {
		t.Fatalf("to another board: %d %v", code, out)
	}
	var card Card
	_ = w.db.Collection("cards").FindOne(ctx, bson.M{"_id": c.ID}).Decode(&card)
	if card.BoardID != to.ID {
		t.Fatalf("its cards go with it: %v", card.BoardID)
	}
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": to.ID}, bson.M{"$set": bson.M{"members": bson.A{bson.M{"userId": co.ID, "isActive": true, "isAdmin": true}}}})
	var moved List
	_ = w.db.Collection("lists").FindOne(ctx, bson.M{"boardId": to.ID, "title": "Renamed"}).Decode(&moved)
	if code, out := call(ann, `["`+moved.ID+`","`+b.ID+`","",null,null,null]`); code != 400 || out["error"] != "not-authorized" {
		t.Fatalf("negative: not from a board the user cannot change: %v", out)
	}
}

// /card_comments/insert: never on a card of another board (CommentBoundaryBleed),
// never by a read-only member, and always as the caller.
func TestInsertCommentMethod(t *testing.T) {
	w := newTestWeKan(t)
	u := w.seedUser(t, "ann", "pw")
	other := w.seedUser(t, "bob", "pw")
	ro := w.seedUser(t, "rob", "pw")
	ctx := context.Background()
	b, _ := w.s.CreateBoard(ctx, u, "Mine")
	victim, _ := w.s.CreateBoard(ctx, other, "Private")
	_, _ = w.db.Collection("boards").UpdateOne(ctx, bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"members": bson.M{"userId": ro.ID, "isActive": true, "isReadOnly": true}}})
	mk := func(board *Board, owner *User) *Card {
		l, _ := w.s.AddList(ctx, board, "L")
		var sw Swimlane
		_ = w.db.Collection("swimlanes").FindOne(ctx, bson.M{"boardId": board.ID}).Decode(&sw)
		c, _ := w.s.AddCard(ctx, board, owner, l.ID, sw.ID, "C")
		return c
	}
	mine, theirs := mk(b, u), mk(victim, other)
	call := func(cl *http.Client, args string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", w.srv.URL+"/_methods/"+url.PathEscape("/card_comments/insert"), strings.NewReader(args))
		req.Header.Set("Content-Type", "application/json")
		res, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	ann := w.client(t)
	body(t, w.signIn(t, ann, "ann", "pw"))
	if code, out := call(ann, `[{"boardId":"`+b.ID+`","cardId":"`+theirs.ID+`","userId":"`+u.ID+`","text":"boundary"}]`); code != 400 || out["error"] != float64(403) {
		t.Fatalf("negative: a card of a foreign private board: %d %v", code, out)
	}
	var row struct {
		Count int64 `bson:"count"`
	}
	_ = w.db.Collection("eventlog").FindOne(ctx, bson.M{"bleed": "CommentBoundaryBleed"}).Decode(&row)
	if row.Count != 1 {
		t.Fatalf("the attempt is recorded: %d", row.Count)
	}
	var doc bson.M
	_ = w.db.Collection("users").FindOne(ctx, bson.M{"_id": u.ID}).Decode(&doc)
	if doc["loginDisabled"] == true {
		t.Fatal("negative: recorded without a user, as WeKan - no account disabled")
	}
	code, out := call(ann, `[{"boardId":"`+b.ID+`","cardId":"`+mine.ID+`","userId":"`+other.ID+`","text":"hello"}]`)
	if code != 200 {
		t.Fatalf("a comment: %d %v", code, out)
	}
	var cm bson.M
	_ = w.db.Collection("card_comments").FindOne(ctx, bson.M{"_id": out["result"]}).Decode(&cm)
	if cm["userId"] != u.ID || cm["text"] != "hello" {
		t.Fatalf("by the caller, never the given userId: %v", cm)
	}
	if code, _ := call(ann, `[{"boardId":"`+b.ID+`","cardId":"`+mine.ID+`","text":"x","deliveredTo":["x"]}]`); code != 400 {
		t.Fatal("negative: only a comment's own fields")
	}
	rob := w.client(t)
	body(t, w.signIn(t, rob, "rob", "pw"))
	if code, out := call(rob, `[{"boardId":"`+b.ID+`","cardId":"`+mine.ID+`","text":"ro"}]`); code != 400 || out["error"] != float64(403) {
		t.Fatalf("negative: a read-only member: %d %v", code, out)
	}
	if n, _ := w.db.Collection("card_comments").CountDocuments(ctx, bson.M{"text": bson.M{"$in": bson.A{"boundary", "ro", "x"}}}); n != 0 {
		t.Fatal("negative: no refused comment was saved")
	}
}

// WeKan's languages whose file is not named by their tag are offered too.
func TestLanguagesWithOtherFileNames(t *testing.T) {
	for _, tag := range []string{"or_IN", "or-IN", "ca-valencia", "ja-Hira", "de-DE", "zh-SG", "ca-ES", "be-BE"} {
		if translations.lookup(tag) == nil {
			t.Errorf("%s is offered", tag)
		}
	}
	if got := tr("or-IN", "save"); got == "" || got == "Save" {
		t.Errorf("or-IN is in its own language: %q", got)
	}
}
