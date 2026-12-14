package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Labels, board members with roles, card members, dates and bulk cards - WeKan's
// REST API as tests/playwright/specs/17-rest-api.e2e.js runs it.
func (s *Server) apiMemberRoutes(m *http.ServeMux) {
	m.HandleFunc("PUT /api/boards/{board}/labels", s.api(s.apiAddLabel))
	m.HandleFunc("DELETE /api/boards/{board}/labels/{label}", s.api(s.apiDeleteLabel))
	m.HandleFunc("POST /api/boards/{board}/cards/labels", s.api(s.apiBulkLabels))
	m.HandleFunc("POST /b/{board}/selection/labels", s.page(s.apiBulkLabels))
	m.HandleFunc("POST /b/{board}/selection/members", s.page(s.bulkCardMembers))
	m.HandleFunc("POST /api/boards/{board}/members/{user}/{action}", s.api(s.apiBoardMember))
	m.HandleFunc("POST /api/boards/{board}/members/{member}", s.api(s.apiMemberPermission))
	m.HandleFunc("POST /api/boards/{board}/lists/{list}/cards/{card}/members/{user}", s.api(s.apiCardMember("members", true)))
	m.HandleFunc("DELETE /api/boards/{board}/lists/{list}/cards/{card}/members/{user}", s.api(s.apiCardMember("members", false)))
	m.HandleFunc("POST /api/boards/{board}/lists/{list}/cards/{card}/assignees/{user}", s.api(s.apiCardMember("assignees", true)))
	m.HandleFunc("DELETE /api/boards/{board}/lists/{list}/cards/{card}/assignees/{user}", s.api(s.apiCardMember("assignees", false)))
}

// idList is a members or assignees value as WeKan takes it: an array of ids, one
// id, or "" / null for none - always stored as an array, never null (#3697, #2875).
func idList(v any) ([]string, error) {
	switch x := v.(type) {
	case nil:
		return []string{}, nil
	case string:
		if x == "" {
			return []string{}, nil
		}
		if !validID(x) {
			return nil, fmt.Errorf("%q is no id", x)
		}
		return []string{x}, nil
	case []any:
		out := make([]string, 0, len(x))
		seen := map[string]bool{}
		for _, e := range x {
			id, ok := e.(string)
			if !ok || !validID(id) {
				return nil, errors.New("ids are strings")
			}
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
		return out, nil
	}
	return nil, errors.New("ids are an array, one id, or empty")
}

var dateFields = []string{"dueAt", "startAt", "endAt", "receivedAt"}

// cardFields are the editable fields of a card in a request: what to $set and
// what to $unset. A date of "" or null clears it (#5846).
func cardFields(req map[string]any) (bson.M, bson.M, error) {
	set, unset := bson.M{}, bson.M{}
	if v, ok := req["title"]; ok {
		t, ok := v.(string)
		t = strings.TrimSpace(t)
		if !ok || len(t) > 1000 {
			return nil, nil, errors.New("invalid card title")
		}
		set["title"] = t
	}
	if v, ok := req["description"]; ok {
		d, isString := v.(string)
		if !isString && v != nil {
			return nil, nil, errors.New("a description is text")
		}
		set["description"] = d
	}
	for _, f := range []string{"members", "assignees"} {
		if v, ok := req[f]; ok {
			ids, err := idList(v)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", f, err)
			}
			set[f] = ids
		}
	}
	if v, ok := req["dueComplete"]; ok { // WeKan: String(v).toLowerCase() === 'true'
		set["dueComplete"] = strings.EqualFold(fmt.Sprint(v), "true")
	}
	if v, ok := req["stickers"]; ok && v != nil && v != "" {
		st, err := stickersFrom(v)
		if err != nil {
			return nil, nil, err
		}
		set["stickers"] = st
	}
	if v, ok := req["locations"]; ok && v != nil && v != "" {
		loc, err := locationsFrom(v)
		if err != nil {
			return nil, nil, err
		}
		set["locations"] = loc
	}
	for _, f := range dateFields {
		v, ok := req[f]
		if !ok {
			continue
		}
		str, isString := v.(string)
		switch {
		case v == nil || (isString && str == ""):
			unset[f] = ""
		case isString:
			t, err := time.Parse(time.RFC3339Nano, str)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: not a date", f)
			}
			set[f] = t.UTC()
		default:
			return nil, nil, fmt.Errorf("%s: not a date", f)
		}
	}
	return set, unset, nil
}

