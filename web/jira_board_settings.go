package web

import (
	"math"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func jiraBoardSettings(data any) jsObject {
	settings := jsObject{}
	theme := jsGet(data, "wekanBoardTheme")
	color := strOf(jsGet(theme, "color"))
	if _, known := xThemeAccents[color]; known {
		settings.set("color", color)
		count := 0
		switch color {
		case "belize", "nephritis", "pomegranate", "pumpkin", "wisteria", "moderatepink", "strongcyan", "limegreen", "natural":
			count = 1
		case "clearblue", "cleargreen", "clearorange", "clearpink", "clearpurple", "clearred":
			count = 2
		}
		if colors, ok := jsGet(theme, "customColors").([]any); ok && count > 0 && len(colors) == count &&
			!slices.ContainsFunc(colors, func(value any) bool { return !hexColor.MatchString(strOf(value)) }) {
			settings.set("customThemeColors", colors)
		}
	}
	announcement := jsGet(data, "wekanAnnouncement")
	if body, ok := jsGet(announcement, "body").(string); ok {
		body = strings.TrimSpace(body)
		if len([]rune(body)) <= 2000 {
			value := bson.M{"body": body, "enabled": body != "" && jsGet(announcement, "enabled") == true}
			if date := parseISO(strOf(jsGet(announcement, "updatedAt"))); !date.IsZero() {
				value["updatedAt"] = date
			}
			settings.set("announcement", value)
		}
	}
	if limit := numberOf(jsGet(data, "wekanPersonWipLimit")); limit >= 1 && limit <= 99 && limit == math.Trunc(limit) {
		settings.set("personWipLimit", int(limit))
	}
	if value, ok := jsGet(data, "wekanAllowsListPolicies").(bool); ok {
		settings.set("allowsListPolicies", value)
	}
	if value, ok := jsGet(data, "wekanAllowsSplitLists").(bool); ok {
		settings.set("allowsSplitLists", value)
	}
	title := strOf(jsGet(data, "wekanCommitmentList"))
	if lists, ok := jsGet(data, "wekanLists").([]any); title != "" && ok && slices.Contains(lists, any(title)) {
		settings.set("commitmentList", title)
	}
	return settings
}

func jiraPortableBoardSettings(board bson.M, includeDescription bool) jsObject {
	settings := jsObject{}
	if color := strOf(board["color"]); color != "" {
		theme := jsObject{{"color", color}}
		if colors, ok := board["customThemeColors"].(bson.A); ok && len(colors) > 0 {
			theme.set("customColors", colors)
		}
		settings.set("wekanBoardTheme", theme)
	}
	if announcement := announcementOf(board); announcement != nil && includeDescription {
		value := jsObject{{"body", announcement.Body}, {"enabled", announcement.Enabled}}
		if updated := isoDate(announcement.UpdatedAt); updated != "" {
			value.set("updatedAt", updated)
		}
		settings.set("wekanAnnouncement", value)
	}
	if limit := numberOf(board["personWipLimit"]); limit >= 1 && limit <= 99 && limit == math.Trunc(limit) {
		settings.set("wekanPersonWipLimit", int(limit))
	}
	if value, ok := board["allowsListPolicies"].(bool); ok {
		settings.set("wekanAllowsListPolicies", value)
	}
	if value, ok := board["allowsSplitLists"].(bool); ok {
		settings.set("wekanAllowsSplitLists", value)
	}
	settings.set("commitmentListId", board["commitmentListId"])
	return settings
}
