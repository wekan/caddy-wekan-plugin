package web

import (
	"context"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The card details' custom fields, as WeKan's cardFieldSectionCustomFields,
// cardCustomField-* and cardCustomFieldsPopup draw them: for whoever may
// change the card, on a board that allows custom fields
// (canShowCustomFieldsOnCard), the card's fields in their sort order - an
// admin-only one (#3141) only for a board admin, one of another card kind
// (#2012) not at all - each with its editor; and from the section's
// hamburger every field of the board, ticked when it is on this card.
// Writes go through setCardCustomField, the methods' own core.

type customFieldCurrency struct{ Code, Name string }

// The currency choices used by WeKan's custom field settings.
var customFieldCurrencies = []customFieldCurrency{
	{"USD", "US Dollar"}, {"EUR", "Euro"}, {"JPY", "Yen"}, {"GBP", "Pound Sterling"},
	{"AUD", "Australian Dollar"}, {"CAD", "Canadian Dollar"}, {"CHF", "Swiss Franc"},
	{"CNY", "Yuan Renminbi"}, {"HKD", "Hong Kong Dollar"}, {"NZD", "New Zealand Dollar"},
}

func customFieldCurrencyChoices(current string) []cardFieldItem {
	choices := make([]cardFieldItem, 0, len(customFieldCurrencies)+1)
	found := false
	for _, currency := range customFieldCurrencies {
		selected := currency.Code == current
		found = found || selected
		choices = append(choices, cardFieldItem{ID: currency.Code, Name: currency.Code + " - " + currency.Name, Selected: selected})
	}
	if !found {
		choices = append([]cardFieldItem{{ID: current, Name: current, Selected: true}}, choices...)
	}
	return choices
}

type cardFieldItem struct {
	ID, Name string
	Selected bool
}

type cardFieldRow struct {
	ID, Name, Type, Title             string
	Set                               bool
	Text                              string // the value as it is shown
	Edit                              string // the value as its editor holds it
	Checked                           bool
	Date                              dueDate
	Items                             []cardFieldItem
	Strings                           []string // a string template's items
	Editable                          bool
	OnCard                            bool
	ShowOnMinicard, ShowMinicardLabel bool

	DefinitionEditable, DefinitionDeletable            bool
	AccessEditable, AdminOnly, ReadOnly, ValueEditable bool
	AddToNewCards, AddToAllCards                       bool
	ShowListTotal                                      bool
	StoryOnly, TaskOnly                                bool
	TemplateFormat, TemplateSeparator                  string
	DefinitionOptions                                  []cardFieldItem
	CurrencyChoices                                    []cardFieldItem
	PickerIndex                                        int
}

// cardFieldDefinitions are the board's fields this member may see
// on the board, in WeKan's order: sort, then those without one, by name.
func (s *Server) cardFieldDefinitions(ctx context.Context, b *Board, u *User) []bson.M {
	cur, err := s.db.Collection("customFields").Find(ctx, bson.M{"boardIds": b.ID})
	if err != nil {
		return nil
	}
	var defs []bson.M
	_ = cur.All(ctx, &defs)
	admin := b.AdminOf(u.ID)
	out := defs[:0]
	for _, d := range defs {
		if d["adminOnly"] == true && !admin {
			continue
		}

		out = append(out, d)
	}
	num := func(d bson.M) (float64, bool) {
		switch v := d["sort"].(type) {
		case float64:
			return v, true
		case int32:
			return float64(v), true
		case int64:
			return float64(v), true
		}
		return 0, false
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, aok := num(out[i])
		c, cok := num(out[j])
		if aok && cok && a != c {
			return a < c
		}
		if aok != cok {
			return aok
		}
		return docString(out[i], "name") < docString(out[j], "name")
	})
	return out
}

func fieldAppliesToCardKind(def bson.M, kind string) bool {
	kinds, _ := def["cardKinds"].(bson.A)
	return len(kinds) == 0 || slices.Contains(stringsOf(kinds), kind)
}