// parentError is a refused parentId: WeKan's NotFound (404) or Forbidden (403).
type parentError struct {
	code   string
	status int
}

func (e *parentError) Error() string { return e.code }

// setParent puts a REST body's parentId into set, when its card is on a board
// the caller may see (WeKan's server/lib/visibleBoardIds.js
// assertParentCardIsVisible). Naming another is an attempt: the UI offers only
// visible parents, so it is recorded as ParentBleed.
func (s *Server) setParent(r *http.Request, u *User, req map[string]any, set bson.M) error {
	v, ok := req["parentId"]
	if !ok || v == nil || v == "" {
		return nil
	}
	id, isString := v.(string)
	if !isString {
		return &parentError{"Invalid parentId", http.StatusBadRequest}
	}
	if !validID(id) {
		return &parentError{"NotFound", http.StatusNotFound}
	}
	var parent Card
	if s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id)}).Decode(&parent) != nil {
		return &parentError{"NotFound", http.StatusNotFound}
	}
	if _, err := s.boardFor(r.Context(), parent.BoardID, u); err != nil {
		s.recordSecurity(r, securityEvent{Key: "authz.parent", Action: "blocked", Source: "parentId", UserID: u.ID,
			Detail: "A card on a board the user cannot see was named as a parent."})
		return &parentError{"Forbidden", http.StatusForbidden}
	}
	set["parentId"] = id
	return nil
}

// jsonArray is a REST array field: an array, or (sent form-encoded) its JSON text.
func jsonArray(v any, name string) ([]any, error) {
	if str, ok := v.(string); ok {
		var arr []any
		if err := json.Unmarshal([]byte(str), &arr); err != nil {
			return nil, fmt.Errorf("%s: not an array", name)
		}
		v = arr
	}
	arr, ok := v.([]any)
	if !ok || len(arr) > 100 {
		return nil, fmt.Errorf("%s: an array of at most 100", name)
	}
	return arr, nil
}

func shortString(v any, max int) (string, bool) {
	if v == nil {
		return "", true
	}
	s, ok := v.(string)
	return s, ok && len(s) <= max
}

// stickersFrom: WeKan's stickers.$ schema - icon, name, highlight underline or
// round, position.
func stickersFrom(v any) ([]bson.M, error) {
	arr, err := jsonArray(v, "stickers")
	if err != nil {
		return nil, err
	}
	out := make([]bson.M, 0, len(arr))
	for i, e := range arr {
		m, ok := e.(map[string]any)
		icon, ok1 := shortString(m["icon"], 100)
		name, ok2 := shortString(m["name"], 1000)
		hl, ok3 := shortString(m["highlight"], 20)
		if !ok || !ok1 || !ok2 || !ok3 || (hl != "" && hl != "underline" && hl != "round") {
			return nil, errors.New("stickers: {icon, name, highlight underline or round}")
		}
		st := bson.M{"icon": icon, "name": name, "position": i}
		if p, isNum := m["position"].(float64); isNum {
			st["position"] = p
		}
		if hl != "" {
			st["highlight"] = hl
		}
		out = append(out, st)
	}
	return out, nil
}

// locationsFrom: WeKan's locations - each with an _id, name, address and
// numeric coordinates.
func locationsFrom(v any) ([]bson.M, error) {
	arr, err := jsonArray(v, "locations")
	if err != nil {
		return nil, err
	}
	out := make([]bson.M, 0, len(arr))
	for _, e := range arr {
		m, ok := e.(map[string]any)
		name, ok1 := shortString(m["name"], 1000)
		addr, ok2 := shortString(m["address"], 1000)
		id, ok3 := shortString(m["_id"], 64)
		if !ok || !ok1 || !ok2 || !ok3 || (id != "" && !validID(id)) {
			return nil, errors.New("locations: {name, address, latitude, longitude}")
		}
		if id == "" {
			id = randomID()
		}
		loc := bson.M{"_id": id, "name": name, "address": addr} // inserted, not a filter
		for _, k := range []string{"latitude", "longitude"} {
			switch c := m[k].(type) {
			case nil:
			case float64:
				loc[k] = c
			case string:
				if c == "" {
					continue
				}
				f, err := strconv.ParseFloat(c, 64)
				if err != nil {
					return nil, fmt.Errorf("locations: %s is a number", k)
				}
				loc[k] = f
			default:
				return nil, fmt.Errorf("locations: %s is a number", k)
			}
		}
		out = append(out, loc)
	}
	return out, nil
}

