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
