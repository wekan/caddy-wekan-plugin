package web

// Two of Meteor's client collection writes that WeKan's pages and specs send
// with their allow rules, as Weddy answers them: /integrations/update
// (server/permissions/integrations.js) and /customFields/update
// (server/permissions/customFields.js). Each takes a $set of the fields a
// page edits and nothing else - another operator or field is denied as
// Meteor denies a write no allow rule accepts - and a write that moves the
// document to another board is RepointBleed (security_attempts.go), refused
// and recorded. Each records a move FIRST, before deciding: neither accepts
// boardId or boardIds at all, so a move it records is always one it refuses.

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var accessDenied = &methodError{"403", "Access denied"}

// selectorID is a collection write's selector: an id, or {_id: id}.
func selectorID(args []json.RawMessage) string {
	if len(args) == 0 {
		return ""
	}
	var sel struct {
		ID string `json:"_id"`
	}
	if json.Unmarshal(args[0], &sel) != nil {
		_ = json.Unmarshal(args[0], &sel.ID)
	}
	if !validID(sel.ID) {
		return ""
	}
	return sel.ID
}

// setOnly is the modifier's $set, when $set is all it has.
func setOnly(args []json.RawMessage) (map[string]any, bool) {
	var mod map[string]any
	if len(args) < 2 || json.Unmarshal(args[1], &mod) != nil || len(mod) != 1 {
		return nil, false
	}
	set, ok := mod["$set"].(map[string]any)
	return set, ok && len(set) > 0
}

// methodUpdateIntegration: a board admin's - or a site admin's - edit of a
// webhook of their board: its title, address (checked as a new one is),
// whether it is on, its activities, token, type and Mattermost direct
// messages. A bot keeps listening to the dispatch only.
func (s *Server) methodUpdateIntegration(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	s.noteDeniedCollectionWrite(r, u, "/integrations/update", args)
	ctx := r.Context()
	id := selectorID(args)
	var hook bson.M
	if id == "" || s.db.Collection("integrations").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&hook) != nil {
		return nil, accessDenied
	}
	boardID := docString(hook, "boardId")
	var b Board
	if !u.IsAdmin && (s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(boardID)}).Decode(&b) != nil || !b.AdminOf(u.ID)) {
		return nil, accessDenied
	}
	if s.refuseWebhookWrite(r, u, "ddp:integrations.update", "Changed webhook "+id+" while webhooks are turned off.") {
		return nil, webhooksOffError
	}
	set, ok := setOnly(args)
	if !ok {
		return nil, accessDenied
	}
	out := bson.M{}
	for k, v := range set {
		switch k {
		case "title", "token":
			str, isStr := v.(string)
			if !isStr || len(str) > 1000 {
				return nil, accessDenied
			}
			out[k] = str
		case "url":
			str, _ := v.(string)
			if why := s.validateWebhookURL(ctx, str); why != "" {
				return nil, &methodError{"invalid-webhook-url", why}
			}
			out[k] = str
		case "enabled", "mattermostDirectMessages":
			on, isBool := v.(bool)
			if !isBool {
				return nil, accessDenied
			}
			out[k] = on
		case "type":
			if v != "outgoing-webhooks" && v != "bidirectional-webhooks" {
				return nil, accessDenied
			}
			out[k] = v
		case "activities":
			list, isList := v.([]any)
			if !isList || hook["bot"] == true {
				return nil, accessDenied
			}
			acts := bson.A{}
			for _, a := range list {
				str, isStr := a.(string)
				if !isStr || len(str) > 100 {
					return nil, accessDenied
				}
				acts = append(acts, str)
			}
			out[k] = acts
		default:
			return nil, accessDenied
		}
	}
	out["modifiedAt"] = time.Now().UTC()
	res, err := s.db.Collection("integrations").UpdateOne(ctx, bson.M{"_id": eq(id), "boardId": eq(boardID)}, bson.M{"$set": out})
	if err != nil {
		return nil, err
	}
	s.hub.publishFrom(boardID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return res.ModifiedCount, nil
}

