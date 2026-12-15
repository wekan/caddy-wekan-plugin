package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// A board changed by something other than Weddy - another program on the
// database, an administrator's mongosh, WeKan's own tests - redraws on the
// pages that have it open, as WeKan's reactive pages do. Weddy's own writes
// announce themselves (hub.publish), keeping the board's stamp as they left
// it; for the rest, each board some page has open is read again every
// boardWatchEvery, one query per board however many pages show it, and
// announced when its document is not what it was.
// The signed-in user's own profile is followed the same way, for that user's
// pages only - a preference changed elsewhere (drag handles, a fold, a
// language) redraws them, as WeKan's reactive user does.
// The page carries the board's stamp as it was drawn (boardStamp), and its
// live connection is told at once when the board is no longer that, so a
// change between drawing the page and connecting is not lost either.

const boardWatchEvery = 2 * time.Second

// boardStamp is the stamp of the board document and of its custom fields
// (what Card Settings and the card details draw of the board, and what
// WeKan's page follows as reactively), "" when there is no board. The fields
// are read in _id order, so the same ones always stamp the same.
func (s *Server) boardStamp(ctx context.Context, id string) string {
	return s.boardStampWithDateFormat(ctx, id, s.siteDateFormat(ctx))
}

func (s *Server) boardStampWithDateFormat(ctx context.Context, id string, date siteDateFormat) string {
	raw, err := s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(id)}).Raw()
	if err != nil {
		return ""
	}
	h := sha256.New()
	h.Write(raw)
	fields := s.siteMinicardFields(ctx)
	for _, key := range []string{"minicardMenu", "collapse", "listTitle", "forecast", "blocked", "classOfService", "moscow", "wsjf"} {
		if !boardFlag(fields, key, true) {
			h.Write([]byte(key))
		}
	}
	// A site-level format change can redraw the cards of any open board.
	if date.CardAvatarNames {
		h.Write([]byte("showCardAvatarFullNames"))
	}
	if date.MinicardAvatarNames {
		h.Write([]byte("showMinicardAvatarFullNames"))
	}
	if date.Enabled {
		h.Write([]byte(date.Format))
	}
	if cur, err := s.db.Collection("customFields").Find(ctx, bson.M{"boardIds": eq(id)},
		options.Find().SetSort(bson.D{{Key: "_id", Value: 1}})); err == nil {
		for cur.Next(ctx) {
			h.Write(cur.Current)
		}
		_ = cur.Close(ctx)
	}
	// Direct database edits to template context may leave timestamps unchanged.
	for _, name := range []string{"cards", "lists", "swimlanes"} {
		projection := bson.M{"title": 1}
		if name == "cards" {
			projection["listId"] = 1
			projection["swimlaneId"] = 1
		}
		cursor, err := s.db.Collection(name).Find(ctx, bson.M{"boardId": eq(id)},
			options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetProjection(projection))
		if err != nil {
			continue
		}
		h.Write([]byte(name))
		for cursor.Next(ctx) {
			h.Write(cursor.Current)
		}
		_ = cursor.Close(ctx)
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// movementHistoryStamp tracks recorded moves independently of card writes.
func (s *Server) movementHistoryStamp(ctx context.Context, boardID string) string {
	rows, err := s.db.Collection("activities").Find(ctx,
		bson.M{"boardId": eq(boardID), "activityType": bson.M{"$in": []string{"moveCard", "moveCardBoard"}}},
		options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).
			SetProjection(bson.M{"cardId": 1, "createdAt": 1}))
	if err != nil {
		return ""
	}
	defer rows.Close(ctx)
	h := sha256.New()
	for rows.Next(ctx) {
		h.Write(rows.Current)
	}
	if rows.Err() != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// linkedContextStamp tracks only source cards readable by this viewer.
func (s *Server) linkedContextStamp(ctx context.Context, boardID string, viewer *User) string {
	cursor, err := s.db.Collection("cards").Find(ctx,
		bson.M{"boardId": eq(boardID), "type": "cardType-linkedCard", "archived": bson.M{"$ne": true}, "deletedAt": nil},
		options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetProjection(bson.M{"linkedId": 1}))
	if err != nil {
		return ""
	}
	defer cursor.Close(ctx)
	var links []struct {
		LinkedID string `bson:"linkedId"`
	}
	if err := cursor.All(ctx, &links); err != nil || len(links) == 0 {
		return ""
	}
	ids := bson.A{}
	for _, link := range links {
		if validID(link.LinkedID) {
			ids = append(ids, link.LinkedID)
		}
	}
	sources := s.minicardDependencyCards(ctx, ids)
	boards := map[string]*Board{}
	definitions := map[string][]bson.M{}
	fieldViewer := viewer
	if fieldViewer == nil {
		fieldViewer = &User{}
	}
	h := sha256.New()
	for _, link := range links {
		source := sources[link.LinkedID]
		if source.ID == "" {
			continue
		}
		board, cached := boards[source.BoardID]
		if !cached {
			board, _ = s.boardFor(ctx, source.BoardID, viewer)
			boards[source.BoardID] = board
		}
		if !source.readable(board, viewer) {
			continue
		}
		var doc struct {
			Title      string `bson:"title"`
			Kind       string `bson:"cardKind"`
			Fields     bson.A `bson:"customFields"`
			ListID     string `bson:"listId"`
			SwimlaneID string `bson:"swimlaneId"`
		}
		err := s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(source.ID), "boardId": eq(board.ID),
			"archived": bson.M{"$ne": true}, "deletedAt": nil}).Decode(&doc)
		if err != nil {
			continue
		}
		raw, err := bson.Marshal(bson.D{{Key: "card", Value: source.ID}, {Key: "title", Value: doc.Title},
			{Key: "board", Value: board.Title},
			{Key: "list", Value: s.templatePlacementTitle(ctx, "lists", board.ID, doc.ListID)},
			{Key: "swimlane", Value: s.templatePlacementTitle(ctx, "swimlanes", board.ID, doc.SwimlaneID)}})
		if err == nil {
			h.Write(raw)
		}
		if len(doc.Fields) == 0 {
			continue
		}
		defs, cached := definitions[board.ID]
		if !cached {
			defs = s.cardFieldDefinitions(ctx, board, fieldViewer)
			definitions[board.ID] = defs
		}
		values := make(map[string]any, len(doc.Fields))
		for _, field := range doc.Fields {
			if id, ok := nestedField(field, "_id").(string); ok {
				values[id] = nestedField(field, "value")
			}
		}
		for _, def := range defs {
			id := docString(def, "_id")
			value, set := values[id]
			if !set || def["type"] != "stringtemplate" || !fieldAppliesToCardKind(def, doc.Kind) {
				continue
			}
			settings := asM(def["settings"])
			raw, err := bson.Marshal(bson.D{{Key: "field", Value: id}, {Key: "value", Value: value},
				{Key: "name", Value: docString(def, "name")},
				{Key: "format", Value: docString(settings, "stringtemplateFormat")},
				{Key: "separator", Value: docString(settings, "stringtemplateSeparator")}})
			if err == nil {
				h.Write(raw)
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// openBoards are the boards some page has open, with their pages' channels.
func (h *hub) openBoards() map[string][]chan string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string][]chan string{}
	for b, chans := range h.subs {
		for ch := range chans {
			out[b] = append(out[b], ch)
		}
	}
	return out
}

// userStamp is the stamp of a user's profile, its notifications left out:
// they change on their own and redraw nothing of the board.
func (s *Server) userStamp(ctx context.Context, id string) string {
	// In the stored order (bson.D): a map's order is Go's, random, and
	// would stamp the same profile differently each look.
	var doc struct {
		Profile bson.D `bson:"profile"`
	}
	if s.db.Collection("users").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&doc) != nil {
		return ""
	}
	kept := bson.D{}
	for _, e := range doc.Profile {
		if e.Key != "notifications" {
			kept = append(kept, e)
		}
	}
	raw, err := bson.Marshal(kept)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

// pageSawItsUser moves the baseline of the user's page whose live connection
// named page (/live?p=...) to the profile as it is now: the page made the
// change itself.
func (s *Server) pageSawItsUser(ctx context.Context, userID, page string) {
	s.hub.mu.Lock()
	var chans []chan string
	for ch, p := range s.hub.pageOf {
		if p == page && s.hub.owner[ch] == userID {
			chans = append(chans, ch)
		}
	}
	s.hub.mu.Unlock()
	if len(chans) == 0 {
		return
	}
	st := s.userStamp(ctx, userID)
	if st == "" {
		return
	}
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	for _, ch := range chans {
		if _, open := s.hub.owner[ch]; open {
			s.hub.seenUsers[ch] = st
		}
	}
}

// openUsers are the signed-in users of the open pages, with their channels.
func (h *hub) openUsers() map[string][]chan string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string][]chan string{}
	for ch, u := range h.owner {
		out[u] = append(out[u], ch)
	}
	return out
}

