package web

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Editing a custom field and its dropdown items, as Node.js WeKan
// (server/models/customFields.js): write access to the board, and only a field
// of that board.
func (s *Server) apiFieldRoutes(m *http.ServeMux) {
	field := "/api/boards/{board}/custom-fields/{field}"
	m.HandleFunc("PUT "+field, s.api(s.apiEditCustomField))
	m.HandleFunc("POST "+field+"/dropdown-items", s.api(s.apiAddDropdownItems))
	m.HandleFunc("PUT "+field+"/dropdown-items/{item}", s.api(s.apiEditDropdownItem))
	m.HandleFunc("DELETE "+field+"/dropdown-items/{item}", s.api(s.apiDeleteDropdownItem))
}

// fieldOf is the board's custom field of the request, or 404.
func (s *Server) fieldOf(w http.ResponseWriter, r *http.Request, b *Board) bson.M {
	id := r.PathValue("field")
	var f bson.M
	if !validID(id) || s.db.Collection("customFields").FindOne(r.Context(), bson.M{"_id": eq(id), "boardIds": b.ID}).Decode(&f) != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Custom field not found"})
		return nil
	}
	return f
}

var customFieldFlags = []string{"showOnCard", "automaticallyOnCard", "alwaysOnCard", "showLabelOnMiniCard", "showSumAtTopOfList"}

var customFieldImportPatterns = map[string]*regexp.Regexp{
	"jiraEstimateFieldId":      regexp.MustCompile(`^customfield_[0-9]{1,20}$`),
	"openProjectChoiceBinding": regexp.MustCompile(`^[a-f0-9]{64}$`),
	"openProjectCommentKey":    regexp.MustCompile(`^custom(Field|Comment)[1-9][0-9]{0,15}$`),
}

var openProjectOptionPatterns = map[string]*regexp.Regexp{
	"openProjectParentHref": regexp.MustCompile(`^/api/v3/custom_field_items/[1-9][0-9]{0,15}$`),
	"openProjectHref":       regexp.MustCompile(`^/api/v3/(users|groups|placeholder_users|versions|custom_options|custom_field_items)/[1-9][0-9]{0,15}$`),
	"openProjectWeight":     regexp.MustCompile(`^[+-]?[0-9]{1,40}(\.[0-9]{1,40})?([eE][+-]?[0-9]{1,4})?$`),
}

func validCustomFieldDropdownItems(value any) bool {
	items, ok := value.([]any)
	if !ok {
		return false
	}
	seen := make(map[string]bool, len(items))
	for _, raw := range items {
		option, ok := raw.(map[string]any)
		if !ok {
			return false
		}
		id, _ := option["_id"].(string)
		name, _ := option["name"].(string)
		if id == "" || strings.TrimSpace(name) == "" || strings.ContainsRune(id, 0) ||
			strings.ContainsRune(name, 0) || seen[id] {
			return false
		}
		seen[id] = true
		for key, pattern := range openProjectOptionPatterns {
			if value, present := option[key]; present {
				text, ok := value.(string)
				if !ok || !pattern.MatchString(text) {
					return false
				}
			}
		}
		for _, key := range []string{"openProjectLabel", "openProjectShort"} {
			if value, present := option[key]; present {
				text, ok := value.(string)
				if !ok || strings.ContainsRune(text, 0) || utf16Len(text) > 500 {
					return false
				}
			}
		}
		if value, present := option["openProjectUnweighted"]; present {
			if _, ok := value.(bool); !ok {
				return false
			}
		}
	}
	return true
}

func validCustomFieldImportSettings(settings map[string]any) bool {
	for _, key := range []string{"currencyCode", "stringtemplateFormat", "stringtemplateSeparator"} {
		if value, present := settings[key]; present {
			text, ok := value.(string)
			if !ok || strings.ContainsRune(text, 0) {
				return false
			}
		}
	}
	for _, key := range []string{
		"jiraDateOnly", "jiraDateTime", "openProjectDateOnly",
		"openProjectDerivedDate", "openProjectLink", "openProjectFormattable",
	} {
		if value, present := settings[key]; present {
			if _, ok := value.(bool); !ok {
				return false
			}
		}
	}
	for key, pattern := range customFieldImportPatterns {
		if value, present := settings[key]; present {
			text, ok := value.(string)
			if !ok || !pattern.MatchString(text) {
				return false
			}
		}
	}
	for key, allowed := range map[string][]string{
		"jiraTimeField":                  {"original", "remaining"},
		"openProjectEmptyChoiceResource": {"principals", "versions", "custom_field_items", "custom_options"},
		"openProjectScalarType":          {"Integer", "Float", "Boolean", "String", "DateTime"},
	} {
		if value, present := settings[key]; present {
			text, ok := value.(string)
			if !ok || !slices.Contains(allowed, text) {
				return false
			}
		}
	}
	if value, present := settings["jiraEstimateUnit"]; present {
		text, ok := value.(string)
		if !ok || strings.ContainsRune(text, 0) || utf16Len(text) > 80 {
			return false
		}
	}
	if items, present := settings["dropdownItems"]; present {
		return validCustomFieldDropdownItems(items)
	}
	return true
}

func customFieldSettingsObject(r *http.Request, value any) (map[string]any, bool) {
	if settings, ok := value.(map[string]any); ok && settings != nil {
		return settings, true
	}
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if contentType != "application/x-www-form-urlencoded" && contentType != "multipart/form-data" {
		return nil, false
	}
	text, ok := value.(string)
	if !ok || len(r.PostForm["settings"]) != 1 {
		return nil, false
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(text), &settings); err != nil || settings == nil {
		return nil, false
	}
	return settings, true
}

