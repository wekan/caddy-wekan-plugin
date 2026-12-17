package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Who may make a board, and how open it may be, as Node.js WeKan's
// server/lib/boardCreationGuard.js and Admin Panel's table visibility
// settings decide it, on every path that makes one: the page, REST, an
// import or a copy, and WeKan's createBoardWithInitialSwimlanes.

// errBoardCreation is WeKan's: "Board creation is restricted to admins."
var errBoardCreation = errors.New("Board creation is restricted to admins.")

// tableSetting is one of Admin Panel's tableVisibilityModeSettings switches.
func (s *Server) tableSetting(ctx context.Context, id string) bool {
	var doc struct {
		On bool `bson:"booleanValue"`
	}
	_ = s.db.Collection("tableVisibilityModeSettings").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&doc)
	return doc.On
}

// mayCreateBoard is WeKan's assertMayCreateBoard (CreateBleed): while Admin
// Panel lets only admins make boards, anybody else may make only a template
// board; a refusal is recorded - never blocking the account.
func (s *Server) mayCreateBoard(ctx context.Context, u *User, typ, source string) error {
	if typ == "" {
		typ = "board"
	}
	if !s.tableSetting(ctx, "tableVisibilityMode-boardCreationAdminOnly") || u.IsAdmin || typ == "template-board" {
		return nil
	}
	s.recordSecurityCtx(ctx, securityEvent{Key: "authz.board-creation", Action: "blocked", Source: source, UserID: u.ID,
		Detail: "Board creation refused: only admins may create boards (type " + typ + ")."})
	return errBoardCreation
}

// boardPermission is the visibility a new board gets: what was asked, but
// private while Admin Panel allows only private boards - and an open one
// asked for then is recorded (VisibilityBleed).
func (s *Server) boardPermission(ctx context.Context, requested, source string) string {
	if requested == "" {
		requested = "private"
	}
	if !s.tableSetting(ctx, "tableVisibilityMode-allowPrivateOnly") {
		return requested
	}
	if requested == "public" || requested == "instance" {
		s.recordSecurityCtx(ctx, securityEvent{Key: "authz.board-visibility", Action: "blocked", Source: source,
			Detail: "Public board creation overridden by private-only policy."})
	}
	return "private"
}

func (s *Server) methodEnsureTemplatesBoard(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	s.templateBoardMu.Lock()
	defer s.templateBoardMu.Unlock()
	var current struct {
		Profile struct {
			ID string `bson:"templatesBoardId"`
		} `bson:"profile"`
	}
	ctx := r.Context()
	if err := s.db.Collection("users").FindOne(ctx, bson.M{"_id": eq(u.ID)}).Decode(&current); err != nil {
		return nil, err
	}
	if id := current.Profile.ID; id != "" {
		var b Board
		err := s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&b)
		if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
			return nil, err
		}
		if b.Type == "template-container" && !b.Archived && b.AdminOf(u.ID) {
			return id, nil
		}
	}
	tag := languageOf(r, u).Tag
	var lanes []bson.M
	for i, role := range []string{"card", "list", "board"} {
		lanes = append(lanes, bson.M{"role": role, "sort": i + 1, "type": "template-container", "title": tr(tag, role+"-templates-swimlane")})
	}
	data, err := json.Marshal(bson.M{"title": tr(tag, "templates"), "type": "template-container", "permission": "private", "swimlanes": lanes})
	if err != nil {
		return nil, err
	}
	return s.methodCreateBoardWithInitialSwimlanes(r, u, []json.RawMessage{data})
}

