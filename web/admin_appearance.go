package web

import (
	"net/http"
	"slices"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func (s *Server) adminAppearancePage(w http.ResponseWriter, r *http.Request, u *User) {
	if !u.IsAdmin {
		http.NotFound(w, r)
		return
	}
	var settings struct {
		ID             string         `bson:"_id"`
		Date           siteDateFormat `bson:",inline"`
		SupportEnabled bool           `bson:"supportPageEnabled"`
		SupportPublic  bool           `bson:"supportPagePublic"`
		SupportTitle   string         `bson:"supportTitle"`
		SupportText    string         `bson:"supportPageText"`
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
	fields := s.siteMinicardFields(r.Context())
	s.render(w, r, "adminappearance", http.StatusOK, map[string]any{
		"Title": tr(lang, "layout"), "User": u, "SettingID": settings.ID,
		"HeaderPageTitle": tr(lang, "admin-panel") + " / " + tr(lang, "settings") + " / " + appearance,
		"Support":         settings, "DateEnabled": settings.Date.Enabled, "DateFormats": formats, "SiteDate": settings.Date,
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
