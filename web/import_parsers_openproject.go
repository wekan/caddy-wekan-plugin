package web

import (
	"cmp"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// OpenProject's work-packages collection (GET /api/v3/work_packages), as
// Node.js WeKan's externalParsers.js parseOpenProject reads it - checked
// against WeKan's own parser.

const openProjectSourceParentField = "OpenProject source parent path"

var openProjectWorkspacePath = regexp.MustCompile(`^/api/v3/(projects|workspaces)/[1-9][0-9]{0,15}$`)

var openProjectSourceParentPath = regexp.MustCompile(`^/api/v3/work_packages/[1-9][0-9]{0,15}$`)
var openProjectSourceResourceID = regexp.MustCompile(`^[1-9][0-9]{0,15}$`)
var openProjectSourceTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})$`)

func init() { importParsers["openproject"] = parseOpenProject }

var (
	isoDuration       = regexp.MustCompile(`^P(?:(\d+(?:\.\d+)?)D)?(?:T(?:(\d+(?:\.\d+)?)H)?(?:(\d+(?:\.\d+)?)M)?(?:(\d+(?:\.\d+)?)S)?)?$`)
	customFieldKey    = regexp.MustCompile(`^customField\d+$`)
	halHrefID         = regexp.MustCompile(`/(\d+)/?$`)
	openProjectRelate = map[string]string{"blocks": "blocks", "blocked": "is-blocked-by", "duplicates": "duplicates", "duplicated": "is-duplicated-by"}
)

// isoDurationHours is WeKan's: PT1H30M and P2D as hours. The caller selects the rounding precision.
func isoDurationHours(v any, scale float64) (float64, bool) {
	s, ok := v.(string)
	if !ok || s == "P" || s == "PT" {
		return 0, false
	}
	m := isoDuration.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	if strings.HasSuffix(s, "T") {
		return 0, false
	}
	var total float64
	for i, factor := range []float64{24, 1, 1.0 / 60, 1.0 / 3600} {
		if m[i+1] == "" {
			continue
		}
		value, err := strconv.ParseFloat(m[i+1], 64)
		if err != nil {
			return 0, false
		}
		total += value * factor
	}
	if total > math.MaxFloat64/scale {
		return 0, false
	}
	if scale == 1 {
		return total, true
	}
	return jsRound(total*scale) / scale, true
}

// halTitle is WeKan's: a link's title, or a list's titles joined.
func halTitle(link any) (string, bool) {
	if list, ok := link.([]any); ok {
		var parts []string
		for _, l := range list {
			if t, ok := halTitle(l); ok {
				parts = append(parts, t)
			}
		}
		if len(parts) == 0 {
			return "", false
		}
		return strings.Join(parts, ", "), true
	}
	if t, ok := jsGet(link, "title").(string); ok && t != "" {
		return t, true
	}
	return "", false
}

func halID(link any) (string, bool) {
	href, ok := jsGet(link, "href").(string)
	if !ok {
		return "", false
	}
	if m := halHrefID.FindStringSubmatch(href); m != nil {
		return m[1], true
	}
	return "", false
}

func embeddedElements(owner any, key string) []any {
	v := jsGet(jsGet(owner, "_embedded"), key)
	if a, ok := v.([]any); ok {
		return a
	}
	if a, ok := jsGet(v, "elements").([]any); ok && jsTruthy(v) {
		return a
	}
	return []any{}
}

func parseOpenProject(data any) (jsObject, error) {
	var elements []any
	if a, ok := jsGet(jsGet(data, "_embedded"), "elements").([]any); ok {
		elements = a
	} else if a, ok := jsGet(data, "elements").([]any); ok {
		elements = a
	} else if a, ok := data.([]any); ok {
		elements = a
	}
	fieldNames := map[string]string{}
	fieldTypes := map[string]string{}
	schemas := append([]any{}, embeddedElements(data, "schemas")...)
	for _, wp := range elements {
		if s := jsGet(jsGet(wp, "_embedded"), "schema"); jsTruthy(s) {
			schemas = append(schemas, s)
		}
	}
	for _, schema := range schemas {
		obj, _ := schema.(jsObject)
		for _, kv := range obj {
			if customFieldKey.MatchString(kv.Key) {
				if n, ok := jsGet(kv.Value, "name").(string); ok && jsTruthy(kv.Value) {
					fieldNames[kv.Key] = n
					fieldTypes[kv.Key] = strOf(jsGet(kv.Value, "type"))
				}
			}
		}
	}
	// Give each choice schema a distinct local name before planning definitions.
	usedNames := map[string]bool{}
	claimed := map[string]bool{}
	for key, name := range fieldNames {
		name = fieldName(name)
		usedNames[name] = true
		if openProjectChoiceResource(fieldTypes[key]) == "" {
			claimed[name] = true
		}
	}
	choiceNames := map[string]string{}
	for _, row := range schemas {
		schema, _ := row.(jsObject)
		for _, field := range schema {
			key := field.Key
			name := fieldName(fieldNames[key])
			if name == "" || choiceNames[key] != "" || openProjectChoiceResource(fieldTypes[key]) == "" {
				continue
			}
			if claimed[name] {
				base := name
				for n := 2; ; n++ {
					suffix := " (" + strconv.Itoa(n) + ")"
					name = jsSlice16(base, maxCustomFieldNameRunes-len(suffix)) + suffix
					if !usedNames[name] {
						break
					}
				}
			}
			choiceNames[key], claimed[name], usedNames[name] = name, true, true
		}
	}
	catalogs := jsGet(jsGet(data, "_embedded"), "customFieldCatalogs")
	choiceDefinitions := make([]importField, 0)
	choiceByKey := map[string]int{}
	catalogObject, _ := catalogs.(jsObject)
	for _, catalog := range catalogObject {
		key := catalog.Key
		name := choiceNames[key]
		rows, ok := catalog.Value.([]any)
		if name == "" || !ok {
			continue
		}
		typ := fieldTypes[key]
		kind := "dropdown"
		if strings.HasPrefix(typ, "[]") {
			kind = "dropdownMultiSelect"
		}
		field := importField{Name: name, Type: kind, OpenProjectBinding: openProjectChoiceBinding(key, typ)}
		for _, row := range rows {
			field.addOpenProjectOption(jsGet(jsGet(row, "_links"), "self"), openProjectChoiceResource(typ))
		}
		choiceByKey[key] = len(choiceDefinitions)
		choiceDefinitions = append(choiceDefinitions, field)
	}
	portable, _ := jsGet(data, "wekanDropdownCatalogs").([]any)
	for _, catalog := range portable {
		name, kind := strOf(jsGet(catalog, "name")), strOf(jsGet(catalog, "type"))
		rows, ok := jsGet(catalog, "options").([]any)
		if !ok || (kind != "dropdown" && kind != "dropdownMultiSelect") {
			continue
		}
		for key, sourceName := range choiceNames {
			if sourceName != name || strings.HasPrefix(fieldTypes[key], "[]") != (kind == "dropdownMultiSelect") {
				continue
			}
			if _, exists := choiceByKey[key]; exists {
				continue
			}
			field := importField{Name: name, Type: kind, OpenProjectBinding: openProjectChoiceBinding(key, fieldTypes[key])}
			for index, row := range rows {
				if title, ok := row.(string); ok {
					if jsTrim(title) != "" && !strings.ContainsRune(title, 0) {
						field.OpenProjectOptions = append(field.OpenProjectOptions, openProjectChoiceOption{ID: "local-" + strconv.Itoa(index+1), Name: title})
					}
				} else {
					field.addOpenProjectOption(row, openProjectChoiceResource(fieldTypes[key]))
				}
			}
			if len(field.OpenProjectOptions) > 0 {
				choiceByKey[key] = len(choiceDefinitions)
				choiceDefinitions = append(choiceDefinitions, field)
			}
		}
	}
	tasks, unsupported := []any{}, []any{}
	hasStoryPoints := false
	for index, wp := range elements {
		links := jsOr(jsGet(wp, "_links"), jsObject{})
		custom, scalarTypes, scalarSelections := jsObject{}, jsObject{}, jsObject{}
		choiceLinks, hierarchySelections, choiceFieldTypes := jsObject{}, jsObject{}, jsObject{}
		addField := func(key string, v any, present bool) {
			if !present {
				return
			}
			name := key
			if n, ok := fieldNames[key]; ok {
				name = n
			}
			typ := fieldTypes[key]
			if localType := openProjectScalarLocalType(typ); localType != "" {
				var valid bool
				v, valid = readOpenProjectScalar(typ, v)
				if !valid {
					unsupported = append(unsupported, importUnsupportedObj(
						"/elements/"+strconv.Itoa(index)+"/"+key, "Value does not match the OpenProject scalar field type."))
					return
				}
				scalarTypes.set(name, typ)
				scalarSelections.set(name, jsObject{{"type", typ}, {"localType", localType}, {"value", v}, {"key", key}})
			} else if v == nil || v == "" {
				return
			}
			custom.setDefined(name, v, true)
		}

		obj, _ := wp.(jsObject)
		for _, kv := range obj {
			if !customFieldKey.MatchString(kv.Key) {
				continue
			}
			if o, isObj := kv.Value.(jsObject); isObj && openProjectScalarLocalType(fieldTypes[kv.Key]) == "" {
				v, def := jsLookup(o, "raw")
				addField(kv.Key, v, def)
			} else {
				addField(kv.Key, kv.Value, true)
			}
		}
		lobj, _ := links.(jsObject)
		for _, kv := range lobj {
			if !customFieldKey.MatchString(kv.Key) {
				continue
			}
			if name := choiceNames[kv.Key]; name != "" {
				typ := fieldTypes[kv.Key]
				multi := strings.HasPrefix(typ, "[]")
				selected, array := kv.Value.([]any)
				if array != multi {
					continue
				}
				if !multi {
					selected = []any{kv.Value}
				}
				kind := "dropdown"
				if multi {
					kind = "dropdownMultiSelect"
				}
				index, exists := choiceByKey[kv.Key]
				field := importField{Name: name, Type: kind, OpenProjectBinding: openProjectChoiceBinding(kv.Key, typ)}
				if exists {
					field = choiceDefinitions[index]
				}
				names, options, paths := []any{}, []any{}, []any{}
				seen := map[string]bool{}
				resource := openProjectChoiceResource(typ)
				for _, link := range selected {
					id := field.addOpenProjectOption(link, resource)
					if id == "" || seen[id] {
						continue
					}
					seen[id] = true
					for _, option := range field.OpenProjectOptions {
						if option.ID != id {
							continue
						}
						names = append(names, option.Name)
						row := jsObject{{"title", option.Name}}
						if option.Href != "" {
							row.set("href", option.Href)
							paths = append(paths, option.Href)
						}
						options = append(options, row)
						break
					}
				}
				if len(names) == 0 {
					continue
				}
				if exists {
					choiceDefinitions[index] = field
				} else {
					choiceByKey[kv.Key] = len(choiceDefinitions)
					choiceDefinitions = append(choiceDefinitions, field)
				}
				if multi {
					custom.set(name, names)
				} else {
					custom.set(name, names[0])
				}
				choiceLinks.set(name, options)
				scalarTypes.set(name, kind)
				allReferenced := len(paths) == len(options)
				for _, link := range selected {
					if openProjectChoiceID(strOf(jsGet(link, "href")), resource) == "" {
						allReferenced = false
						break
					}
				}
				if allReferenced {
					hierarchySelections.set(name, paths)
					choiceFieldTypes.set(name, jsObject{{"key", kv.Key}, {"type", kind}, {"resource", resource}})
				}
				continue
			}
			t, ok := halTitle(kv.Value)
			addField(kv.Key, t, ok)
		}
		for _, effort := range []struct{ remote, local string }{
			{"estimatedTime", "Estimated time (hours)"}, {"remainingTime", "Remaining time (hours)"}, {"percentageDone", "Progress (%)"},
		} {
			value, present := jsLookup(wp, effort.remote)
			if present && value == nil {
				custom.setDefined(effort.local, nil, true)
			} else if effort.remote == "percentageDone" {
				if percentage, ok := value.(float64); ok {
					custom.set(effort.local, percentage)
				}
			} else if hours, ok := isoDurationHours(value, 1); ok {
				custom.set(effort.local, hours)
			}
		}
		if sp, ok := jsGet(wp, "storyPoints").(float64); ok && !isInf(sp) && sp >= 0 {
			custom.set(importStoryPointsField, sp)
			hasStoryPoints = true
		}
		id, hasID := "", false
		if v := jsGet(wp, "id"); v != nil {
			id, hasID = jsStr(v), true
		}
		deps := []any{}
		for _, rel := range embeddedElements(wp, "relations") {
			rl := jsOr(jsGet(rel, "_links"), jsObject{})
			from, fok := halID(jsGet(rl, "from"))
			to, tok := halID(jsGet(rl, "to"))
			if !hasID || !fok || from != id || !tok {
				continue
			}
			d := jsObject{}
			d.set("ref", to)
			typ := openProjectRelate[jsStr(jsGetOrUndef(rel, "type"))]
			if typ == "" {
				typ = "related-to"
			}
			d.set("type", typ)
			deps = append(deps, d)
		}
		var watchers []any
		for _, w := range embeddedElements(wp, "watchers") {
			if n := jsOr(jsGet(w, "name"), jsGet(w, "login")); w != nil && jsTruthy(n) {
				watchers = append(watchers, n)
			}
		}
		var files []any
		for _, f := range embeddedElements(wp, "attachments") {
			fl := jsOr(jsGet(f, "_links"), jsObject{})
			href := jsOr(jsGet(jsGet(fl, "downloadLocation"), "href"), jsGet(jsGet(fl, "staticDownloadLocation"), "href"))
			hs, ok := href.(string)
			if !ok || hs == "" {
				continue
			}
			o := jsObject{}
			o.set("name", jsStr(jsOr(jsGet(f, "fileName"), jsGet(f, "title"), "attachment")))
			if httpURL.MatchString(hs) {
				o.set("url", hs)
			} else {
				o.set("path", hs)
			}
			files = append(files, o)
		}
		var tags []any
		seenTags := map[string]bool{}
		if colored, ok := jsGet(wp, "wekanLabelColors").([]any); ok {
			for _, label := range colored {
				name := strOf(jsGet(label, "name"))
				if strings.TrimSpace(name) != "" && !seenTags[name] {
					if color := importedColor(jsGet(label, "color"), allowedColors); color != "" {
						tags = append(tags, jsObject{{"name", name}, {"color", color}})
					} else {
						tags = append(tags, name)
					}
					seenTags[name] = true
				}
			}
		}
		if names, ok := jsGet(wp, "wekanLabels").([]any); ok {
			for _, value := range names {
				if name := strOf(value); strings.TrimSpace(name) != "" && !seenTags[name] {
					tags = append(tags, name)
					seenTags[name] = true
				}
			}
		}
		if t, ok := halTitle(jsGet(links, "type")); ok {
			tags = append(tags, t)
		}
		addLabel := func(link any, prefix string) {
			title := jsTrim(strOf(jsGet(link, "title")))
			if title == "" {
				return
			}
			label := prefix + title
			for _, tag := range tags {
				if strOf(tag) == label || strOf(jsGet(tag, "name")) == label {
					return
				}
			}
			tags = append(tags, label)
		}
		addLabel(jsGet(links, "projectPhase"), "OpenProject phase: ")
		addLabel(jsGet(links, "priority"), "priority:")
		if observed, ok := jsGet(links, "observedInVersions").([]any); ok {
			for _, row := range observed {
				if jsTrim(strOf(jsGet(row, "title"))) == "" {
					id, ok := halID(row)
					if !ok {
						continue
					}
					for _, catalog := range [][]any{
						embeddedElements(wp, "observedInVersions"),
						embeddedElements(wp, "targetVersions"),
						embeddedElements(data, "versions"),
					} {
						for _, version := range catalog {
							if jsStr(jsGet(version, "id")) == id && jsTrim(strOf(jsGet(version, "name"))) != "" {
								row = jsObject{{"title", jsGet(version, "name")}}
								break
							}
						}
						if jsTrim(strOf(jsGet(row, "title"))) != "" {
							break
						}
					}
				}
				addLabel(row, "observed-in:")
			}
		}
		if labels, ok := jsGet(links, "labels").([]any); ok {
			for _, row := range labels {
				addLabel(row, "OpenProject label: ")
			}
		}
		if categories, exists := jsLookup(links, "categories"); exists {
			if rows, ok := categories.([]any); ok {
				for _, row := range rows {
					addLabel(row, "OpenProject category: ")
				}
			}
		} else {
			addLabel(jsGet(links, "category"), "OpenProject category: ")
		}
		if t, ok := halTitle(jsGet(links, "version")); ok && jsTruthy(jsGet(links, "version")) {
			tags = append(tags, "version:"+t)
		}
		if tags == nil {
			tags = []any{}
		}
		t := jsObject{}
		if len(files) > 0 {
			t.set("attachments", files)
		}
		if hasID {
			t.set("externalId", id)
			t.set("ref", id)
		}
		sourceParent, saved := jsLookup(wp, "wekanSourceParent")
		if !saved {
			sourceParent = jsGet(jsGet(links, "parent"), "href")
		}
		if path, ok := sourceParent.(string); ok && openProjectSourceParentPath.MatchString(path) {
			custom.set(openProjectSourceParentField, path)
		}
		if p, ok := halID(jsGet(links, "parent")); ok {
			t.set("parent_ref", p)
		}
		t.set("dependencies", deps)
		t.set("title", jsOr(jsGet(wp, "subject"), jsGet(wp, "name"), "Imported work package"))
		desc := any("")
		if d := jsGet(wp, "description"); jsTruthy(d) {
			if v := jsOr(jsGet(d, "raw"), jsGet(d, "html")); jsTruthy(v) {
				desc = v
			}
		}
		t.set("description", desc)
		if name := strOf(jsGet(wp, "wekanListName")); strings.TrimSpace(name) != "" {
			t.set("column_name", name)
		} else if s, ok := halTitle(jsGet(links, "status")); ok {
			t.set("column_name", s)
		} else {
			t.set("column_name", jsOr(jsGet(wp, "status"), "Imported"))
		}
		lane := strOf(jsGet(wp, "wekanSwimlane"))
		if strings.TrimSpace(lane) == "" {
			lane = "Default"
		}
		t.set("swimlane_name", lane)
		if color := importedColor(jsGet(wp, "wekanCardColor"), allowedColors); color != "" {
			t.set("color", color)
		}
		if _, milestone := jsLookup(wp, "date"); milestone {
			custom.set("OpenProject milestone", true)
		}
		v, def := jsOrDefined(wp, "dueDate", "due_date", "date")
		t.setDefined("date_due", v, def)
		v, def = jsLookup(wp, "startDate")
		t.setDefined("date_started", v, def)
		v, def = jsLookup(wp, "createdAt")
		t.setDefined("date_creation", v, def)
		if updated, ok := readOpenProjectSourceTimestamp(jsGet(wp, "updatedAt")); ok {
			t.set("date_modified", updated)
			t.set("openProjectOriginalUpdated", updated)
		}
		for _, field := range []struct{ source, target string }{
			{"wekanReceivedAt", "date_received"},
			{"wekanReminderAt", "date_reminder"},
			{"wekanEndAt", "date_end"},
		} {
			if value, ok := readOpenProjectSourceTimestamp(jsGet(wp, field.source)); ok {
				t.set(field.target, value)
			}
		}
		switch kind := strOf(jsGet(wp, "wekanCardKind")); kind {
		case "story", "task":
			t.set("card_kind", kind)
		}
		if jsGet(wp, "wekanSplitDone") == true {
			t.set("splitDone", true)
		}
		if jsGet(wp, "wekanBlocked") == true {
			t.set("blocked", true)
			if reason, ok := jsGet(wp, "wekanBlockedReason").(string); ok {
				t.set("blocked_reason", reason)
			}
		}
		complete, ok := jsGet(wp, "wekanDueComplete").(bool)
		if !ok {
			complete, ok = jsGet(wp, "openProjectStatusClosed").(bool)
		}
		if ok {
			t.set("dueComplete", complete)
			t.set("due_complete", complete)
		}
		switch recurrence := jsGet(wp, "wekanRecurrence"); recurrence {
		case "daily", "weekly", "monthly":
			t.set("recurrence_interval", recurrence)
		}
		if h, ok := isoDurationHours(jsGet(wp, "spentTime"), 10000); ok {
			t.set("spent_hours", h)
			t.set("spentTime", h)
		}
		if a, ok := halTitle(jsGet(links, "assignee")); ok {
			t.set("owner_username", a)
		}
		assignees := []any{}
		if r, ok := halTitle(jsGet(links, "responsible")); ok {
			assignees = append(assignees, r)
		}
		t.set("assignees", assignees)
		if a, ok := halTitle(jsGet(links, "author")); ok {
			t.set("requested_by", a)
		}
		t.set("tags", tags)
		if priority, ok := jsLookup(links, "priority"); ok {
			if title, ok := halTitle(priority); ok {
				t.set("openProjectPriorityLabels", []any{"priority:" + title})
			} else if href, present := jsLookup(priority, "href"); priority == nil || (present && href == nil) {
				t.set("openProjectPriorityLabels", []any{})
			}
		}
		addOpenProjectSourceFields(&custom, &scalarTypes, wp, links)
		t.set("custom_fields", custom)
		if len(hierarchySelections) > 0 {
			t.set("openProjectHierarchySelections", hierarchySelections)
			t.set("openProjectChoiceFieldTypes", choiceFieldTypes)
		}
		if len(choiceLinks) > 0 {
			t.set("custom_field_choice_links", choiceLinks)
		}
		if len(scalarSelections) > 0 {
			t.set("openProjectScalarSelections", scalarSelections)
		}
		if len(scalarTypes) > 0 {
			t.set("custom_field_types", scalarTypes)
		}
		if len(watchers) > 0 {
			t.set("watchers", watchers)
		}
		comments := []any{}
		for _, a := range embeddedElements(wp, "activities") {
			if internal, present := jsLookup(a, "internal"); a == nil || (present && internal != false) {
				continue
			}
			raw := strOf(jsGet(jsGet(a, "comment"), "raw"))
			if jsTrim(raw) == "" {
				raw = ""
			}
			var details []string
			journal := map[string]any{}
			if raw != "" {
				journal["comment"] = raw
			}
			if rows, ok := jsGet(a, "details").([]any); ok {
				for _, row := range rows {
					if detail := jsTrim(strOf(jsGet(row, "raw"))); detail != "" {
						details = append(details, detail)
					}
				}
			}
			if raw == "" && len(details) == 0 {
				continue
			}
			c := jsObject{}
			if ref, ok := jsGet(a, "wekanCommentId").(string); ok && ref != "" {
				c.set("ref", ref)
			}
			if parent, ok := jsGet(a, "wekanParentId").(string); ok && parent != "" {
				c.set("reply_to", parent)
			}
			if reactions, ok := jsGet(a, "wekanReactions").([]any); ok && len(reactions) > 0 {
				c.set("reactions", reactions)
			}
			if au, ok := halTitle(jsGet(jsGet(a, "_links"), "user")); ok {
				c.set("author", au)
				journal["author"] = au
			}
			if len(details) > 0 {
				journal["details"] = details
				if id, ok := jsGet(a, "id").(float64); ok && id > 0 && id <= 9007199254740991 && math.Trunc(id) == id {
					journal["id"] = strconv.FormatFloat(id, 'f', 0, 64)
				}
				c.set("openProjectJournal", journal)
				c.set("text", openProjectJournalText(raw, details))
			} else {
				c.set("text", raw)
			}
			v, def := jsLookup(a, "createdAt")
			c.setDefined("date", v, def)
			comments = append(comments, c)
		}
		t.set("comments", comments)
		if checklists, ok := jsGet(wp, "wekanChecklists").([]any); ok {
			t.set("checklists", checklists)
			t.set("keep_empty_checklists", true)
		}
		tasks = append(tasks, t)
	}
	var name any
	if self := jsGet(jsGet(data, "_links"), "self"); jsTruthy(self) {
		name = jsGet(self, "title")
	}
	if !jsTruthy(name) && len(elements) > 0 {
		if p, ok := halTitle(jsGet(jsGet(elements[0], "_links"), "project")); ok {
			name = p
		}
	}
	if !jsTruthy(name) {
		name = "Imported OpenProject"
	}
	columns := []any{}
	var columnNames []string
	if names, ok := jsGet(data, "wekanLists").([]any); ok {
		for _, raw := range names {
			title := strOf(raw)
			if strings.TrimSpace(title) != "" && !slices.Contains(columnNames, title) {
				columnNames = append(columnNames, title)
				columns = append(columns, jsObject{{"title", title}})
			}
		}
	}
	for _, column := range uniqColumns(tasks) {
		if !slices.Contains(columnNames, strOf(jsGet(column, "title"))) {
			columns = append(columns, column)
		}
	}
	settingsByTitle := map[string]jsObject{}
	listColors, _ := jsGet(data, "wekanListColors").([]any)
	for _, entry := range listColors {
		title := strOf(jsGet(entry, "title"))
		settings := settingsByTitle[title]
		if color := importedColor(jsGet(entry, "color"), allowedColors); color != "" {
			settings.set("color", color)
		}
		if inherit, ok := jsGet(entry, "cardsUseListColor").(bool); ok {
			settings.set("cardsUseListColor", inherit)
		}
		settingsByTitle[title] = settings
	}
	listLimits, _ := jsGet(data, "wekanListLimits").([]any)
	for _, entry := range listLimits {
		if value, ok := jsGet(entry, "value").(float64); ok && value >= 1 && value <= 9007199254740991 {
			title := strOf(jsGet(entry, "title"))
			settings := settingsByTitle[title]
			settings.set("wipLimit", jsObject{{"value", value}, {"enabled", jsGet(entry, "enabled") == true}, {"soft", jsGet(entry, "soft") == true}})
			settingsByTitle[title] = settings
		}
	}
	for i, entry := range columns {
		columns[i] = append(entry.(jsObject), settingsByTitle[strOf(jsGet(entry, "title"))]...)
	}
	doc := importDoc(name, columns, tasks, []any{}, unsupported)
	if !jsTruthy(jsGet(data, "wekanLists")) {
		if statuses := openProjectImportStatusIDs(elements, tasks); len(statuses) > 0 {
			doc.set("importStatusIds", statuses)
		}
	}
	if len(choiceDefinitions) > 0 {
		doc.set("openProjectChoiceDefinitions", choiceDefinitions)
	}
	if description, ok := jsGet(jsGet(data, "description"), "raw").(string); ok {
		board := jsGet(doc, "board").(jsObject)
		board.set("description", description)
		doc.set("board", board)
	}
	var laneNames []string
	if names, ok := jsGet(data, "wekanSwimlanes").([]any); ok {
		for _, name := range names {
			if title := strOf(name); strings.TrimSpace(title) != "" && !slices.Contains(laneNames, title) {
				laneNames = append(laneNames, title)
			}
		}
	}
	for _, task := range tasks {
		lane := strOf(jsGet(task, "swimlane_name"))
		if !slices.Contains(laneNames, lane) {
			laneNames = append(laneNames, lane)
		}
	}
	lanes := []any{}
	laneColors := map[string]string{}
	colorEntries, _ := jsGet(data, "wekanSwimlaneColors").([]any)
	for _, entry := range colorEntries {
		if color := importedColor(jsGet(entry, "color"), allowedColors); color != "" {
			laneColors[strOf(jsGet(entry, "title"))] = color
		}
	}
	for _, lane := range laneNames {
		row := jsObject{{"name", lane}}
		if color := laneColors[lane]; color != "" {
			row.set("color", color)
		}
		lanes = append(lanes, row)
	}
	doc.set("swimlanes", lanes)
	labels, _ := jsGet(data, "wekanBoardLabels").([]any)
	boardLabels := []any{}
	seenLabels := map[string]bool{}
	for _, entry := range labels {
		name, ok := jsGet(entry, "name").(string)
		if !ok || jsTrim(name) == "" || seenLabels[name] {
			continue
		}
		seenLabels[name] = true
		color := importedColor(jsGet(entry, "color"), allowedColors)
		if color == "" {
			color = "black"
		}
		boardLabels = append(boardLabels, jsObject{{"name", name}, {"color", color}})
	}
	if len(boardLabels) > 0 {
		doc.set("boardLabels", boardLabels)
	}

	openProjectImportPlanning(&doc, elements, tasks, data)
	if hasStoryPoints {
		doc.set("openproject_story_points", true)
	}
	return doc, nil
}

// A list can use a status hint only when every task in it agrees on the
// status and no other imported list uses the same status.
func openProjectImportStatusIDs(elements, tasks []any) jsObject {
	idsByTitle := map[string]string{}
	titleByID := map[string]string{}
	ambiguousTitle := map[string]bool{}
	ambiguousID := map[string]bool{}
	var titles []string
	for i, item := range elements {
		if jsTrim(strOf(jsGet(item, "wekanListName"))) != "" {
			return nil
		}
		title := strOf(jsGet(tasks[i], "column_name"))
		link := jsGet(jsGet(item, "_links"), "status")
		href := strings.TrimSuffix(strOf(jsGet(link, "href")), "/")
		_, id, found := strings.Cut(href, "/api/v3/statuses/")
		if !found || !openProjectSourceResourceID.MatchString(id) {
			id = ""
		}
		if previous, seen := idsByTitle[title]; !seen {
			titles = append(titles, title)
			idsByTitle[title] = id
		} else if previous != id {
			ambiguousTitle[title] = true
		}
		if id != "" {
			if previous, seen := titleByID[id]; seen && previous != title {
				ambiguousID[id] = true
			} else {
				titleByID[id] = title
			}
		}
	}
	var statuses jsObject
	for _, title := range titles {
		id := idsByTitle[title]
		if id != "" && !ambiguousTitle[title] && !ambiguousID[id] {
			statuses.set(title, id)
		}
	}
	return statuses
}

var openProjectPeopleFields = []string{
	"OpenProject assignee reference", "OpenProject responsible reference", "OpenProject author name",
}

func pruneOpenProjectTasks(doc *jsObject, fields []string) {
	want := func(group string) bool { return slices.Contains(fields, group) }
	if !want("description") {
		if board, ok := jsGet(*doc, "board").(jsObject); ok {
			board.del("description")
			doc.set("board", board)
		}
	}
	if !want("custom-fields") {
		doc.del("openProjectChoiceDefinitions")
	}
	groups := map[string][]string{
		"description": {"description"},
		"dates": {
			"date_due", "date_started", "date_creation", "date_modified", "openProjectOriginalUpdated",
			"date_received", "date_reminder", "date_end", "spent_hours", "spentTime",
			"due_complete", "dueComplete", "recurrence_interval",
		},
		"people":       {"owner_username", "assignees", "requested_by", "watchers"},
		"subtasks":     {"parent_ref"},
		"dependencies": {"dependencies"},
		"comments":     {"comments"},
		"checklists":   {"checklists"},
		"attachments":  {"attachments"},
		"labels":       {"tags", "openProjectPriorityLabels"},
	}
	tasks := importTasks(*doc)
	for index, raw := range tasks {
		task := raw.(jsObject)
		for group, keys := range groups {
			if !want(group) {
				for _, key := range keys {
					task.del(key)
				}
			}
		}
		if custom, ok := jsGet(task, "custom_fields").(jsObject); ok {
			values := jsObject{}
			for _, field := range custom {
				group := "custom-fields"
				if slices.Contains(openProjectPeopleFields, field.Key) {
					group = "people"
				}
				switch field.Key {
				case "OpenProject source author path", "OpenProject source reporter path":
					if !want("people") {
						continue
					}
				}
				if want(group) {
					values = append(values, field)
				}
			}
			task.set("custom_fields", values)
		}
		tasks[index] = task
	}
}

func readOpenProjectScalar(typ string, value any) (any, bool) {
	if value == nil {
		return nil, true
	}
	switch typ {
	case "Integer", "Float":
		n, ok := value.(float64)
		return value, ok && !math.IsNaN(n) && !math.IsInf(n, 0) &&
			(typ != "Integer" || (math.Abs(n) <= 9007199254740991 && n == math.Trunc(n)))
	case "Boolean":
		_, ok := value.(bool)
		return value, ok
	case "Date":
		text, ok := value.(string)
		if !ok {
			return nil, false
		}
		_, err := time.Parse("2006-01-02", text)
		return text, err == nil
	case "DateTime":
		return readOpenProjectSourceTimestamp(value)
	case "Formattable":
		value = jsGet(value, "raw")
	case "Link":
		text, ok := value.(string)
		if !ok || len(text) > maxCustomFieldTextLength || strings.ContainsAny(text, "<>\"\\") ||
			strings.ContainsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return nil, false
		}
		link, err := url.Parse(text)
		if err != nil || link.Hostname() == "" || link.User != nil ||
			(!strings.EqualFold(link.Scheme, "http") && !strings.EqualFold(link.Scheme, "https")) {
			return nil, false
		}
	}
	text, ok := value.(string)
	return jsSlice16(text, maxCustomFieldTextLength), ok
}

func readOpenProjectSourceTimestamp(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || !openProjectSourceTimestamp.MatchString(text) {
		return "", false
	}
	if _, err := time.Parse(time.RFC3339Nano, text); err != nil {
		return "", false
	}
	return text, true
}

func addOpenProjectSourceFields(custom, scalarTypes *jsObject, wp, links any) {
	for _, field := range []struct{ key, name string }{
		{"displayId", "OpenProject work package identifier"}, {"originSource", "OpenProject origin source"},
		{"originId", "OpenProject origin identifier"}, {"parentDisplayId", "OpenProject source parent identifier"},
	} {
		value := strOf(jsGet(wp, field.key))
		if value == "" && field.key == "parentDisplayId" {
			value = strOf(jsGet(jsGet(links, "parent"), "displayId"))
		}
		if jsTrim(value) != "" {
			custom.set(field.name, value)
		}
	}
	for _, field := range []struct{ key, name string }{
		{"type", "OpenProject work package type"}, {"budget", "OpenProject budget name"},
		{"projectPhaseDefinition", "OpenProject phase definition name"}, {"author", openProjectPeopleFields[2]},
		{"project", "OpenProject workspace name"}, {"status", "OpenProject work package status"},
		{"category", "OpenProject work package category"}, {"priority", "OpenProject work package priority"},
	} {
		title, _ := halTitle(jsGet(links, field.key))
		if title == "" && (field.key == "status" || field.key == "type") {
			title = strOf(jsGet(wp, field.key))
		}
		if jsTrim(title) != "" {
			custom.set(field.name, title)
		}
	}
	for index, role := range []string{"assignee", "responsible"} {
		if href := strOf(jsGet(jsGet(links, role), "href")); openProjectOptionPatterns["openProjectHref"].MatchString(href) &&
			(strings.HasPrefix(href, "/api/v3/users/") || strings.HasPrefix(href, "/api/v3/groups/") || strings.HasPrefix(href, "/api/v3/placeholder_users/")) {
			custom.set(openProjectPeopleFields[index], href)
		}
	}
	path := strOf(jsGet(wp, "wekanSourceWorkspace"))
	if path == "" {
		path = strOf(jsGet(jsGet(links, "project"), "href"))
	}
	if openProjectWorkspacePath.MatchString(path) {
		custom.set("OpenProject source workspace path", path)
	}
	for _, field := range []struct{ link, portable, collection, name string }{
		{"author", "wekanSourceAuthor", "users", "OpenProject source author path"},
		{"reporter", "wekanSourceReporter", "users", "OpenProject source reporter path"},
		{"type", "wekanSourceType", "types", "OpenProject source type path"},
		{"status", "wekanSourceStatus", "statuses", "OpenProject source status path"},
		{"priority", "wekanSourcePriority", "priorities", "OpenProject source priority path"},
	} {
		href := jsGet(jsGet(links, field.link), "href")
		if href == nil {
			href = jsGet(wp, field.portable)
		}
		if id, ok := strings.CutPrefix(strOf(href), "/api/v3/"+field.collection+"/"); ok && openProjectSourceResourceID.MatchString(id) {
			custom.set(field.name, href)
		}
	}
	attachmentPath := strOf(jsGet(jsGet(links, "attachments"), "href"))
	packageID := jsStr(jsGetOrUndef(wp, "id"))
	if attachmentPath == "" {
		attachmentPath = strOf(jsGet(wp, "wekanSourceAttachments"))
		packageID = ""
		if self := strOf(jsGet(wp, "wekanSourceWorkPackage")); openProjectSourceParentPath.MatchString(self) {
			packageID = strings.TrimPrefix(self, "/api/v3/work_packages/")
		}
	}
	if parent, ok := strings.CutSuffix(attachmentPath, "/attachments"); ok && openProjectSourceParentPath.MatchString(parent) {
		if packageID == "" || parent == "/api/v3/work_packages/"+packageID {
			custom.set("OpenProject source attachments path", attachmentPath)
		}
	}
	for _, field := range []struct{ key, name string }{
		{"createdAt", "OpenProject source creation time"},
		{"updatedAt", "OpenProject last updated"},
	} {
		if value, ok := readOpenProjectSourceTimestamp(jsGet(wp, field.key)); ok {
			custom.set(field.name, value)
		}
	}
	for _, date := range []struct{ key, name string }{{"derivedStartDate", "Derived start date"}, {"derivedDueDate", "Derived due date"}} {
		if value, err := time.Parse("2006-01-02", strOf(jsGet(wp, date.key))); err == nil {
			custom.set(date.name, jsDate(value))
			scalarTypes.set(date.name, "Date")
		}
	}
	if duration := strOf(jsGet(wp, "duration")); duration != "" {
		if _, ok := isoDurationHours(duration, 1); ok {
			custom.set("OpenProject scheduled duration", duration)
		}
	}
	for _, effort := range []struct{ key, name string }{
		{"derivedEstimatedTime", "Total estimated time (hours)"}, {"derivedRemainingTime", "Total remaining time (hours)"},
	} {
		if hours, ok := isoDurationHours(jsGet(wp, effort.key), 1); ok {
			custom.set(effort.name, hours)
		}
	}
	if progress, ok := toFloat(jsGet(wp, "derivedPercentageDone")); ok && progress >= 0 && progress <= 100 {
		custom.set("Total progress (%)", progress)
	}
	for _, flag := range []struct{ key, name string }{
		{"readonly", "OpenProject read-only status"}, {"scheduleManually", "OpenProject manual scheduling"},
		{"ignoreNonWorkingDays", "OpenProject allow non-working days"},
	} {
		if value, ok := jsGet(wp, flag.key).(bool); ok {
			custom.set(flag.name, value)
		}
	}
	position := jsGet(wp, "wekanSourceBacklogPosition")
	if position == nil {
		position = jsGet(wp, "position")
	}
	if value, ok := toFloat(position); ok && value >= 0 && value <= 1e12 && math.Trunc(value) == value {
		custom.set("OpenProject backlog position", value)
	}
}

func openProjectImportPlanning(doc *jsObject, elements, tasks []any, data any) {
	var losses []any
	lost := func(path, reason string) {
		losses = append(losses, jsObject{{"path", path}, {"reason", reason}})
	}
	for _, kind := range []string{"version", "sprint"} {
		resources := map[string]any{}
		keep := func(resource any) {
			if id := jsGet(resource, "id"); id != nil {
				resources[jsStr(id)] = resource
			}
		}
		for _, resource := range embeddedElements(data, kind+"s") {
			keep(resource)
		}
		for _, item := range elements {
			keep(jsGet(jsGet(item, "_embedded"), kind))
			if kind == "version" {
				for _, resource := range embeddedElements(item, "targetVersions") {
					keep(resource)
				}
			}
		}
		byTitle := map[string]string{}
		for id, resource := range resources {
			title := strings.ToLower(strings.TrimSpace(strOf(jsGet(resource, "name"))))
			if _, duplicate := byTitle[title]; duplicate {
				byTitle[title] = ""
			} else if title != "" {
				byTitle[title] = id
			}
		}
		var records []any
		seen := map[string]bool{}
		skipped := map[string]bool{}
		recordPlanning := func(id, name string, resource any) {
			path := "/" + kind + "s/" + id
			if seen[id] {
				return
			}
			seen[id] = true
			state := "planned"
			if resource == nil {
				lost(path, "only the title was exported; imported as planned")
			} else if kind == "sprint" {
				status := strOf(jsGet(jsGet(jsGet(resource, "_links"), "status"), "href"))
				switch strings.TrimPrefix(status, "urn:openproject-org:api:v3:sprints:status:") {
				case "completed":
					lost(path, "completed sprint was skipped because the export lacks commitment and close snapshots")
					skipped[id] = true
				case "active":
					lost(path, "active sprint imported as planned because the export lacks a commitment snapshot")
				case "in_planning":
				default:
					lost(path, "unknown sprint status; imported as planned")
				}
			} else {
				switch jsGet(resource, "status") {
				case "closed":
					state = "released"
					lost(path, "closed version imported as released without a release date")
				case "open", "locked":
				default:
					lost(path, "unknown version status; imported as planned")
				}
			}
			if !skipped[id] {
				description := jsGet(resource, "description")
				if raw, ok := jsLookup(description, "raw"); ok {
					description = raw
				}
				endKey, textKey := "endDate", "notes"
				if kind == "sprint" {
					endKey, textKey = "finishDate", "goal"
				}
				notes, _ := truncText(jsTrim(importText(description)), 10000)
				record := jsObject{{"recordId", id}, {"id", id}, {"name", name}, {"state", state},
					{textKey, notes}}
				if kind == "version" {
					record.set("openProjectVersionLocked", jsGet(resource, "status") == "locked")
					sharing := strOf(jsGet(resource, "sharing"))
					if slices.Contains([]string{"none", "descendants", "hierarchy", "tree", "system"}, sharing) {
						record.set("openProjectVersionSharing", sharing)
					}
				}
				startRaw, endRaw := jsGet(resource, "startDate"), jsGet(resource, endKey)
				start, hasStart := importedDate(startRaw)
				end, hasEnd := importedDate(endRaw)
				switch {
				case (startRaw != nil && !hasStart) || (endRaw != nil && !hasEnd):
					lost(path, "invalid planned dates were omitted")
				case hasStart && hasEnd && end.Before(start):
					lost(path, "reversed planned dates were omitted")
				default:
					if hasStart {
						record.set("plannedStart", jsDate(start))
					}
					if hasEnd {
						record.set("plannedEnd", jsDate(end))
					}
				}
				records = append(records, record)
			}
		}
		for index, item := range elements {
			links := jsGet(item, "_links")
			assignments := []any{jsGet(links, kind)}
			if kind == "version" {
				if value, present := jsLookup(links, "targetVersions"); present {
					assignments, _ = value.([]any)
				}
			}
			var assigned []string
			for _, link := range assignments {
				id, _ := halID(link)
				title, _ := halTitle(link)
				if id == "" && title == "" && !jsTruthy(jsGet(link, "href")) {
					continue
				}
				if _, hasHref := jsLookup(link, "href"); !hasHref {
					key := strings.ToLower(strings.TrimSpace(title))
					local := map[string]bool{}
					if key != "" {
						embedded := []any{jsGet(jsGet(item, "_embedded"), kind)}
						if kind == "version" {
							embedded = append(embedded, embeddedElements(item, "targetVersions")...)
						}
						for _, candidate := range embedded {
							if strings.ToLower(strings.TrimSpace(strOf(jsGet(candidate, "name")))) == key {
								if candidateID := jsGet(candidate, "id"); candidateID != nil {
									local[jsStr(candidateID)] = true
								}
							}
						}
					}
					switch len(local) {
					case 0:
						id = byTitle[key]
					case 1:
						for candidateID := range local {
							id = candidateID
						}
					}
				}
				resource := resources[id]
				name, _ := truncText(jsTrim(importText(jsOr(jsGet(resource, "name"), title))), 200)
				if name == "" {
					lost(fmt.Sprintf("/_embedded/elements/%d/_links/%s", index, kind), "untitled "+kind+" was not imported")
					continue
				}
				if id == "" {
					id = "title:" + name
				}
				recordPlanning(id, name, resource)
				if skipped[id] || slices.Contains(assigned, id) {
					continue
				}
				if len(assigned) == maxCardReleases {
					lost(fmt.Sprintf("/_embedded/elements/%d/_links/targetVersions", index), "version exceeds the card release limit")
					continue
				}
				assigned = append(assigned, id)
			}
			if len(assigned) > 0 {
				task := tasks[index].(jsObject)
				task.set("openproject_"+kind, assigned[0])
				if kind == "version" && len(assigned) > 1 {
					task.set("openproject_versions", assigned)
				}
				tasks[index] = task
			}
		}
		for _, resource := range embeddedElements(data, kind+"s") {
			sourceID := jsGet(resource, "id")
			if sourceID == nil {
				continue
			}
			id := jsStr(sourceID)
			name, _ := truncText(jsTrim(importText(jsGet(resource, "name"))), 200)
			if id != "" && name != "" {
				recordPlanning(id, name, resource)
			}
		}
		if len(records) > 0 {
			key := "openproject_releases"
			if kind == "sprint" {
				key = "openproject_sprints"
			}
			doc.set(key, records)
		}
	}
	type rankedTask struct {
		index    int
		position float64
	}
	var ranked []rankedTask
	for index, item := range elements {
		if position, ok := toFloat(jsGet(item, "position")); ok && !isInf(position) && position == position {
			ranked = append(ranked, rankedTask{index, position})
		}
	}
	slices.SortStableFunc(ranked, func(a, b rankedTask) int { return cmp.Compare(a.position, b.position) })
	for rank, entry := range ranked {
		task := tasks[entry.index].(jsObject)
		task.set("openproject_rank", float64(rank+1))
		tasks[entry.index] = task
	}
	for index, item := range elements {
		source, present := jsLookup(item, "wekanSourceBacklogPosition")
		if !present {
			continue
		}
		task := tasks[index].(jsObject)
		if rank, ok := toFloat(source); ok && rank >= 0 && rank <= 1e12 {
			task.set("openproject_rank", rank)
		} else if source == nil {
			task.set("openproject_rank", nil)
		}
		tasks[index] = task
	}
	unavailable, _ := jsGet(data, "planningCatalogUnavailable").([]any)
	for _, kind := range []string{"sprints", "versions"} {
		if slices.Contains(unavailable, any(kind)) {
			lost("/_embedded/"+kind, "OpenProject did not allow reading the project's "+kind+" catalog.")
		}
	}
	if len(losses) > 0 {
		doc.set("openproject_planning_losses", losses)
	}
}
