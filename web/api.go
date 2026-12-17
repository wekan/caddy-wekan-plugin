package web

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The REST API at WeKan's own addresses and in WeKan's own shapes
// (server/apiAuthRoutes.js, server/models/*.js), so a script written for WeKan
// works against Weddy unchanged.
func (s *Server) apiRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /users/login", s.apiLogin)
	m.HandleFunc("GET /api/user", s.api(s.apiUser))
	m.HandleFunc("GET /api/users/{user}/boards", s.api(s.apiUserBoards))
	m.HandleFunc("POST /api/boards", s.api(s.apiCreateBoard))
	m.HandleFunc("GET /api/boards/{board}", s.api(s.apiBoard))
	m.HandleFunc("GET /api/boards/{board}/swimlanes", s.api(s.apiSwimlanes))
	m.HandleFunc("GET /api/boards/{board}/members", s.api(s.apiBoardMembers))
	m.HandleFunc("GET /api/boards/{board}/lists", s.api(s.apiLists))
	m.HandleFunc("POST /api/boards/{board}/lists", s.api(s.apiAddList))
	m.HandleFunc("GET /api/boards/{board}/lists/{list}/cards", s.api(s.apiCards))
	m.HandleFunc("GET /api/boards/{board}/cards", s.api(s.apiBoardCards))
	m.HandleFunc("GET /api/boards/{board}/cards_count", s.api(s.apiCardsCount))
	m.HandleFunc("GET /api/boards/{board}/lists/{list}/cards_count", s.api(s.apiCardsCount))
	m.HandleFunc("POST /api/boards/{board}/lists/{list}/cards", s.api(s.apiAddCard))
	m.HandleFunc("POST /api/boards/{board}/lists/{list}/cards/bulk", s.api(s.apiBulkAddCards))
	m.HandleFunc("GET /api/boards/{board}/lists/{list}/cards/{card}", s.api(s.apiCard))
	m.HandleFunc("PUT /api/boards/{board}/lists/{list}/cards/{card}", s.api(s.apiEditCard))
	m.HandleFunc("DELETE /api/boards/{board}/lists/{list}/cards/{card}", s.api(s.apiDeleteCard))
	s.apiMoreRoutes(m)
	s.apiMemberRoutes(m)
	s.apiCardRoutes(m)
	s.apiDependencyRoutes(m)
	s.apiRuleRoutes(m)
	s.exportRoutes(m)
	s.importRoutes(m)
	s.apiItemRoutes(m)
	s.apiLaneRoutes(m)
	s.apiBoardRoutes(m)
	s.apiBoardAttachmentRoutes(m)
	s.apiFieldRoutes(m)
	s.apiIntegrationRoutes(m)
	s.botRoutes(m)
	s.adminAttachmentSettingsRoutes(m)
	s.apiUserRoutes(m)
	s.apiSettingsRoutes(m)
	s.apiAdminRoutes(m)
	s.exportCSVRoutes(m)
	s.exportOfficeRoutes(m)
	s.exportChartRoutes(m)
	s.exportFormatRoutes(m)
	s.importPageRoutes(m)
	s.exportICSRoutes(m)
	s.importICSRoutes(m)
	s.exportZipRoutes(m)
	s.exportAllRoutes(m)
	s.cardFieldOrderRoutes(m)
	s.boardViewRoutes(m)
	s.importZipRoutes(m)
}

// parentStatus is a refused parentId's own status, else 400.
func parentStatus(err error) int {
	var pe *parentError
	if errors.As(err, &pe) {
		return pe.status
	}
	return http.StatusBadRequest
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeConditionalJSON(w http.ResponseWriter, r *http.Request, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	body = append(body, '\n')
	tag := fmt.Sprintf(`"%x"`, sha256.Sum256(body))
	w.Header().Set("ETag", tag)
	w.Header().Set("Cache-Control", "private, no-cache")
	for _, header := range r.Header.Values("If-None-Match") {
		for _, candidate := range strings.Split(header, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == "*" || strings.TrimPrefix(candidate, "W/") == tag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func apiError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg, "statusCode": status})
}

// decodeJSON reads a JSON body, or a form, into v (at most 1 MiB).
func decodeJSON(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 1<<20)
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "application/x-www-form-urlencoded" || ct == "multipart/form-data" {
		var err error
		if ct == "multipart/form-data" {
			err = r.ParseMultipartForm(1 << 20)
			if r.MultipartForm != nil {
				defer r.MultipartForm.RemoveAll()
			}
		} else {
			err = r.ParseForm()
		}
		if err != nil {
			return err
		}
		flat := map[string]string{}
		for k, vs := range r.PostForm {
			flat[k] = vs[0]
		}
		b, _ := json.Marshal(flat)
		return json.Unmarshal(b, v)
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return errors.New("the body is not JSON")
	}
	return nil
}

