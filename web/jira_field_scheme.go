package web

import (
	"math"
	"regexp"
	"strings"
)

var jiraFieldKey = regexp.MustCompile(`(?i)^[a-z0-9._:-]{1,128}$`)
var jiraFieldOperation = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

func jiraFieldParameters(source any) map[string]any {
	params := map[string]any{}
	if value, ok := jiraComponentValue(source, "description").(string); ok && utf16Len(value) <= 4000 && !strings.ContainsRune(value, 0) {
		params["description"] = value
	}
	if required, ok := jiraComponentValue(source, "isRequired").(bool); ok {
		params["isRequired"] = required
	}
	if renderer := strOf(jiraComponentValue(source, "rendererType")); jiraFieldKey.MatchString(renderer) {
		params["rendererType"] = renderer
	}
	return params
}

func jiraFieldScheme(source any) map[string]any {
	id := jiraIssueID(jiraComponentValue(source, "id"))
	name := jiraProjectDisplayText(source, "name", 256)
	if !jiraComponentID.MatchString(id) || name == "" {
		return nil
	}
	scheme := map[string]any{"id": id, "name": name}
	if description, ok := jiraFieldParameters(source)["description"]; ok {
		scheme["description"] = description
	}
	count, hasCount := toFloat(jiraComponentValue(source, "fieldsCount"))
	hasCount = hasCount && count >= 0 && count <= 9007199254740991 && math.Trunc(count) == count
	if hasCount {
		scheme["fieldsCount"] = count
	}
	if flag, ok := jiraComponentValue(source, "isDefault").(bool); ok {
		scheme["isDefault"] = flag
	}
	rows, ok := jiraComponentValue(source, "fields").([]any)
	if !ok || len(rows) > 1000 || (hasCount && float64(len(rows)) != count) {
		return scheme
	}
	fields := make([]any, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		field := jiraFieldSchemeField(row)
		id := strOf(field["id"])
		if field == nil || seen[id] {
			return scheme
		}
		seen[id] = true
		fields = append(fields, field)
	}
	scheme["fields"] = fields
	return scheme
}

func jiraFieldSchemeField(row any) map[string]any {
	id := strOf(jiraComponentValue(row, "id"))
	if !jiraFieldKey.MatchString(id) {
		return nil
	}
	field := map[string]any{"id": id}
	if raw, ok := jiraComponentValue(row, "allowedOperations").([]any); ok && len(raw) <= 64 {
		unique := []string{}
		seen := map[string]bool{}
		valid := true
		for _, value := range raw {
			name := strOf(value)
			if !jiraFieldOperation.MatchString(name) {
				valid = false
				break
			}
			if !seen[name] {
				unique = append(unique, name)
				seen[name] = true
			}
		}
		if valid {
			field["allowedOperations"] = unique
		}
	}
	if raw, exists := jiraProjectValue(row, "restrictedToWorkTypes"); exists {
		ids, ok := raw.([]any)
		if !ok || len(ids) > 1000 {
			return nil
		}
		normalized := []string{}
		seen := map[string]bool{}
		for _, value := range ids {
			id := jiraIssueID(value)
			if !jiraComponentID.MatchString(id) || seen[id] {
				return nil
			}
			normalized = append(normalized, id)
			seen[id] = true
		}
		field["restrictedToWorkTypes"] = normalized
	}
	if params, exists := jiraProjectValue(row, "parameters"); exists {
		switch params.(type) {
		case jsObject, map[string]any:
			field["parameters"] = jiraFieldParameters(params)
		}
	}
	if raw, exists := jiraProjectValue(row, "workTypeParameters"); exists {
		rows, ok := raw.([]any)
		if !ok || len(rows) > 1000 {
			return nil
		}
		overrides := make([]any, 0, len(rows))
		seen := map[string]bool{}
		for _, row := range rows {
			id := jiraIssueID(jiraComponentValue(row, "workTypeId"))
			if !jiraComponentID.MatchString(id) || seen[id] {
				return nil
			}
			params := jiraFieldParameters(row)
			params["workTypeId"] = id
			overrides = append(overrides, params)
			seen[id] = true
		}
		field["workTypeParameters"] = overrides
	}
	return field
}

func jiraProjectValue(row any, key string) (any, bool) {
	if object, ok := row.(jsObject); ok {
		return jsLookup(object, key)
	}
	value := cdGet(row, key)
	_, missing := value.(undefinedValue)
	return value, !missing
}