type numericFieldSummary struct {
	sum, min, max float64
	count         int
}

func (summary *numericFieldSummary) merge(other numericFieldSummary) {
	if other.count == 0 {
		return
	}
	if summary.count == 0 {
		summary.min, summary.max = other.min, other.max
	} else {
		summary.min = min(summary.min, other.min)
		summary.max = max(summary.max, other.max)
	}
	summary.count += other.count
	summary.sum += other.sum
}

type listDateRange struct {
	first, last time.Time
	cards       int
}

func (dates *listDateRange) include(first, last time.Time) {
	if dates.cards == 0 || first.Before(dates.first) {
		dates.first = first
	}
	if dates.cards == 0 || last.After(dates.last) {
		dates.last = last
	}
	dates.cards++
}

type listDateLabel struct {
	ISO, Text string
}

func customFieldSummaryDate(value any) (time.Time, bool) {
	if date := dueDateOf(value); date.Set() {
		return *date.At, true
	}
	switch v := value.(type) {
	case string:
		for _, layout := range []string{time.RFC3339Nano, time.DateOnly} {
			if parsed, err := time.Parse(layout, v); err == nil {
				return parsed, true
			}
		}
	case int32:
		return time.UnixMilli(int64(v)), true
	case int64:
		if v >= -8640000000000000 && v <= 8640000000000000 {
			return time.UnixMilli(v), true
		}
	case float64:
		if v >= -8640000000000000 && v <= 8640000000000000 {
			return time.UnixMilli(int64(v)), true
		}
	}
	return time.Time{}, false
}

// Board cards are grouped into list rows before applying display filters.
func (s *Server) annotateListFieldTotals(ctx context.Context, b *Board, viewer *User, lanes []lane, dateFormat string) {
	definitions := map[string]bson.M{}
	showNumbers := false
	for _, def := range s.cardFieldDefinitions(ctx, b, viewer) {
		if (def["type"] == "number" || def["type"] == "date") && def["showSumAtTopOfList"] == true {
			showNumbers = showNumbers || def["type"] == "number"
			definitions[docString(def, "_id")] = def
		}
	}
	if len(definitions) == 0 {
		return
	}
	cur, err := s.db.Collection("cards").Find(ctx,
		bson.M{"boardId": b.ID, "archived": bson.M{"$ne": true}, "deletedAt": nil},
		options.Find().SetProjection(bson.M{"_id": 1, "customFields": 1, "cardKind": 1}))
	if err != nil {
		return
	}
	defer cur.Close(ctx)
	summaries := map[string]numericFieldSummary{}
	datesByCard := map[string]listDateRange{}
	for cur.Next(ctx) {
		var raw bson.M
		if cur.Decode(&raw) != nil {
			continue
		}
		fields, _ := raw["customFields"].(bson.A)
		seen := map[string]bool{}
		var summary numericFieldSummary
		var dates listDateRange
		for _, field := range fields {
			id, _ := nestedField(field, "_id").(string)
			def, show := definitions[id]
			if !show || seen[id] || !fieldAppliesToCardKind(def, docString(raw, "cardKind")) {
				continue
			}
			seen[id] = true
			if def["type"] == "date" {
				if stamp, ok := customFieldSummaryDate(nestedField(field, "value")); ok {
					dates.include(stamp, stamp)
				}
				continue
			}
			value := formatFieldNumber(nestedField(field, "value"))
			n, err := strconv.ParseFloat(strings.Replace(strings.TrimSpace(value), ",", ".", 1), 64)
			if err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
				summary.merge(numericFieldSummary{sum: n, min: n, max: n, count: 1})
			}
		}
		summaries[docString(raw, "_id")] = summary
		datesByCard[docString(raw, "_id")] = dates
	}
	if cur.Err() != nil {
		return
	}
	restricted := !viewer.IsAdmin && assignedOnlyOn(b, viewer)
	for _, lane := range lanes {
		for i := range lane.Lists {
			list := &lane.Lists[i]
			var summary numericFieldSummary
			var dates listDateRange
			cardCount := 0
			for _, card := range list.Cards {
				if restricted && !slices.Contains(card.Assignees, viewer.ID) {
					continue
				}
				cardCount++
				if entry := datesByCard[card.ID]; entry.cards > 0 {
					dates.include(entry.first, entry.last)
				}
				entry := summaries[card.ID]
				if entry.count > 0 {
					entry.count = 1
					summary.merge(entry)
				}
			}
			if showNumbers && !math.IsInf(summary.sum, 0) && !math.IsNaN(summary.sum) {
				list.NumericFieldTotal = strconv.FormatFloat(summary.sum, 'f', -1, 64)
			}
			if summary.count > 0 {
				list.NumericFieldStats = " (" + strconv.FormatFloat(summary.min, 'f', -1, 64) + "–" +
					strconv.FormatFloat(summary.max, 'f', -1, 64) + ", " + strconv.Itoa(summary.count) + "/" +
					strconv.Itoa(cardCount) + ")"
			}
			if dates.cards > 0 {
				label := func(t time.Time) listDateLabel {
					return listDateLabel{t.UTC().Format(time.RFC3339), formatDateByUserPreference(t, dateFormat, false, time.Local.String())}
				}
				list.FirstFieldDate = label(dates.first)
				if !dates.first.Equal(dates.last) {
					list.LastFieldDate = label(dates.last)
				}
				list.DateFieldStats = " (" + strconv.Itoa(dates.cards) + "/" + strconv.Itoa(cardCount) + ")"
			}
		}
	}
}

