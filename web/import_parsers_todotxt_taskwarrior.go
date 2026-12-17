package web

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// todo.txt and Taskwarrior's `task export`, text sources as Node.js WeKan's
// todoTxtFormat.js and taskwarriorFormat.js read them - checked against
// WeKan's own parsers.

func init() {
	importTextParsers["todotxt"] = parseTodoTxt
	importTextParsers["taskwarrior"] = parseTaskwarrior
}

var (
	todoLink           = regexp.MustCompile(`^wekan-(id|parent):([1-9][0-9]*)$|^wekan-link:([1-9][0-9]*),([a-z-]+)$`)
	todoDate           = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	todoPriority       = regexp.MustCompile(`^\(([A-Z])\)$`)
	todoProject        = jsRegexp(`^\+(\S+)$`)
	todoContext        = jsRegexp(`^@(\S+)$`)
	todoPair           = jsRegexp(`^([^:\s]+):([^:\s]+)$`)
	todoFieldEscape    = strings.NewReplacer(" ", "%20", "\t", "%09", "\r", "%0D", "\n", "%0A")
	todoFieldUnescape  = strings.NewReplacer("%20", " ", "%09", "\t", "%0D", "\r", "%0A", "\n")
	todoSprintEscape   = strings.NewReplacer("%", "%25", "_", "%5F", ":", "%3A")
	todoSprintUnescape = strings.NewReplacer("%25", "%", "%5F", "_", "%3A", ":")
	todoKnown          = []string{"due", "t", "list", "pri", "sprint"}
	jsSpaces           = jsRegexp(`\s+`)
)

// jsSplitWords is s.trim().split(/\s+/).filter(Boolean).
func jsSplitWords(s string) []string {
	var out []string
	for _, w := range jsSpaces.Split(jsTrim(s), -1) {
		if w != "" {
			out = append(out, w)
		}
	}
	return out
}

func unspace(s string) string { return strings.ReplaceAll(s, "_", " ") }