// addCardFrom adds a card from a REST body: the author is the caller
// (GHSA-6jr3-42jf-vhm5), members and assignees are arrays, dates are dates.
func (s *Server) addCardFrom(r *http.Request, b *Board, u *User, listID, swimlaneID string, req map[string]any) (string, error) {
	title, _ := req["title"].(string)
	set, _, err := cardFields(req)
	if err != nil {
		return "", err
	}
	if err := s.setParent(r, u, req, set); err != nil {
		return "", err
	}
	c, err := s.AddCard(r.Context(), b, u, listID, swimlaneID, title)
	if err != nil {
		return "", err
	}
	delete(set, "title")
	if _, ok := set["parentId"]; !ok {
		set["parentId"] = ""
	}
	if len(set) > 0 {
		if _, err := s.db.Collection("cards").UpdateOne(r.Context(), bson.M{"_id": c.ID}, bson.M{"$set": set}); err != nil {
			return "", err
		}
	}
	return c.ID, nil
}

func (s *Server) apiBulkAddCards(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	if s.refuseInList(r.Context(), b, r.PathValue("list"), u, "write", "rest:card-bulk-add") {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	var req struct {
		SwimlaneID any   `json:"swimlaneId"`
		Cards      []any `json:"cards"`
	}
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Cards) == 0 || len(req.Cards) > 500 {
		apiError(w, http.StatusBadRequest, "1 to 500 cards")
		return
	}
	ids := make([]map[string]any, 0, len(req.Cards))
	for i, input := range req.Cards {
		c, ok := input.(map[string]any)
		if !ok {
			ids = append(ids, map[string]any{"index": i, "error": "card must be an object"})
			continue
		}
		lane := c["swimlaneId"]
		switch lane {
		case nil, "", false, float64(0):
			lane = req.SwimlaneID
		}
		if lane == nil || lane == "" {
			ids = append(ids, map[string]any{"index": i, "error": "swimlaneId is required"})
			continue
		}
		swimlane, ok := lane.(string)
		if !ok || !validID(swimlane) {
			ids = append(ids, map[string]any{"index": i, "error": "swimlaneId does not belong to this board."})
			continue
		}
		err := s.db.Collection("swimlanes").FindOne(r.Context(), bson.M{"_id": eq(swimlane), "boardId": b.ID}).Err()
		if errors.Is(err, mongo.ErrNoDocuments) {
			ids = append(ids, map[string]any{"index": i, "error": "swimlaneId does not belong to this board."})
			continue
		}
		if err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		id, err := s.addCardFrom(r, b, u, r.PathValue("list"), swimlane, c)
		if err != nil {
			var parent *parentError
			message := err.Error()
			if errors.As(err, &parent) {
				message = parent.code
			}
			ids = append(ids, map[string]any{"index": i, "error": message})
			continue
		}
		ids = append(ids, map[string]any{"index": i, "_id": id})
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, ids) // WeKan's shape: {index, _id} or {index, error} per card
}

var labelColors = map[string]bool{"white": true, "green": true, "yellow": true, "orange": true, "red": true, "purple": true,
	"blue": true, "sky": true, "lime": true, "pink": true, "black": true, "silver": true, "peachpuff": true, "crimson": true,
	"plum": true, "darkgreen": true, "slateblue": true, "magenta": true, "gold": true, "navy": true, "gray": true,
	"saddlebrown": true, "paleturquoise": true, "mistyrose": true, "indigo": true}

// apiAddLabel: only a board admin adds a label (#5819); the answer is its id.
func (s *Server) apiAddLabel(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	if !b.AdminOf(u.ID) {
		apiError(w, http.StatusForbidden, "only a board admin adds labels")
		return
	}
	var req struct {
		Label struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		} `json:"label"`
	}
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(req.Label.Name)
	if len(name) > 200 || !labelColors[req.Label.Color] {
		apiError(w, http.StatusBadRequest, "a label needs one of WeKan's colors")
		return
	}
	for _, l := range b.Labels {
		if l.Name == name && l.Color == req.Label.Color {
			writeJSON(w, http.StatusOK, l.ID)
			return
		}
	}
	l := Label{ID: randomString(idAlphabet, 6), Name: name, Color: req.Label.Color}
	if _, err := s.db.Collection("boards").UpdateOne(r.Context(), bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"labels": l}}); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, l.ID)
}

