package web

import "regexp"

var jiraScreenFieldID = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)

func jiraScreenRecord(source any) map[string]any {
	id := jiraIssueID(jiraComponentValue(source, "id"))
	name := jiraProjectDisplayText(source, "name", 256)
	if !jiraComponentID.MatchString(id) || name == "" {
		return nil
	}
	row := map[string]any{"id": id, "name": name}
	if description, ok := jiraFieldParameters(source)["description"]; ok {
		row["description"] = description
	}
	return row
}

func jiraScreenRecords(source any, normalize func(any) map[string]any, references map[string]bool) []any {
	records, ok := source.([]any)
	if !ok || len(records) > 1000 {
		return nil
	}
	result := make([]any, 0, len(records))
	seen := map[string]bool{}
	for _, record := range records {
		row := normalize(record)
		id := strOf(row["id"])
		if row == nil {
			return nil
		}
		if references != nil && !references[id] {
			continue
		}
		if seen[id] {
			return nil
		}
		seen[id] = true
		result = append(result, row)
	}
	if references != nil && len(records) > 0 && len(result) == 0 {
		return nil
	}
	return result
}

func jiraIssueTypeScreens(source any) map[string]any {
	scheme := jiraScreenRecord(source)
	if scheme == nil {
		return nil
	}
	references := map[string]bool{}
	mappings := jiraScreenRecords(jiraComponentValue(source, "issueTypeMappings"), func(source any) map[string]any {
		issueType := strOf(jiraComponentValue(source, "issueTypeId"))
		screenScheme := strOf(jiraComponentValue(source, "screenSchemeId"))
		if (issueType != "default" && !jiraComponentID.MatchString(issueType)) || !jiraComponentID.MatchString(screenScheme) {
			return nil
		}
		references[screenScheme] = true
		return map[string]any{"id": issueType, "issueTypeId": issueType, "screenSchemeId": screenScheme}
	}, nil)
	if mappings == nil {
		return scheme
	}
	for _, mapping := range mappings {
		delete(mapping.(map[string]any), "id")
	}
	scheme["issueTypeMappings"] = mappings
	screenIDs := map[string]bool{}
	screenSchemes := jiraScreenRecords(jiraComponentValue(source, "screenSchemes"), func(source any) map[string]any {
		row := jiraScreenRecord(source)
		if row == nil {
			return nil
		}
		operations := jiraComponentValue(source, "screens")
		screens := map[string]any{}
		for _, operation := range []string{"default", "create", "edit", "view"} {
			if id := jiraIssueID(jiraComponentValue(operations, operation)); jiraComponentID.MatchString(id) {
				screens[operation] = id
			}
		}
		if screens["default"] == nil {
			return nil
		}
		row["screens"] = screens
		return row
	}, references)
	if screenSchemes != nil {
		scheme["screenSchemes"] = screenSchemes
		for _, row := range screenSchemes {
			for _, id := range row.(map[string]any)["screens"].(map[string]any) {
				screenIDs[strOf(id)] = true
			}
		}
	}
	screens := jiraScreenRecords(jiraComponentValue(source, "screens"), func(source any) map[string]any {
		row := jiraScreenRecord(source)
		if row == nil {
			return nil
		}
		tabs := jiraScreenRecords(jiraComponentValue(source, "tabs"), func(source any) map[string]any {
			row := jiraScreenRecord(source)
			if row == nil {
				return nil
			}
			fields := jiraScreenRecords(jiraComponentValue(source, "fields"), func(source any) map[string]any {
				id := strOf(jiraComponentValue(source, "id"))
				name := jiraProjectDisplayText(source, "name", 256)
				if !jiraScreenFieldID.MatchString(id) || name == "" {
					return nil
				}
				return map[string]any{"id": id, "name": name}
			}, nil)
			if fields != nil {
				row["fields"] = fields
			}
			return row
		}, nil)
		if tabs != nil {
			row["tabs"] = tabs
		}
		return row
	}, screenIDs)
	if screens != nil {
		scheme["screens"] = screens
	}
	return scheme
}

func (b *Board) JiraScreenName(catalog, id string) string {
	project := b.JiraProjectDisplay()
	scheme, _ := project["issueTypeScreenScheme"].(map[string]any)
	rows, _ := scheme[catalog].([]any)
	for _, row := range rows {
		if cdGet(row, "id") == id {
			return strOf(cdGet(row, "name"))
		}
	}
	return id
}