func parseTodoTxt(text string) (jsObject, error) {
	lines := jsLines(text)
	if len(lines) > 10000 {
		return nil, errors.New("todo.txt has more than 10000 lines")
	}
	tasks, unsupported := []any{}, []any{}
	var releases []any
	seenReleases := map[string]bool{}
	for n, line := range lines {
		words := jsSplitWords(line)
		if len(words) == 0 {
			continue
		}
		done, priority := false, ""
		if words[0] == "x" {
			done, words = true, words[1:]
		} else if m := todoPriority.FindStringSubmatch(words[0]); m != nil {
			priority, words = m[1], words[1:]
		}
		first := func() string {
			if len(words) > 0 {
				return words[0]
			}
			return ""
		}
		completed, created := "", ""
		if done && todoDate.MatchString(first()) {
			completed, words = words[0], words[1:]
			if todoDate.MatchString(first()) {
				created, words = words[0], words[1:]
			}
		} else if todoDate.MatchString(first()) {
			created, words = words[0], words[1:]
		}
		tags := []any{}
		meta := map[string]string{}
		var releaseNames, assigned, notes []string
		var checks, comments, links []any
		var check jsObject
		itemIndex := -1
		var title []string
		for _, w := range words {
			if m := todoProject.FindStringSubmatch(w); m != nil {
				tags = append(tags, unspace(m[1]))
			} else if m := todoContext.FindStringSubmatch(w); m != nil {
				tags = append(tags, "@"+unspace(m[1]))
			} else if link := todoLink.FindStringSubmatch(w); link != nil {
				if link[1] == "" {
					links = append(links, jsObject{{"ref", link[3]}, {"type", link[4]}})
				} else {
					meta["wekan-"+link[1]] = link[2]
				}
			} else if m := todoPair.FindStringSubmatch(w); m != nil && (m[1] == "wekan-comment" || (len(comments) > 0 && (m[1] == "wekan-reply" || m[1] == "wekan-author" || m[1] == "wekan-posted"))) {
				value := jsTrim(todoSprintUnescape.Replace(todoFieldUnescape.Replace(unspace(m[2]))))
				if m[1] == "wekan-comment" {
					if value != "" {
						comments = append(comments, jsObject{{"ref", strconv.Itoa(len(comments) + 1)}, {"text", value}})
					}
					continue
				}
				comment := comments[len(comments)-1].(jsObject)
				switch m[1] {
				case "wekan-reply":
					comment.set("reply_to", value)
				case "wekan-author":
					comment.set("author", value)
				case "wekan-posted":
					comment.set("date", value)
				}
				comments[len(comments)-1] = comment
			} else if m := todoPair.FindStringSubmatch(w); m != nil && (m[1] == "wekan-checklist" || (check != nil && (m[1] == "wekan-open" || m[1] == "wekan-done"))) {
				caption := jsTrim(todoSprintUnescape.Replace(todoFieldUnescape.Replace(unspace(m[2]))))
				itemIndex = -1
				if m[1] == "wekan-checklist" {
					check = jsObject{{"title", caption}, {"items", []any{}}}
					checks = append(checks, check)
				} else if caption != "" {
					items := jsGet(check, "items").([]any)
					itemIndex = len(items)
					check.set("items", append(items, jsObject{{"title", caption}, {"done", m[1] == "wekan-done"}}))
				}
			} else if m := todoPair.FindStringSubmatch(w); itemIndex >= 0 && m != nil && (m[1] == "wekan-item-due" || m[1] == "wekan-item-assignee") {
				items := jsGet(check, "items").([]any)
				item := items[itemIndex].(jsObject)
				value := jsTrim(todoSprintUnescape.Replace(todoFieldUnescape.Replace(unspace(m[2]))))
				if m[1] == "wekan-item-due" {
					if _, valid := importedDate(value); valid {
						item.set("due", value)
					} else {
						unsupported = append(unsupported, importUnsupportedObj("/"+strconv.Itoa(n)+"/wekan-item-due", "Invalid checklist item deadline"))
					}
				} else {
					item.set("assignee", value)
				}
				items[itemIndex] = item
			} else if m := todoPair.FindStringSubmatch(w); m != nil && (m[1] == "wekan-description" || (m[1] == "wekan-field" && strings.Contains(m[2], "%3A"))) {
				note := todoFieldUnescape.Replace(unspace(m[2]))
				notes = append(notes, todoSprintUnescape.Replace(note))
			} else if m := todoPair.FindStringSubmatch(w); m != nil && m[1] == "wekan-assignee" {
				if name := jsTrim(todoSprintUnescape.Replace(unspace(m[2]))); name != "" {
					assigned = append(assigned, name)
				}
			} else if m := todoPair.FindStringSubmatch(w); m != nil && m[1] == "release" {
				name, _ := truncText(jsTrim(todoSprintUnescape.Replace(unspace(m[2]))), 200)
				if name != "" && !contains(releaseNames, name) {
					releaseNames = append(releaseNames, name)
					if !seenReleases[name] {
						seenReleases[name] = true
						releases = append(releases, jsObject{{"id", name}, {"name", name}, {"state", "planned"}, {"notes", ""}})
					}
				}
			} else if m := todoPair.FindStringSubmatch(w); m != nil && contains(todoKnown, m[1]) && func() bool { _, has := meta[m[1]]; return !has }() {
				meta[m[1]] = m[2]
			} else {
				title = append(title, w)
			}
		}
		if priority == "" && regexp.MustCompile(`^[A-Z]$`).MatchString(meta["pri"]) {
			priority = meta["pri"]
		}
		if priority != "" {
			tags = append([]any{"priority:" + priority}, tags...)
		}
		for _, k := range []string{"due", "t"} {
			if v, ok := meta[k]; ok && !todoDate.MatchString(v) {
				unsupported = append(unsupported, importUnsupportedObj("/"+strconv.Itoa(n)+"/"+k, k+": is not a YYYY-MM-DD date"))
				delete(meta, k)
			}
		}
		t := jsObject{}
		name := strings.Join(title, " ")
		if name == "" {
			name = "Imported task"
		}
		t.set("title", name)
		t.set("description", strings.Join(notes, "\n"))
		if ref := meta["wekan-id"]; ref != "" {
			t.set("ref", ref)
		}
		if parent := meta["wekan-parent"]; parent != "" {
			t.set("parent_ref", parent)
		}
		if len(links) > 0 {
			t.set("dependencies", links)
		}
		if len(comments) > 0 {
			t.set("comments", comments)
		}
		if len(checks) > 0 {
			t.set("checklists", checks)
			t.set("keep_empty_checklists", true)
		}
		if l, ok := meta["list"]; ok && l != "" {
			t.set("column_name", unspace(l))
		} else {
			t.set("column_name", map[bool]string{true: "Done", false: "To Do"}[done])
		}
		t.set("swimlane_name", "Default")
		t.set("tags", tags)
		if v := meta["due"]; v != "" {
			t.set("date_due", v)
		}
		if v := meta["t"]; v != "" {
			t.set("date_started", v)
		}
		if created != "" {
			t.set("date_creation", created)
		}
		if done && completed != "" {
			t.set("date_end", completed)
		}
		if len(assigned) > 0 {
			t.set("assignees", uniqStrings(assigned))
		}
		if name, _ := truncText(jsTrim(todoSprintUnescape.Replace(unspace(meta["sprint"]))), 200); name != "" {
			t.set("todotxt_sprint", name)
		}
		if len(releaseNames) > 0 {
			t.set("todotxt_releases", releaseNames)
		}
		tasks = append(tasks, t)
	}
	doc := importDoc("Imported todo.txt", uniqColumns(tasks), tasks, []any{}, unsupported)
	var sprints []any
	seen := map[string]bool{}
	for _, task := range tasks {
		if name := strOf(jsGet(task, "todotxt_sprint")); name != "" && !seen[name] {
			seen[name] = true
			sprints = append(sprints, jsObject{{"recordId", name}, {"name", name}})
		}
	}
	if len(sprints) > 0 {
		doc.set("todotxt_sprints", sprints)
	}
	if len(releases) > 0 {
		doc.set("todotxt_releases", releases)
	}
	return doc, nil
}