func dropdownItemsOf(def bson.M) []cardFieldItem {
	var out []cardFieldItem
	if items, ok := nestedField(def, "settings", "dropdownItems").(bson.A); ok {
		for _, it := range items {
			out = append(out, cardFieldItem{ID: docString(asM(it), "_id"), Name: docString(asM(it), "name")})
		}
	}
	return out
}

// asM is a document however it was decoded: bson.M as the code builds it,
// bson.D as the driver decodes a stored nested document (a bson.M assertion
// on it finds nothing), or map[string]any from JSON; else an empty one.
func asM(v any) bson.M {
	if m, ok := v.(bson.M); ok {
		return m
	}
	if m, ok := v.(map[string]any); ok {
		return bson.M(m)
	}
	if d, ok := v.(bson.D); ok {
		m := bson.M{}
		for _, e := range d {
			m[e.Key] = e.Value
		}
		return m
	}
	return bson.M{}
}

func formatFieldNumber(v any) string {
	switch n := v.(type) {
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64)
	case int32:
		return strconv.Itoa(int(n))
	case int64:
		return strconv.FormatInt(n, 10)
	case string:
		return n
	}
	return ""
}

func (s *Server) templatePlacementTitle(ctx context.Context, collection, boardID, id string) *string {
	if !validID(id) {
		return nil
	}
	var row struct{ Title string }
	if err := s.db.Collection(collection).FindOne(ctx, bson.M{"_id": eq(id), "boardId": eq(boardID)}).Decode(&row); err != nil {
		return nil
	}
	return &row.Title
}