// liveAs follows the page's user. Each page is compared with the profile it
// was drawn from (drawn, its stamp on the page), else as it is now: one
// baseline per page, not per user - a page drawn after a change already
// shows it, while another of the user's pages, drawn before, does not.
func (s *Server) liveAs(ctx context.Context, userID, drawn, page string, ch chan string) {
	st := drawn
	if st == "" {
		st = s.userStamp(ctx, userID)
	}
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	s.hub.owner[ch] = userID
	s.hub.seenUsers[ch] = st
	if validID(page) {
		s.hub.pageOf[ch] = page
	}
}

// watchUsersOnce looks at each open page's user once, and tells each of that
// user's pages whose profile is not the one it shows.
func (s *Server) watchUsersOnce(ctx context.Context) {
	for id, chans := range s.hub.openUsers() {
		st := s.userStamp(ctx, id)
		if st == "" {
			continue
		}
		s.hub.mu.Lock()
		for _, ch := range chans {
			before, open := s.hub.seenUsers[ch]
			if _, still := s.hub.owner[ch]; !still || !open || before == st {
				continue // closed since, or up to date
			}
			s.hub.seenUsers[ch] = st
			select {
			case ch <- "board-changed":
			default:
			}
		}
		s.hub.mu.Unlock()
	}
}