// methodCreateBoardWithInitialSwimlanes is WeKan's createBoardWithInitialSwimlanes:
// a board - its title, slug, visibility and type - with the swimlanes given,
// for whoever may make one.
func (s *Server) methodCreateBoardWithInitialSwimlanes(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	var p struct {
		Title      string `json:"title"`
		Slug       string `json:"slug"`
		Permission string `json:"permission"`
		Type       string `json:"type"`
		Swimlanes  []struct {
			Title string   `json:"title"`
			Role  string   `json:"role"`
			Sort  *float64 `json:"sort"`
			Type  string   `json:"type"`
		} `json:"swimlanes"`
	}
	if len(args) < 1 || json.Unmarshal(args[0], &p) != nil || strings.TrimSpace(p.Title) == "" || len(p.Title) > 1000 || len(p.Swimlanes) > 100 {
		return nil, &methodError{"Match.Error", "Expected a title and a slug"}
	}
	if p.Type == "" {
		p.Type = "board"
	}
	if p.Type != "board" && p.Type != "template-board" && p.Type != "template-container" {
		return nil, &methodError{"Match.Error", "Unknown board type"}
	}
	ctx := r.Context()
	if err := s.mayCreateBoard(ctx, u, p.Type, "createBoardWithInitialSwimlanes"); err != nil {
		return nil, &methodError{"not-authorized", err.Error()}
	}
	perm := s.boardPermission(ctx, p.Permission, "createBoardWithInitialSwimlanes")
	if perm != "private" && perm != "public" && perm != "instance" {
		perm = "private"
	}
	b, err := s.insertBoard(ctx, u, strings.TrimSpace(p.Title), p.Type, perm)
	if err != nil {
		return nil, err
	}
	pointers := bson.M{"profile.templatesBoardId": b.ID}
	for i, sw := range p.Swimlanes {
		sort := float64(i)
		if sw.Sort != nil {
			sort = *sw.Sort
		}
		typ := sw.Type
		if typ == "" {
			typ = "swimlane"
		}
		laneID := randomID()
		if p.Type == "template-container" {
			typ = p.Type
			switch sw.Role {
			case "card", "list", "board":
				pointers["profile."+sw.Role+"TemplatesSwimlaneId"] = laneID
			}
		}
		if _, err := s.db.Collection("swimlanes").InsertOne(ctx, bson.M{"_id": laneID, "title": sw.Title, "boardId": b.ID, // inserted, not a filter
			"sort": sort, "type": typ, "archived": false, "createdAt": time.Now().UTC()}); err != nil { // inserted, not a filter
			s.deleteBoardData(context.WithoutCancel(ctx), b.ID)
			return nil, err
		}
	}
	if p.Type == "template-container" {
		update := bson.M{"$set": pointers}
		unset := bson.M{}
		for _, role := range []string{"card", "list", "board"} {
			key := "profile." + role + "TemplatesSwimlaneId"
			if pointers[key] == nil {
				unset[key] = ""
			}
		}
		if len(unset) > 0 {
			update["$unset"] = unset
		}
		result, err := s.db.Collection("users").UpdateOne(ctx, bson.M{"_id": eq(u.ID)}, update)
		if err != nil || result.MatchedCount != 1 {
			s.deleteBoardData(context.WithoutCancel(ctx), b.ID)
			return nil, errors.New("could not register template container")
		}
	}
	s.activity(ctx, u.ID, "createBoard", bson.M{"type": "board", "activityTypeId": b.ID, "boardId": b.ID})
	return b.ID, nil
}

