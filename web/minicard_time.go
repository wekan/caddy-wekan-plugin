package web

import (
	"math"
	"strconv"
	"strings"
)

func minicardSpentDuration(value any) string {
	hours, ok := toFloat(value)
	if !ok || !(hours > 0 && hours <= 1e12) {
		return ""
	}
	seconds := int64(math.Round(hours * 3600))
	var text strings.Builder
	for _, unit := range []struct {
		seconds int64
		suffix  byte
	}{{86400, 'd'}, {3600, 'h'}, {60, 'm'}, {1, 's'}} {
		if seconds >= unit.seconds {
			text.WriteString(strconv.FormatInt(seconds/unit.seconds, 10))
			text.WriteByte(unit.suffix)
			seconds %= unit.seconds
		}
	}
	if text.Len() == 0 {
		return "0s"
	}
	return text.String()
}
