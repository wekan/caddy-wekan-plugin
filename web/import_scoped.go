package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// A WeKan export imported INTO a board, beside the thing whose menu it was
// started from, as Node.js WeKan's models/server/scopedImporter.js does it
// (#1173): a swimlane below that swimlane, a list after that list, a card
// below that card - or, with none, every swimlane of the document at the top
// of the board. Lists are matched by title unless it is a list's import;
// custom fields by name. Everything is new, with new ids; the selection says
// what comes in. The list, swimlane and card beside it must be the board's
// own (ImportPlacementBleed).

// sortsAfter is models/lib/insertPosition.js sortsAfter: the sorts of count
// new items after targetSort (nil: before everything), evenly in the gap
// before whatever comes next.
func sortsAfter(existing []float64, target *float64, count int) []float64 {
	if count < 1 {
		return nil
	}
	var sorts []float64
	for _, v := range existing {
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			sorts = append(sorts, v)
		}
	}
	sort.Float64s(sorts)
	out := make([]float64, count)
	if len(sorts) == 0 {
		from := 0.0
		if target != nil {
			from = *target + 1
		}
		for i := range out {
			out[i] = from + float64(i)
		}
		return out
	}
	if target == nil {
		for i := range out {
			out[i] = sorts[0] - float64(count-i)
		}
		return out
	}
	next, found := 0.0, false
	for _, v := range sorts {
		if v > *target {
			next, found = v, true
			break
		}
	}
	if !found {
		for i := range out {
			out[i] = *target + 1 + float64(i)
		}
		return out
	}
	step := (next - *target) / float64(count+1)
	for i := range out {
		out[i] = *target + step*float64(i+1)
	}
	return out
}

// scopedTarget is importScoped's target.
type scopedTarget struct {
	BoardID, SwimlaneID, ListID, CardID string
}

// errImportPlacement is error-import-placement: which id is not the board's.
type errImportPlacement struct{ key string }

func (e errImportPlacement) Error() string { return e.key + " does not belong to this board." }

// scopedImporter is ScopedImporter.
type scopedImporter struct {
	s            *Server
	r            *http.Request
	u            *User
	target       scopedTarget
	doc          map[string]any
	want         exportWant
	source       string
	files        func(a bson.M) io.ReadCloser
	board        *Board
	card         bson.M // the card whose menu was used
	cardIDs      map[string]string
	cardAt       map[string][2]string // new card -> list, swimlane
	listIDs      map[string]string
	laneIDs      map[string]string
	counts       map[string]int
	jiraOptions  map[string]map[string]string
	jiraSprints  []jiraClosedSprint
	jiraEstimate jsObject
	fieldIDs     map[string]string
}