// cardCustomFields are the card's fields (customFieldsWD) and, for the
// picker, every field of the board with whether it is on the card.
func (s *Server) cardCustomFields(ctx context.Context, b *Board, u *User, raw bson.M, format string, includePicker bool) (onCard, all []cardFieldRow) {
	defs := s.cardFieldDefinitions(ctx, b, u)
	kind := docString(raw, "cardKind")
	values := map[string]any{}
	has := map[string]bool{}
	if a, ok := raw["customFields"].(bson.A); ok {
		for _, f := range a {
			id, _ := nestedField(f, "_id").(string)
			has[id] = true
			values[id] = nestedField(f, "value")
		}
	}
	for i, d := range defs {
		id, name, typ := docString(d, "_id"), docString(d, "name"), docString(d, "type")
		row := cardFieldRow{ID: id, Name: name, Type: typ, OnCard: has[id],
			ShowOnMinicard: boardFlag(d, "showOnCard", true), ShowMinicardLabel: d["showLabelOnMiniCard"] == true}
		row.AdminOnly, row.ReadOnly = d["adminOnly"] == true, d["readOnly"] == true
		applies := fieldAppliesToCardKind(d, kind)
		row.ValueEditable = applies && (!row.ReadOnly || b.AdminOf(u.ID))
		if includePicker {
			boardIDs := stringsOf(d["boardIds"])
			if b.Writable(u, "write", nil) || s.anyBoardWritable(ctx, u, boardIDs) {
				row.AccessEditable = b.AdminOf(u.ID) && !s.notAdminOfAll(ctx, u, boardIDs)
				row.DefinitionEditable = !row.AdminOnly || u.IsAdmin || row.AccessEditable
			}
			row.DefinitionDeletable = row.DefinitionEditable && b.Writable(u, "write", nil) && (!row.ReadOnly || row.AccessEditable || u.IsAdmin)
			row.ShowListTotal = d["showSumAtTopOfList"] == true
			if typ == "dropdown" || typ == "dropdownMultiSelect" {
				row.DefinitionOptions = dropdownItemsOf(d)
			}
			if typ == "currency" {
				row.CurrencyChoices = customFieldCurrencyChoices(docString(asM(d["settings"]), "currencyCode"))
			} else if typ == "stringtemplate" {
				settings := asM(d["settings"])
				row.TemplateFormat = docString(settings, "stringtemplateFormat")
				row.TemplateSeparator = docString(settings, "stringtemplateSeparator")
			}
			row.PickerIndex = i
			row.AddToNewCards = d["automaticallyOnCard"] == true
			row.AddToAllCards = d["alwaysOnCard"] == true
			kinds := stringsOf(d["cardKinds"])
			row.StoryOnly = slices.Contains(kinds, "story")
			row.TaskOnly = slices.Contains(kinds, "task")
			if applies || row.DefinitionEditable {
				all = append(all, row)
			}
		}
		if !applies || !has[id] {
			continue
		}
		v := values[id]
		row.Set = v != nil && v != ""
		switch typ {
		case "checkbox":
			row.Checked = v == true
		case "number":
			row.Text, row.Edit = formatFieldNumber(v), formatFieldNumber(v)
		case "currency":
			row.Edit = formatFieldNumber(v)
			if row.Set {
				row.Text = strings.TrimSpace(formatFieldNumber(v) + " " + docString(asM(d["settings"]), "currencyCode"))
			}
		case "date":
			row.Date = dueDateOf(v)
			row.Set = row.Date.Set()
			if row.Set {
				row.Text = row.Date.Show(format)
			}
		case "dropdown":
			row.Items = dropdownItemsOf(d)
			for i := range row.Items {
				if row.Items[i].ID == v {
					row.Items[i].Selected, row.Text = true, row.Items[i].Name
				}
			}
		case "dropdownMultiSelect":
			row.Items = dropdownItemsOf(d)
			var names []string
			if ids, ok := v.(bson.A); ok {
				for _, id := range ids {
					for i := range row.Items {
						if row.Items[i].ID == id {
							row.Items[i].Selected = true
							names = append(names, row.Items[i].Name)
						}
					}
				}
			}
			row.Text = strings.Join(names, ", ")
			row.Set = len(names) > 0
		case "stringtemplate":
			var list []any
			if a, ok := v.(bson.A); ok {
				for _, x := range a {
					if str, ok := x.(string); ok {
						row.Strings = append(row.Strings, str)
						list = append(list, str)
					}
				}
			}
			settings := asM(d["settings"])
			context := map[string]string{"card.title": docString(raw, "title"), "board.title": b.Title}
			if title := s.templatePlacementTitle(ctx, "lists", b.ID, docString(raw, "listId")); title != nil {
				context["list.title"] = *title
			}
			if title := s.templatePlacementTitle(ctx, "swimlanes", b.ID, docString(raw, "swimlaneId")); title != nil {
				context["swimlane.title"] = *title
			}
			row.Text = formatStringTemplate(list, docString(settings, "stringtemplateFormat"), docString(settings, "stringtemplateSeparator"), context)
			row.Set = len(row.Strings) > 0
		default:
			if str, ok := v.(string); ok {
				row.Text, row.Edit = str, str
			} else if v != nil {
				row.Text = formatFieldNumber(v)
			}
		}
		// The types the card details edit; the others are shown.
		switch typ {
		case "text", "number", "checkbox", "currency", "date", "dropdown", "dropdownMultiSelect", "stringtemplate":
			row.Editable = row.ValueEditable
		}
		row.Title = name
		if row.Set && row.Text != "" {
			row.Title = name + ": " + row.Text
		}
		onCard = append(onCard, row)
	}
	return onCard, all
}