func (s *Server) apiEditCustomField(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	f := s.fieldOf(w, r, b)
	if f == nil {
		return
	}
	var req map[string]any
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	set := bson.M{}
	if v, ok := req["name"]; ok {
		name, _ := v.(string)
		if name = strings.TrimSpace(name); name == "" || len(name) > 200 {
			apiError(w, http.StatusBadRequest, "a custom field needs a name")
			return
		}
		set["name"] = name
	}
	if v, ok := req["type"]; ok {
		typ, _ := v.(string)
		if !customFieldTypes[typ] {
			apiError(w, http.StatusInternalServerError, "Could not update custom field")
			return
		}
		set["type"] = typ
	}
	if v, ok := req["settings"]; ok {
		settings, isMap := customFieldSettingsObject(r, v)
		if !isMap {
			apiError(w, http.StatusInternalServerError, "Could not update custom field")
			return
		}
		if !validCustomFieldImportSettings(settings) {
			apiError(w, http.StatusBadRequest, "Invalid Jira or OpenProject custom-field settings")
			return
		}
		set["settings"] = cleanImported(settings, "")
	}
	for _, k := range customFieldFlags {
		if v, ok := req[k]; ok {
			set[k] = isTrue(v)
		}
	}
	if len(set) > 0 {
		if _, err := s.db.Collection("customFields").UpdateOne(r.Context(), bson.M{"_id": f["_id"], "boardIds": b.ID}, bson.M{"$set": set}); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"_id": f["_id"]})
}

func dropdownName(v any) (string, bool) {
	name, ok := v.(string)
	return name, ok && len(name) <= 1000
}

func (s *Server) apiAddDropdownItems(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	f := s.fieldOf(w, r, b)
	if f == nil {
		return
	}
	var req struct {
		Items []any `json:"items"`
	}
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	items := bson.A{}
	for _, v := range req.Items {
		if name, ok := dropdownName(v); ok { // WeKan keeps the names, skips anything else
			items = append(items, bson.M{"_id": randomString(idAlphabet, 6), "name": name}) // inserted, not a filter
		}
	}
	if len(items) > 0 {
		if _, err := s.db.Collection("customFields").UpdateOne(r.Context(), bson.M{"_id": f["_id"]},
			bson.M{"$push": bson.M{"settings.dropdownItems": bson.M{"$each": items}}}); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"_id": f["_id"]})
}

func (s *Server) apiEditDropdownItem(w http.ResponseWriter, r *http.Request, u *User) {
	s.apiMutateDropdownItem(w, r, u, false)
}

func (s *Server) apiMutateDropdownItem(w http.ResponseWriter, r *http.Request, u *User, remove bool) {
	b := s.apiBoardFor(w, r, u, true)
	if b == nil {
		return
	}
	notFound := func() {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Dropdown item not found"})
	}
	fieldID := r.PathValue("field")
	var field bson.M
	if !validID(fieldID) {
		notFound()
		return
	}
	ctx := r.Context()
	err := s.db.Collection("customFields").FindOne(ctx, bson.M{"_id": eq(fieldID), "boardIds": b.ID}).Decode(&field)
	if errors.Is(err, mongo.ErrNoDocuments) {
		notFound()
		return
	}
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	item := r.PathValue("item")
	settings, _ := field["settings"].(bson.D)
	previous, _ := docMap(settings)["dropdownItems"].(bson.A)
	index := slices.IndexFunc(previous, func(value any) bool {
		option, _ := value.(bson.D)
		return docMap(option)["_id"] == item
	})
	if index < 0 {
		notFound()
		return
	}
	if (field["adminOnly"] == true || field["readOnly"] == true) && !u.IsAdmin && !b.AdminOf(u.ID) {
		apiError(w, http.StatusForbidden, "Dropdown mutation forbidden")
		return
	}
	items := slices.Clone(previous)
	replyID := item
	if remove {
		items = slices.Delete(items, index, index+1)
		replyID = fieldID
	} else {
		var req map[string]any
		if err := decodeJSON(r, &req); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		value, present := req["name"]
		if !present {
			writeJSON(w, http.StatusOK, map[string]string{"_id": item})
			return
		}
		name, ok := dropdownName(value)
		if !ok || strings.TrimSpace(name) == "" || strings.ContainsRune(name, 0) {
			apiError(w, http.StatusBadRequest, "a dropdown item's name is text")
			return
		}
		items[index] = renamedDropdownOption(previous[index].(bson.D), name)
	}
	saved, err := s.saveDropdownOptions(ctx, field["_id"], b.ID, previous, items)
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !saved {
		apiError(w, http.StatusConflict, "Dropdown options changed")
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]string{"_id": replyID})
}

func renamedDropdownOption(option bson.D, name string) bson.D {
	updated := append(bson.D(nil), option...)
	for i := range updated {
		if updated[i].Key == "name" {
			updated[i].Value = name
			return updated
		}
	}
	return append(updated, bson.E{Key: "name", Value: name})
}

func (s *Server) saveDropdownOptions(ctx context.Context, fieldID any, boardID string, previous, items bson.A) (bool, error) {
	filter := bson.M{"_id": fieldID, "boardIds": boardID,
		"settings.dropdownItems": bson.M{"$eq": previous}}
	result, err := s.db.Collection("customFields").UpdateOne(ctx, filter,
		bson.M{"$set": bson.M{"settings.dropdownItems": items}})
	if err != nil {
		return false, err
	}
	return result.MatchedCount == 1, nil
}

func (s *Server) apiDeleteDropdownItem(w http.ResponseWriter, r *http.Request, u *User) {
	s.apiMutateDropdownItem(w, r, u, true)
}