func (si *scopedImporter) rows(key string) []map[string]any {
	var out []map[string]any
	if arr, ok := si.doc[key].([]any); ok {
		for _, x := range arr {
			if m, ok := x.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

func rowStr(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func (si *scopedImporter) docs(ctx context.Context, coll string, filter bson.M, sorted bool) []bson.M {
	opts := options.Find()
	if sorted {
		opts.SetSort(bson.D{{Key: "sort", Value: 1}})

	}
	var out []bson.M
	if cur, err := si.s.db.Collection(coll).Find(ctx, filter, opts); err == nil {
		_ = cur.All(ctx, &out)
	}
	return out
}

func sortOf(d bson.M) (float64, bool) {
	f, ok := toFloat(plain(d["sort"]))

	return f, ok
}

func sortsOfDocs(docs []bson.M) []float64 {
	var out []float64
	for _, d := range docs {
		if f, ok := sortOf(d); ok {
			out = append(out, f)
		}
	}
	return out
}

// checkPlacement is _checkPlacement: each id beside the import is looked up
// ON the board; one that is not there is refused and recorded.
func (si *scopedImporter) checkPlacement(ctx context.Context) error {
	t := si.target
	found := func(coll, id string) bson.M {
		if id == "" {
			return nil
		}
		var d bson.M
		if !validID(id) || si.s.db.Collection(coll).FindOne(ctx, bson.M{"_id": eq(id), "boardId": si.board.ID}).Decode(&d) != nil {
			return nil
		}
		return d
	}
	list, lane, card := found("lists", t.ListID), found("swimlanes", t.SwimlaneID), found("cards", t.CardID)
	for _, c := range []struct {
		key, id string
		doc     bson.M
	}{{"listId", t.ListID, list}, {"swimlaneId", t.SwimlaneID, lane}, {"cardId", t.CardID, card}} {
		if c.id != "" && c.doc == nil {
			func() {
				defer func() { _ = recover() }() // logging must never break the guard
				si.s.recordSecurity(si.r, securityEvent{Key: "authz.import-placement", Action: "blocked", Source: si.source, UserID: si.u.ID,
					Detail: "Import into board " + si.board.ID + " refused: " + c.key + " is not on that board"})
			}()
			return errImportPlacement{c.key}
		}
		if c.doc["archived"] == true || c.doc["deletedAt"] != nil {
			return errors.New("import destination " + c.key + " is archived or deleted")
		}
	}
	if card != nil {
		for _, parent := range []struct{ collection, key, requested string }{
			{"lists", "listId", t.ListID},
			{"swimlanes", "swimlaneId", t.SwimlaneID},
		} {
			id := strOf(card[parent.key])
			if parent.requested != "" && parent.requested != id {
				return errImportPlacement{"cardId"}
			}
			doc := found(parent.collection, id)
			if doc == nil || doc["archived"] == true || doc["deletedAt"] != nil {
				return errors.New("import destination card needs an active list and swimlane")
			}
		}
	}
	si.card = card
	return nil
}

func (si *scopedImporter) run(ctx context.Context) (map[string]int, error) {
	if err := si.checkPlacement(ctx); err != nil {
		return nil, err
	}
	var err error
	switch {
	case si.target.CardID != "":
		err = si.importCards(ctx)
	case si.target.ListID != "":
		err = si.importLists(ctx)
	default:
		err = si.importSwimlanes(ctx)
	}
	if err == nil && len(si.jiraSprints) > 0 {
		cards := si.rows("cards")
		mapped := make([]string, len(cards))
		for i, card := range cards {
			mapped[i] = si.cardIDs[rowStr(card, "_id")]
		}
		lists := map[string]string{}
		for _, row := range si.docs(ctx, "lists", bson.M{"boardId": eq(si.board.ID), "deletedAt": nil}, true) {
			name := strOf(row["title"])
			if lists[name] == "" || row["archived"] != true {
				lists[name] = strOf(row["_id"])
			}
		}
		for name, id := range si.listIDs {
			lists[name] = id
		}
		g := generalImport{s: si.s, u: si.u, ctx: ctx, lists: lists, now: time.Now().UTC(),
			scopedSnapshotUnit: strOf(jsOr(jsGet(si.jiraEstimate, "unit"), "points")),
			jiraEstimateField:  si.fieldIDs[strOf(jsGet(si.jiraEstimate, "key"))]}
		err = g.storeJiraClosedSprints(si.board.ID, mapped, si.jiraSprints)
		if err == nil {
			si.counts["scrumSprints"] = len(si.jiraSprints)
		}
	}
	return si.counts, err
}

func (si *scopedImporter) importSwimlanes(ctx context.Context) error {
	lanes := si.rows("swimlanes")
	if len(lanes) == 0 {
		return si.importLists(ctx)
	}
	existing := si.docs(ctx, "swimlanes", bson.M{"boardId": si.board.ID}, false)
	var target *float64
	if si.target.SwimlaneID != "" {
		for _, d := range existing {
			if strOf(d["_id"]) == si.target.SwimlaneID {
				if f, ok := sortOf(d); ok {
					target = &f
				}
			}
		}
	}
	sorts := sortsAfter(sortsOfDocs(existing), target, len(lanes))
	now := time.Now().UTC()
	for i, l := range lanes {
		id := randomID()
		title := rowStr(l, "title")
		if title == "" {
			title = "Swimlane"
		}
		doc := bson.M{"_id": id, "archived": false, "boardId": si.board.ID, "createdAt": now, "updatedAt": now, "title": title, "sort": sorts[i], "type": "swimlane"} // inserted, not a filter

		if c := rowStr(l, "color"); c != "" {
			doc["color"] = c
		}
		if t := rowStr(l, "type"); t != "" {
			doc["type"] = t
		}
		if _, err := si.s.db.Collection("swimlanes").InsertOne(ctx, doc); err != nil {
			return err
		}
		si.laneIDs[rowStr(l, "_id")] = id
		si.counts["swimlanes"]++
	}
	return si.importLists(ctx)
}

func (si *scopedImporter) importLists(ctx context.Context) error {
	lists := si.rows("lists")
	reuseLists := si.target.ListID == "" && si.target.SwimlaneID == ""
	listLanes := make(map[string]string)
	for _, card := range si.rows("cards") {
		if lane := si.laneIDs[rowStr(card, "swimlaneId")]; lane != "" {
			listID := rowStr(card, "listId")
			if listLanes[listID] == "" {
				listLanes[listID] = lane
			}
		}
	}
	existing := si.docs(ctx, "lists", bson.M{"boardId": si.board.ID}, false)
	byTitle := map[string]string{}
	for _, d := range existing {
		if d["archived"] == true || d["deletedAt"] != nil {
			continue
		}
		if _, ok := byTitle[strOf(d["title"])]; !ok {
			byTitle[strOf(d["title"])] = strOf(d["_id"])
		}
	}
	var target *float64
	if si.target.ListID != "" {
		for _, d := range existing {
			if strOf(d["_id"]) == si.target.ListID {
				if f, ok := sortOf(d); ok {
					target = &f
				}
			}
		}
	}
	toCreate := 0
	for _, l := range lists {
		if _, ok := byTitle[rowStr(l, "title")]; !ok || !reuseLists {
			toCreate++
		}
	}
	sorts := sortsAfter(sortsOfDocs(existing), target, toCreate)
	created := 0
	now := time.Now().UTC()
	for _, l := range lists {
		title := rowStr(l, "title")
		if title == "" {
			title = "List"
		}
		if reuseLists {
			if id, ok := byTitle[title]; ok {
				si.listIDs[rowStr(l, "_id")] = id
				continue
			}
		}
		id := randomID()
		lane := si.laneIDs[rowStr(l, "swimlaneId")]
		if lane == "" && si.target.SwimlaneID != "" {
			lane = listLanes[rowStr(l, "_id")]
			if lane == "" && len(si.laneIDs) == 1 {
				for _, importedLane := range si.laneIDs {
					lane = importedLane
				}
			}
		}
		doc := bson.M{"_id": id, "archived": false, "boardId": si.board.ID, "createdAt": now, "updatedAt": now, "title": title, "sort": sorts[created], // inserted, not a filter

			"type": "list", "swimlaneId": lane, "syncCredentialIncarnation": randomID()}
		if c := rowStr(l, "color"); c != "" {
			doc["color"] = c
		}
		if wd, ok := l["width"].(float64); ok {
			doc["width"] = wd
		}
		if col, ok := l["collapsed"].(bool); ok {
			doc["collapsed"] = col
		}
		if limit, ok := l["wipLimit"].(map[string]any); ok {
			value, ok := limit["value"].(float64)
			if ok && value > 0 && value <= 9007199254740991 && math.Trunc(value) == value {
				doc["wipLimit"] = bson.M{"value": value, "enabled": limit["enabled"] == true, "soft": limit["soft"] == true}
			}
		}
		if scrum, ok := l["scrum"].(map[string]any); si.want.has("scrum") && ok {
			switch category := rowStr(scrum, "category"); category {
			case "todo", "doing", "done":
				doc["scrum"] = bson.M{"category": category}
			}
		}
		if _, err := si.s.db.Collection("lists").InsertOne(ctx, doc); err != nil {
			return err
		}
		si.listIDs[rowStr(l, "_id")] = id
		si.counts["lists"]++
		created++
	}
	return si.importCards(ctx)
}

// importDate is new Date(v): ISO text or a time value.
func importDate(v any) (time.Time, bool) {
	switch x := v.(type) {
	case string:
		if x == "" {
			return time.Time{}, false
		}
		return jsParseDate(x)
	case float64:
		return time.UnixMilli(int64(x)).UTC(), true
	case time.Time:
		return x, true
	}
	return time.Time{}, false
}

func (si *scopedImporter) scopedLabelMap(ctx context.Context, cards []map[string]any) (map[string]string, error) {
	mapped := map[string]string{}
	if !si.want.has("labels") {
		return mapped, nil
	}
	used := map[string]bool{}
	for _, card := range cards {
		for _, id := range cdList(card["labelIds"]) {
			used[strOf(id)] = true
		}
	}
	labels := append([]Label{}, si.board.Labels...)
	for _, row := range si.rows("labels") {
		id, name := rowStr(row, "_id"), strings.TrimSpace(rowStr(row, "name"))
		if id == "" || !used[id] || name == "" {
			continue
		}
		color := importedColor(row["color"], allowedColors)
		for _, existing := range labels {
			if strings.TrimSpace(existing.Name) == name && (color == "" || color == existing.Color) {
				mapped[id] = existing.ID
				break
			}
		}
		if mapped[id] != "" {
			continue
		}
		if color == "" {
			color = "black"
		}
		label := Label{ID: randomString(idAlphabet, 6), Name: name, Color: color, JiraComponent: readJiraComponent(row["jiraComponent"])}
		if si.source == "jira-scoped" && label.JiraComponent != nil {
			meta := row["jiraComponent"]
			label.JiraComponent.LeadUserID = strOf(cdGet(meta, "leadUserId"))
			label.JiraComponent.AssigneeUserID = strOf(cdGet(meta, "assigneeUserId"))
			label.JiraComponent.RealAssigneeUserID = strOf(cdGet(meta, "realAssigneeUserId"))
		}
		res, err := si.s.db.Collection("boards").UpdateOne(ctx,
			bson.M{"_id": eq(si.board.ID), "labels": bson.M{"$not": bson.M{"$elemMatch": bson.M{"name": eq(name), "color": eq(color)}}}},
			bson.M{"$push": bson.M{"labels": label}})
		if err != nil {
			return nil, err
		}
		if res.MatchedCount == 0 {
			var current Board
			if err := si.s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(si.board.ID)}).Decode(&current); err != nil {
				return nil, err
			}
			label = Label{}
			for _, existing := range current.Labels {
				if existing.Name == name && existing.Color == color {
					label = existing
					break
				}
			}
			if label.ID == "" {
				return nil, errors.New("scoped label changed during import")
			}
		}
		labels = append(labels, label)
		mapped[id] = label.ID
	}
	return mapped, nil
}

func (si *scopedImporter) importCards(ctx context.Context) error {
	cards := si.rows("cards")
	if len(cards) == 0 {
		if si.source == "openproject-scoped" {
			_, err := si.customFieldMap(ctx)
			return err
		}
		return nil
	}
	b := si.board
	fallbackList, fallbackLane := "", ""
	if si.card != nil {
		fallbackList, fallbackLane = strOf(si.card["listId"]), strOf(si.card["swimlaneId"])
	}
	if si.card == nil && si.target.ListID != "" {
		fallbackList = si.target.ListID
	}
	if si.card == nil && si.target.SwimlaneID != "" {
		fallbackLane = si.target.SwimlaneID
	}
	fallbackListsByLane := make(map[string]string)
	createLaneFallback := si.target.SwimlaneID != "" && len(si.listIDs) == 0 && len(si.laneIDs) > 0
	if createLaneFallback {
		fallbackLane = si.laneIDs[rowStr(si.rows("swimlanes")[0], "_id")]
	}
	if fallbackList == "" {
		if l := si.docs(ctx, "lists", bson.M{"boardId": b.ID, "archived": bson.M{"$ne": true}, "deletedAt": nil}, true); len(l) > 0 {
			fallbackList = strOf(l[0]["_id"])
		}
	}
	if fallbackLane == "" {
		if l := si.docs(ctx, "swimlanes", bson.M{"boardId": b.ID, "archived": bson.M{"$ne": true}, "deletedAt": nil}, true); len(l) > 0 {
			fallbackLane = strOf(l[0]["_id"])
		}
	}
	siblings := si.docs(ctx, "cards", bson.M{"boardId": b.ID, "listId": eq(fallbackList), "swimlaneId": eq(fallbackLane), "archived": false}, false)
	var target *float64
	if si.card != nil {
		if f, ok := sortOf(si.card); ok {
			target = &f
		}
	}
	sorts := sortsAfter(sortsOfDocs(siblings), target, len(cards))
	fieldMap, err := si.customFieldMap(ctx)
	if err != nil {
		return err
	}
	si.fieldIDs = fieldMap
	labelMap, err := si.scopedLabelMap(ctx, cards)
	if err != nil {
		return err
	}
	members := map[string]bool{}
	for _, m := range b.Members {
		members[m.UserID] = m.IsActive
	}
	onBoard := func(v any) bson.A {
		out := bson.A{}
		seen := map[string]bool{}
		if arr, ok := v.([]any); ok {
			for _, x := range arr {
				if id, ok := x.(string); ok && members[id] && !seen[id] {
					out = append(out, id)
					seen[id] = true
				}
			}
		}
		return out
	}
	now := time.Now().UTC()
	for i, c := range cards {
		listID := si.listIDs[rowStr(c, "listId")]
		if listID == "" {
			listID = fallbackList
		}
		laneID := si.laneIDs[rowStr(c, "swimlaneId")]
		if laneID == "" {
			laneID = fallbackLane
		}
		if createLaneFallback {
			listID = fallbackListsByLane[laneID]
			if listID == "" {
				listID = randomID()
				doc := bson.M{
					"_id": listID, "boardId": b.ID, "swimlaneId": laneID,
					"title": "Default", "type": "list", "archived": false, "sort": 0,
					"createdAt": now, "updatedAt": now, "syncCredentialIncarnation": randomID(),
				}
				if _, err := si.s.db.Collection("lists").InsertOne(ctx, doc); err != nil {
					return err
				}
				fallbackListsByLane[laneID] = listID
				si.counts["lists"]++
			}
		}
		if listID == "" || laneID == "" {
			return errors.New("imported cards need an active destination list and swimlane")
		}
		number, err := si.s.nextCardNumber(ctx, b.ID)
		if err != nil {
			return err
		}
		id := randomID()
		doc := bson.M{"_id": id, "archived": false, "boardId": b.ID, "listId": listID, "swimlaneId": laneID, "title": rowStr(c, "title"), // inserted, not a filter
			"sort": sorts[i], "createdAt": now, "dateLastActivity": now, "userId": si.u.ID, "labelIds": bson.A{}, "members": bson.A{},

			"assignees": bson.A{}, "type": "cardType-card", "cardNumber": number}
		if si.source == "jira-scoped" {
			for _, key := range []string{"jiraSourceStatus", "jiraSourcePriority"} {
				if value := c[key]; value != nil {
					doc[key] = value
				}
			}
		}
		labelIDs := bson.A{}
		for _, raw := range cdList(c["labelIds"]) {
			if id := labelMap[strOf(raw)]; id != "" && !slices.Contains(labelIDs, any(id)) {
				labelIDs = append(labelIDs, id)
			}
		}
		doc["labelIds"] = labelIDs
		if color := importedColor(c["color"], allowedColors); color != "" {
			doc["color"] = color
		}
		switch kind := rowStr(c, "cardKind"); kind {
		case "story", "task":
			doc["cardKind"] = kind
		}
		if c["splitDone"] == true {
			doc["splitDone"] = true
		}
		if flow, ok := c["flow"].(map[string]any); ok && flow["blocked"] == true {
			doc["flow"] = bson.M{"blocked": true, "blockedReason": rowStr(flow, "blockedReason")}
		}
		if si.source == "jira-scoped" && doc["splitDone"] == true {
			if doc["flow"] == nil {
				doc["flow"] = bson.M{}
			}
			asM(doc["flow"])["splitDoneListId"] = listID
		}
		if si.want.has("description") && rowStr(c, "description") != "" {
			doc["description"] = rowStr(c, "description")
		}
		if si.want.has("people") {
			if v := rowStr(c, "requestedBy"); v != "" {
				doc["requestedBy"] = v
			}
			if v := rowStr(c, "assignedBy"); v != "" {
				doc["assignedBy"] = v
			}
			doc["requesters"], doc["assigners"] = onBoard(c["requesters"]), onBoard(c["assigners"])
			doc["members"], doc["assignees"] = onBoard(c["members"]), onBoard(c["assignees"])
			if watchers := onBoard(c["watchers"]); len(watchers) > 0 {
				doc["watchers"] = watchers
			}
		}
		if si.want.has("dates") {
			if complete, ok := c["dueComplete"].(bool); ok {
				doc["dueComplete"] = complete
			}
			for _, k := range []string{"receivedAt", "startAt", "dueAt", "endAt", "reminderAt"} {
				if cdTruthy(c[k]) {
					if t, ok := importDate(c[k]); ok {
						doc[k] = t
					}
				}
			}
			switch v := c["recurrenceInterval"]; v {
			case "daily", "weekly", "monthly":
				doc["recurrenceInterval"] = v
			}
			if v, ok := c["spentTime"].(float64); ok {
				doc["spentTime"] = v
			}
			if v, ok := c["isOvertime"].(bool); ok {
				doc["isOvertime"] = v
			}
		}
		if si.want.has("voting") {
			if v, ok := c["vote"].(map[string]any); ok {
				doc["vote"] = v
			}
		}
		if si.want.has("poker") {
			if v, ok := c["poker"].(map[string]any); ok {
				doc["poker"] = v
			}
		}
		if si.want.has("custom-fields") {
			if arr, ok := c["customFields"].([]any); ok {
				mapped := bson.A{}
				for _, x := range arr {
					if f, ok := x.(map[string]any); ok {
						if n := fieldMap[rowStr(f, "_id")]; n != "" {
							value := f["value"]
							if options := si.jiraOptions[rowStr(f, "_id")]; options != nil {
								switch raw := value.(type) {
								case string:
									value = options[raw]
									if value == "" {
										continue
									}
								case []any:
									ids := []string{}
									for _, item := range raw {
										if id := options[strOf(item)]; id != "" && !slices.Contains(ids, id) {
											ids = append(ids, id)
										}
									}
									if len(ids) != len(raw) {
										continue
									}
									value = ids
								}
							}
							mapped = append(mapped, bson.M{"_id": n, "value": value}) // inserted, not a filter
						}
					}
				}
				if len(mapped) > 0 {
					doc["customFields"] = mapped
				}
			}
		}
		if si.source == "openproject-scoped" && si.want.has("dates") {
			if value, ok := c["openProjectOriginalUpdated"].(string); ok && fieldMap["openProjectOriginalUpdated"] != "" {
				values, _ := doc["customFields"].(bson.A)
				doc["customFields"] = append(values, bson.M{"_id": fieldMap["openProjectOriginalUpdated"], "value": value}) // document, not a filter
			}
		}
		if _, err := si.s.db.Collection("cards").InsertOne(ctx, doc); err != nil {
			return err
		}
		if si.source == "jira-scoped" && si.want.has("dates") {
			var logs []jiraWorklog
			for _, row := range cdList(c["jiraWorklogs"]) {
				hours := numberOf(cdGet(row, "hours"))
				if hours > 0 && hours <= 1000 {
					logs = append(logs, jiraWorklog{hours: hours, day: strOf(cdGet(row, "day")),
						name: strOf(cdGet(row, "name")), note: strOf(cdGet(row, "note"))})
				}
			}
			total, _ := toFloat(doc["spentTime"])
			if err := si.s.storeJiraWorklogs(ctx, b.ID, id, logs, total, nil); err != nil {
				return err
			}
		}
		si.cardIDs[rowStr(c, "_id")] = id
		si.cardAt[id] = [2]string{listID, laneID}
		si.counts["cards"]++
	}
	tasks := make([]any, 0, len(cards))
	importedIDs := make([]string, 0, len(cards))
	styles := map[[2]string]dependency{}
	for _, card := range cards {
		ref := rowStr(card, "_id")
		id := si.cardIDs[ref]
		if id == "" || ref == "" {
			continue
		}
		task := jsObject{{"ref", ref}}
		if parent := rowStr(card, "parentId"); si.want.has("subtasks") && parent != "" {
			task.set("parent_ref", parent)
		}
		if rows, ok := card["cardDependencies"].([]any); si.want.has("dependencies") && ok {
			var deps []any
			for _, row := range rows {
				var target, kind, color, icon string
				switch dep := row.(type) {
				case string:
					target = dep
				case map[string]any:
					target, kind = rowStr(dep, "cardId"), rowStr(dep, "type")
					color, icon = rowStr(dep, "color"), rowStr(dep, "icon")
				default:
					continue
				}
				deps = append(deps, jsObject{{"ref", target}, {"type", kind}})
				key := [2]string{id, si.cardIDs[target]}
				if _, exists := styles[key]; exists {
					continue
				}
				if !dependencyColor.MatchString(color) {
					color = defaultDependencyColor
				}
				if !dependencyIcon.MatchString(icon) {
					icon = defaultDependencyIcon
				}
				styles[key] = dependency{Color: color, Icon: icon}
			}
			task.set("dependencies", deps)
		}
		tasks = append(tasks, task)
		importedIDs = append(importedIDs, id)
	}
	links := planImportedLinks(tasks)
	for _, link := range links.Parents {
		if _, err := si.s.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": eq(importedIDs[link.Index])},
			bson.M{"$set": bson.M{"parentId": importedIDs[link.Parent]}}); err != nil {
			return err
		}
	}
	for _, link := range links.Dependencies {
		deps := make(bson.A, 0, len(link.Deps))
		for _, dep := range link.Deps {
			target := importedIDs[dep.Target]
			style := styles[[2]string{importedIDs[link.Index], target}]
			style.CardID, style.Type = target, dep.Type
			deps = append(deps, style.normalized())
		}
		if _, err := si.s.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": eq(importedIDs[link.Index])},
			bson.M{"$set": bson.M{"cardDependencies": deps}}); err != nil {
			return err
		}
	}
	if err := si.importChecklists(ctx); err != nil {
		return err
	}
	if err := si.importComments(ctx); err != nil {
		return err
	}
	si.importAttachments(ctx)
	return nil
}

