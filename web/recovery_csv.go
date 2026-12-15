package web

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func (s *Server) recoveryCSV(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := s.currentUser(r)
	if token := r.URL.Query().Get("authToken"); token != "" {
		u = nil
		if len(token) <= 10000 {
			u, _ = s.userByToken(ctx, token)
		}
	}
	if u == nil {
		apiError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if err := s.assertRecoveryAdmin(ctx, u.ID); err != nil {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}

	filename := "activity-notification-recovery.csv"
	report := s.activityReport
	columns := []string{"intentId", "activityId", "boardId", "cardId", "createdAt", "status", "paused"}
	header := "intent id,activity id,board id,card id,created at,status,paused"
	email := strings.HasSuffix(r.URL.Path, "/email-recovery.csv")
	if email {
		filename = "email-recovery.csv"
		report = s.emailOutboxReport
		columns = []string{"userId", "username", "paused", "queued", "retrying", "failed", "attempts", "failures", "oldest", "nextAttemptAt", "changedAt", "changedBy"}
		header = "user id,username,paused,queued,retrying,failed,attempts,failure counts,oldest at,next attempt at,changed at,changed by"
	}
	out := csv.NewWriter(w)
	out.UseCRLF = true
	for page := int64(1); page <= 20000; page++ {
		result, err := report(ctx, "", page)
		if err != nil {
			if page == 1 {
				http.Error(w, "Could not read the report", http.StatusInternalServerError)
			}
			return
		}
		if result["page"] != page {
			return
		}
		if page == 1 {
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="wekan-`+filename+`"`)
			w.Header().Set("Cache-Control", "no-store")
			if err := out.Write(strings.Split(header, ",")); err != nil {
				return
			}
		}
		for _, raw := range result["rows"].([]any) {
			row := raw.(map[string]any)
			cells := make([]string, len(columns))
			for i, key := range columns {
				value := row[key]
				switch key {
				case "paused":
					value = "no"
					if row[key] == true {
						value = "yes"
					}
				case "nextAttemptAt":
					if row["paused"] == true {
						value = ""
					}
				case "failures":
					var counts []string
					for _, raw := range row[key].([]any) {
						failure := raw.(map[string]any)
						counts = append(counts, fmt.Sprintf("%s: %d", failure["reason"], failure["count"]))
					}
					value = strings.Join(counts, "; ")
				}
				switch v := value.(type) {
				case nil:
				case time.Time:
					cells[i] = isoMillis(v)
				case string:
					if csvFormula.MatchString(v) {
						v = "'" + v
					}
					cells[i] = v
				default:
					cells[i] = fmt.Sprint(v)
				}
			}
			if err := out.Write(cells); err != nil {
				return
			}
		}
		out.Flush()
		if out.Error() != nil {
			return
		}
		if page*10 >= result["total"].(int64) {
			return
		}
	}
}
