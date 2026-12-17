package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func (s *Server) meetingFeatures(ctx context.Context) bson.M {
	var settings struct {
		FeatureStates bson.M `bson:"featureStates"`
	}
	_ = s.db.Collection("settings").FindOne(ctx, bson.M{}).Decode(&settings)
	return settings.FeatureStates
}

func (s *Server) adminMeetingFeaturesPage(w http.ResponseWriter, r *http.Request, u *User) {
	if !u.IsAdmin {
		http.NotFound(w, r)
		return
	}
	var settings bson.M
	if err := s.db.Collection("settings").FindOne(r.Context(), bson.M{}).Decode(&settings); err != nil {
		http.Error(w, "Settings are unavailable", http.StatusInternalServerError)
		return
	}
	if r.URL.Path == "/admin/settings/email" {
		s.render(w, r, "adminemail", http.StatusOK, map[string]any{
			"Title": tr(languageOf(r, u).Tag, "email"), "User": u, "SettingID": settings["_id"],
			"DomainInvites": settings["allowDomainInvitations"] == true, "MailDomain": strOf(settings["mailDomainName"]),
		})
		return
	}
	fields := s.siteMinicardFields(r.Context())
	flowFields := []struct {
		Key, Label string
		Shown      bool
	}{
		{"blocked", "card-blocked", boardFlag(fields, "blocked", true)},
		{"classOfService", "class-of-service", boardFlag(fields, "classOfService", true)},
		{"moscow", "moscow-priority", boardFlag(fields, "moscow", true)},
		{"wsjf", "wsjf-score", boardFlag(fields, "wsjf", true)},
	}
	s.render(w, r, "adminmeetingfeatures", http.StatusOK, map[string]any{
		"Title": tr(languageOf(r, u).Tag, "features"), "User": u, "SettingID": settings["_id"],
		"Billing":       shopBillingEnabled(settings, nil),
		"DomainInvites": settings["allowDomainInvitations"] == true,
		"MailDomain":    strOf(settings["mailDomainName"]),
		"Standup":       asM(settings["featureStates"])["standup-timer"] != false,
		"Retrospective": asM(settings["featureStates"])["retrospective-board"] != false,
		"FlowFields":    flowFields,
		"WebhooksOff":   s.webhooksOff(r.Context()),
	})
}

func (s *Server) meetingAvailability(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	board, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil || board.Archived {
		http.NotFound(w, r)
		return
	}
	var raw bson.M
	if err := s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(board.ID)}).Decode(&raw); err != nil {
		http.NotFound(w, r)
		return
	}
	flags, scrum := s.meetingFeatures(ctx), asM(raw["scrum"])
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]bool{
		"standup":       flags["standup-timer"] != false && scrum["standupTimer"] != false,
		"retrospective": flags["retrospective-board"] != false && scrum["retrospectiveBoard"] != false,
	})
}

func (s *Server) createRetrospective(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	source, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil || source.Archived {
		http.NotFound(w, r)
		return
	}
	var raw bson.M
	if err := s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(source.ID)}).Decode(&raw); err != nil {
		http.NotFound(w, r)
		return
	}
	if asM(raw["scrum"])["retrospectiveBoard"] == false || s.meetingFeatures(ctx)["retrospective-board"] == false {
		http.Error(w, "Retrospective boards are disabled", http.StatusForbidden)
		return
	}
	if err := s.mayCreateBoard(ctx, u, "board", "createRetrospective"); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, errBoardCreation) {
			code = http.StatusForbidden
		}
		http.Error(w, err.Error(), code)
		return
	}
	lang := languageOf(r, u).Tag
	title := strings.NewReplacer("__board__", source.Title, "__date__", time.Now().UTC().Format("2006-01-02")).Replace(tr(lang, "retrospective-board-title"))
	if runes := []rune(title); len(runes) > 250 {
		title = string(runes[:250])
	}
	board, err := s.insertBoard(ctx, u, title, "board", "private")
	if err != nil {
		http.Error(w, "Could not create retrospective board", http.StatusInternalServerError)
		return
	}
	lane := Swimlane{ID: randomID(), Title: tr(lang, "default"), BoardID: board.ID, Type: "swimlane"}
	_, err = s.db.Collection("swimlanes").InsertOne(ctx, lane)
	if err == nil {
		var lists []any
		for i, key := range []string{"retro-start", "retro-stop", "retro-continue", "action-items"} {
			lists = append(lists, List{ID: randomID(), SyncCredentialIncarnation: randomID(), BoardID: board.ID, Title: tr(lang, key), Sort: float64(i), Type: "list"})
		}
		_, err = s.db.Collection("lists").InsertMany(ctx, lists)
	}
	if err != nil {
		// The SQLite-backed Mongo implementation does not support transactions.
		// Remove rows created by this request, even if the request was canceled.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for _, name := range []string{"lists", "swimlanes"} {
			_, _ = s.db.Collection(name).DeleteMany(cleanup, bson.M{"boardId": eq(board.ID)})
		}
		_, _ = s.db.Collection("boards").DeleteOne(cleanup, bson.M{"_id": eq(board.ID)})
		http.Error(w, "Could not create retrospective board", http.StatusInternalServerError)
		return
	}
	s.activity(ctx, u.ID, "createBoard", bson.M{"type": "board", "activityTypeId": board.ID, "boardId": board.ID})
	http.Redirect(w, r, "/b/"+board.ID+"/"+board.Slug, http.StatusSeeOther)
}