// customFieldMap is _customFieldMap: an imported field is the board's of
// the same name.
func (si *scopedImporter) customFieldMap(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	if !si.want.has("custom-fields") && si.source != "openproject-scoped" {
		return out, nil
	}
	incoming := si.rows("customFields")
	if len(incoming) == 0 {
		return out, nil
	}
	existing := si.docs(ctx, "customFields", bson.M{"boardIds": si.board.ID}, false)
	for _, f := range incoming {
		name, kind := rowStr(f, "name"), rowStr(f, "type")
		id := rowStr(f, "_id")
		if id == "openProjectOriginalUpdated" && !si.want.has("dates") ||
			id != "openProjectOriginalUpdated" && !si.want.has("custom-fields") {
			continue
		}
		settings := asM(f["settings"])
		for _, d := range existing {
			if strOf(d["name"]) != name {
				continue
			}
			if si.source == "jira-scoped" {
				if strOf(d["type"]) != kind {
					continue
				}
				if incoming := cdList(plain(settings["dropdownItems"])); len(incoming) > 0 {
					current := asM(d["settings"])
					original := cdList(plain(current["dropdownItems"]))
					merged := append([]any{}, original...)
					byName := map[string]string{}
					for _, row := range original {
						byName[strOf(cdGet(row, "name"))] = strOf(cdGet(row, "_id"))
					}
					options := map[string]string{}
					for _, row := range incoming {
						title := strOf(cdGet(row, "name"))
						local := byName[title]
						if local == "" && si.board.AdminOf(si.u.ID) && len(cdList(plain(d["boardIds"]))) == 1 {
							local = randomID()
							merged = append(merged, bson.M{"_id": local, "name": title}) // document, not a filter
							byName[title] = local
						}
						options[strOf(cdGet(row, "_id"))] = local
					}
					if len(merged) > len(original) {
						filter := bson.M{"_id": eq(strOf(d["_id"])), "boardIds": bson.M{"$eq": bson.A{si.board.ID}}}
						if current["dropdownItems"] == nil {
							filter["settings.dropdownItems"] = nil
						} else {
							filter["settings.dropdownItems"] = bson.M{"$eq": current["dropdownItems"]}
						}
						result, err := si.s.db.Collection("customFields").UpdateOne(ctx, filter,
							bson.M{"$set": bson.M{"settings.dropdownItems": merged}})
						if err != nil {
							return nil, err
						}
						if result.MatchedCount != 1 {
							return nil, errors.New("scoped dropdown catalog changed during import")
						}
					}
					if si.jiraOptions == nil {
						si.jiraOptions = map[string]map[string]string{}
					}
					si.jiraOptions[id] = options
				}
			}
			if si.source == "openproject-scoped" {
				current := asM(d["settings"])
				if current["openProjectChoiceBinding"] != settings["openProjectChoiceBinding"] ||
					(settings["dropdownItems"] != nil && settings["openProjectChoiceBinding"] == nil) || strOf(d["type"]) != kind || current["openProjectDateOnly"] != settings["openProjectDateOnly"] ||
					current["openProjectScalarType"] != settings["openProjectScalarType"] ||
					current["openProjectLink"] != settings["openProjectLink"] ||
					current["openProjectFormattable"] != settings["openProjectFormattable"] {
					continue
				}
			}
			if settings["openProjectChoiceBinding"] != nil && si.board.AdminOf(si.u.ID) {
				var options []any
				switch rows := settings["dropdownItems"].(type) {
				case []map[string]any:
					for _, row := range rows {
						options = append(options, row)
					}
				default:
					options = cdList(plain(rows))
				}
				current := asM(d["settings"])
				merged := append([]any{}, cdList(plain(current["dropdownItems"]))...)
				originalCount := len(merged)
				knownIDs := map[string]bool{}
				for _, old := range merged {
					knownIDs[cdString(cdGet(old, "_id"))] = true
				}
				for _, option := range options {
					if !knownIDs[cdString(cdGet(option, "_id"))] {
						merged = append(merged, option)
					}
				}
				if len(merged) != originalCount {
					filter := bson.M{"_id": eq(strOf(d["_id"])), "boardIds": eq(si.board.ID),
						"settings.dropdownItems": bson.M{"$size": originalCount}}
					result, err := si.s.db.Collection("customFields").UpdateOne(ctx, filter,
						bson.M{"$set": bson.M{"settings.dropdownItems": merged}})
					if err != nil {
						return nil, err
					}
					if result.MatchedCount != 1 {
						return nil, errors.New("scoped dropdown catalog changed during import")
					}
				}
			}
			out[id] = strOf(d["_id"])
		}
		if out[id] == "" && (si.source == "openproject-scoped" || si.source == "jira-scoped") && si.board.AdminOf(si.u.ID) {
			newID := randomID()
			_, err := si.s.db.Collection("customFields").InsertOne(ctx, bson.M{"_id": newID, "name": name,
				"type": kind, "boardIds": bson.A{si.board.ID}, "settings": settings})
			if err != nil {
				return nil, err
			}
			out[id] = newID
		}
	}
	return out, nil
}

