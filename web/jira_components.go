package web

import (
	"maps"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

type jiraComponentMetadata struct {
	ID                      string `bson:"id,omitempty" json:"id,omitempty"`
	Description             string `bson:"description,omitempty" json:"description,omitempty"`
	LeadDisplayName         string `bson:"leadDisplayName,omitempty" json:"leadDisplayName,omitempty"`
	AssigneeDisplayName     string `bson:"assigneeDisplayName,omitempty" json:"assigneeDisplayName,omitempty"`
	RealAssigneeDisplayName string `bson:"realAssigneeDisplayName,omitempty" json:"realAssigneeDisplayName,omitempty"`
	AssigneeType            string `bson:"assigneeType,omitempty" json:"assigneeType,omitempty"`
	RealAssigneeType        string `bson:"realAssigneeType,omitempty" json:"realAssigneeType,omitempty"`
	LeadUserID              string `bson:"leadUserId,omitempty" json:"leadUserId,omitempty"`
	AssigneeUserID          string `bson:"assigneeUserId,omitempty" json:"assigneeUserId,omitempty"`
	RealAssigneeUserID      string `bson:"realAssigneeUserId,omitempty" json:"realAssigneeUserId,omitempty"`
	IsAssigneeTypeValid     *bool  `bson:"isAssigneeTypeValid,omitempty" json:"isAssigneeTypeValid,omitempty"`
}

var jiraComponentID = regexp.MustCompile(`^[1-9][0-9]{0,15}$`)

func jiraComponentValue(record any, key string) any {
	if row, ok := record.(jsObject); ok {
		return jsGet(row, key)
	}
	return cdGet(record, key)
}

func jiraComponentPeople(records []any) []any {
	people := []any{}
	seen := map[string]bool{}
	for _, record := range records {
		for _, role := range []string{"lead", "assignee", "realAssignee"} {
			identity := jsGet(record, role)
			key := strOf(jsOr(jsGet(identity, "accountId"), jsGet(identity, "name")))
			if key == "" || utf16Len(key) > 256 || seen[key] {
				continue
			}
			seen[key] = true
			name := strings.TrimSpace(strOf(jsGet(identity, "displayName")))
			people = append(people, jsObject{{"key", key}, {"name", jsOr(jsSlice16(name, 256), key)}})
		}
	}
	return people
}
func readJiraComponent(record any) *jiraComponentMetadata {
	if record == nil {
		return nil
	}
	id := jiraIssueID(jiraComponentValue(record, "id"))
	if !jiraComponentID.MatchString(id) {
		id = ""
	}
	displayName := func(role string) string {
		name := strings.TrimSpace(strOf(jiraComponentValue(jiraComponentValue(record, role), "displayName")))
		if name == "" {
			name = strings.TrimSpace(strOf(jiraComponentValue(record, role+"DisplayName")))
		}
		return jsSlice16(name, 256)
	}
	assignment := func(key string) string {
		value := strOf(jiraComponentValue(record, key))
		switch value {
		case "PROJECT_DEFAULT", "COMPONENT_LEAD", "PROJECT_LEAD", "UNASSIGNED":
			return value
		}
		return ""
	}
	result := jiraComponentMetadata{ID: id, Description: jsSlice16(strOf(jiraComponentValue(record, "description")), 4000),
		LeadDisplayName: displayName("lead"), AssigneeDisplayName: displayName("assignee"),
		RealAssigneeDisplayName: displayName("realAssignee"), AssigneeType: assignment("assigneeType"),
		RealAssigneeType: assignment("realAssigneeType")}
	if valid, ok := jiraComponentValue(record, "isAssigneeTypeValid").(bool); ok {
		result.IsAssigneeTypeValid = &valid
	}
	if result == (jiraComponentMetadata{}) {
		return nil
	}
	return &result
}

var jiraProjectKey = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,99}$`)

func jiraProjectCategory(record any) jsObject {
	name := jsSlice16(strings.TrimSpace(strOf(jiraComponentValue(record, "name"))), 256)
	if name == "" {
		return nil
	}
	category := jsObject{{"name", name}}
	if id := jiraIssueID(jiraComponentValue(record, "id")); jiraComponentID.MatchString(id) {
		category.set("id", id)
	}
	if description := jsSlice16(strOf(jiraComponentValue(record, "description")), 4000); description != "" {
		category.set("description", description)
	}
	return category
}

func jiraProjectIdentity(record any) jsObject {
	key := strOf(jiraComponentValue(record, "key"))
	if !jiraProjectKey.MatchString(key) {
		return nil
	}
	identity := jsObject{{"key", key}}
	if id := jiraIssueID(jiraComponentValue(record, "id")); jiraComponentID.MatchString(id) {
		identity.set("id", id)
	}
	for _, field := range []string{"name", "projectTypeKey", "style", "assigneeType"} {
		value := strings.TrimSpace(strOf(jiraComponentValue(record, field)))
		if value != "" && utf16Len(value) <= 256 && !strings.ContainsAny(value, "\x00\r\n") {
			identity.set(field, value)
		}
	}
	if value, ok := jiraComponentValue(record, "simplified").(bool); ok {
		identity.set("simplified", value)
	}
	rawLead := jiraComponentValue(record, "lead")
	lead := strings.TrimSpace(strOf(jiraComponentValue(rawLead, "displayName")))
	if lead == "" {
		lead = strings.TrimSpace(strOf(jiraComponentValue(record, "leadDisplayName")))
	}
	if lead != "" && utf16Len(lead) <= 256 && !strings.ContainsAny(lead, "\x00\r\n") {
		identity.set("leadDisplayName", lead)
	}
	rawKeys := jiraComponentValue(record, "projectKeys")
	if keys, ok := rawKeys.([]any); !ok || keys == nil {
		rawKeys = jiraComponentValue(record, "previousKeys")
	}
	if keys, ok := rawKeys.([]any); ok && len(keys) <= 1000 {
		seen := map[string]bool{strings.ToUpper(key): true}
		previous := []string{}
		for _, raw := range keys {
			old := strings.ToUpper(strOf(raw))
			if jiraProjectKey.MatchString(old) && !seen[old] {
				previous = append(previous, old)
				seen[old] = true
			}
		}
		identity.set("previousKeys", previous)
	}
	homepage := strOf(jiraComponentValue(record, "url"))
	if parsed, err := url.Parse(homepage); err == nil && len(homepage) <= 2048 && parsed.Hostname() != "" &&
		(parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.User == nil &&
		!strings.ContainsAny(homepage, " \t\r\n\\") {
		identity.set("url", homepage)
	}
	source := jiraComponentValue(record, "insight")
	insight := map[string]any{}
	if count, ok := toFloat(jiraComponentValue(source, "totalIssueCount")); ok && count >= 0 && count <= 9007199254740991 && math.Trunc(count) == count {
		insight["totalIssueCount"] = count
	}
	if stamp := strOf(jiraComponentValue(source, "lastIssueUpdateTime")); jiraProjectTimestamp.MatchString(stamp) {
		if _, ok := importedDate(jiraImportDate(stamp)); ok {
			insight["lastIssueUpdateTime"] = stamp
		}
	}
	if len(insight) > 0 {
		identity.set("insight", insight)
	}
	if id := strOf(jiraComponentValue(record, "prioritySchemeId")); jiraComponentID.MatchString(id) {
		identity.set("prioritySchemeId", id)
	}
	if name := jiraProjectDisplayText(record, "priorityCatalogName", 256); name != "" {
		identity.set("priorityCatalogName", name)
	}
	for _, key := range []string{"priorities", "roles"} {
		if catalog := jiraProjectCatalog(jiraComponentValue(record, key), key); catalog != nil {
			identity.set(key, catalog)
		}
	}
	for _, kind := range []string{"workflowScheme", "issueTypeScheme"} {
		if scheme := jiraProjectScheme(jiraComponentValue(record, kind), kind); scheme != nil {
			identity.set(kind, scheme)
		}
	}
	if types := jiraProjectCatalog(jiraComponentValue(record, "issueTypes"), "issueTypes"); types != nil {
		identity.set("issueTypes", types)
	}
	if hierarchy := jiraIssueTypeHierarchy(jiraComponentValue(record, "hierarchy")); hierarchy != nil {
		identity.set("hierarchy", hierarchy)
	}
	if scheme := jiraFieldScheme(jiraComponentValue(record, "fieldScheme")); scheme != nil {
		identity.set("fieldScheme", scheme)
	}
	if scheme := jiraIssueTypeScreens(jiraComponentValue(record, "issueTypeScreenScheme")); scheme != nil {
		identity.set("issueTypeScreenScheme", scheme)
	}
	return identity
}

var jiraProjectTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:?[0-9]{2})$`)
var jiraProjectColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
var jiraProjectRoleType = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,31}$`)

func jiraProjectDisplayText(row any, field string, limit int) string {
	value := strings.TrimSpace(strOf(jiraComponentValue(row, field)))
	if utf16Len(value) > limit || strings.ContainsAny(value, "\x00\r\n") {
		return ""
	}
	return value
}

func jiraProjectCatalog(source any, key string) []any {
	rows, ok := source.([]any)
	if !ok || len(rows) > 1000 {
		return nil
	}
	catalog := make([]any, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		id := jiraIssueID(jiraComponentValue(row, "id"))
		name := jiraProjectDisplayText(row, "name", 256)
		if !jiraComponentID.MatchString(id) || seen[id] || (key != "priorities" && name == "") {
			if key == "priorities" {
				return nil
			}
			continue
		}
		seen[id] = true
		entry := map[string]any{"id": id}
		if name != "" {
			entry["name"] = name
		}
		if description := strOf(jiraComponentValue(row, "description")); description != "" && utf16Len(description) <= 4000 && !strings.ContainsRune(description, 0) {
			entry["description"] = description
		}
		if key == "priorities" {
			if color := strOf(jiraComponentValue(row, "statusColor")); jiraProjectColor.MatchString(color) {
				entry["statusColor"] = color
			}
			if value, ok := jiraComponentValue(row, "isDefault").(bool); ok {
				entry["isDefault"] = value
			}
		} else if key == "issueTypes" {
			if value, ok := jiraComponentValue(row, "subtask").(bool); ok {
				entry["subtask"] = value
			}
			if id := jiraIssueID(jiraComponentValue(row, "avatarId")); jiraComponentID.MatchString(id) {
				entry["avatarId"] = id
			}
			if entity := strOf(jiraComponentValue(row, "entityId")); jiraIssueTypeEntityID.MatchString(entity) {
				entry["entityId"] = entity
			}
			scope := jiraComponentValue(row, "scope")
			if id := jiraIssueID(jiraComponentValue(jiraComponentValue(scope, "project"), "id")); jiraComponentValue(scope, "type") == "PROJECT" && jiraComponentID.MatchString(id) {
				entry["scope"] = map[string]any{"type": "PROJECT", "project": map[string]any{"id": id}}
			}
			if level, ok := jiraIssueTypeLevel(jiraComponentValue(row, "hierarchyLevel")); ok {
				entry["hierarchyLevel"] = level
			}
		} else {
			if name := jiraProjectDisplayText(row, "translatedName", 256); name != "" {
				entry["translatedName"] = name
			}
			if kind := strOf(jiraComponentValue(row, "type")); jiraProjectRoleType.MatchString(kind) {
				entry["type"] = kind
			}
			for _, flag := range []string{"admin", "default", "roleConfigurable"} {
				if value, ok := jiraComponentValue(row, flag).(bool); ok {
					entry[flag] = value
				}
			}
		}
		catalog = append(catalog, entry)
	}
	return catalog
}

var jiraIssueTypeEntityID = regexp.MustCompile(`(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func jiraIssueTypeLevel(value any) (int64, bool) {
	level, ok := toFloat(value)
	return int64(level), ok && level >= -1 && level <= 9007199254740991 && math.Trunc(level) == level
}

func jiraIssueTypeHierarchy(source any) []any {
	rows, ok := source.([]any)
	if !ok || len(rows) == 0 || len(rows) > 1000 {
		return nil
	}
	hierarchy := make([]any, 0, len(rows))
	levels := map[int64]bool{}
	ids := map[string]bool{}
	for _, row := range rows {
		level, ok := jiraIssueTypeLevel(jiraComponentValue(row, "level"))
		name := jiraProjectDisplayText(row, "name", 256)
		raw, hasTypes := jiraComponentValue(row, "issueTypes").([]any)
		if !ok || levels[level] || name == "" || !hasTypes || len(ids)+len(raw) > 1000 {
			return nil
		}
		catalog := jiraProjectCatalog(raw, "issueTypes")
		if len(catalog) != len(raw) {
			return nil
		}
		for _, entry := range catalog {
			row := entry.(map[string]any)
			id := strOf(row["id"])
			if ids[id] {
				return nil
			}
			ids[id] = true
			for _, key := range []string{"description", "subtask", "scope", "hierarchyLevel"} {
				delete(row, key)
			}
		}
		levels[level] = true
		hierarchy = append(hierarchy, map[string]any{"level": level, "name": name, "issueTypes": catalog})
	}
	return hierarchy
}

func jiraProjectScheme(source any, kind string) map[string]any {
	name := jiraProjectDisplayText(source, "name", 256)
	workflow := kind == "workflowScheme"
	id := jiraIssueID(jiraComponentValue(source, "id"))
	if name == "" || (workflow && jiraComponentValue(source, "draft") == true) || (!workflow && !jiraComponentID.MatchString(id)) {
		return nil
	}
	scheme := map[string]any{"name": name}
	if jiraComponentID.MatchString(id) {
		scheme["id"] = id
	}
	if description := strOf(jiraComponentValue(source, "description")); utf16Len(description) <= 4000 && description != "" && !strings.ContainsRune(description, 0) {
		scheme["description"] = description
	}
	if workflow {
		if name := jiraProjectDisplayText(source, "defaultWorkflow", 256); name != "" {
			scheme["defaultWorkflow"] = name
		}
		raw := jiraComponentValue(source, "issueTypeMappings")
		pairs, ok := raw.([]any)
		if !ok {
			switch rows := raw.(type) {
			case jsObject:
				pairs = make([]any, 0, len(rows))
				for _, row := range rows {
					pairs = append(pairs, map[string]any{"issueTypeId": row.Key, "workflow": row.Value})
				}
			case map[string]any:
				pairs = make([]any, 0, len(rows))
				for _, key := range slices.Sorted(maps.Keys(rows)) {
					pairs = append(pairs, map[string]any{"issueTypeId": key, "workflow": rows[key]})
				}
			}
		}
		if pairs != nil && len(pairs) <= 1000 {
			mappings := make([]any, 0, len(pairs))
			seen := map[string]bool{}
			for _, pair := range pairs {
				key := strOf(jiraComponentValue(pair, "issueTypeId"))
				name := jiraProjectDisplayText(pair, "workflow", 256)
				if !jiraComponentID.MatchString(key) || name == "" || seen[key] {
					return scheme
				}
				seen[key] = true
				mappings = append(mappings, map[string]any{"issueTypeId": key, "workflow": name})
			}
			scheme["issueTypeMappings"] = mappings
		}
		return scheme
	}
	if id := strOf(jiraComponentValue(source, "defaultIssueTypeId")); jiraComponentID.MatchString(id) {
		scheme["defaultIssueTypeId"] = id
	}
	if flag, ok := jiraComponentValue(source, "isDefault").(bool); ok {
		scheme["isDefault"] = flag
	}
	if ids, ok := jiraComponentValue(source, "issueTypeIds").([]any); ok && len(ids) <= 1000 {
		seen := map[string]bool{}
		for _, raw := range ids {
			id := strOf(raw)
			if !jiraComponentID.MatchString(id) || seen[id] {
				return scheme
			}
			seen[id] = true
		}
		scheme["issueTypeIds"] = ids
	}
	return scheme
}

func (label Label) Tooltip() string {
	if label.JiraComponent != nil && label.JiraComponent.Description != "" {
		return label.Name + " — " + label.JiraComponent.Description
	}
	return label.Name
}

func (meta *jiraComponentMetadata) mapPeople(record any, native bool, users map[string]string) {
	if meta == nil {
		return
	}
	for role, destination := range map[string]*string{"lead": &meta.LeadUserID, "assignee": &meta.AssigneeUserID, "realAssignee": &meta.RealAssigneeUserID} {
		key := strOf(jiraComponentValue(record, role+"UserId"))
		if !native {
			identity := jiraComponentValue(record, role)
			key = strOf(jsOr(jiraComponentValue(identity, "accountId"), jiraComponentValue(identity, "name")))
		}
		*destination = users[key]
	}
}

func plainJiraProject(row jsObject) map[string]any {
	result := make(map[string]any, len(row))
	for _, field := range row {
		result[field.Key] = field.Value
	}
	return result
}

func (b *Board) JiraProjectTitle() string {
	key := strOf(b.JiraProjectIdentity["key"])
	if key == "" {
		return ""
	}
	if previous := stringsOf(b.JiraProjectIdentity["previousKeys"]); len(previous) > 0 {
		key += " (" + strings.Join(previous, ", ") + ")"
	}
	return key
}

func (b *Board) JiraProjectDisplay() map[string]any {
	value, _ := plain(b.JiraProjectIdentity).(map[string]any)
	return value
}

func (b *Board) JiraIssueTypeName(id string) string {
	rows, _ := plain(b.JiraProjectIdentity["issueTypes"]).([]any)
	for _, row := range rows {
		if cdGet(row, "id") == id {
			return strOf(cdGet(row, "name"))
		}
	}
	return id
}