func (s *Server) cardCustomFieldRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /b/{board}/cards/{card}/kind", s.page(s.setCardKindPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/custom-fields/{field}/delete", s.page(s.deleteCardFieldDefinitionPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/custom-fields/{field}/toggle", s.page(s.toggleCardCustomFieldPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/custom-fields/{field}", s.page(s.cardCustomFieldValuePage))
	m.HandleFunc("POST /b/{board}/custom-fields", s.page(s.createCustomFieldPage))
}

func (s *Server) setCardKindPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, _, ok := s.checklistTarget(w, r, u, false)
	if !ok {
		return
	}
	ctx := r.Context()
	if c.Archived || c.Type == "cardType-linkedCard" || c.Type == "cardType-linkedBoard" || !b.WritableIn(ctx, s, u, "write", c) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	kind := r.FormValue("kind")
	if kind != "" && kind != "story" && kind != "task" {
		http.Error(w, "Invalid card kind", http.StatusBadRequest)
		return
	}
	cards := s.db.Collection("cards")
	filter := bson.M{"_id": eq(c.ID), "boardId": b.ID, "archived": bson.M{"$ne": true}, "deletedAt": nil}
	update := bson.M{"$unset": bson.M{"cardKind": ""}}
	if kind != "" {
		update = bson.M{"$set": bson.M{"cardKind": kind}}
		var raw bson.M
		if err := cards.FindOne(ctx, filter).Decode(&raw); err != nil {
			http.NotFound(w, r)
			return
		}
		fields, _ := raw["customFields"].(bson.A)
		have := make(map[string]bool, len(fields))
		for _, field := range fields {
			id, _ := nestedField(field, "_id").(string)
			have[id] = true
		}
		add := bson.A{}
		for _, def := range s.cardFieldDefinitions(ctx, b, u) {
			id := docString(def, "_id")
			if id != "" && !have[id] && slices.Contains(stringsOf(def["cardKinds"]), kind) {
				add = append(add, bson.M{"_id": id, "value": nil}) // document, not a filter
			}
		}
		if len(add) > 0 {
			// A concurrent value change forces a retry instead of losing it
			// or adding another entry for a field that was just assigned.
			if current, exists := raw["customFields"]; exists {
				filter["customFields"] = bson.M{"$eq": current}
			} else {
				filter["customFields"] = bson.M{"$exists": false}
			}
			update["$push"] = bson.M{"customFields": bson.M{"$each": add}}
		}
	}
	res, err := cards.UpdateOne(ctx, filter, update)
	if err != nil {
		http.Error(w, "Could not save card kind", http.StatusInternalServerError)
		return
	}
	if res.MatchedCount == 0 {
		http.Error(w, "Card changed", http.StatusConflict)
		return
	}
	s.backToCard(w, r, b, c)
}