func (si *scopedImporter) importChecklists(ctx context.Context) error {
	if !si.want.has("checklists") {
		return nil
	}
	activeMembers := map[string]bool{}
	if si.want.has("people") {
		for _, member := range si.board.Members {
			if member.IsActive {
				activeMembers[member.UserID] = true
			}
		}
	}
	ids := map[string]string{}
	checklistCards := map[string]string{}
	now := time.Now().UTC()
	for _, cl := range si.rows("checklists") {
		cardID := si.cardIDs[rowStr(cl, "cardId")]
		if cardID == "" {
			continue
		}
		id := randomID()
		title := rowStr(cl, "title")
		if title == "" {
			title = "Checklist"
		}
		s, _ := cl["sort"].(float64)

		doc := bson.M{"_id": id, "cardId": cardID, "boardId": si.board.ID, "title": title, "sort": s, "createdAt": now} // inserted, not a filter

		switch interval := rowStr(cl, "resetInterval"); interval {
		case "none", "daily", "weekly", "monthly":
			doc["resetInterval"], doc["lastResetAt"] = interval, now
		}
		if h, ok := cl["hideCheckedItems"].(bool); ok {
			doc["hideCheckedItems"] = h
		}
		for _, field := range []string{"hideCheckedChecklistItems", "hideAllChecklistItems", "showChecklistAtMinicard"} {
			if hidden, ok := cl[field].(bool); ok {
				doc[field] = hidden
			}
		}
		if si.want.has("dates") {
			for _, field := range []string{"dueAt", "finishedAt"} {
				if stamp, ok := importedDate(cl[field]); ok {
					doc[field] = stamp
				}
			}
		}
		if _, err := si.s.db.Collection("checklists").InsertOne(ctx, doc); err != nil {
			return err
		}
		ids[rowStr(cl, "_id")] = id
		checklistCards[id] = cardID
		si.counts["checklists"]++
	}
	for _, it := range si.rows("checklistItems") {
		clID := ids[rowStr(it, "checklistId")]
		cardID := checklistCards[clID]
		if cardID == "" {
			continue
		}
		if sourceCard, present := it["cardId"]; present {
			ref, ok := sourceCard.(string)
			if !ok || (ref != "" && si.cardIDs[ref] != cardID) {
				continue
			}
		}
		s, _ := it["sort"].(float64)

		fin, _ := it["isFinished"].(bool)
		doc := bson.M{"_id": randomID(), "cardId": cardID, "boardId": si.board.ID, "checklistId": clID,
			"title": rowStr(it, "title"), "isFinished": fin, "sort": s, "createdAt": now} // inserted, not a filter
		if si.want.has("dates") {
			if due, ok := importedDate(it["dueAt"]); ok {
				doc["dueAt"] = due
			}
		}
		if assignee := rowStr(it, "assigneeId"); activeMembers[assignee] {
			doc["assigneeId"] = assignee
		}
		if linked := si.cardIDs[rowStr(it, "linkedCardId")]; linked != "" {
			doc["linkedCardId"] = linked
		}
		if _, err := si.s.db.Collection("checklistItems").InsertOne(ctx, doc); err != nil {
			return err
		}
	}
	return nil
}