func (s *Server) runBoardWatch(stop chan struct{}) {
	t := time.NewTicker(boardWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if !s.boardWatchOff.Load() {
				s.watchBoardsOnce(context.Background())
				s.watchUsersOnce(context.Background())
			}
		}
	}
}

// watchBoardsOnce looks at each open board once and tells each of its pages
// that does not show the board as it is: one baseline per page, so a page
// drawn after a change is never told of it again.
func (s *Server) watchBoardsOnce(ctx context.Context) {
	boards := s.hub.openBoards()
	if len(boards) == 0 {
		return
	}
	date := s.siteDateFormat(ctx)
	for id, chans := range boards {
		stamp := s.boardStampWithDateFormat(ctx, id, date)
		if stamp == "" {
			continue
		}
		s.hub.mu.Lock()
		for _, ch := range chans {
			before, ok := s.hub.seen[ch]
			if !ok || !s.hub.subs[id][ch] || before == stamp {
				continue
			}
			s.hub.seen[ch] = stamp
			select {
			case ch <- "board-changed":
			default:
			}
		}
		s.hub.mu.Unlock()
	}
}

// liveSince starts a page's live connection: the page is compared with the
// board it was drawn from (drawn, its stamp on the page), and told at once
// when the board has changed since.
func (s *Server) liveSince(ctx context.Context, board, drawn string, ch chan string) {
	now := s.boardStamp(ctx, board)
	if now == "" {
		return
	}
	s.hub.mu.Lock()
	s.hub.seen[ch] = now
	s.hub.mu.Unlock()
	if drawn != "" && drawn != now {
		select {
		case ch <- "board-changed":
		default:
		}
	}
}