// apiBulkLabels adds and removes labels on many cards: a merge, never a
// replacement, and only labels of the board (#5819).
func (s *Server) apiBulkLabels(w http.ResponseWriter, r *http.Request, u *User) {
	s.bulkCardSelection(w, r, u, false)
}

func (s *Server) bulkCardMembers(w http.ResponseWriter, r *http.Request, u *User) {
	s.bulkCardSelection(w, r, u, true)
}

func (s *Server) bulkCardSelection(w http.ResponseWriter, r *http.Request, u *User, members bool) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	var req struct {
		CardIDs         []string `json:"cardIds"`
		AddLabelIDs     []string `json:"addLabelIds"`
		RemoveLabelIDs  []string `json:"removeLabelIds"`
		AddMemberIDs    []string `json:"addMemberIds"`
		RemoveMemberIDs []string `json:"removeMemberIds"`
	}
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.CardIDs) == 0 || len(req.CardIDs) > 500 {
		apiError(w, http.StatusBadRequest, "1 to 500 cards")
		return
	}
	field, add, remove := "labelIds", req.AddLabelIDs, req.RemoveLabelIDs
	if members {
		field, add, remove = "members", req.AddMemberIDs, req.RemoveMemberIDs
		for _, id := range add {
			if !validID(id) || !b.MemberOf(id) {
				apiError(w, http.StatusBadRequest, "An added user is not an active member of this board")
				return
			}
		}
		for _, id := range remove {
			if !validID(id) {
				apiError(w, http.StatusBadRequest, "Invalid member ID")
				return
			}
		}
	} else {
		for _, id := range append(slices.Clone(add), remove...) {
			if !slices.ContainsFunc(b.Labels, func(label Label) bool { return label.ID == id }) {
				apiError(w, http.StatusBadRequest, fmt.Sprintf("label %q is not on this board", id))
				return
			}
		}
	}
	in, ok := inIDs(req.CardIDs)
	if !ok {
		apiError(w, http.StatusBadRequest, "no such card on this board")
		return
	}
	filter := bson.M{"boardId": b.ID, "_id": in, "archived": bson.M{"$ne": true}, "deletedAt": nil}
	cards := s.db.Collection("cards")
	cur, err := cards.Find(r.Context(), filter)
	if err != nil {
		apiError(w, http.StatusInternalServerError, "Could not read selected cards")
		return
	}
	var selected []Card
	if err := cur.All(r.Context(), &selected); err != nil {
		apiError(w, http.StatusInternalServerError, "Could not read selected cards")
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/") && len(selected) != len(req.CardIDs) {
		apiError(w, http.StatusBadRequest, "a card is not on this board")
		return
	}
	for _, c := range selected {
		if s.refuseInList(r.Context(), b, c.ListID, u, "write", "rest:card-bulk-labels") {
			apiError(w, http.StatusForbidden, "Forbidden")
			return
		}
	}
	if len(remove) > 0 {
		if _, err := cards.UpdateMany(r.Context(), filter, bson.M{"$pullAll": bson.M{field: remove}}); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if len(add) > 0 {
		if _, err := cards.UpdateMany(r.Context(), filter, bson.M{"$addToSet": bson.M{field: bson.M{"$each": add}}}); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	updated := make([]bson.M, 0, len(req.CardIDs))
	notFound := make([]string, 0)
	result, err := cards.Find(r.Context(), filter, options.Find().SetProjection(bson.M{field: 1}))
	if err != nil {
		apiError(w, http.StatusInternalServerError, "Could not read updated cards")
		return
	}
	var saved []Card
	if err := result.All(r.Context(), &saved); err != nil {
		apiError(w, http.StatusInternalServerError, "Could not read updated cards")
		return
	}
	byID := make(map[string][]string, len(saved))
	for _, card := range saved {
		values := card.LabelIDs
		if members {
			values = card.Members
		}
		byID[card.ID] = append([]string{}, values...)
	}
	for _, id := range req.CardIDs {
		if values, ok := byID[id]; ok {
			updated = append(updated, bson.M{"_id": id, field: values}) // document, not a filter
		} else {
			notFound = append(notFound, id)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"cardIds": req.CardIDs, "updated": updated, "notFound": notFound})
}

// roles are WeKan's board roles and the member flags each sets.
// roleFlags is WeKan's boardMemberRoleToFlags: a role's name, in any case,
// as the member's flags; ok false for a name that is no role.
func roleFlags(role string) (Member, bool) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "normal", "member":
		return Member{}, true
	case "admin":
		return Member{IsAdmin: true}, true
	case "nocomments":
		return Member{IsNoComments: true}, true
	case "comment", "commentonly":
		return Member{IsCommentOnly: true}, true
	case "worker":
		return Member{IsWorker: true}, true
	case "normalassignedonly":
		return Member{IsNormalAssignedOnly: true}, true
	case "commentassignedonly":
		return Member{IsCommentAssignedOnly: true}, true
	case "readonly":
		return Member{IsReadOnly: true}, true
	case "readassignedonly":
		return Member{IsReadAssignedOnly: true}, true
	}
	return Member{}, false
}

