package web

import (
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type accessibilitySettings struct {
	Enabled bool
	Title   string
	Body    string
}

type siteAnnouncement struct {
	ID    string `bson:"_id"`
	Title string
	Body  string
}

func (s *Server) siteAnnouncement(r *http.Request) (siteAnnouncement, string) {
	var notice siteAnnouncement
	_ = s.db.Collection("announcements").FindOne(r.Context(), bson.M{"enabled": true}).Decode(&notice)
	if notice.ID == "" || notice.Body == "" {
		return siteAnnouncement{}, ""
	}
	var hash uint32 = 5381
	for _, code := range utf16.Encode([]rune(notice.ID + " " + notice.Title + " " + notice.Body)) {
		hash = hash*33 + uint32(code)
	}
	return notice, notice.ID + ":" + strconv.FormatUint(uint64(hash), 36)
}

func (s *Server) dismissSiteAnnouncement(w http.ResponseWriter, r *http.Request, u *User) {
	_, version := s.siteAnnouncement(r)
	if version != "" && version == r.FormValue("version") {
		if err := s.setProfileFields(r, u, bson.M{"profile.dismissedAnnouncementVersion": version}); err != nil {
			http.Error(w, "Could not dismiss announcement", http.StatusInternalServerError)
			return
		}
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) saveAccessibilitySettings(w http.ResponseWriter, r *http.Request, u *User) {
	s.saveAppearanceNotice(w, r, u, "accessibilitySettings")
}

func (s *Server) saveAnnouncementSettings(w http.ResponseWriter, r *http.Request, u *User) {
	s.saveAppearanceNotice(w, r, u, "announcements")
}

func (s *Server) saveAppearanceNotice(w http.ResponseWriter, r *http.Request, u *User, collection string) {
	if !u.IsAdmin {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	_, err := s.db.Collection(collection).UpdateOne(r.Context(), bson.M{}, bson.M{
		"$set":         bson.M{"enabled": r.PostForm.Get("enabled") == "on", "title": r.PostForm.Get("title"), "body": r.PostForm.Get("body"), "modifiedAt": time.Now().UTC()},
		"$setOnInsert": bson.M{"_id": randomID(), "createdAt": time.Now().UTC(), "sort": 0},
	}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		http.Error(w, "Could not save settings", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin/settings/appearance", http.StatusSeeOther)
}

func (s *Server) saveBoardCreationSetting(w http.ResponseWriter, r *http.Request, u *User) {
	s.saveBoardPolicySetting(w, r, u, "tableVisibilityMode-boardCreationAdminOnly", "adminOnly")
}

func (s *Server) savePrivateBoardsSetting(w http.ResponseWriter, r *http.Request, u *User) {
	s.saveBoardPolicySetting(w, r, u, "tableVisibilityMode-allowPrivateOnly", "privateOnly")
}

func (s *Server) saveBoardPolicySetting(w http.ResponseWriter, r *http.Request, u *User, id, field string) {
	if !u.IsAdmin {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	_, err := s.db.Collection("tableVisibilityModeSettings").UpdateOne(r.Context(),
		bson.M{"_id": eq(id)},
		bson.M{"$set": bson.M{"booleanValue": r.PostForm.Get(field) == "on", "modifiedAt": time.Now().UTC()}},
		options.UpdateOne().SetUpsert(true))
	if err != nil {
		http.Error(w, "Could not save settings", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin/settings/appearance", http.StatusSeeOther)
}

func (s *Server) cardDetailsDefaultWidth(r *http.Request) int {
	var settings struct {
		Width int `bson:"cardDetailsDefaultWidthPercent"`
	}
	_ = s.db.Collection("settings").FindOne(r.Context(), bson.M{}, options.FindOne().
		SetProjection(bson.M{"cardDetailsDefaultWidthPercent": 1})).Decode(&settings)
	if settings.Width < 30 || settings.Width > 95 {
		return 0
	}
	return settings.Width
}

func (s *Server) saveCardDetailsDefaultWidth(w http.ResponseWriter, r *http.Request, u *User) {
	if !u.IsAdmin {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if r.ParseForm() != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	field := "cardDetailsDefaultWidthPercent"
	update := bson.M{"$unset": bson.M{field: ""}}
	if value := strings.TrimSpace(r.PostForm.Get("width")); value != "" {
		width, err := strconv.Atoi(value)
		if err != nil || width < 30 || width > 95 {
			http.Error(w, "Invalid width", http.StatusBadRequest)
			return
		}
		update = bson.M{"$set": bson.M{field: width}}
	}
	result, err := s.db.Collection("settings").UpdateOne(r.Context(), bson.M{}, update)
	if err != nil || result.MatchedCount != 1 {
		http.Error(w, "Could not save settings", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin/settings/appearance", http.StatusSeeOther)
}

func validCommentHintLanguage(tag string) bool {
	return tag == "default" || slices.ContainsFunc(Languages(), func(lang Language) bool { return lang.Tag == tag })
}

func (s *Server) saveCommentEditorHint(w http.ResponseWriter, r *http.Request, u *User) {
	if !u.IsAdmin {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	tag, value := r.PostForm.Get("language"), strings.TrimSpace(r.PostForm.Get("hint"))
	if !validCommentHintLanguage(tag) ||
		strings.ContainsAny(value, "\r\n\x00") || len(utf16.Encode([]rune(value))) > 300 {
		http.Error(w, "Invalid comment hint", http.StatusBadRequest)
		return
	}
	field := "commentEditorHints." + tag
	update := bson.M{"$set": bson.M{field: value}}
	if value == "" {
		update = bson.M{"$unset": bson.M{field: ""}}
	}
	result, err := s.db.Collection("settings").UpdateOne(r.Context(), bson.M{}, update)
	if err != nil || result.MatchedCount != 1 {
		http.Error(w, "Could not save settings", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin/settings/appearance?hintLanguage="+url.QueryEscape(tag), http.StatusSeeOther)
}

func (s *Server) saveSupportAppearance(w http.ResponseWriter, r *http.Request, u *User) {
	if !u.IsAdmin {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	fields := bson.M{
		"supportPageEnabled": r.PostForm.Get("enabled") == "on",
		"supportPagePublic":  r.PostForm.Get("public") == "on",
		"supportTitle":       r.PostForm.Get("title"),
		"supportPageText":    r.PostForm.Get("content"),
	}
	result, err := s.db.Collection("settings").UpdateOne(r.Context(), bson.M{}, bson.M{"$set": fields})
	if err != nil || result.MatchedCount != 1 {
		http.Error(w, "Could not save settings", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin/settings/appearance", http.StatusSeeOther)
}

func (s *Server) saveLegalNoticeAppearance(w http.ResponseWriter, r *http.Request, u *User) {
	if !u.IsAdmin {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	value := strings.TrimSpace(r.PostForm.Get("legalNotice"))
	result, err := s.db.Collection("settings").UpdateOne(r.Context(), bson.M{}, bson.M{"$set": bson.M{"legalNotice": value}})
	if err != nil || result.MatchedCount != 1 {
		http.Error(w, "Could not save settings", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin/settings/appearance", http.StatusSeeOther)
}

func (s *Server) adminAppearancePage(w http.ResponseWriter, r *http.Request, u *User) {
	if !u.IsAdmin {
		http.NotFound(w, r)
		return
	}
	var settings struct {
		ID                  string            `bson:"_id"`
		Date                siteDateFormat    `bson:",inline"`
		CardAvatarNames     bool              `bson:"showCardAvatarFullNames"`
		MinicardAvatarNames bool              `bson:"showMinicardAvatarFullNames"`
		SupportEnabled      bool              `bson:"supportPageEnabled"`
		SupportPublic       bool              `bson:"supportPagePublic"`
		SupportTitle        string            `bson:"supportTitle"`
		SupportText         string            `bson:"supportPageText"`
		CommentHints        map[string]string `bson:"commentEditorHints"`
	}
	if err := s.db.Collection("settings").FindOne(r.Context(), bson.M{}).Decode(&settings); err != nil {
		http.Error(w, "Settings are unavailable", http.StatusInternalServerError)
		return
	}
	format := settings.Date.Format
	if !slices.Contains(dateFormats, format) {
		format = dateFormats[0]
	}
	var formats []dateOption
	for _, f := range dateFormats {
		formats = append(formats, dateOption{Value: f, Name: f, Selected: f == format})
	}
	lang := languageOf(r, u).Tag
	appearance := tr(lang, "appearance")
	if appearance == "appearance" {
		appearance = "Appearance"
	}
	var accessibility, announcement accessibilitySettings
	_ = s.db.Collection("announcements").FindOne(r.Context(), bson.M{}).Decode(&announcement)
	_ = s.db.Collection("accessibilitySettings").FindOne(r.Context(), bson.M{}).Decode(&accessibility)
	fields := s.siteMinicardFields(r.Context())
	selectedHint := r.URL.Query().Get("hintLanguage")
	if !validCommentHintLanguage(selectedHint) {
		selectedHint = "default"
	}
	type hintOption struct {
		Tag, Name, Hint string
		Selected        bool
	}
	hints := []hintOption{{"default", tr(lang, "default"), settings.CommentHints["default"], selectedHint == "default"}}
	for _, option := range Languages() {
		hints = append(hints, hintOption{option.Tag, option.Name, settings.CommentHints[option.Tag], selectedHint == option.Tag})
	}
	s.render(w, r, "adminappearance", http.StatusOK, map[string]any{
		"Title": tr(lang, "layout"), "User": u, "SettingID": settings.ID, "CommentHintOptions": hints, "SelectedCommentHint": settings.CommentHints[selectedHint], "CardDetailsDefaultWidth": s.cardDetailsDefaultWidth(r),
		"HeaderPageTitle":        tr(lang, "admin-panel") + " / " + tr(lang, "settings") + " / " + appearance,
		"PrivateBoardsOnly":      s.tableSetting(r.Context(), "tableVisibilityMode-allowPrivateOnly"),
		"BoardCreationAdminOnly": s.tableSetting(r.Context(), "tableVisibilityMode-boardCreationAdminOnly"),
		"Accessibility":          accessibility, "Support": settings, "DateEnabled": settings.Date.Enabled, "DateFormats": formats, "SiteDate": settings.Date,
		"MinicardMenu": boardFlag(fields, "minicardMenu", true), "MinicardCollapse": boardFlag(fields, "collapse", true),
		"ListTitle": boardFlag(fields, "listTitle", true), "Forecast": boardFlag(fields, "forecast", true),
	})
}

func (s *Server) adminImportSecurityPage(w http.ResponseWriter, r *http.Request, u *User) {
	if !u.IsAdmin {
		http.NotFound(w, r)
		return
	}
	var settings struct {
		ID               string `bson:"_id"`
		DisableAllImport bool   `bson:"disableAllImport"`
	}
	if err := s.db.Collection("settings").FindOne(r.Context(), bson.M{}).Decode(&settings); err != nil {
		http.Error(w, "Settings are unavailable", http.StatusInternalServerError)
		return
	}
	lang := languageOf(r, u).Tag
	security := tr(lang, "features-security")
	if security == "features-security" {
		security = "Security"
	}
	s.render(w, r, "adminimportsecurity", http.StatusOK, map[string]any{
		"Title": tr(lang, "disable-all-import"), "User": u,
		"HeaderPageTitle": tr(lang, "admin-panel") + " / " + tr(lang, "settings") + " / " + security,
		"SettingID":       settings.ID, "DisableAllImport": settings.DisableAllImport,
	})
}