func (si *scopedImporter) importComments(ctx context.Context) error {
	if !si.want.has("comments") {
		return nil
	}
	now := time.Now().UTC()
	rows := si.rows("comments")
	ids := map[[2]string]string{}
	for _, comment := range rows {
		if ref := rowStr(comment, "_id"); ref != "" {
			ids[[2]string{rowStr(comment, "cardId"), ref}] = randomID()
		}
	}
	for _, c := range rows {
		sourceCard := rowStr(c, "cardId")
		cardID := si.cardIDs[sourceCard]
		if cardID == "" {
			continue
		}
		id := ids[[2]string{sourceCard, rowStr(c, "_id")}]
		if id == "" {
			id = randomID()
		}
		row := bson.M{"_id": id, "boardId": si.board.ID, "cardId": cardID, // document, not a filter
			"text": rowStr(c, "text"), "userId": si.u.ID, "createdAt": now, "modifiedAt": now}
		if parent := ids[[2]string{sourceCard, rowStr(c, "parentId")}]; parent != "" && parent != id {
			row["parentId"] = parent
		}
		if _, err := si.s.db.Collection("card_comments").InsertOne(ctx, row); err != nil {
			return err
		}
		if (si.source == "openproject-scoped" || si.source == "jira-scoped") && si.want.has("people") {
			if reactions, ok := c["importedCommentReactions"].([]any); ok {
				for i, reaction := range reactions {
					if record, ok := reaction.(map[string]any); ok {
						reactions[i] = jsObject{{"emoji", record["emoji"]}, {"authors", record["authors"]}}
					}
				}
				if err := si.s.storeImportedCommentReactions(ctx, si.board.ID, cardID, id, reactions, nil, si.u.ID); err != nil {
					return err
				}
			}
		}
		si.counts["comments"]++
	}
	return nil
}