type apiHandler func(w http.ResponseWriter, r *http.Request, u *User)

func (s *Server) api(h apiHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := s.currentUser(r)
		if u == nil {
			apiError(w, http.StatusUnauthorized, "Unauthorized")
			return
		}
		h(w, r, u)
	}
}

// loginThrottle refuses a client that failed loginFailures logins in a row, for
// loginLockout - WeKan's REST login throttle (GHSA-2g94-9x3m-hv37).
type loginThrottle struct {
	mu   sync.Mutex
	fail map[string]*throttleEntry
}

type throttleEntry struct {
	n     int
	until time.Time
}

const (
	loginFailures = 5
	loginLockout  = 15 * time.Minute
)

func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (t *loginThrottle) blocked(key string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.fail[key]
	return e != nil && now.Before(e.until)
}

func (t *loginThrottle) failed(key string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fail == nil {
		t.fail = map[string]*throttleEntry{}
	}
	e := t.fail[key]
	if e == nil {
		e = &throttleEntry{}
		t.fail[key] = e
	}
	e.n++
	if e.n >= loginFailures {
		e.until = now.Add(loginLockout)
		e.n = 0
	}
	if len(t.fail) > 100000 { // an attacker rotating addresses must not grow this without end
		for k, v := range t.fail {
			if now.After(v.until) {
				delete(t.fail, k)
			}
		}
	}
}

func (t *loginThrottle) succeeded(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.fail, key)
}

