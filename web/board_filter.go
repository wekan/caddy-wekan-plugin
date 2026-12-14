package web

import (
	"context"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The Filter sidebar's card text and label filters, as WeKan's
// client/lib/filter.js - applied on the server, by the board (and its
// Calendar view) drawn again with only the cards they match, like the Advanced
// Filter beside them. They are a display filter of the board the viewer
// already reads, never an authorization selector.
//
//	?text=     the card text filter (#3361): title, description, comments,
//	           checklist and item titles, case-insensitive (boardTextSearch.js)
//	?labels=   labels a card must carry, comma separated; __none__ is "no label"
//	?xlabels=  labels a card must not carry (#2886: exclusion wins)
//	?labelMode=and  every chosen label instead of any (#2044)

const (
	maxFilterText = 512 // sidebarFilters.jade maxlength
	noLabel       = "__none__"
)

type boardDateField struct{ ID, Label string }

var boardDateFields = []boardDateField{
	{"createdAt", "createdAt"}, {"modifiedAt", "modifiedAt"}, {"receivedAt", "card-received"},
	{"startAt", "card-start"}, {"dueAt", "card-due"}, {"endAt", "card-end"}, {"listEnteredAt", "filter-date-range-list-entry"},
}

type peopleFilterGroup struct {
	Key, Label, Empty string
}

var peopleFilterGroups = []peopleFilterGroup{
	{"member", "filter-member-label", "filter-no-member"},
	{"assignee", "filter-assignee-label", "filter-no-assignee"},
	{"creator", "filter-creator-label", ""},
}

type boardFilter struct {
	ColumnAgeList                   string
	ColumnAgeDays                   int
	Parents                         []string
	MovementFrom, MovementTo        string
	MovementBounds                  bson.M
	People                          map[string][]string
	DateField, DateFrom, DateTo     string
	DateMissing                     bool
	DateSelector, DueSelector       bson.M
	DuePreset                       string
	CreatedRecency, ModifiedRecency string
	Text                            string
	Labels                          []string // chosen labels, without noLabel
	NoLabel                         bool
	Excluded                        []string
	And                             bool
}

func columnAgeDays(raw string) int {
	days, err := strconv.Atoi(raw)
	if err != nil || days < 1 || days > 365000 {
		return 0
	}
	return days
}

func boardSearchText(raw string) string {
	text := []rune(strings.TrimSpace(raw))
	return string(text[:min(len(text), maxFilterText)])
}

func recencyDays(preset string) int {
	switch preset {
	case "day":
		return 1
	case "week":
		return 7
	case "month", "older":
		return 30
	}
	return 0
}

// Browser offsets are minutes west of UTC at each local midnight.
func movementOffset(raw string) time.Duration {
	minutes, err := strconv.Atoi(raw)
	if err != nil || minutes < -14*60 || minutes > 14*60 {
		return 0
	}
	return time.Duration(minutes) * time.Minute
}

func parseBoardFilter(q url.Values, b *Board) boardFilter {
	f := boardFilter{Text: boardSearchText(q.Get("text")), And: q.Get("labelMode") == "and"}
	if recencyDays(q.Get("createdRecency")) > 0 {
		f.CreatedRecency = q.Get("createdRecency")
	}
	if recencyDays(q.Get("modifiedRecency")) > 0 {
		f.ModifiedRecency = q.Get("modifiedRecency")
	}
	if field := q.Get("dateField"); cardDateFields["@"+strings.ToLower(field)] == field && field != "" {
		from, to := q.Get("dateFrom"), q.Get("dateTo")
		start, startErr := time.Parse(time.DateOnly, from)
		end, endErr := time.Parse(time.DateOnly, to)
		if (from == "" || startErr == nil) && (to == "" || endErr == nil) &&
			(from == "" || to == "" || !start.After(end)) {
			f.DateField, f.DateFrom, f.DateTo = field, from, to
			f.DateMissing = q.Get("dateMissing") == "1"
			if from != "" || to != "" {
				bounds := bson.M{"$type": 9}
				if from != "" {
					bounds["$gte"] = start
				}
				if to != "" {
					bounds["$lt"] = end.AddDate(0, 0, 1)
				}
				f.DateSelector = bson.M{field: bounds}
				if f.DateMissing {
					f.DateSelector = bson.M{"$or": bson.A{f.DateSelector, bson.M{field: bson.M{"$type": 10}}, bson.M{field: bson.M{"$exists": false}}}}
				}
			}
		}
	}
	from, to := q.Get("movementFrom"), q.Get("movementTo")
	start, startErr := time.Parse(time.DateOnly, from)
	end, endErr := time.Parse(time.DateOnly, to)
	if (from != "" || to != "") && (from == "" || startErr == nil) &&
		(to == "" || endErr == nil) && (from == "" || to == "" || !start.After(end)) {
		bounds := bson.M{"$type": 9}
		if from != "" {
			bounds["$gte"] = start.Add(movementOffset(q.Get("movementStartOffset")))
		}
		if to != "" {
			bounds["$lt"] = end.AddDate(0, 0, 1).Add(movementOffset(q.Get("movementEndOffset")))
		}
		f.MovementFrom, f.MovementTo, f.MovementBounds = from, to, bounds
	}
	switch preset := q.Get("duePreset"); preset {
	case "noDate":
		f.DuePreset = preset
		f.DueSelector = bson.M{"dueAt": nil}
	case "past":
		f.DuePreset = preset
		f.DueSelector = bson.M{"dueAt": bson.M{"$type": 9, "$lte": time.Now().UTC()}}
	case "today", "tomorrow", "previousweek", "thisweek", "nextweek", "nextmonth":
		start, startErr := time.Parse(time.RFC3339, q.Get("dueFrom"))
		end, endErr := time.Parse(time.RFC3339, q.Get("dueUntil"))
		if startErr == nil && endErr == nil && start.Before(end) {
			f.DuePreset = preset
			f.DueSelector = bson.M{"dueAt": bson.M{"$type": 9, "$gte": start, "$lt": end}}
		}
	}
	// Only the board's own labels: anything else in the URL is not a filter,
	// and what is put in the filter is the board's own id of the label, not
	// the text of the URL.
	known := map[string]string{}
	for _, l := range b.Labels {
		known[l.ID] = l.ID
	}
	ids := func(raw string, allowNone bool) []string {
		var out []string
		for _, id := range strings.Split(raw, ",") {
			switch {
			case id == noLabel && allowNone:
				f.NoLabel = true
			case known[id] != "" && !contains(out, known[id]):
				out = append(out, known[id])
			}
		}
		return out
	}
	f.Labels = ids(q.Get("labels"), true)
	f.Excluded = ids(q.Get("xlabels"), false)
	f.People = make(map[string][]string)
	for _, group := range peopleFilterGroups {
		for _, id := range strings.Split(q.Get(group.Key), ",") {
			member := b.member(id)
			if ((id == noLabel && group.Empty != "") || (member != nil && member.IsActive)) &&
				!contains(f.People[group.Key], id) {
				f.People[group.Key] = append(f.People[group.Key], id)
			}
		}
	}
	return f
}

func (f boardFilter) active() bool {
	return f.ColumnAgeList != "" || len(f.Parents) > 0 || f.MovementBounds != nil || len(f.People) > 0 || f.DueSelector != nil || f.DateSelector != nil || f.CreatedRecency != "" || f.ModifiedRecency != "" || f.Text != "" || len(f.Labels) > 0 || f.NoLabel || len(f.Excluded) > 0
}

// labelSelector is WeKan's: the chosen labels - any of them, or all of them in
// AND mode - or no label at all as its own alternative, and never an excluded
// one.
func (f boardFilter) labelSelector() bson.M {
	var alts bson.A
	if len(f.Labels) > 0 {
		op := "$in"
		if f.And {
			op = "$all"
		}
		alts = append(alts, bson.M{"labelIds": bson.M{op: f.Labels}})
	}
	if f.NoLabel {
		// No label: labelIds missing, null or [].
		alts = append(alts, bson.M{"$or": bson.A{bson.M{"labelIds": nil}, bson.M{"labelIds": bson.M{"$size": 0}}}})
	}
	var all bson.A
	if len(alts) > 0 {
		all = append(all, bson.M{"$or": alts})
	}
	if len(f.Excluded) > 0 {
		all = append(all, bson.M{"labelIds": bson.M{"$nin": f.Excluded}})
	}
	if len(all) == 0 {
		return bson.M{}
	}
	return bson.M{"$and": all}
}

// boardFilterSelector matches a board's cards by labels and searchable text.
func (s *Server) boardFilterSelector(ctx context.Context, boardID string, f boardFilter) bson.M {
	sel := bson.A{bson.M{"boardId": eq(boardID)}, f.labelSelector()}
	if f.ColumnAgeList != "" {
		cutoff := time.Now().UTC().AddDate(0, 0, -f.ColumnAgeDays)
		sel = append(sel, bson.M{"$or": bson.A{
			bson.M{"listId": bson.M{"$ne": queryText(f.ColumnAgeList)}},
			bson.M{"listEnteredAt": nil},
			bson.M{"listEnteredAt": bson.M{"$gte": cutoff}},
		}})
	}
	if len(f.Parents) > 0 {
		choices := bson.M{"$in": f.Parents}
		sel = append(sel, bson.M{"$or": bson.A{bson.M{"parentId": choices}, bson.M{"parentIds": choices}}})
	}
	for key, field := range map[string]string{"member": "members", "assignee": "assignees", "creator": "userId"} {
		var choices bson.A
		for _, id := range f.People[key] {
			if id == noLabel {
				choices = append(choices, bson.M{field: nil}, bson.M{field: bson.M{"$size": 0}})
			} else {
				choices = append(choices, bson.M{field: eq(id)})
			}
		}
		if len(choices) > 0 {
			sel = append(sel, bson.M{"$or": choices})
		}
	}
	if f.MovementBounds != nil {
		ids := bson.A{}
		if err := s.db.Collection("activities").Distinct(ctx, "cardId", bson.M{
			"boardId": eq(boardID), "activityType": bson.M{"$in": []string{"moveCard", "moveCardBoard"}},
			"createdAt": f.MovementBounds,
		}).Decode(&ids); err != nil {
			ids = bson.A{}
		}
		sel = append(sel, bson.M{"_id": dbIn(ids)})
	}
	if f.DueSelector != nil {
		sel = append(sel, f.DueSelector)
	}
	if f.DateSelector != nil {
		sel = append(sel, f.DateSelector)
	}
	now := time.Now().UTC()
	for field, preset := range map[string]string{"createdAt": f.CreatedRecency, "modifiedAt": f.ModifiedRecency} {
		if days := recencyDays(preset); days > 0 {
			cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
			bounds := bson.M{"$type": 9, "$gte": cutoff, "$lte": now}
			if preset == "older" {
				bounds = bson.M{"$type": 9, "$lt": cutoff}
			}
			sel = append(sel, bson.M{field: bounds})
		}
	}
	if f.Text != "" {
		matched := s.boardTextMatches(ctx, boardID, f.Text)
		sel = append(sel, bson.M{"$or": matched})
	}
	return bson.M{"$and": sel}
}

// boardTextMatches builds the alternatives shared by the filter and search.
func (s *Server) boardTextMatches(ctx context.Context, boardID, text string) bson.A {
	rx := bson.Regex{Pattern: queryText(regexp.QuoteMeta(text)), Options: "i"}
	matched := bson.A{bson.M{"title": rx}, bson.M{"description": rx}}
	var hits bson.A // card ids read from the database
	for coll, field := range map[string]string{"card_comments": "text", "checklists": "title", "checklistItems": "title"} {
		cur, err := s.db.Collection(coll).Find(ctx, bson.M{"boardId": eq(boardID), field: rx})
		if err != nil {
			continue
		}
		var rows []struct {
			CardID string `bson:"cardId"`
		}
		_ = cur.All(ctx, &rows)
		for _, r := range rows {
			hits = append(hits, r.CardID)
		}
	}
	if len(hits) > 0 {
		matched = append(matched, bson.M{"_id": dbIn(hits)})
	}
	return matched
}

// boardFilterCardIDs returns the board's cards the filter matches.
func (s *Server) boardFilterCardIDs(ctx context.Context, boardID string, f boardFilter) map[string]bool {
	out := map[string]bool{}
	cur, err := s.db.Collection("cards").Find(ctx, s.boardFilterSelector(ctx, boardID, f))
	if err != nil {
		return out
	}
	var rows []struct {
		ID string `bson:"_id"`
	}
	_ = cur.All(ctx, &rows)
	for _, r := range rows {
		out[r.ID] = true
	}
	return out
}

// filterLabel is one of the board's labels in the sidebar, with its state.
type filterLabel struct {
	Label
	Chosen, Excluded bool
}

func (f boardFilter) sidebarLabels(b *Board) []filterLabel {
	out := make([]filterLabel, 0, len(b.Labels))
	for _, l := range b.Labels {
		out = append(out, filterLabel{Label: l, Chosen: contains(f.Labels, l.ID), Excluded: contains(f.Excluded, l.ID)})
	}
	return out
}