// importAttachments is _importAttachments: each file, from the archive or
// the document's base64; one that fails never stops the rest.
func (si *scopedImporter) importAttachments(ctx context.Context) {
	if !si.want.has("attachments") {
		return
	}
	for _, a := range si.rows("attachments") {
		cardID := si.cardIDs[rowStr(a, "cardId")]
		if cardID == "" {
			continue
		}
		var body io.ReadCloser
		if si.files != nil {
			body = si.files(bson.M(a))
		}
		if body == nil {
			if data, err := base64.StdEncoding.DecodeString(rowStr(a, "file")); err == nil && len(data) > 0 {
				body = io.NopCloser(bytes.NewReader(data))
			} else if u := rowStr(a, "url"); u != "" {
				// FollowBleed: the URL and every redirect validated.
				data, _, err := fetchImportedAttachment(ctx, u, nil)
				si.s.recordAttachmentBlocked(ctx, "scoped", err)
				if err == nil && len(data) > 0 {
					body = io.NopCloser(bytes.NewReader(data))
				}
			}
		}
		if body == nil {
			continue
		}
		var c Card
		if si.s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID)}).Decode(&c) != nil {
			body.Close()
			continue
		}
		name := rowStr(a, "name")
		if name == "" {
			name = "attachment"
		}
		if _, err := si.s.StoreAttachment(si.r, si.board, &c, si.u, name, rowStr(a, "type"), body); err == nil {
			si.counts["attachments"]++
		}
		body.Close()
	}
}

// pruneImportDocument is models/lib/importParts.js's: a section the
// selection leaves out is emptied, never deleted.
func pruneImportDocument(doc map[string]any, want exportWant) {
	if want == nil {
		return
	}
	parts := map[string][]string{"comments": {"comments", "cardComments", "actions"}, "checklists": {"checklists", "checklistItems"},
		"attachments": {"attachments"}, "custom-fields": {"customFields"}, "activities": {"activities"}, "subtasks": {"subtaskItems"}}
	if !want["scrum"] || !want["custom-fields"] {
		delete(doc, "wekanScrumMapping")
	}
	if !want["scrum"] {
		delete(doc, "scrumTransfer")
		delete(doc, "scrumTransferLosses")
	}
	for key, arrays := range parts {
		if want[key] {
			continue
		}
		for _, name := range arrays {
			if _, ok := doc[name].([]any); ok {
				doc[name] = []any{}
			}
		}
	}
}