func (s *Server) apiLogin(w http.ResponseWriter, r *http.Request) {
	key, now := clientKey(r), time.Now()
	if s.throttle.blocked(key, now) {
		w.Header().Set("Retry-After", "900")
		apiError(w, http.StatusTooManyRequests, "Too many failed login attempts. Try again later.")
		return
	}
	var req struct {
		Username string `json:"username"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := req.Username
	if name == "" {
		name = req.Email
	}
	u, err := s.findLoginUser(r.Context(), name)
	if err == nil && u.LoginDisabled {
		err = errBadPassword
	}
	if err == nil {
		err = CheckPassword(u, req.Password)
	}
	if err != nil {
		s.throttle.failed(key, now)
		apiError(w, http.StatusUnauthorized, "Login failed")
		return
	}
	s.throttle.succeeded(key)
	s.noteSignInPassword(r, u, req.Password)
	token, expires, err := s.newLoginToken(r.Context(), u.ID)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.reportAccountEvent("login", u.ID, r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]any{"id": u.ID, "token": token, "tokenExpires": expires})
}

// apiUser is WeKan's GET /api/user: the caller without secrets, and the boards
// they are an active member of (StaleBleed: never one they were removed from).
func (s *Server) apiUser(w http.ResponseWriter, r *http.Request, u *User) {
	var doc bson.M
	if s.db.Collection("users").FindOne(r.Context(), bson.M{"_id": u.ID}).Decode(&doc) != nil {
		apiError(w, http.StatusNotFound, "User not found")
		return
	}
	doc["boards"] = s.memberships(r, u.ID, true)
	writeJSON(w, http.StatusOK, withoutSecrets(doc))
}

func (s *Server) apiUserBoards(w http.ResponseWriter, r *http.Request, u *User) {
	id := r.PathValue("user")
	if (id != u.ID && !u.IsAdmin) || !validID(id) {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	boards, err := s.boardsOf(r.Context(), id)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]map[string]string, 0, len(boards))
	for _, b := range boards {
		out = append(out, map[string]string{"_id": b.ID, "title": b.Title})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiCreateBoard(w http.ResponseWriter, r *http.Request, u *User) {
	var req struct {
		Title string `json:"title"`
		Owner string `json:"owner"`
	}
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Owner != "" && req.Owner != u.ID {
		apiError(w, http.StatusForbidden, "a board is created for yourself")
		return
	}
	b, err := s.CreateBoard(r.Context(), u, req.Title)
	if errors.Is(err, errBoardCreation) {
		apiError(w, http.StatusForbidden, err.Error())
		return
	}
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	var sw Swimlane
	_ = s.db.Collection("swimlanes").FindOne(r.Context(), bson.M{"boardId": b.ID}).Decode(&sw)
	writeJSON(w, http.StatusOK, map[string]string{"_id": b.ID, "defaultSwimlaneId": sw.ID})
}

// apiBoardFor is the board the caller may read, or writes 403 and returns nil.
// write: the caller's role must have the write capability.
func (s *Server) apiBoardFor(w http.ResponseWriter, r *http.Request, u *User, write bool) *Board {
	if write {
		return s.apiBoardCan(w, r, u, "write")
	}
	return s.apiBoardCan(w, r, u, "")
}

// apiBoardCan is WeKan's server/authentication.js for a REST route: capability ""
// reads the whole board (checkBoardAccess), "write" changes it
// (checkBoardWriteAccess), "comment" comments. A site admin may do all of them,
// on any board. A read needs a role that sees the whole board, so an
// assigned-only member is refused (AssignedBleed), and a write refuses an
// assigned-only member too: these routes act on any card of the board by id.
// Not recorded: an API client of such a member reaches it in ordinary use.
func (s *Server) apiBoardCan(w http.ResponseWriter, r *http.Request, u *User, capability string) *Board {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil && u.IsAdmin && validID(r.PathValue("board")) {
		var any Board
		if s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(r.PathValue("board"))}).Decode(&any) == nil {
			b, err = &any, nil
		}
	}
	if err != nil {
		apiError(w, http.StatusForbidden, "Forbidden")
		return nil
	}
	if u.IsAdmin {
		return b
	}
	m := b.member(u.ID)
	ok := true
	switch capability {
	case "":
		ok = m == nil || m.ReadsWholeBoard() // a public board's reader, or a member who sees every card
	case "write":
		ok = m != nil && b.Can(u.ID, "write") && !m.AssignedOnly()
	default:
		ok = m != nil && b.Can(u.ID, capability)
	}
	if !ok {
		apiError(w, http.StatusForbidden, "Forbidden")
		return nil
	}
	return b
}

func (s *Server) apiBoard(w http.ResponseWriter, r *http.Request, u *User) {
	if b := s.apiBoardFor(w, r, u, false); b != nil {
		var doc bson.M
		if err := s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": b.ID}).Decode(&doc); err != nil {
			apiError(w, http.StatusNotFound, "Board not found")
			return
		}
		encoded, err := json.Marshal(b)
		var payload bson.M
		if err != nil || json.Unmarshal(encoded, &payload) != nil {
			apiError(w, http.StatusInternalServerError, "Could not encode board")
			return
		}
		if u.IsAdmin || b.MemberOf(u.ID) {
			payload["domains"] = s.domainsOf(r, b.ID)
		}
		writeRESTRevision(w, doc, payload)
	}
}

func (s *Server) idTitles(w http.ResponseWriter, r *http.Request, coll string, filter bson.M) {
	cur, err := s.db.Collection(coll).Find(r.Context(), filter, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var docs []struct {
		ID    string `bson:"_id" json:"_id"`
		Title string `bson:"title" json:"title"`
	}
	if err := cur.All(r.Context(), &docs); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if coll == "lists" {
		if docs == nil {
			writeConditionalJSON(w, r, []any{})
			return
		}
		writeConditionalJSON(w, r, docs)
		return
	}
	writeJSON(w, http.StatusOK, docs)
}

func (s *Server) apiSwimlanes(w http.ResponseWriter, r *http.Request, u *User) {
	if b := s.apiBoardFor(w, r, u, false); b != nil {
		s.idTitles(w, r, "swimlanes", bson.M{"boardId": b.ID, "archived": false})
	}
}

func (s *Server) apiLists(w http.ResponseWriter, r *http.Request, u *User) {
	if b := s.apiBoardFor(w, r, u, false); b != nil {
		s.idTitles(w, r, "lists", bson.M{"boardId": b.ID, "archived": false, "deletedAt": nil})
	}
}

func (s *Server) apiAddList(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	var req map[string]any
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	lane, specified, err := s.restListLane(ctx, b.ID, req)
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !specified {
		lane = s.firstSwimlane(ctx, b.ID)
		if lane == "" {
			if err := s.ensureSwimlaneAfterMove(ctx, b.ID); err != nil {
				apiError(w, http.StatusInternalServerError, err.Error())
				return
			}
			lane = s.firstSwimlane(ctx, b.ID)
		}
	}
	title, _ := req["title"].(string)
	l, err := s.AddList(ctx, b, title, lane)
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.activity(r.Context(), u.ID, "createList", bson.M{"boardId": b.ID, "listId": l.ID, "title": l.Title})
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]string{"_id": l.ID})
}

func (s *Server) apiCards(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, false)
	if b == nil {
		return
	}
	list := r.PathValue("list")
	if !validID(list) {
		apiError(w, http.StatusNotFound, "no such list")
		return
	}
	cur, err := s.db.Collection("cards").Find(r.Context(), bson.M{"boardId": b.ID, "listId": eq(list), "archived": false, "deletedAt": nil},
		options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var cards []bson.M
	if err := cur.All(r.Context(), &cards); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(cards))
	reader := s.fieldReaderFor(r.Context(), b, u)
	for _, c := range cards {
		item := map[string]any{"_id": c["_id"], "title": docString(c, "title"), "description": docString(c, "description"), "swimlaneId": docString(c, "swimlaneId")}
		addCardSyncFields(reader, c, item)
		out = append(out, item)
	}
	s.addCardRelatedCounts(r, b.ID, out)
	writeConditionalJSON(w, r, out)
}

// apiCardsCount: the board's or a list's open cards, as WeKan answers
// {board_cards_count} or {list_cards_count}. A non-member gets 403 (ErrorBleed:
// WeKan once answered 200 with the error object).
func (s *Server) apiCardsCount(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, false)
	if b == nil {
		return
	}
	filter, key := bson.M{"boardId": b.ID, "archived": false, "deletedAt": nil}, "board_cards_count"
	if list := r.PathValue("list"); list != "" {
		if !validID(list) {
			apiError(w, http.StatusNotFound, "no such list")
			return
		}
		filter["listId"], key = eq(list), "list_cards_count"
	}
	n, err := s.db.Collection("cards").CountDocuments(r.Context(), filter)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{key: n})
}

func (s *Server) addLinkedBoard(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	ctx, list := r.Context(), r.PathValue("list")
	if s.refuseInList(ctx, b, list, u, "write", "card-link-board") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	var req struct {
		LinkedID   string `json:"linkedId"`
		SwimlaneID string `json:"swimlaneId"`
	}
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.LinkedID == "" || req.LinkedID == b.ID {
		writeJSON(w, http.StatusOK, bson.M{})
		return
	}
	target, err := s.boardFor(ctx, req.LinkedID, u)
	if err != nil || target.Archived || assignedOnlyOn(target, u) {
		apiError(w, http.StatusNotFound, "no such board")
		return
	}
	s.boardLinkMu.Lock()
	defer s.boardLinkMu.Unlock()
	n, err := s.db.Collection("cards").CountDocuments(ctx, bson.M{"boardId": b.ID,
		"type": "cardType-linkedBoard", "linkedId": target.ID, "archived": bson.M{"$ne": true}, "deletedAt": nil})
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if n > 0 {
		writeJSON(w, http.StatusOK, bson.M{})
		return
	}
	card, err := s.insertCard(ctx, b, u, list, req.SwimlaneID, target.Title, "cardType-linkedBoard", target.ID, nil)
	if err != nil {
		apiError(w, parentStatus(err), err.Error())
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, bson.M{"_id": card.ID})
}

func (s *Server) apiAddCard(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	// The list it goes into: a list that refuses the caller's role refuses the API too.
	if s.refuseInList(r.Context(), b, r.PathValue("list"), u, "write", "rest:card-add") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	var req map[string]any
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	swimlane, _ := req["swimlaneId"].(string)
	// #5897: a linked card shows another card. LinkedWriteBleed: one the caller
	// may change on its own board (WeKan's createLinkedCardFor) - not a
	// read-only member's, and an assigned-only member's only when it is
	// assigned to them - as the in-app Link popup allows.
	composer := strings.HasSuffix(r.Pattern, "/linked-cards")
	if composer && docString(req, "linkedId") == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-linked-card"})
		return
	}
	var linked *Card
	if v, ok := req["linkedId"]; ok && v != nil && v != "" {
		id, _ := v.(string)
		var src Card
		if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "deletedAt": nil}).Decode(&src) != nil {
			apiError(w, http.StatusNotFound, "no such card to link")
			return
		}
		sb, err := s.boardFor(r.Context(), src.BoardID, u)
		if err != nil {
			apiError(w, http.StatusForbidden, "Forbidden")
			return
		}
		if !sb.WritableIn(r.Context(), s, u, "write", &src) {
			s.recordSecurity(r, securityEvent{Key: "authz.linked-write", Action: "blocked", Source: "rest:card-link", UserID: u.ID,
				Detail: "a card link from a board the user may not change: " + sb.ID})
			apiError(w, http.StatusForbidden, "Forbidden")
			return
		}
		if src.Archived || (src.Type != "" && src.Type != "cardType-card") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-linked-card"})
			return
		}
		if composer {
			s.boardLinkMu.Lock()
			defer s.boardLinkMu.Unlock()
			n, err := s.db.Collection("cards").CountDocuments(r.Context(), bson.M{"boardId": b.ID,
				"type": "cardType-linkedCard", "linkedId": src.ID, "archived": bson.M{"$ne": true}, "deletedAt": nil})
			if err != nil {
				apiError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if n > 0 {
				writeJSON(w, http.StatusConflict, bson.M{"error": "invalid-linked-card"})
				return
			}
		}
		linked = &src
		if t, _ := req["title"].(string); strings.TrimSpace(t) == "" {
			req["title"] = src.Title
		}
	}
	id, err := s.addCardFrom(r, b, u, r.PathValue("list"), swimlane, req)
	if err != nil {
		var parent *parentError
		if errors.As(err, &parent) && parent.status == http.StatusBadRequest {
			writeJSON(w, parent.status, map[string]string{"error": parent.code})
		} else {
			apiError(w, parentStatus(err), err.Error())
		}
		return
	}
	if linked != nil {
		if _, err := s.db.Collection("cards").UpdateOne(r.Context(), bson.M{"_id": eq(id)},
			bson.M{"$set": bson.M{"type": "cardType-linkedCard", "linkedId": linked.ID}}); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]string{"_id": id})
}

func (s *Server) readScopedCard(w http.ResponseWriter, r *http.Request, b *Board, result any) bool {
	card, list := r.PathValue("card"), r.PathValue("list")
	if !validID(card) || !validID(list) {
		apiError(w, http.StatusNotFound, "no such card")
		return false
	}
	err := s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(card), "boardId": eq(b.ID), "listId": eq(list), "deletedAt": nil}).Decode(result)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			apiError(w, http.StatusNotFound, "no such card")
		} else {
			apiError(w, http.StatusInternalServerError, err.Error())
		}
		return false
	}
	return true
}

func (s *Server) cardOf(w http.ResponseWriter, r *http.Request, b *Board) *Card {
	var card Card
	if !s.readScopedCard(w, r, b, &card) {
		return nil
	}
	return &card
}

// apiCard is WeKan's: the whole card, with its checklists and their items.
func (s *Server) apiCard(w http.ResponseWriter, r *http.Request, u *User) {
	if b := s.apiBoardFor(w, r, u, false); b != nil {
		var raw bson.M
		if s.readScopedCard(w, r, b, &raw) {
			writeRESTRevision(w, raw, s.cardWithChecklists(r, b, u, maps.Clone(raw)))
		}
	}
}

func (s *Server) apiEditCard(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	ctx := r.Context()
	cardID, listID := r.PathValue("card"), r.PathValue("list")
	notFound := func() {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Card not found"})
	}
	if !validID(cardID) || !validID(listID) {
		notFound()
		return
	}
	scope := bson.M{"_id": eq(cardID), "boardId": b.ID, "listId": eq(listID),
		"archived": bson.M{"$ne": true}, "deletedAt": nil}
	cards := s.db.Collection("cards")
	var snapshot bson.Raw
	if err := cards.FindOne(ctx, scope).Decode(&snapshot); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			notFound()
		} else {
			apiError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	c := new(Card)
	var raw bson.M
	if bson.Unmarshal(snapshot, c) != nil || bson.Unmarshal(snapshot, &raw) != nil {
		apiError(w, http.StatusInternalServerError, "Could not read card")
		return
	}
	// A list that refuses the caller's role refuses the API too.
	if s.refuseInList(r.Context(), b, c.ListID, u, "write", "rest:card-edit") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if !checkRESTRevision(w, r, raw) {
		return
	}
	var req map[string]any
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if bulk, ok := ctx.Value(bulkCardFieldsKey{}).([]bulkCardField); ok && len(bulk) > 0 {
		merged := []any{}
		for _, entry := range fieldValues(plain(raw).(map[string]any)) {
			merged = append(merged, entry)
		}
		for _, field := range bulk {
			index := -1
			for i, entry := range merged {
				if docString(asM(entry), "_id") == field.ID {
					index = i
					break
				}
			}
			if index < 0 {
				apiError(w, http.StatusConflict, "Custom field is not attached to this card")
				return
			}
			next := maps.Clone(asM(merged[index]))
			next["value"] = field.Value
			merged[index] = next
		}
		req["customFields"] = merged
	}
	if value, present := req["title"]; present {
		title, ok := value.(string)
		if !ok || strings.ContainsRune(title, 0) || len(strings.TrimSpace(title)) > 1000 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid title"})
			return
		}
	}
	set, unset, err := cardFields(req)
	if err == nil {
		err = s.setParent(r, u, req, set)
	}
	if err != nil {
		apiError(w, parentStatus(err), err.Error())
		return
	}
	if value, present := req["sort"]; present {
		number, ok := value.(float64)
		if text, isString := value.(string); isString {
			number, err = strconv.ParseFloat(strings.TrimSpace(text), 64)
			ok = err == nil
		}
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid sort"})
			return
		}
		set["sort"] = number
	}
	if input, exists := req["color"]; exists {
		color, ok := input.(string)
		if !ok || (color != "" && !cardColors[color] && !hexColor.MatchString(color)) {
			apiError(w, http.StatusBadRequest, "Invalid card color")
			return
		}
		set["color"] = color
	}
	if input, exists := req["labelIds"]; exists {
		var requested []string
		switch labels := input.(type) {
		case string:
			if strings.TrimSpace(labels) != "" {
				requested = strings.Split(labels, ",")
			}
		case []any:
			for _, label := range labels {
				id, ok := label.(string)
				if !ok {
					apiError(w, http.StatusBadRequest, "Invalid label ID")
					return
				}
				requested = append(requested, id)
			}
		default:
			apiError(w, http.StatusBadRequest, "Expected an ID array or comma-separated string")
			return
		}
		allowed := make(map[string]bool, len(b.Labels))
		for _, label := range b.Labels {
			allowed[label.ID] = true
		}
		selected := []string{}
		for _, id := range requested {
			id = strings.TrimSpace(id)
			available, belongs := allowed[id]
			if !belongs {
				apiError(w, http.StatusBadRequest, "Label is not on this board")
				return
			}
			if available {
				selected = append(selected, id)
				allowed[id] = false
			}
		}
		set["labelIds"] = selected
	}
	if value, exists := req["recurrenceInterval"]; exists {
		interval, _ := value.(string)
		if !validChecklistResetInterval(interval) {
			apiError(w, http.StatusBadRequest, "Invalid recurrenceInterval")
			return
		}
		set["recurrenceInterval"] = interval
	}
	if value, exists := req["spentTime"]; exists {
		hours, ok := value.(float64)
		if raw, isString := value.(string); isString {
			var err error
			hours, err = strconv.ParseFloat(strings.TrimSpace(raw), 64)
			ok = err == nil
		}
		if !ok || math.IsNaN(hours) || math.IsInf(hours, 0) || hours < 0 {
			apiError(w, http.StatusBadRequest, "Invalid spentTime")
			return
		}
		set["spentTime"] = hours
	}
	if value, exists := req["isOverTime"]; exists {
		switch value {
		case true, "true":
			set["isOvertime"] = true
		case false, "false":
			set["isOvertime"] = false
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid isOverTime"})
			return
		}
	}
	// The card's custom field values, as WeKan's PUT takes them: under
	// assertFieldWrite - a change to a value the caller may not read or write
	// is AdminFieldBleed, refused and recorded - and only fields of this board.
	if v, ok := req["customFields"]; ok {
		list, isList := v.([]any)
		if !isList {
			apiError(w, http.StatusBadRequest, "customFields is a list")
			return
		}
		before := plain(raw).(map[string]any)
		if s.fieldWriteRefused(r, u, b, before, map[string]any{"customFields": list}, "rest:card-edit") {
			apiError(w, http.StatusForbidden, "Protected custom field")
			return
		}
		fr := s.fieldReaderFor(r.Context(), b, u)
		old := map[string]string{}
		for _, f := range fieldValues(before) {
			old[f["_id"].(string)] = canonical(f)
		}
		next := bson.A{}
		for _, f := range fieldValues(map[string]any{"customFields": list}) {
			id := f["_id"].(string)
			if !fr.mayRead(id) && old[id] == "" {
				continue // not a field of this board
			}
			if old[id] != canonical(f) && !fr.mayWrite(id) {
				apiError(w, http.StatusForbidden, "Protected custom field")
				return
			}
			next = append(next, f)
		}
		set["customFields"] = next
	}
	set["modifiedAt"] = time.Now().UTC()
	// A move to another board: newBoardId, newSwimlaneId and newListId together
	// (WeKan's isBoardMove), with write access there and a list and swimlane of
	// that board.
	newBoard, _ := req["newBoardId"].(string)
	newSwimlane, _ := req["newSwimlaneId"].(string)
	newList, _ := req["newListId"].(string)
	var moveTo *Board
	if newBoard != "" && newSwimlane != "" && newList != "" && newBoard != b.ID {
		if moveTo = s.writableBoard(r.Context(), newBoard, u); moveTo == nil {
			apiError(w, http.StatusForbidden, "Forbidden")
			return
		}
		if !validID(newList) || s.db.Collection("lists").FindOne(r.Context(), bson.M{"_id": eq(newList), "boardId": moveTo.ID, "archived": false}).Err() != nil {
			apiError(w, http.StatusNotFound, "Destination list not found or does not belong to destination board")
			return
		}
		if !validID(newSwimlane) || s.db.Collection("swimlanes").FindOne(r.Context(), bson.M{"_id": eq(newSwimlane), "boardId": moveTo.ID, "archived": false}).Err() != nil {
			apiError(w, http.StatusNotFound, "Destination swimlane not found or does not belong to destination board")
			return
		}
		if s.refuseInList(r.Context(), moveTo, newList, u, "moveCard", "rest:card-move-into") {
			apiError(w, http.StatusForbidden, "Forbidden")
			return
		}
	}
	reason, _ := req["moveReason"].(string)
	reason = strings.TrimSpace(reason)
	if len(reason) > 4096 || strings.ContainsRune(reason, 0) {
		apiError(w, http.StatusBadRequest, "Invalid move reason")
		return
	}
	destinationList, hasList := req["listId"].(string)
	swimlaneID, hasSwimlane := req["swimlaneId"].(string)
	if moveTo != nil {
		hasList, hasSwimlane = false, false
	}
	if hasList || hasSwimlane {
		list, lane := c.ListID, c.SwimlaneID
		if hasList {
			list = destinationList
		}
		if hasSwimlane {
			lane = swimlaneID
		}
		for coll, id := range map[string]string{"lists": list, "swimlanes": lane} {
			if !validID(id) || s.db.Collection(coll).FindOne(ctx, bson.M{"_id": eq(id), "boardId": b.ID}).Err() != nil {
				apiError(w, http.StatusBadRequest, "Invalid destination "+strings.TrimSuffix(coll, "s"))
				return
			}
		}
		if s.refuseInList(ctx, b, c.ListID, u, "moveCard", "list-locked:move-out") ||
			c.ListID != list && s.refuseInList(ctx, b, list, u, "moveCard", "list-locked:move-into") {
			apiError(w, http.StatusForbidden, "Forbidden")
			return
		}
		set["listId"], set["swimlaneId"], set["lastMoveReason"] = list, lane, reason
		if list != c.ListID {
			set["listEnteredAt"] = time.Now().UTC()
		}
	}
	if moveTo != nil {
		proposed := maps.Clone(raw)
		maps.Copy(proposed, set)
		for field := range unset {
			delete(proposed, field)
		}
		moveFields, err := s.crossBoardMoveFields(ctx, u, proposed, b, moveTo, newSwimlane, newList, &reason)
		if err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for field, value := range moveFields {
			set[field] = value
			delete(unset, field)
		}
	}
	update := bson.M{"$set": set}
	if len(unset) > 0 {
		update["$unset"] = unset
	}
	guard := restRevisionScope(raw, set)
	for field := range unset {
		if _, exists := raw[field]; !exists {
			guard[field] = bson.M{"$exists": false}
		}
	}
	var saved bson.M
	err = cards.FindOneAndUpdate(ctx, guard, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&saved)
	if errors.Is(err, mongo.ErrNoDocuments) {
		apiError(w, http.StatusPreconditionFailed, "Revision no longer matches")
		return
	}
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.recordEntityUpdate(ctx, u.ID, "card", raw, saved, update)
	if ctx.Value(bulkCardFieldsKey{}) != nil {
		s.activity(ctx, u.ID, "editCard", bson.M{"boardId": b.ID, "cardId": c.ID, "listId": saved["listId"], "swimlaneId": saved["swimlaneId"]}) // document, not a filter
	}
	for _, kind := range cardDateKinds {
		if value, changed := set[kind.Field]; changed || unset[kind.Field] != nil {
			s.cardDateActivity(ctx, u, raw, kind.Field, value)
		}
	}
	if list, lane := docString(saved, "listId"), docString(saved, "swimlaneId"); moveTo == nil && (list != c.ListID || lane != c.SwimlaneID) {
		s.activity(ctx, u.ID, "moveCard", bson.M{"boardId": b.ID, "cardId": c.ID, "cardTitle": c.Title,
			"oldListId": c.ListID, "listId": list, "listName": s.titleOfID(ctx, "lists", list),
			"oldSwimlaneId": c.SwimlaneID, "swimlaneId": lane, "swimlaneName": s.titleOfID(ctx, "swimlanes", lane),
			"moveReason": reason})
	}
	s.cardTextActivities(r.Context(), u, c, set)
	if moveTo != nil {
		originalPlacement := maps.Clone(raw)
		originalPlacement["title"] = saved["title"]
		s.finishCrossBoardMove(ctx, u, originalPlacement, b, moveTo, newSwimlane, newList, reason)
		s.hub.publishFrom(moveTo.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]string{"_id": c.ID})
}

func (s *Server) apiDeleteCard(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	cardID, listID := r.PathValue("card"), r.PathValue("list")
	notFound := func() {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Card not found"})
	}
	if !validID(cardID) || !validID(listID) {
		notFound()
		return
	}
	c := new(Card)
	scope := bson.M{"_id": eq(cardID), "boardId": b.ID, "listId": eq(listID), "deletedAt": nil}
	if err := s.db.Collection("cards").FindOne(r.Context(), scope).Decode(c); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			notFound()
		} else {
			apiError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	// A list that refuses the caller's role refuses the API too.
	if s.refuseInList(r.Context(), b, c.ListID, u, "write", "rest:card-delete") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if err := s.DeleteCard(r.Context(), b, u, c); errors.Is(err, errCardGone) {
		notFound()
		return
	} else if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]string{"_id": c.ID})
}
