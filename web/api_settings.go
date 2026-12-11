package web

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// A board's domains, and Admin Panel's global settings, as Node.js WeKan
// (server/models/boards.js, server/models/settings.js).
func (s *Server) apiSettingsRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/admin/domains", s.api(s.apiAdminDomains))
	m.HandleFunc("GET /api/boards/{board}/domains", s.api(s.apiBoardDomains))
	m.HandleFunc("POST /api/boards/{board}/domains", s.api(s.apiAddBoardDomain))
	m.HandleFunc("DELETE /api/boards/{board}/domains/{domain}", s.api(s.apiDeleteBoardDomain))
	m.HandleFunc("GET /api/settings", s.api(s.apiSettings))
	m.HandleFunc("PUT /api/settings", s.api(s.apiSetSettings))
}

// restSettingsFields are the settings a site admin reads and writes over REST:
// WeKan's REST_SETTINGS_FIELDS - never mailServer, which holds SMTP credentials.
var restSettingsFields = []string{
	"disableRegistration",
	"disableForgotPassword",
	"productName",
	"displayAuthenticationMethod",
	"defaultAuthenticationMethod",
	"spinnerName",
	"hideLogo",
	"hideCardCounterList",
	"hideBoardMemberList",
	"customLoginLogoImageUrl",
	"customLoginLogoLinkUrl",
	"customHelpLinkUrl",
	"textBelowCustomLoginLogo",
	"loginBackgroundColor",
	"automaticLinkedUrlSchemes",
	"customTopLeftCornerLogoImageUrl",
	"customTopLeftCornerLogoLinkUrl",
	"customTopLeftCornerLogoHeight",
	"oidcBtnText",
	"mailDomainName",
	"legalNotice",
	"customHeadEnabled",
	"customHeadMetaTags",
	"customHeadLinkTags",
	"customManifestEnabled",
	"customManifestContent",
	"customAssetLinksEnabled",
	"customAssetLinksContent",
	"accessibilityPageEnabled",
	"accessibilityTitle",
	"accessibilityContent",
	"supportPopupText",
	"supportPageEnabled",
	"supportPagePublic",
	"supportTitle",
	"supportPageText",
}

// domainProblem is WeKan's check of a board domain: text with a dot, no @, no space.
func domainProblem(d string) bool {
	return d == "" || !strings.Contains(d, ".") || strings.Contains(d, "@") || strings.ContainsAny(d, " \t\r\n\f\v") || len(d) > 253
}

type boardDomain struct {
	Domain   string `bson:"domain" json:"domain"`
	IsActive bool   `bson:"isActive" json:"isActive"`
}

func (s *Server) domainsOf(r *http.Request, boardID string) []boardDomain {
	var b struct {
		Domains []boardDomain `bson:"domains"`
	}
	_ = s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(boardID)}).Decode(&b)
	if b.Domains == nil {
		return []boardDomain{}
	}
	return b.Domains
}

// apiBoardDomains: a site admin reads a board's domains.
func (s *Server) apiBoardDomains(w http.ResponseWriter, r *http.Request, u *User) {
	if !siteAdmin(w, u) {
		return
	}
	id := r.PathValue("board")
	if !validID(id) || s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(id)}).Err() != nil {
		apiError(w, http.StatusNotFound, "Board not found")
		return
	}
	writeJSON(w, http.StatusOK, s.domainsOf(r, id))
}

// apiAddBoardDomain: a board admin or a site admin adds a domain, once.
func (s *Server) apiAddBoardDomain(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardAdmin(w, r, u)
	if b == nil {
		return
	}
	var req map[string]any
	_ = decodeJSON(r, &req)
	raw, ok := req["domain"].(string)
	if !ok {
		apiError(w, http.StatusBadRequest, "Missing domain")
		return
	}
	d := strings.ToLower(strings.TrimSpace(raw))
	if domainProblem(d) {
		apiError(w, http.StatusBadRequest, "Invalid domain: "+raw)
		return
	}
	var doc bson.M
	ctx := r.Context()
	if err := s.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&doc); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	previous := doc["domains"]
	values, _ := previous.(bson.A)
	for _, entry := range values {
		option, _ := entry.(bson.D)
		if docMap(option)["domain"] == d {
			writeJSON(w, http.StatusOK, s.domainsOf(r, b.ID))
			return
		}
	}
	values = append(values, boardDomain{Domain: d, IsActive: true})
	result, err := s.db.Collection("boards").UpdateOne(ctx,
		bson.M{"_id": b.ID, "domains": bson.M{"$eq": previous}},
		bson.M{"$set": bson.M{"domains": values}})
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if result.MatchedCount == 0 {
		apiError(w, http.StatusConflict, "Board domains changed")
		return
	}
	writeJSON(w, http.StatusOK, s.domainsOf(r, b.ID))
}