// methodUpdateCustomField: an edit of a custom field's definition by
// somebody who may write to one of its boards - its name, type, settings and
// where it shows. An admin-only field, or one being made admin-only, needs a
// board admin of every board it is on; anyone else is AdminFieldBleed.
func (s *Server) methodUpdateCustomField(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	s.noteDeniedCollectionWrite(r, u, "/customFields/update", args)
	ctx := r.Context()
	id := selectorID(args)
	var f bson.M
	if id == "" || s.db.Collection("customFields").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&f) != nil {
		return nil, accessDenied
	}
	boardIDs := stringsOf(f["boardIds"])
	set, ok := setOnly(args)
	if !ok || !s.anyBoardWritable(ctx, u, boardIDs) {
		return nil, accessDenied
	}
	out := bson.M{}
	typedSettings := bson.M{}
	for k, v := range set {
		switch {
		case k == "name":
			name, _ := v.(string)
			if name = strings.TrimSpace(name); name == "" || len(name) > 200 {
				return nil, accessDenied
			}
			out[k] = name
		case k == "type":
			typ, _ := v.(string)
			if !customFieldTypes[typ] {
				return nil, accessDenied
			}
			out[k] = typ
		case k == "settings":
			settings, isMap := v.(map[string]any)
			if !isMap {
				return nil, accessDenied
			}
			out[k] = cleanImported(settings, "")
		case k == "settings.currencyCode":
			code, ok := v.(string)
			if !ok || f["type"] != "currency" ||
				!slices.ContainsFunc(customFieldCurrencies, func(choice customFieldCurrency) bool { return choice.Code == code }) {
				return nil, accessDenied
			}
			typedSettings["currencyCode"] = code
		case k == "settings.stringtemplateFormat" || k == "settings.stringtemplateSeparator":
			text, ok := v.(string)
			if !ok || f["type"] != "stringtemplate" || len(text) > 8192 || strings.ContainsRune(text, 0) {
				return nil, accessDenied
			}
			typedSettings[strings.TrimPrefix(k, "settings.")] = text
		case k == "settings.dropdownItems":
			if f["type"] != "dropdown" && f["type"] != "dropdownMultiSelect" {
				return nil, accessDenied
			}
			items, ok := editedDropdownItems(f, v)
			if !ok {
				return nil, accessDenied
			}
			typedSettings["dropdownItems"] = items
		case k == "cardKinds":
			kinds, ok := v.([]any)
			if !ok {
				return nil, accessDenied
			}
			seen := map[string]bool{}
			valid := bson.A{}
			for _, value := range kinds {
				kind, ok := value.(string)
				if !ok || (kind != "story" && kind != "task") || seen[kind] {
					return nil, accessDenied
				}
				seen[kind] = true
				valid = append(valid, kind)
			}
			out[k] = valid
		case k == "sort":
			// Its place among the board's fields (Card Settings' drag).
			n, isNum := v.(float64)
			if !isNum || n < 0 || n > 1e6 {
				return nil, accessDenied
			}
			out[k] = n
		case k == "adminOnly" || k == "readOnly" || isCustomFieldFlag(k):
			on, isBool := v.(bool)
			if !isBool {
				return nil, accessDenied
			}
			out[k] = on
		default:
			return nil, accessDenied
		}
	}
	if (f["adminOnly"] == true || out["adminOnly"] != nil || out["readOnly"] != nil) &&
		!u.IsAdmin && s.notAdminOfAll(ctx, u, boardIDs) {
		if f["adminOnly"] == true || out["adminOnly"] != nil {
			s.recordSecurity(r, securityEvent{Key: "authz.admin-only-field", Action: "blocked", Source: "ddp:customFields.definition", UserID: u.ID,
				Detail: "Tried to change an admin-only custom field without being an admin of its boards."})
		}
		return nil, accessDenied
	}
	filter := bson.M{"_id": eq(id), "boardIds": bson.M{"$eq": f["boardIds"]}, "adminOnly": bson.M{"$ne": true}}
	if f["adminOnly"] == true {
		filter["adminOnly"] = true
	}
	if len(typedSettings) > 0 {
		if set["settings"] != nil || set["type"] != nil {
			return nil, accessDenied
		}
		filter["type"] = f["type"]
		if _, changesDropdown := typedSettings["dropdownItems"]; changesDropdown {
			filter["settings.dropdownItems"] = bson.M{"$eq": nestedField(f, "settings", "dropdownItems")}
		}
		if settings, exists := f["settings"]; exists && settings == nil {
			filter["settings"] = nil
			out["settings"] = typedSettings
		} else {
			for key, field := range map[string]string{
				"currencyCode":            "settings.currencyCode",
				"stringtemplateFormat":    "settings.stringtemplateFormat",
				"stringtemplateSeparator": "settings.stringtemplateSeparator",
				"dropdownItems":           "settings.dropdownItems",
			} {
				if value, ok := typedSettings[key]; ok {
					out[field] = value
				}
			}
		}
	}
	res, err := s.db.Collection("customFields").UpdateOne(ctx, filter, bson.M{"$set": out})
	if err != nil {
		return nil, err
	}
	if res.MatchedCount == 0 {
		return nil, accessDenied
	}
	// WeKan's CustomFields.after.update: a field always on cards is added to
	// every card of its boards.
	if out["alwaysOnCard"] == true || (f["alwaysOnCard"] == true && out["alwaysOnCard"] == nil) {
		s.addToAllCards(ctx, id, boardIDs)
	}
	for _, bid := range boardIDs {
		s.hub.publishFrom(bid, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	return res.ModifiedCount, nil
}

type dropdownOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Check the picker snapshot before replacing the option list, and keep metadata
// belonging to existing option IDs.
func editedDropdownItems(definition bson.M, payload any) (bson.A, bool) {
	var edit struct {
		Previous []dropdownOption `json:"previous"`
		Items    []dropdownOption `json:"items"`
	}
	data, err := json.Marshal(payload)
	if err != nil || json.Unmarshal(data, &edit) != nil || edit.Previous == nil || edit.Items == nil || len(edit.Items) > 500 {
		return nil, false
	}
	current, _ := nestedField(definition, "settings", "dropdownItems").(bson.A)
	if len(edit.Previous) != len(current) {
		return nil, false
	}
	old := make(map[string]bson.D, len(current))
	for i, raw := range current {
		option, ok := raw.(bson.D)
		if !ok {
			return nil, false
		}
		fields := docMap(option)
		id, name := docString(fields, "_id"), docString(fields, "name")
		if id == "" || edit.Previous[i] != (dropdownOption{ID: id, Name: name}) {
			return nil, false
		}
		old[id] = option
	}
	items := make(bson.A, 0, len(edit.Items))
	used := make(map[string]bool, len(edit.Items))
	for _, option := range edit.Items {
		name, ok := dropdownName(strings.TrimSpace(option.Name))
		if !ok || name == "" || strings.ContainsRune(name, 0) {
			return nil, false
		}
		var item bson.D
		if option.ID == "" {
			id := randomString(idAlphabet, 6)
			for old[id] != nil || used[id] {
				id = randomString(idAlphabet, 6)
			}
			option.ID = id
			item = bson.D{{Key: "_id", Value: id}, {Key: "name", Value: name}}
		} else {
			if old[option.ID] == nil || used[option.ID] {
				return nil, false
			}
			item = renamedDropdownOption(old[option.ID], name)
		}
		used[option.ID] = true
		items = append(items, item)
	}
	return items, true
}

func isCustomFieldFlag(k string) bool {
	for _, f := range customFieldFlags {
		if f == k {
			return true
		}
	}
	return false
}

// anyBoardWritable is WeKan's allowIsAnyBoardMemberWithWriteAccess.
func (s *Server) anyBoardWritable(ctx context.Context, u *User, ids []string) bool {
	for _, id := range ids {
		var b Board
		if validID(id) && s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&b) == nil && b.Writable(u, "write", nil) {
			return true
		}
	}
	return false
}

// addToAllCards is WeKan's CustomFields.addToAllCards: the field, with no
// value, on every card of its boards that has it not yet.
func (s *Server) addToAllCards(ctx context.Context, fieldID string, boardIDs []string) {
	ids := bson.A{}
	for _, b := range boardIDs {
		ids = append(ids, b)
	}
	if len(ids) == 0 {
		return
	}
	_, _ = s.db.Collection("cards").UpdateMany(ctx, bson.M{"boardId": dbIn(ids), "customFields": bson.M{"$not": bson.M{"$elemMatch": bson.M{"_id": eq(fieldID)}}}},
		bson.M{"$push": bson.M{"customFields": bson.M{"_id": fieldID, "value": nil}}}) // inserted, not a filter
}