// memberFlags is a body's role, or - without one - its eight flags, as WeKan reads them.
func memberFlags(req map[string]any) (Member, error) {
	if v, ok := req["role"]; ok {
		name, _ := v.(string)
		m, ok := roleFlags(name)
		if !ok {
			return m, fmt.Errorf("invalid role: %v", v)
		}
		return m, nil
	}
	return Member{IsAdmin: isTrue(req["isAdmin"]), IsNoComments: isTrue(req["isNoComments"]), IsCommentOnly: isTrue(req["isCommentOnly"]),
		IsWorker: isTrue(req["isWorker"]), IsNormalAssignedOnly: isTrue(req["isNormalAssignedOnly"]),
		IsCommentAssignedOnly: isTrue(req["isCommentAssignedOnly"]), IsReadOnly: isTrue(req["isReadOnly"]),
		IsReadAssignedOnly: isTrue(req["isReadAssignedOnly"])}, nil
}

// apiMemberPermission is WeKan's POST /api/boards/:boardId/members/:memberId: a
// board admin or a site admin sets a member's role; nobody changes their own
// admin flag that way.
func (s *Server) apiMemberPermission(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil && !u.IsAdmin {
		apiError(w, http.StatusForbidden, "Only a board admin can change member permissions")
		return
	}
	if err != nil {
		var any Board
		if !validID(r.PathValue("board")) || s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(r.PathValue("board"))}).Decode(&any) != nil {
			apiError(w, http.StatusNotFound, "Board not found")
			return
		}
		b = &any
	}
	if !b.AdminOf(u.ID) && !u.IsAdmin {
		apiError(w, http.StatusForbidden, "Only a board admin can change member permissions")
		return
	}
	var req map[string]any
	_ = decodeJSON(r, &req)
	flags, err := memberFlags(req)
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	id := r.PathValue("member")
	at := -1
	for i, m := range b.Members {
		if m.UserID == id {
			at = i
		}
	}
	if at < 0 {
		apiError(w, http.StatusNotFound, "no such member of this board")
		return
	}
	m := b.Members[at]
	if id == u.ID {
		flags.IsAdmin = m.IsAdmin
	}
	flags.UserID, flags.IsActive = m.UserID, m.IsActive
	b.Members[at] = flags
	if _, err := s.db.Collection("boards").UpdateOne(r.Context(), bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"members": b.Members}}); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, 1) // WeKan answers the number of boards changed
}