// methodCreateBoardFromCard converts an ordinary card in place, preserving
// its contents and linking it to a new board owned by the caller.
func (s *Server) methodCreateBoardFromCard(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	id, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	var title string
	if len(args) > 2 || (len(args) == 2 && json.Unmarshal(args[1], &title) != nil) {
		return nil, &methodError{"Match.Error", "Expected a title"}
	}
	ctx := r.Context()
	var raw bson.Raw
	if !validID(id) || s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&raw) != nil {
		return nil, &methodError{"not-found", "not-found"}
	}
	var c Card
	if err := bson.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	var b Board
	denied := &methodError{"not-authorized", "not-authorized"}
	if s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(c.BoardID)}).Decode(&b) != nil || !b.Can(u.ID, "write") {
		return nil, denied
	}
	const source = "method:createBoardFromCard"
	filter := bson.M{"_id": eq(id), "boardId": eq(b.ID), "listId": eq(c.ListID), "archived": bson.M{"$ne": true}}
	if b.member(u.ID).AssignedOnly() {
		if !containsString(c.Assignees, u.ID) {
			s.recordSecurity(r, securityEvent{Key: "authz.assigned-card-write", Action: "blocked", Source: source, UserID: u.ID, Detail: "Assigned-only member tried to convert another card."})
			return nil, denied
		}
		filter["assignees"] = eq(u.ID)
	}
	if !b.WritableIn(ctx, s, u, "write", &c) {
		return nil, denied
	}
	if c.Archived {
		return nil, &methodError{"invalid-card", "invalid-card"}
	}
	switch c.Type {
	case "template-card", "cardType-linkedCard", "cardType-linkedBoard":
		return nil, &methodError{"invalid-linked-card", "invalid-linked-card"}
	}
	if raw.Lookup("type").IsZero() {
		filter["type"] = nil
	} else {
		filter["type"] = eq(c.Type)
	}
	if err = s.mayCreateBoard(ctx, u, "board", source); err != nil {
		return nil, denied
	}
	title = strings.TrimSpace(title)
	if title == "" {
		title = strings.TrimSpace(c.Title)
	}
	if title == "" {
		return nil, &methodError{"invalid-title", "invalid-title"}
	}
	visibility := b.Permission
	if visibility != "public" && visibility != "instance" {
		visibility = "private"
	}
	target, err := s.insertColoredBoard(ctx, u, title, "board", s.boardPermission(ctx, visibility, source), b.Color)
	if err != nil {
		return nil, err
	}
	lane := Swimlane{ID: randomID(), Title: tr(languageOf(r, u).Tag, "default"), BoardID: target.ID, Type: "swimlane"}
	// A competing conversion or move must not leave a second board behind.
	linked := false
	defer func() {
		if linked {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = s.db.Collection("swimlanes").DeleteOne(cleanup, bson.M{"_id": lane.ID, "boardId": target.ID})
		_, _ = s.db.Collection("boards").DeleteOne(cleanup, bson.M{"_id": target.ID})
	}()
	if _, err = s.db.Collection("swimlanes").InsertOne(ctx, lane); err != nil {
		return nil, err
	}
	result, err := s.cardsUpdateOne(ctx, u.ID, filter, bson.M{"$set": bson.M{"type": "cardType-linkedBoard", "linkedId": target.ID}})
	if err != nil {
		return nil, err
	}
	if result.MatchedCount != 1 {
		return nil, &methodError{"invalid-card", "Card changed during conversion"}
	}
	linked = true
	s.activity(ctx, u.ID, "createBoard", bson.M{"type": "board", "activityTypeId": target.ID, "boardId": target.ID})
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return target.ID, nil
}

// Resolve the current user's container and lane on every opening of the picker.
func (s *Server) methodCurrentBoardTemplates(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	ctx := r.Context()
	out := []map[string]string{}
	var current struct {
		Profile struct {
			Container string `bson:"templatesBoardId"`
			Lane      string `bson:"boardTemplatesSwimlaneId"`
		} `bson:"profile"`
	}
	if err := s.db.Collection("users").FindOne(ctx, bson.M{"_id": eq(u.ID)}).Decode(&current); err != nil {
		return nil, err
	}
	p := current.Profile
	if !validID(p.Container) || !validID(p.Lane) {
		return out, nil
	}
	var container Board
	err := s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(p.Container)}).Decode(&container)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if container.Archived || container.Type != "template-container" || !container.AdminOf(u.ID) {
		return out, nil
	}
	filter := bson.M{"boardId": eq(p.Container), "swimlaneId": eq(p.Lane), "archived": bson.M{"$ne": true}, "deletedAt": nil, "type": "cardType-linkedBoard"}
	cur, err := s.db.Collection("cards").Find(ctx, filter)
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var card Card
		if err := cur.Decode(&card); err != nil {
			return nil, err
		}
		if !validID(card.LinkedID) {
			continue
		}
		var b Board
		err := s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(card.LinkedID)}).Decode(&b)
		if errors.Is(err, mongo.ErrNoDocuments) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !b.Archived && b.Type == "template-board" && b.AdminOf(u.ID) {
			out = append(out, map[string]string{"id": b.ID, "title": card.Title})
		}
	}
	return out, cur.Err()
}
