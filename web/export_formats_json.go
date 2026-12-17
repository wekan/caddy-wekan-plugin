package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

// The other tools' formats that are JSON documents, as Node.js WeKan's
// formatters write them - key for key, in their order - so the tools'
// importers, and WeKan's own, read Weddy's export as WeKan's.

// jsSpace is JavaScript's \s, which trim() and /\s+/ use: Unicode's white
// space and the byte order mark.
func jsSpace(r rune) bool { return unicode.IsSpace(r) || r == '\ufeff' }

// jsTrim is String.prototype.trim.
func jsTrim(s string) string { return strings.TrimFunc(s, jsSpace) }

// jsCollapse is s.replace(/\s+/g, rep).
func jsCollapse(s, rep string) string {
	var b strings.Builder
	inSpace := false
	for _, r := range s {
		if jsSpace(r) {
			if !inSpace {
				b.WriteString(rep)
			}
			inSpace = true
			continue
		}
		inSpace = false
		b.WriteRune(r)
	}
	return b.String()
}

// jsJSON is JSON.stringify(v, null, indent): no HTML escaping, as JavaScript.
func jsJSON(v any, indent string) []byte {
	v = jsPositiveZero(v)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// compactDate is taskwarriorFormat.js's: 20261010T000000Z.
func compactDate(iso string) string {
	t := parseISO(iso)
	if t.IsZero() {
		return ""
	}
	return t.Format("20060102T150405Z")
}

// taskwarriorUUID is WeKan's taskwarriorUuid: the card id spread over an RFC
// 4122 UUID, FNV-1a over its UTF-16 code units, so a card always exports with
// the same uuid.
func taskwarriorUUID(cardID string) string {
	units := utf16.Encode([]rune(cardID))
	hex := ""
	for round := uint32(0); len(hex) < 32; round++ {
		h := uint32(0x811c9dc5) ^ round
		for _, u := range units {
			h ^= uint32(u)
			h *= 0x01000193
		}
		hex += fmt.Sprintf("%08x", h)
	}
	b := []byte(hex[:32])
	b[12] = '4'
	n, _ := strconv.ParseInt(string(b[16]), 16, 64)
	b[16] = "89ab"[n%4]
	h := string(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

var (
	twPriority = regexp.MustCompile(`^priority:([HML])$`)
	twProject  = regexp.MustCompile(`^project:(.+)$`)
)

type twAnnotation struct {
	Entry       string `json:"entry,omitempty"`
	Description string `json:"description"`
}

type twTask struct {
	Assigned         []any          `json:"-"`
	UUID             string         `json:"uuid"`
	Status           string         `json:"status"`
	Description      string         `json:"description"`
	Entry            string         `json:"entry,omitempty"`
	End              string         `json:"end,omitempty"`
	Due              string         `json:"due,omitempty"`
	Scheduled        string         `json:"scheduled,omitempty"`
	Project          string         `json:"project,omitempty"`
	Priority         string         `json:"priority,omitempty"`
	Tags             []string       `json:"tags,omitempty"`
	Recurrence       string         `json:"recur,omitempty"`
	Depends          []string       `json:"depends,omitempty"`
	Annotations      []twAnnotation `json:"annotations,omitempty"`
	WekanList        string         `json:"wekanlist,omitempty"`
	WekanDescription string         `json:"wekandescription,omitempty"`
}

// Append numbered text attributes without changing the standard task field order.
func (t twTask) MarshalJSON() ([]byte, error) {
	type standardTask twTask
	data := jsJSON(standardTask(t), "")
	if len(t.Assigned) == 0 {
		return data, nil
	}
	data = data[:len(data)-1]
	for i, name := range t.Assigned {
		data = append(data, `,"assigned`...)
		if i > 0 {
			data = strconv.AppendInt(data, int64(i+1), 10)
		}
		data = append(data, '"', ':')
		data = append(data, jsJSON(name, "")...)
	}
	return append(data, '}'), nil
}

// formatTaskwarrior is taskwarriorFormat.js: `task import` JSON.
func formatTaskwarrior(d extBoard, includePeople bool) string {
	planning := exportTextPlanning(d)
	tasks := []twTask{}
	blockers := externalBlockers(d.Items)
	for _, i := range d.Items {
		done := isClosedList(i.ListTitle)
		var priority, project string
		tags := []string{}
		for _, l := range i.Labels {
			if m := twPriority.FindStringSubmatch(l); m != nil && priority == "" {
				priority = m[1]
			}
			if m := twProject.FindStringSubmatch(l); m != nil && project == "" {
				project = m[1]
			}
		}
		for _, l := range i.Labels {
			if twPriority.MatchString(l) || twProject.MatchString(l) {
				continue
			}
			if t := jsCollapse(jsTrim(l), "_"); t != "" {
				tags = append(tags, t)
			}
		}
		source := i.CardID
		if source == "" {
			source = i.Title
		}
		desc := jsTrim(jsCollapse(i.Title, " "))
		if desc == "" {
			desc = "Untitled"
		}
		t := twTask{UUID: taskwarriorUUID(source), Status: map[bool]string{true: "completed", false: "pending"}[done], Description: desc,
			Entry: compactDate(i.CreatedAt), Due: compactDate(i.DueAt), Scheduled: compactDate(i.StartAt),
			Project: project, Priority: priority, Tags: tags, WekanList: i.ListTitle, WekanDescription: i.Description}
		for _, field := range i.CustomFields {
			text := cdString(field.Value)
			switch field.Key {
			case "Priority":
				switch strings.ToUpper(jsTrim(text)) {
				case "H", "HIGH":
					t.Priority = "H"
					continue
				case "M", "MEDIUM":
					t.Priority = "M"
					continue
				case "L", "LOW":
					t.Priority = "L"
					continue
				}
			case "Project":
				if project := jsTrim(text); project != "" {
					t.Project = project
					continue
				}
			}
			if t.WekanDescription != "" {
				t.WekanDescription += "\n"
			}
			t.WekanDescription += field.Key + ": " + text
		}
		if lines := planning(i); len(lines) > 0 {
			if t.WekanDescription != "" {
				t.WekanDescription += "\n"
			}
			t.WekanDescription += strings.Join(lines, "\n")
		}
		if done {
			t.End = compactDate(i.EndAt)
		}
		if !done {
			t.Recurrence = i.Recurrence
		}
		for _, id := range blockers[i.CardID] {
			t.Depends = append(t.Depends, taskwarriorUUID(id))
		}
		for _, c := range i.Comments {
			if jsTrim(c.Text) == "" {
				continue
			}
			text := c.Text
			if c.Author != "" {
				text = c.Author + ": " + c.Text
			}
			t.Annotations = append(t.Annotations, twAnnotation{Entry: compactDate(c.Date), Description: text})
		}
		if includePeople {
			t.Assigned = uniqStrings(people(i))
		}
		tasks = append(tasks, t)
	}
	return string(jsJSON(tasks, "  ")) + "\n"
}

type zkChecklistItem struct {
	Text    string `json:"text"`
	Checked bool   `json:"checked"`
}

type zkChecklist struct {
	Name  string            `json:"name"`
	Items []zkChecklistItem `json:"items"`
}

type zkItem struct {
	ID          string        `json:"id"`
	Title       string        `json:"title"`
	Description string        `json:"description"`
	StageName   string        `json:"stage_name"`
	Due         string        `json:"due,omitempty"`
	Tags        []string      `json:"tags"`
	Start       string        `json:"start,omitempty"`
	CreatedAt   string        `json:"created_at,omitempty"`
	ParentID    string        `json:"parent_id,omitempty"`
	Assignees   []string      `json:"assignees,omitempty"`
	Fields      jsObject      `json:"fields,omitempty"`
	Checklists  []zkChecklist `json:"checklists,omitempty"`
	Comments    []extComment  `json:"comments,omitempty"`
}

type zkStage struct {
	Name string `json:"name"`
}

type zkBoard struct {
	Title  string    `json:"title"`
	Stages []zkStage `json:"stages"`
	Items  []zkItem  `json:"items"`
}

// formatZenkit is WeKan's zenkit formatter: stages and items, the shape its
// importer reads. One JSON document, sent as WeKan's sendJsonResult sends it.
func formatZenkit(d extBoard) []byte {
	out := zkBoard{Title: d.Board.Title, Stages: []zkStage{}, Items: []zkItem{}}
	planning := exportTextPlanning(d)
	for _, l := range d.Lists {
		out.Stages = append(out.Stages, zkStage{Name: l.Title})
	}
	for _, i := range d.Items {
		description := i.Description
		for _, line := range planning(i) {
			if description != "" {
				description += "\n"
			}
			description += line
		}
		it := zkItem{ID: i.CardID, Title: i.Title, Description: description, StageName: i.ListTitle, Due: i.DueAt,
			Tags: append([]string{}, i.Labels...), Start: i.StartAt, CreatedAt: i.CreatedAt, ParentID: i.ParentCardID, Fields: i.CustomFields}
		for _, p := range append([]string{i.Owner}, i.Assignees...) {
			if p != "" {
				it.Assignees = append(it.Assignees, p)
			}
		}
		for _, c := range i.Checklists {
			zc := zkChecklist{Name: c.Title, Items: []zkChecklistItem{}}
			for _, x := range c.Items {
				zc.Items = append(zc.Items, zkChecklistItem{Text: x.Title, Checked: x.Done})
			}
			it.Checklists = append(it.Checklists, zc)
		}
		it.Comments = i.Comments
		out.Items = append(out.Items, it)
	}
	return jsJSON(out, "")
}

// jsPositiveZero is JSON.stringify's -0, which it writes as 0 where Go's
// encoder writes -0: in v, and in the arrays and maps in it (a jsObject's
// values come back through jsJSON on their own).
func jsPositiveZero(v any) any {
	switch x := v.(type) {
	case float64:
		if x == 0 {
			return 0.0
		}
	case []any:
		for i, e := range x {
			x[i] = jsPositiveZero(e)
		}
	case map[string]any:
		for k, e := range x {
			x[k] = jsPositiveZero(e)
		}
	}
	return v
}
