package web

import (
	"regexp"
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
	return identity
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