// createCustomFieldPage is createCustomFieldPopup from the card's picker: a
// field of the board, shown on cards, by whoever may change the board - as
// the REST API's - with WeKan's createCustomField activity; back to the card.
func (s *Server) createCustomFieldPage(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.writableBoard(r.Context(), r.PathValue("board"), u)
	if b == nil {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	name, typ := strings.TrimSpace(r.FormValue("name")), r.FormValue("type")
	if name == "" || len(name) > 200 || !customFieldTypes[typ] {
		http.Error(w, "a name and a known type are needed", http.StatusBadRequest)
		return
	}
	id := randomID()
	// The last of the board's fields (WeKan's Card Settings: + adds the last item).
	n, _ := s.db.Collection("customFields").CountDocuments(r.Context(), bson.M{"boardIds": eq(b.ID)})
	if _, err := s.db.Collection("customFields").InsertOne(r.Context(), bson.M{"_id": id, "name": name, "type": typ, "settings": bson.M{}, "sort": n, // inserted, not a filter
		"showOnCard": true, "automaticallyOnCard": false, "alwaysOnCard": false, "showLabelOnMiniCard": false,
		"showSumAtTopOfList": false, "boardIds": bson.A{b.ID}, "createdAt": time.Now().UTC()}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.activity(r.Context(), u.ID, "createCustomField", bson.M{"boardId": b.ID, "customFieldId": id, "customFieldName": name})
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	to := "/b/" + b.ID + "/" + b.Slug
	var c Card
	if card := r.FormValue("card"); validID(card) && s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(card), "boardId": eq(b.ID)}).Decode(&c) == nil {
		to += "/" + c.ID
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// fieldWriteError answers a setCardCustomField refusal as a page does.
func fieldWriteError(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if me, ok := err.(*methodError); ok {
		switch me.Code {
		case "not-authorized":
			code = http.StatusForbidden
		case "not-found", "custom-field-not-found", "custom-field-not-on-card":
			code = http.StatusNotFound
		}
	}
	http.Error(w, err.Error(), code)
}

// toggleCardCustomFieldPage is cardCustomFieldsPopup's js-select-field.
func (s *Server) toggleCardCustomFieldPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, _, ok := s.checklistTarget(w, r, u, false)
	if !ok {
		return
	}
	var raw bson.M
	_ = s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(c.ID)}).Decode(&raw)
	on := true
	if a, ok := raw["customFields"].(bson.A); ok {
		for _, f := range a {
			if nestedField(f, "_id") == r.PathValue("field") {
				on = false
			}
		}
	}
	if _, err := s.setCardCustomField(r, u, c.ID, r.PathValue("field"), "assigned", func(bson.M) (any, error) { return on, nil }); err != nil {
		fieldWriteError(w, err)
		return
	}
	s.backToCard(w, r, b, c)
}

// Deleting from the picker detaches a shared field from the current board.
func (s *Server) deleteCardFieldDefinitionPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, _, ok := s.checklistTarget(w, r, u, false)
	if !ok {
		return
	}
	ctx := r.Context()
	if !b.Writable(u, "write", nil) || !b.WritableIn(ctx, s, u, "write", c) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	id := r.PathValue("field")
	fields := s.db.Collection("customFields")
	filter := bson.M{"_id": eq(id), "boardIds": b.ID}
	var doc bson.M
	if !validID(id) || fields.FindOne(ctx, filter).Decode(&doc) != nil {
		http.NotFound(w, r)
		return
	}
	ids := stringsOf(doc["boardIds"])
	if (doc["adminOnly"] == true || doc["readOnly"] == true) && !u.IsAdmin && s.notAdminOfAll(ctx, u, ids) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	// Match the saved bindings and admin-only flag so a concurrent change
	// cannot turn a detach into a delete or widen the authorized scope.
	filter["boardIds"] = bson.M{"$eq": doc["boardIds"]}
	for _, flag := range []string{"adminOnly", "readOnly"} {
		filter[flag] = bson.M{"$ne": true}
		if doc[flag] == true {
			filter[flag] = true
		}
	}
	var changed int64
	var err error
	if len(ids) > 1 {
		var result *mongo.UpdateResult
		result, err = fields.UpdateOne(ctx, filter, bson.M{"$pull": bson.M{"boardIds": b.ID}})
		if err == nil {
			changed = result.ModifiedCount
		}
	} else {
		var result *mongo.DeleteResult
		result, err = fields.DeleteOne(ctx, filter)
		if err == nil {
			changed = result.DeletedCount
		}
	}
	if err != nil {
		http.Error(w, "Could not delete custom field", http.StatusInternalServerError)
		return
	}
	if changed == 0 {
		http.Error(w, "Custom field changed", http.StatusConflict)
		return
	}
	s.removeCustomFieldValues(r, u, b.ID, doc, bson.A{b.ID})
	s.backToCard(w, r, b, c)
}