// apiBoardMember adds a user to the board with a role, or removes them - only a
// board admin (#5998). Removing keeps the entry with isActive false, as WeKan does.
func (s *Server) apiBoardMember(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	if !b.AdminOf(u.ID) && !u.IsAdmin {
		apiError(w, http.StatusForbidden, "only a board admin adds members")
		return
	}
	action := r.PathValue("action")
	var req map[string]any
	_ = decodeJSON(r, &req)
	// HashBleed sibling: WeKan answered any other body action with the whole user
	// document, password hash included. The action must be the route's own verb.
	if bodyAction, _ := req["action"].(string); (action == "add" || action == "remove") && bodyAction != action {
		apiError(w, http.StatusBadRequest, `action must be "`+action+`"`)
		return
	}
	role, err := memberFlags(req)
	if action != "add" && action != "remove" || err != nil {
		apiError(w, http.StatusBadRequest, "action add or remove, and one of WeKan's roles")
		return
	}
	userID := r.PathValue("user")
	var target User
	if !validID(userID) || s.db.Collection("users").FindOne(r.Context(), bson.M{"_id": eq(userID)}).Decode(&target) != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "User not found"})
		return
	}
	if action == "add" && target.LoginDisabled {
		apiError(w, http.StatusBadRequest, "a disabled user cannot be added (#1894)")
		return
	}
	current := b.member(target.ID)
	if action == "remove" && current == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Member not found"})
		return
	}
	if action == "add" && current != nil {
		writeJSON(w, http.StatusOK, map[string]string{"_id": b.ID})
		return
	}
	role.UserID, role.IsActive = target.ID, action == "add"
	if action == "remove" {
		role = Member{UserID: target.ID}
	}
	if current != nil && current.IsAdmin && !slices.ContainsFunc(b.Members, func(m Member) bool {
		return m.UserID != target.ID && m.IsAdmin && m.IsActive
	}) {
		apiError(w, http.StatusConflict, "The last board admin cannot be removed")
		return
	}
	ctx := r.Context()
	var snapshot struct {
		Members bson.A `bson:"members"`
	}
	if err := s.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID},
		options.FindOne().SetProjection(bson.M{"members": 1})).Decode(&snapshot); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var fresh []Member
	raw, err := bson.Marshal(snapshot)
	if err == nil {
		var typed struct{ Members []Member }
		err = bson.Unmarshal(raw, &typed)
		fresh = typed.Members
	}
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !reflect.DeepEqual(fresh, b.Members) {
		apiError(w, http.StatusConflict, "Board membership changed")
		return
	}
	members := slices.Clone(snapshot.Members)
	index := slices.IndexFunc(b.Members, func(m Member) bool { return m.UserID == target.ID })
	if index < 0 {
		members = append(members, role)
	} else if action == "remove" {
		entry, _ := members[index].(bson.D)
		member := docMap(entry)
		member["isActive"], member["isAdmin"] = false, false
		members[index] = member
	} else {
		members[index] = role
	}
	result, err := s.db.Collection("boards").UpdateOne(ctx,
		bson.M{"_id": b.ID, "members": bson.M{"$eq": snapshot.Members}},
		bson.M{"$set": bson.M{"members": members}})
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if result.MatchedCount == 0 {
		apiError(w, http.StatusConflict, "Board membership changed")
		return
	}
	if b.MemberOf(target.ID) != role.IsActive {
		kind := "removeBoardMember"
		if role.IsActive {
			kind = "addBoardMember"
		}
		s.activity(r.Context(), u.ID, kind, bson.M{"boardId": b.ID, "memberId": target.ID})
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]string{"_id": b.ID})
}

// apiCardMember adds or removes a card member - only an active member of the
// board (#5998).
// apiCardMember adds or removes a card's member or assignee (field): only an
// active member of the board is added; a stale id is still removed.
func (s *Server) apiCardMember(field string, add bool) apiHandler {
	return func(w http.ResponseWriter, r *http.Request, u *User) {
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
		var c Card
		if err := s.db.Collection("cards").FindOne(ctx, scope).Decode(&c); err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				notFound()
			} else {
				apiError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		if s.refuseInList(r.Context(), b, c.ListID, u, "write", "rest:card-"+field) {
			apiError(w, http.StatusForbidden, "Forbidden")
			return
		}
		userID := r.PathValue("user")
		update := bson.M{"$pull": bson.M{field: userID}}
		if add {
			if !validID(userID) || !b.MemberOf(userID) || s.db.Collection("users").FindOne(ctx,
				bson.M{"_id": eq(userID), "loginDisabled": bson.M{"$ne": true}}).Err() != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "userId is not an active member of this board"})
				return
			}
			update = bson.M{"$addToSet": bson.M{field: userID}}
		}
		result, err := s.cardsUpdateOne(ctx, u.ID, scope, update)
		if err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if result.MatchedCount == 0 {
			notFound()
			return
		}
		if result.ModifiedCount > 0 {
			noun, key := "Member", "memberId"
			if field == "assignees" {
				noun, key = "Assignee", "assigneeId"
			}
			kind := "unjoin" + noun
			if add {
				kind = "join" + noun
			}
			var target struct{ Username string }
			_ = s.db.Collection("users").FindOne(r.Context(), bson.M{"_id": eq(userID)}).Decode(&target)
			s.activity(r.Context(), u.ID, kind, bson.M{"boardId": b.ID, "cardId": c.ID, "listId": c.ListID,
				"swimlaneId": c.SwimlaneID, key: userID, "username": target.Username})
		}
		var now Card
		_ = s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": c.ID}).Decode(&now)
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		writeJSON(w, http.StatusOK, map[string]any{"_id": c.ID, "members": nonNil(now.Members), "assignees": nonNil(now.Assignees)})
	}
}

