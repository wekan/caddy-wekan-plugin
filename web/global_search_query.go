package web

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var globalSearchOperators = [...]struct{ name, key string }{
	{"title", msg("operator-title")},
	{"due", msg("operator-due")},
	{"created", msg("operator-created")},
	{"modified", msg("operator-modified")},
}

var globalSearchPeriods = [...]struct{ name, key string }{
	{"overdue", msg("predicate-overdue")},
	{"week", msg("predicate-week")},
	{"month", msg("predicate-month")},
	{"quarter", msg("predicate-quarter")},
	{"year", msg("predicate-year")},
}

type globalSearchQuery struct {
	text    string
	filters bson.A
}

// Search words outside operators form the ordinary text query. Quoted values
// may contain whitespace, and repeated operators match any of their values.
func parseGlobalSearch(query, lang string, now time.Time) globalSearchQuery {
	var parsed globalSearchQuery
	var words []string
	var groups [len(globalSearchOperators)]bson.A
	for start := 0; start < len(query); {
		end, sepWidth, quoted := len(query), 0, false
		for i, ch := range query[start:] {
			if ch == '"' {
				quoted = !quoted
			} else if !quoted && unicode.IsSpace(ch) {
				end, sepWidth = start+i, utf8.RuneLen(ch)
				break
			}
		}
		token := query[start:end]
		start = end + sepWidth
		if token == "" {
			continue
		}
		op, value, hasColon := strings.Cut(token, ":")
		if hasColon && !quoted {
			if strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) && len(value) >= 2 {
				value = value[1 : len(value)-1]
			}
			if value != "" {
				for i, operator := range globalSearchOperators {
					name := operator.name
					if !strings.EqualFold(op, name) && !strings.EqualFold(op, tr(lang, operator.key)) {
						continue
					}
					var filter bson.M
					if name == "title" {
						filter = bson.M{"title": bson.Regex{Pattern: queryText(regexp.QuoteMeta(value)), Options: "i"}}
					} else {
						filter = globalSearchDate(name, value, lang, now)
					}
					if filter != nil {
						groups[i] = append(groups[i], filter)
						token = ""
					}
					break
				}
			}
		}
		if token != "" {
			words = append(words, token)
		}
	}
	parsed.text = strings.Join(words, " ")
	for _, group := range groups {
		if len(group) == 1 {
			parsed.filters = append(parsed.filters, group[0])
		} else if len(group) > 1 {
			parsed.filters = append(parsed.filters, bson.M{"$or": group})
		}
	}
	if len(parsed.filters) == 0 {
		parsed.text = query
	}
	return parsed
}

func globalSearchDate(field, value, lang string, now time.Time) bson.M {
	is := func(name string) bool {
		for _, period := range globalSearchPeriods {
			if period.name == name {
				return strings.EqualFold(value, name) || strings.EqualFold(value, tr(lang, period.key))
			}
		}
		return false
	}
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	column := field + "At"
	switch {
	case field == "due" && is("overdue"):
		return bson.M{column: bson.M{"$lt": now}}
	case is("week"):
		days := (8 - int(today.Weekday())) % 7
		if days == 0 {
			days = 7
		}
		return bson.M{column: bson.M{"$lt": today.AddDate(0, 0, days)}}
	case is("month"):
		return bson.M{column: bson.M{"$lt": time.Date(y, m+1, 1, 0, 0, 0, 0, now.Location())}}
	case is("quarter"):
		end := time.Month((int(m)-1)/3*3 + 4)
		return bson.M{column: bson.M{"$lt": time.Date(y, end, 1, 0, 0, 0, 0, now.Location())}}
	case is("year"):
		return bson.M{column: bson.M{"$lt": time.Date(y+1, 1, 1, 0, 0, 0, 0, now.Location())}}
	}
	days, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		return nil
	}
	if field == "due" {
		return bson.M{column: bson.M{"$lt": today.AddDate(0, 0, int(days+2))}}
	}
	return bson.M{column: bson.M{"$gte": today.AddDate(0, 0, int(-days))}}
}