var currencyJunk = regexp.MustCompile(`[^0-9.,+-]`)

// parseFieldValue is the value of a form for a field's type, as WeKan's
// cardCustomField-* editors make it: an empty one clears it.
func parseFieldValue(r *http.Request, def bson.M) (any, error) {
	bad := &methodError{"invalid-custom-field-value", "invalid-custom-field-value"}
	v := r.FormValue("value")
	switch docString(def, "type") {
	case "text":
		if len(v) > 100000 {
			return nil, bad
		}
		if strings.TrimSpace(v) == "" {
			return nil, nil
		}
		return v, nil
	case "number", "currency":
		t := strings.TrimSpace(v)
		if docString(def, "type") == "currency" {
			t = currencyJunk.ReplaceAllString(t, "")
			// 123,45 is 123.45 (the decimal comma); 1,234.5 keeps its point.
			if strings.Contains(t, ",") && !strings.Contains(t, ".") {
				t = strings.Replace(t, ",", ".", 1)
			}
			t = strings.ReplaceAll(t, ",", "")
		}
		if t == "" {
			return nil, nil
		}
		n, err := strconv.ParseFloat(t, 64)
		if err != nil || n != n || n > 1e300 || n < -1e300 {
			return nil, bad
		}
		return n, nil
	case "checkbox":
		return v == "true" || v == "on" || v == "1", nil
	case "date":
		at, del, why := datePickerValue(r)
		if why != "" {
			return nil, bad
		}
		if del {
			return nil, nil
		}
		return *at, nil
	case "dropdown":
		if v == "" {
			return nil, nil
		}
		for _, it := range dropdownItemsOf(def) {
			if it.ID == v {
				return v, nil
			}
		}
		return nil, bad
	case "dropdownMultiSelect":
		// The items ticked, each one of the field's, once.
		known := map[string]bool{}
		for _, it := range dropdownItemsOf(def) {
			known[it.ID] = true
		}
		out, seen := bson.A{}, map[string]bool{}
		for _, id := range r.PostForm["value"] {
			if id == "" {
				continue
			}
			if !known[id] {
				return nil, bad
			}
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
		if len(out) == 0 {
			return nil, nil
		}
		return out, nil
	case "stringtemplate":
		// The items written, the blank ones dropped (cardCustomField-stringtemplate).
		out := bson.A{}
		for _, item := range r.PostForm["value"] {
			if strings.TrimSpace(item) == "" {
				continue
			}
			if len(item) > 10000 || len(out) >= 200 {
				return nil, bad
			}
			out = append(out, item)
		}
		if len(out) == 0 {
			return nil, nil
		}
		return out, nil
	}
	return nil, &methodError{"not-authorized", "not editable here"}
}

// cardCustomFieldValuePage is a cardCustomField-* editor's save.
func (s *Server) cardCustomFieldValuePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, _, ok := s.checklistTarget(w, r, u, false)
	if !ok {
		return
	}
	if !s.boardAllows(r.Context(), b.ID, "allowsCustomFields") {
		http.Error(w, "this board does not use custom fields", http.StatusForbidden)
		return
	}
	if _, err := s.setCardCustomField(r, u, c.ID, r.PathValue("field"), "value", func(def bson.M) (any, error) { return parseFieldValue(r, def) }); err != nil {
		fieldWriteError(w, err)
		return
	}
	s.backToCard(w, r, b, c)
}