// labelPalette is WeKan's label colors in its order, for the color picker.
var labelPalette = []string{"green", "yellow", "orange", "red", "purple", "blue", "sky", "lime", "pink", "black", "silver",
	"peachpuff", "crimson", "plum", "darkgreen", "slateblue", "magenta", "gold", "navy", "gray", "saddlebrown",
	"paleturquoise", "mistyrose", "indigo"}

// cardLabel is a board label as a card's labels pop-over shows it.
type cardLabel struct {
	Label
	Selected bool
}

func cardLabels(b *Board, c *Card) []cardLabel {
	out := make([]cardLabel, 0, len(b.Labels))
	for _, l := range b.Labels {
		out = append(out, cardLabel{Label: l, Selected: slices.Contains(c.LabelIDs, l.ID)})
	}
	return out
}

// toggleCardLabelPage is cardLabelsPopup's click: a label of the board on the
// card or off it, by whoever may change the card.
func (s *Server) toggleCardLabelPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	id, label := r.PathValue("card"), r.PathValue("label")
	var raw bson.M
	var c Card
	ctx := r.Context()
	if !validID(id) || s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&raw) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	encoded, err := bson.Marshal(raw)
	if err != nil || bson.Unmarshal(encoded, &c) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", &c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	viewBoard := b
	if c.Type == "cardType-linkedCard" {
		target, _, source := s.flowCardSource(ctx, &c, raw, u)
		if target == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if !source.WritableIn(ctx, s, u, "write", target) {
			http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
			return
		}
		c, b = *target, source
	}
	labelIndex := slices.IndexFunc(b.Labels, func(l Label) bool { return l.ID == label })
	if labelIndex < 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	update, kind := bson.M{"$addToSet": bson.M{"labelIds": label}}, "addedLabel"
	if slices.Contains(c.LabelIDs, label) {
		update, kind = bson.M{"$pull": bson.M{"labelIds": label}}, "removedLabel"
	}
	if _, err := s.cardsUpdateOne(r.Context(), u.ID, bson.M{"_id": c.ID}, update); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	name := b.Labels[labelIndex].Name
	if name == "" {
		name = b.Labels[labelIndex].Color
	}
	s.activity(r.Context(), u.ID, kind, bson.M{"boardId": b.ID, "cardId": c.ID, "labelId": label, "labelName": name, "listId": c.ListID, "swimlaneId": c.SwimlaneID})
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	if viewBoard.ID != b.ID {
		s.hub.publishFrom(viewBoard.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	http.Redirect(w, r, "/b/"+viewBoard.ID+"/"+viewBoard.Slug+"/"+id, http.StatusSeeOther)
}

// createLabelPage is WeKan's createLabelPopup: a board admin adds a label
// (#5819) - a name and one of WeKan's colors - and is back on the card.
func (s *Server) createLabelPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil || !b.AdminOf(u.ID) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	name, color := strings.TrimSpace(r.FormValue("name")), r.FormValue("color")
	if color == "" {
		color = "green"
	}
	if len(name) > 200 || !labelColors[color] {
		http.Error(w, "a label needs one of WeKan's colors", http.StatusBadRequest)
		return
	}
	if !slices.ContainsFunc(b.Labels, func(l Label) bool { return l.Name == name && l.Color == color }) {
		l := Label{ID: randomString(idAlphabet, 6), Name: name, Color: color}
		if _, err := s.db.Collection("boards").UpdateOne(r.Context(), bson.M{"_id": b.ID}, bson.M{"$push": bson.M{"labels": l}}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	back := "/b/" + b.ID + "/" + b.Slug
	if card := r.FormValue("card"); validID(card) {
		back += "/" + card
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