var (
	twCompact  = regexp.MustCompile(`^(\d{4})(\d{2})(\d{2})T(\d{2})(\d{2})(\d{2})Z$`)
	twIgnored  = []string{"id", "urgency", "modified", "mask", "imask", "start"}
	twMapped   = []string{"uuid", "status", "description", "entry", "due", "scheduled", "end", "project", "priority", "tags", "annotations", "depends", "recur", "wekanlist", "wekandescription"}
	trailComma = regexp.MustCompile(`,$`)
)

// taskwarriorDate is WeKan's: Taskwarrior's 20260901T120000Z or an ISO
// date, as ISO.
func taskwarriorDate(v any) (string, bool) {
	s, ok := v.(string)
	if !ok || s == "" {
		return "", false
	}
	if m := twCompact.FindStringSubmatch(s); m != nil {
		s = m[1] + "-" + m[2] + "-" + m[3] + "T" + m[4] + ":" + m[5] + ":" + m[6] + "Z"
	}
	t, ok := jsParseDate(s)
	if !ok {
		return "", false
	}
	return isoDate(t), true
}

func twWords(v any) []any {
	var src []any
	switch x := v.(type) {
	case []any:
		src = x
	case string:
		for _, p := range strings.Split(x, ",") {
			src = append(src, p)
		}
	}
	out := []any{}
	for _, it := range src {
		if s := jsTrim(jsStr(it)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parseTaskwarrior(text string) (jsObject, error) {
	planning := textPlanning{sprintSeen: map[string]bool{}, releaseSeen: map[string]bool{}}
	source := jsTrim(text)
	var tasks []any
	switch {
	case source == "":
	case strings.HasPrefix(source, "["):
		v, err := decodeJS([]byte(source))
		if err != nil {
			return nil, err
		}
		a, ok := v.([]any)
		if !ok {
			return nil, errors.New("Taskwarrior export is not a JSON array")
		}
		tasks = a
	default:
		n := 0
		for _, line := range jsLines(source) {
			if jsTrim(line) == "" {
				continue
			}
			n++
			v, err := decodeJS([]byte(trailComma.ReplaceAllString(jsTrim(line), "")))
			if err != nil {
				return nil, errors.New("Taskwarrior line " + strconv.Itoa(n) + " is not a JSON object")
			}
			tasks = append(tasks, v)
		}
	}
	if len(tasks) > 10000 {
		return nil, errors.New("Taskwarrior export has more than 10000 tasks")
	}
	normalized, unsupported := []any{}, []any{}
	newest := map[string]int{}
	for n, task := range tasks {
		at := "/" + strconv.Itoa(n)
		obj, ok := task.(jsObject)
		if !ok {
			unsupported = append(unsupported, importUnsupportedObj(at, "not a task object"))
			continue
		}
		status := jsGet(obj, "status")
		if status == "deleted" {
			unsupported = append(unsupported, importUnsupportedObj(at+"/status", "a deleted task is not imported"))
			continue
		}
		if status == "recurring" {
			unsupported = append(unsupported, importUnsupportedObj(at+"/status", "a recurring template is not imported; its instances are"))
			continue
		}
		// Numbered custom attributes preserve punctuation in individual names.
		var assigned []string
		attributes := map[string]bool{}
		for n := 1; n <= len(obj); n++ {
			key := "assigned"
			if n > 1 {
				key += strconv.Itoa(n)
			}
			name, ok := jsGet(obj, key).(string)
			if !ok {
				break
			}
			attributes[key] = true
			if name = jsTrim(name); name != "" {
				assigned = append(assigned, name)
			}
		}
		for _, kv := range obj {
			if attributes[kv.Key] {
				continue
			}
			if !contains(twMapped, kv.Key) && !contains(twIgnored, kv.Key) {
				unsupported = append(unsupported, importUnsupportedObj(at+"/"+kv.Key, "Taskwarrior attribute "+kv.Key+" has no WeKan field"))
			}
		}
		done := status == "completed"
		column := ""
		if l, ok := jsGet(obj, "wekanlist").(string); ok && jsTrim(l) != "" {
			column = jsTrim(l)
		} else if done {
			column = "Done"
		} else if status == "waiting" {
			column = "Waiting"
		} else if jsTruthy(jsGet(obj, "start")) {
			column = "In Progress"
		} else {
			column = "To Do"
		}
		tags := []any{}
		if p, ok := jsGet(obj, "project").(string); ok && p != "" {
			tags = append(tags, "project:"+p)
		}
		if p, ok := jsGet(obj, "priority").(string); ok && contains([]string{"H", "M", "L"}, p) {
			tags = append(tags, "priority:"+p)
		}
		tags = append(tags, twWords(jsGet(obj, "tags"))...)
		for _, k := range []string{"entry", "due", "scheduled", "end"} {
			if v, def := jsLookup(obj, k); def {
				if _, ok := taskwarriorDate(v); !ok {
					unsupported = append(unsupported, importUnsupportedObj(at+"/"+k, k+" is not a Taskwarrior date"))
				}
			}
		}
		comments := []any{}
		notes, _ := jsGet(obj, "annotations").([]any)
		for _, note := range notes {
			d, ok := jsGet(note, "description").(string)
			if note == nil || !ok || jsTrim(d) == "" {
				continue
			}
			c := jsObject{}
			c.set("text", d)
			if when, ok := taskwarriorDate(jsGet(note, "entry")); ok {
				c.set("date", when)
			}
			comments = append(comments, c)
		}
		deps := []any{}
		for _, ref := range twWords(jsGet(obj, "depends")) {
			d := jsObject{}
			d.set("ref", ref)
			d.set("type", "is-blocked-by")
			deps = append(deps, d)
		}
		t := jsObject{}
		if u, ok := jsGet(obj, "uuid").(string); ok && u != "" {
			t.set("ref", u)
		}
		title := "Imported task"
		if d, ok := jsGet(obj, "description").(string); ok && jsTrim(d) != "" {
			title = jsTrim(d)
		}
		t.set("title", title)
		if len(assigned) > 0 {
			t.set("assignees", uniqStrings(assigned))
		}
		desc := ""
		if d, ok := jsGet(obj, "wekandescription").(string); ok {
			desc = d
		}
		var kept []string
		for _, line := range strings.Split(desc, "\n") {
			if !planning.readLine(strings.TrimSuffix(line, "\r"), &t) {
				kept = append(kept, line)
			}
		}
		t.set("description", strings.Join(kept, "\n"))
		t.set("column_name", column)
		t.set("swimlane_name", "Default")
		t.set("tags", tags)
		if v, ok := taskwarriorDate(jsGet(obj, "due")); ok {
			t.set("date_due", v)
		}
		if v, ok := taskwarriorDate(jsGet(obj, "scheduled")); ok {
			t.set("date_started", v)
		}
		if v, ok := taskwarriorDate(jsGet(obj, "entry")); ok {
			t.set("date_creation", v)
		}
		if v, ok := taskwarriorDate(jsGet(obj, "end")); ok && done {
			t.set("date_end", v)
		}
		if len(comments) > 0 {
			t.set("comments", comments)
		}
		if len(deps) > 0 {
			t.set("dependencies", deps)
		}
		if raw := jsGet(obj, "recur"); raw != nil {
			rule, _ := raw.(string)
			interval := importTextRecurrence(rule)
			if interval == "" || done || jsTruthy(jsGet(obj, "until")) {
				unsupported = append(unsupported, importUnsupportedObj(at+"/recur", "Unsupported, limited or completed Taskwarrior repeat imported once"))
			} else {
				parent, _ := jsGet(obj, "parent").(string)
				if parent != "" {
					if index, found := newest[parent]; found {
						previous := normalized[index].(jsObject)
						oldDue, _ := jsGet(previous, "date_due").(string)
						due, _ := jsGet(t, "date_due").(string)
						if due > oldDue {
							previous.del("recurrence")
							normalized[index] = previous
						} else {
							interval = ""
						}
					}
					if interval != "" {
						newest[parent] = len(normalized)
					}
				}
				if interval != "" {
					t.set("recurrence", interval)
				}
			}
		}
		normalized = append(normalized, t)
	}
	doc := importDoc("Imported Taskwarrior", uniqColumns(normalized), normalized, []any{}, unsupported)
	planning.addTo(&doc, "taskwarrior")
	return doc, nil
}

func importTextRecurrence(rule string) string {
	interval := ""
	switch strings.ToLower(jsTrim(rule)) {
	case "daily", "1d", "p1d", "day", "days", "1day", "1days", "1 day", "1 days", "every day":
		interval = "daily"
	case "weekly", "1w", "p1w", "week", "weeks", "1week", "1weeks", "1 week", "1 weeks", "every week":
		interval = "weekly"
	case "monthly", "1m", "p1m", "month", "months", "1month", "1months", "1 month", "1 months", "every month":
		interval = "monthly"
	}
	return interval
}