func (s *Server) apiDeleteBoardDomain(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.apiBoardAdmin(w, r, u)
	if b == nil {
		return
	}
	d := strings.ToLower(strings.TrimSpace(r.PathValue("domain")))
	result, err := s.db.Collection("boards").UpdateOne(r.Context(),
		bson.M{"_id": b.ID, "domains.domain": eq(d)},
		bson.M{"$pull": bson.M{"domains": bson.M{"domain": eq(d)}}})
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if result.MatchedCount == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Domain not found"})
		return
	}
	writeJSON(w, http.StatusOK, s.domainsOf(r, b.ID))
}

func pickSettings(doc bson.M) map[string]any {
	out := map[string]any{"_id": doc["_id"]}
	for _, f := range restSettingsFields {
		if v, ok := doc[f]; ok {
			out[f] = v
		}
	}
	return out
}

func (s *Server) apiSettings(w http.ResponseWriter, r *http.Request, u *User) {
	if !siteAdmin(w, u) {
		return
	}
	var doc bson.M
	_ = s.db.Collection("settings").FindOne(r.Context(), bson.M{}).Decode(&doc)
	writeJSON(w, http.StatusOK, pickSettings(doc))
}

// apiSetSettings: a site admin sets any of the REST settings - text, a number
// or true or false, as WeKan's settings schema has them.
func (s *Server) apiSetSettings(w http.ResponseWriter, r *http.Request, u *User) {
	if !siteAdmin(w, u) {
		return
	}
	var req map[string]any
	if err := decodeJSON(r, &req); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	set := bson.M{}
	for _, f := range restSettingsFields {
		v, ok := req[f]
		if !ok || v == nil {
			continue
		}
		switch x := v.(type) {
		case bool, float64:
		case string:
			if len(x) > 1<<20 {
				apiError(w, http.StatusBadRequest, f+" is too long")
				return
			}
		default:
			apiError(w, http.StatusBadRequest, f+" is text, a number, or true or false")
			return
		}
		set[f] = v
	}
	ctx := r.Context()
	var doc bson.M
	if s.db.Collection("settings").FindOne(ctx, bson.M{}).Decode(&doc) != nil {
		// WeKan makes its one settings document at start; Weddy when it is first written.
		doc = bson.M{"_id": randomID(), "createdAt": time.Now().UTC()} // inserted, not a filter
		if _, err := s.db.Collection("settings").InsertOne(ctx, doc); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if len(set) > 0 {
		if _, err := s.db.Collection("settings").UpdateOne(ctx, bson.M{"_id": doc["_id"]}, bson.M{"$set": set}); err != nil {
			apiError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	doc = bson.M{}
	_ = s.db.Collection("settings").FindOne(ctx, bson.M{}).Decode(&doc)
	writeJSON(w, http.StatusOK, pickSettings(doc))
}

// apiAdminDomains is WeKan's GET /api/admin/domains (#Admin Panel / People's
// domain grouping): every user counted by the domain of their primary
// address, most first, then by name; for a site administrator only.
func (s *Server) apiAdminDomains(w http.ResponseWriter, r *http.Request, u *User) {
	if !u.IsAdmin {
		apiError(w, http.StatusForbidden, "Admin access required")
		return
	}
	cur, err := s.db.Collection("users").Find(r.Context(), bson.M{}, options.Find().SetProjection(bson.M{"emails": 1}))
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var users []User
	_ = cur.All(r.Context(), &users)
	counts := map[string]int{}
	for _, x := range users {
		if len(x.Emails) == 0 {
			continue
		}
		addr := x.Emails[0].Address
		at := strings.LastIndex(addr, "@")
		if at < 0 {
			continue
		}
		if d := strings.ToLower(strings.TrimSpace(addr[at+1:])); d != "" {
			counts[d]++
		}
	}
	type row struct {
		Domain string `json:"domain"`
		Count  int    `json:"count"`
	}
	out := make([]row, 0, len(counts))
	for d, n := range counts {
		out = append(out, row{d, n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Domain < out[j].Domain
	})
	writeJSON(w, http.StatusOK, out)
}