// importScopedInto runs the scoped importer for u on the board.
func (s *Server) importScopedInto(r *http.Request, u *User, b *Board, t scopedTarget, doc map[string]any, want exportWant,
	source string, files func(a bson.M) io.ReadCloser, jira ...jsObject) (map[string]int, error) {
	si := &scopedImporter{s: s, r: r, u: u, target: t, doc: doc, want: want, source: source, files: files, board: b,
		cardIDs: map[string]string{}, cardAt: map[string][2]string{}, listIDs: map[string]string{}, laneIDs: map[string]string{},
		counts: map[string]int{"swimlanes": 0, "lists": 0, "cards": 0, "checklists": 0, "comments": 0, "attachments": 0}}
	if len(jira) != 0 && want.has("scrum") {
		sprints, _ := jsGet(jira[0], "jira_closed_sprints").([]jiraClosedSprint)
		si.jiraSprints = slices.DeleteFunc(slices.Clone(sprints), func(sprint jiraClosedSprint) bool { return sprint.active })
		si.jiraEstimate, _ = jsGet(jira[0], "jira_estimate_mapping").(jsObject)
		if len(si.jiraSprints) != 0 && !b.AdminOf(u.ID) {
			return nil, &methodError{"error-notAuthorized", "Importing sprint history requires board administration"}
		}
	}
	counts, err := si.run(r.Context())
	if err == nil {
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	return counts, err
}

func scopedExternalTaskDocument(parsed jsObject, want exportWant) map[string]any {
	tasks := importTasks(parsed)
	// Scoped OpenProject updates use the Dates field below, including the
	// original timestamp's precision and offset.
	for _, raw := range tasks {
		if task, ok := raw.(jsObject); ok && jsGet(task, "openProjectOriginalUpdated") != nil {
			if custom, ok := jsGet(task, "custom_fields").(jsObject); ok {
				custom = slices.Clone(custom)
				custom.del("OpenProject last updated")
				task.set("custom_fields", custom)
			}
		}
	}
	fields := importedFieldDefinitions(tasks, parsed).Fields
	definitions := make([]any, 0, len(fields))
	for _, field := range fields {
		row := map[string]any{"_id": field.Name, "name": field.Name, "type": field.Type, "settings": field.settings()}
		definitions = append(definitions, row)
	}
	estimateID := ""
	if want.has("scrum") && want.has("custom-fields") {
		mapping := jsGet(parsed, "jira_estimate_mapping")
		estimateID = strOf(jsGet(mapping, "key"))
		if estimateID != "" {
			unit := strOf(jsGet(mapping, "unit"))
			definitions = append(definitions, map[string]any{"_id": estimateID, "name": "Jira estimate (" + unit + ")", "type": "number",
				"settings": map[string]any{"jiraEstimateFieldId": estimateID, "jiraEstimateUnit": unit}})
		}
	}
	cards := make([]any, 0, len(tasks))
	labels, lists, lanes := []any{}, []any{}, []any{}
	checklists, items, comments := []any{}, []any{}, []any{}
	seenLabels, seenLists, seenLanes := map[string]bool{}, map[string]bool{}, map[string]bool{}
	appendNamed := func(rows *[]any, seen map[string]bool, id, key string) {
		if id != "" && !seen[id] {
			seen[id] = true
			*rows = append(*rows, map[string]any{"_id": id, key: id})
		}
	}
	if want.has("dates") {
		for _, task := range tasks {
			if jsGet(task, "openProjectOriginalUpdated") != nil {
				definitions = append(definitions, map[string]any{"_id": "openProjectOriginalUpdated", "name": "OpenProject last updated", "type": "text"})
				break
			}
		}
	}
	labelColors := map[string]string{}
	for _, source := range []string{"jira_board_labels", "boardLabels"} {
		if rows, ok := jsGet(parsed, source).([]any); ok {
			for _, row := range rows {
				labelColors[strOf(jsGet(row, "name"))] = importedColor(jsGet(row, "color"), allowedColors)
			}
		}
	}
	components := map[string]any{}
	if records, ok := jsGet(parsed, "jira_components").([]any); ok {
		for _, component := range records {
			name := strings.TrimSpace(strOf(jsGet(component, "name")))
			if _, exists := components[name]; !exists && name != "" {
				components[name] = component
			}
		}
	}
	for i, task := range tasks {
		plan := planImportedTask(task, nil, allowedColors, nil)
		card := map[string]any{}
		for _, field := range plan.Card {
			value := field.Value
			if date, ok := value.(jsDate); ok {
				value = time.Time(date).UTC().Format("2006-01-02T15:04:05.000Z")
			}
			card[field.Key] = value
		}
		for _, key := range []string{"jiraSourceStatus", "jiraSourcePriority"} {
			if value := jsGet(task, key); value != nil {
				card[key] = value
			}
		}
		if spent, ok := jsGet(task, "spentTime").(float64); ok && want.has("dates") {
			card["spentTime"] = spent
		}
		if logs, ok := jsGet(task, "jira_worklogs").([]jiraWorklog); ok && want.has("dates") {
			rows := make([]any, 0, len(logs))
			for _, log := range logs {
				row := map[string]any{"hours": log.hours, "day": log.day}
				if want.has("people") {
					row["name"] = strOf(jsOr(log.name, log.author))
				}
				if want.has("comments") {
					row["note"] = log.note
				}
				rows = append(rows, row)
			}
			card["jiraWorklogs"] = rows
		}
		card["_id"] = strOf(jsGet(task, "ref"))
		if card["_id"] == "" {
			card["_id"] = strconv.Itoa(i + 1)
		}
		list := strOf(jsGet(task, "column_name"))
		lane := strOf(jsGet(task, "swimlane_name"))
		appendNamed(&lists, seenLists, list, "title")
		appendNamed(&lanes, seenLanes, lane, "title")
		card["listId"], card["swimlaneId"] = list, lane
		if parent := strOf(jsGet(task, "parent_ref")); parent != "" {
			card["parentId"] = parent
		}
		if dependencies, ok := jsGet(task, "dependencies").([]any); ok {
			rows := make([]any, 0, len(dependencies))
			for _, dependency := range dependencies {
				rows = append(rows, map[string]any{
					"cardId": strOf(jsGet(dependency, "ref")),
					"type":   strOf(jsGet(dependency, "type")),
				})
			}
			card["cardDependencies"] = rows
		}
		if complete, ok := jsGet(task, "due_complete").(bool); ok {
			card["dueComplete"] = complete
		}
		tags := []any{}
		if names, ok := jsGet(task, "tags").([]any); ok {
			for _, name := range names {
				label := strOf(name)
				if label == "" {
					label = strOf(jsGet(name, "name"))
				}
				if label == "" {
					continue
				}
				if !seenLabels[label] {
					color := importedColor(jsGet(name, "color"), allowedColors)
					if color == "" {
						color = labelColors[label]
					}
					row := map[string]any{"_id": label, "name": label, "color": color}
					if meta := readJiraComponent(components[label]); meta != nil {
						raw, _ := json.Marshal(meta)
						var safe map[string]any
						if json.Unmarshal(raw, &safe) == nil {
							row["jiraComponent"] = safe
						}
					}
					labels = append(labels, row)
					seenLabels[label] = true
				}
				tags = append(tags, label)
			}
		}
		card["labelIds"] = tags
		values := []any{}
		for _, value := range importedCustomFieldValues(task, fields) {
			raw := value.Value
			if date, ok := raw.(jsDate); ok {
				raw = time.Time(date).UTC().Format("2006-01-02T15:04:05.000Z")
			}
			values = append(values, map[string]any{"_id": value.Name, "value": raw})
		}
		if value := jsGet(task, "openProjectOriginalUpdated"); value != nil && want.has("dates") {
			card["openProjectOriginalUpdated"] = value
		}
		if value := jsGet(task, "jira_estimate"); estimateID != "" && value != nil {
			values = append(values, map[string]any{"_id": estimateID, "value": value})
		}
		card["customFields"] = values
		cards = append(cards, card)
		for _, check := range plan.Checklists {
			checkID := strconv.Itoa(len(checklists) + 1)
			checklists = append(checklists, map[string]any{"_id": checkID, "cardId": card["_id"], "title": check.Title, "sort": float64(check.Sort)})
			for _, item := range check.Items {
				row := map[string]any{"_id": strconv.Itoa(len(items) + 1), "cardId": card["_id"], "checklistId": checkID,
					"title": item.Title, "sort": float64(item.Sort), "isFinished": item.IsFinished}
				if !item.DueAt.IsZero() {
					row["dueAt"] = item.DueAt.UTC().Format(time.RFC3339Nano)
				}
				items = append(items, row)
			}
		}
		for _, comment := range plan.Comments {
			comments = append(comments, map[string]any{"cardId": card["_id"], "text": comment.Text,
				"_id": comment.Ref, "parentId": comment.Parent, "importedCommentReactions": comment.Reactions})
		}
	}
	return map[string]any{"cards": cards, "lists": lists, "swimlanes": lanes, "labels": labels, "customFields": definitions, "checklists": checklists, "checklistItems": items, "comments": comments}
}

// methodImportScoped is the importScoped method: (target, doc, fields).
func (s *Server) methodImportScoped(r *http.Request, u *User, raw []json.RawMessage) (any, error) {
	if len(raw) < 2 {
		return nil, &methodError{"Match.Error", "Match failed"}
	}
	args := make([]any, len(raw))
	for i, a := range raw {
		if json.Unmarshal(a, &args[i]) != nil {
			return nil, &methodError{"Match.Error", "Match failed"}
		}
	}
	tg, ok := args[0].(map[string]any)
	doc, okDoc := args[1].(map[string]any)
	if !ok || !okDoc {
		return nil, &methodError{"Match.Error", "Match failed"}
	}
	t := scopedTarget{}
	for k, dst := range map[string]*string{"boardId": &t.BoardID, "swimlaneId": &t.SwimlaneID, "listId": &t.ListID, "cardId": &t.CardID} {
		v, has := tg[k]
		if !has || v == nil {
			if k == "boardId" {
				return nil, &methodError{"Match.Error", "Match failed"}
			}
			continue
		}
		str, isStr := v.(string)
		if !isStr {
			return nil, &methodError{"Match.Error", "Match failed"}
		}
		*dst = str
	}
	var want exportWant
	if len(args) > 2 && args[2] != nil {
		list, ok := args[2].([]any)
		if !ok {
			return nil, &methodError{"Match.Error", "Match failed"}
		}
		for _, x := range list {
			k, ok := x.(string)
			if !ok {
				return nil, &methodError{"Match.Error", "Match failed"}
			}
			if want == nil {
				want = exportWant{}
			}
			want[k] = true
		}
	}
	if s.importDisabled(r.Context()) {
		return nil, &methodError{"import-disabled", "Import is disabled by the administrator."}
	}
	var b Board
	if !validID(t.BoardID) || s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(t.BoardID)}).Decode(&b) != nil {
		return nil, &methodError{"board-not-found", "Board not found"}
	}
	if !b.Can(u.ID, "write") {
		return nil, &methodError{"error-notAuthorized", "Not authorized"}
	}
	source := "wekan-scoped"
	var componentOptions struct {
		Preview bool
		Mapping []struct{ Source, UserID string }
	}
	if len(raw) > 4 {
		// Native imports also accept the legacy current-user boolean.
		if _, legacy := args[4].(bool); !legacy && json.Unmarshal(raw[4], &componentOptions) != nil {
			return nil, &methodError{"Match.Error", "Invalid scoped import people options"}
		}
	}
	var jiraPlanning []jsObject
	format := ""
	_, wrapped := doc["scopedApiSource"]
	if wrapped {
		format = rowStr(doc, "scopedApiSource")
		if format != "openproject" && format != "jira" {
			return nil, &methodError{"invalid-import-format", "Invalid scoped API source"}
		}
		if _, ok := doc["scopedApiDocument"].(map[string]any); !ok {
			return nil, &methodError{"invalid-import-format", "Invalid scoped API document"}
		}
	} else if doc["_embedded"] != nil || doc["elements"] != nil {
		format = "openproject"
	} else if _, jira := doc["issues"].([]any); jira {
		format = "jira"
	}
	if format != "" {
		input, err := decodeJS(raw[1])
		if err != nil {
			return nil, &methodError{"invalid-import-format", "Invalid scoped import document"}
		}
		if wrapped {
			input = jsGet(input, "scopedApiDocument")
		}
		parsed, err := s.importParse(r, u, format, input)
		if err != nil {
			return nil, err
		}
		if componentOptions.Preview {
			records, _ := jsGet(parsed, "jira_components").([]any)
			if format == "jira" && want.has("labels") && want.has("people") {
				return jiraComponentPeople(records), nil
			}
			return []any{}, nil
		}
		doc = scopedExternalTaskDocument(parsed, want)
		if format == "jira" {
			jiraPlanning = []jsObject{parsed}
		}
		source = format + "-scoped"
	}
	if f, has := doc["_format"]; has && f != nil && f != "wekan-board-1.0.0" {
		return nil, &methodError{"invalid-format", "Unknown export format: " + cdString(f)}
	}
	clean, err := s.secureImport(r, u, source, doc)
	if err != nil {
		return nil, &methodError{"import-too-large", "Import/export limit exceeded"}
	}
	safe, _ := clean.(map[string]any)
	if componentOptions.Preview {
		return []any{}, nil
	}
	if source == "jira-scoped" && want.has("people") && want.has("labels") {
		mapped := map[string]string{}
		for _, entry := range componentOptions.Mapping {
			if member := b.member(entry.UserID); member != nil && member.IsActive {
				mapped[entry.Source] = entry.UserID
			}
		}
		records, _ := jsGet(jiraPlanning[0], "jira_components").([]any)
		for _, record := range records {
			for _, label := range cdList(safe["labels"]) {
				row, ok := label.(map[string]any)
				if !ok || rowStr(row, "name") != strOf(jsGet(record, "name")) {
					continue
				}
				for _, role := range []string{"lead", "assignee", "realAssignee"} {
					identity := jsGet(record, role)
					if id := mapped[strOf(jsOr(jsGet(identity, "accountId"), jsGet(identity, "name")))]; id != "" {
						if meta, ok := row["jiraComponent"].(map[string]any); ok {
							meta[role+"UserId"] = id
						}
					}
				}
			}
		}
	}
	placementSource := "method:importScoped"
	if source == "openproject-scoped" || source == "jira-scoped" {
		placementSource = source
	}
	counts, err := s.importScopedInto(r, u, &b, t, safe, want, placementSource, nil, jiraPlanning...)
	var pe errImportPlacement
	if errors.As(err, &pe) {
		return nil, &methodError{"error-import-placement", pe.Error()}
	}
	if err != nil {
		return nil, &methodError{"import-failed", err.Error()}
	}
	return counts, nil
}
