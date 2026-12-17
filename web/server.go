package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Joker/jade"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/wekan/caddy-ferretdb-plugin/store"
)

//go:embed templates/*.pug
var templateFiles embed.FS

//go:embed static
var staticFiles embed.FS

// Server is the WeKan of one domain.
type Server struct {
	shopRollbackVerified atomic.Bool

	templateBoardMu   sync.Mutex
	listArchiveMu     sync.Mutex
	githubImportMu    sync.Mutex
	boardLinkMu       sync.Mutex
	classOfServiceMu  sync.Mutex
	swimlaneArchiveMu sync.Mutex
	db                *mongo.Database
	release           func() error
	pages             map[string]*template.Template
	hub               *hub
	// boardWatchOff stops the board watch's looks (board_watch.go), for a
	// test that looks itself.
	boardWatchOff atomic.Bool
	throttle      loginThrottle
	mux           *http.ServeMux
	log           *slog.Logger
	// Tenant: a customer's WeKan in a many-domain Weddy - no Cloud menu.
	Tenant bool
	// CloudDir: the primary's WeKan in a many-domain Weddy - Admin Panel /
	// People / Cloud, and the Cloud Panel (cloudpanel.go).
	CloudDir string
	// FilesDir: <dir>/files, where attachments/ is (attachments.go).
	FilesDir string
	// OIDC: sign in with OAuth2 / OpenID Connect (oidc.go), from WeKan's OAUTH2_*.
	OIDC      *OIDCConfig
	cloudOnce sync.Once
	cloudF    *cloudFiles
	// stopMail ends the notification e-mail outbox's pass (mail_outbox.go).
	stopMail chan struct{}
	// framing: FrameBleed's headers, on every response (frame_policy.go).
	framing map[string]string
}

// Open starts the WeKan of the domain whose files are in dir: its database is
// dir/files/db (wekan.sqlite), as for Node.js WeKan. dbListen, when set, is a TCP
// address where the database also answers, for MongoDB tools and backups.
func Open(ctx context.Context, dir, dbListen string, log *slog.Logger) (*Server, error) {
	db, release, err := store.Acquire(ctx, filepath.Join(dir, "files", "db"), &store.Options{TCP: dbListen, Logger: log})
	if err != nil {
		return nil, err
	}
	s, err := New(db.DB, log)
	if err != nil {
		_ = release()
		return nil, err
	}
	s.release = release
	s.FilesDir = filepath.Join(dir, "files")
	s.OIDC = OIDCFromEnv(nil)
	return s, nil
}

// New makes a Server over an open database (the tests give one directly).
func New(db *mongo.Database, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Server{db: db, pages: map[string]*template.Template{}, hub: newHub(), log: log, framing: framingHeadersFromEnv()}
	if err := s.compileTemplates(); err != nil {
		return nil, err
	}
	if err := s.ensureSettings(context.Background()); err != nil {
		return nil, err
	}
	s.routes()
	s.emailIndexes(context.Background())
	// WeKan's indexes, for a database Weddy alone runs (#6892) - before the
	// first request, as WeKan does at startup: on SQLite a query that meets a
	// CREATE INDEX fails with "database schema has changed". Each is created
	// once; on later starts it already exists and the call returns at once.
	if n := s.ensureWekanIndexes(context.Background()); n > 0 {
		s.log.Debug("wekan indexes: some were not created", "count", n)
	}
	s.stopMail = make(chan struct{})
	go s.runEmailOutbox(s.stopMail)
	go s.runActivityRecovery(s.stopMail)
	go s.runActivityPlanCleanup(s.stopMail)
	go s.runEmailReceipts(s.stopMail)
	go s.runScheduledRules(s.stopMail)
	go s.runWebhookQueue(s.stopMail)
	go s.runScrumDaily(s.stopMail)
	go s.resumeRollovers()
	go s.resumeBatchJobs()
	s.hub.stamp = func(board string) string { return s.boardStamp(context.Background(), board) }
	go s.runChecklistResets(s.stopMail)
	go s.runSyncCredentialCleanup(s.stopMail)
	go s.runBoardWatch(s.stopMail)
	return s, nil
}

// ensureSettings makes the site's one settings document when there is none,
// with Node.js WeKan's defaults (server/models/settings.js, at startup), so
// Admin Panel and WeKan's tools always find it. Mail is off until set; its
// sender is left to Admin Panel, as Weddy serves more than one domain.
func (s *Server) ensureSettings(ctx context.Context) error {
	// WeKan's collectionBootstrap.js: Admin Panel's account switches, off until
	// an admin turns them on - an existing one is never changed.
	for i, id := range []string{"accounts-allowEmailChange", "accounts-allowUserNameChange", "accounts-allowUserDelete"} {
		sort := 0
		if i == 1 {
			sort = 1
		}
		if _, err := s.db.Collection("accountSettings").UpdateOne(ctx, bson.M{"_id": eq(id)},
			bson.M{"$setOnInsert": bson.M{"booleanValue": false, "sort": sort}}, options.UpdateOne().SetUpsert(true)); err != nil {
			return err
		}
	}
	if n, err := s.db.Collection("settings").CountDocuments(ctx, bson.M{}); err != nil || n > 0 {
		return err
	}
	now := time.Now().UTC()
	mail := bson.M{"username": "", "password": "", "host": "", "port": "", "enableTLS": false, "from": "", // inserted, not a filter
		"enabled": false, "service": "SMTP", "configurations": bson.M{"SMTP": bson.M{}}, // inserted, not a filter
		"passwords": bson.M{}, "passwordSet": bson.M{}} // inserted, not a filter
	_, err := s.db.Collection("settings").InsertOne(ctx, bson.M{"_id": randomID(), "disableRegistration": false, "mailServer": mail, // inserted, not a filter
		"createdAt": now, "modifiedAt": now, "displayAuthenticationMethod": true, "defaultAuthenticationMethod": "password"}) // inserted, not a filter
	return err
}

// DB is the domain's database.
func (s *Server) DB() *mongo.Database { return s.db }

// Close releases the database.
func (s *Server) Close() error {
	s.hub.closeAll()
	if s.stopMail != nil {
		close(s.stopMail)
		s.stopMail = nil
	}
	if s.release != nil {
		return s.release()
	}
	return nil
}

var funcs = template.FuncMap{
	"selectionIDs": func(ids []string) string {
		data, _ := json.Marshal(ids)
		return string(data)
	},
	"isoDateWeek": isoDateWeek,
	"memberName":  func(u *User) string { return u.Name() },
	// avatarURL is WeKan's avatarDisplayUrl, for a stored profile.avatarUrl.
	"avatarURL":    avatarDisplayURL,
	"t":            tr,
	"riskText":     riskText,
	"forecastText": forecastText,
	// tv is t with WeKan's __name__ placeholders filled: tv lang key name value ...
	"tv": trVars,
	// viewer is WeKan's +viewer: a text written in Markdown, shown safely.
	"viewer":        viewer,
	"commentViewer": commentViewer,
	// attachmentURL is getAttachmentUrl, for the attachment menu.
	"attachmentURL": attachmentURL,
	// visibilityIcon is WeKan's: the lock, the users, or the globe.
	"visibilityIcon": visibilityIcon,
	// copula is WeKan's ruleTriggerCopula: the linking verb of a rule's trigger,
	// none where the language's own phrase already holds it.
	"copula": func(lang string) string {
		if regexp.MustCompile(`(?i)^(?:eu|th|kn|ml|la|ga)(?:[-_]|$)`).MatchString(lang) {
			return ""
		}
		return tr(lang, msg("r-is"))
	},
	// nameBeforeSubject is WeKan's ruleNameBeforeSubject: a Basque named
	// subject ends with its demonstrative, so the name comes first.
	"nameBeforeSubject": func(lang string) bool { return regexp.MustCompile(`(?i)^eu(?:[-_]|$)`).MatchString(lang) },
	// watching is whether the user is one of the watchers.
	"filterHasPerson": slices.Contains[[]string, string],
	"watching":        func(u *User, watchers []string) bool { return u != nil && slices.Contains(watchers, u.ID) },
	// starred is whether the board is one of the user's favorites.
	"starred": func(u *User, id string) bool { return u != nil && slices.Contains(u.Profile.StarredBoards, id) },
}

// formPasswordMin is WeKan's sign-up form's own password minimum
// (config/accounts.js), while no minimum is enforced.
const formPasswordMin = 6

// compileTemplates turns every templates/<page>.pug into an html/template, inside
// templates/layout.pug.
func (s *Server) compileTemplates() error {
	layoutSrc, err := templateFiles.ReadFile("templates/layout.pug")
	if err != nil {
		return err
	}
	layout, err := jade.Parse("layout", layoutSrc)
	if err != nil {
		return fmt.Errorf("layout.pug: %w", err)
	}
	entries, err := fs.ReadDir(templateFiles, "templates")
	if err != nil {
		return err
	}
	// templates/_<name>.pug are partials: every page may call them, as
	// {{template "_<name>" .}}.
	partials := map[string]string{}
	for _, e := range entries {
		if name := strings.TrimSuffix(e.Name(), ".pug"); strings.HasPrefix(name, "_") {
			src, err := templateFiles.ReadFile("templates/" + e.Name())
			if err != nil {
				return err
			}
			if partials[name], err = jade.Parse(name, src); err != nil {
				return fmt.Errorf("%s: %w", e.Name(), err)
			}
		}
	}
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".pug")
		if name == "layout" || strings.HasPrefix(name, "_") {
			continue
		}
		src, err := templateFiles.ReadFile("templates/" + e.Name())
		if err != nil {
			return err
		}
		body, err := jade.Parse(name, src)
		if err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
		t, err := template.New("layout").Funcs(funcs).Parse(layout)
		if err != nil {
			return fmt.Errorf("layout.pug: %w", err)
		}
		if _, err := t.New("content").Parse(body); err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
		for pn, psrc := range partials {
			if _, err := t.New(pn).Parse(psrc); err != nil {
				return fmt.Errorf("%s.pug: %w", pn, err)
			}
		}
		s.pages[name] = t
	}
	return nil
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, status int, data map[string]any) {
	u, _ := data["User"].(*User)
	lang := languageOf(r, u)
	data["L"], data["Lang"] = lang.Tag, lang
	if u == nil || translations.lookup(u.Profile.Language) == nil {
		var tags []string
		for _, language := range Languages() {
			tags = append(tags, language.Tag)
		}
		data["BrowserLanguageTags"] = strings.Join(tags, " ")
	}
	data["TextPolicy"] = s.textPolicy(r.Context())
	// The password fields' minlength: the enforced minimum, else the form's
	// own 6 (WeKan's config/accounts.js password field) - the server refuses
	// nothing shorter while not enforced, it only reports it (users.go).
	if p := s.passwordPolicy(r.Context()); p.Enforce {
		data["PasswordMin"] = p.MinLength
	} else {
		data["PasswordMin"] = formPasswordMin
	}
	if _, ok := data["SiteDate"]; !ok {
		data["SiteDate"] = s.siteDateFormat(r.Context())
	}
	if page == "signin" || page == "reset" {
		data["ForgotAllowed"] = s.forgotAllowed(r.Context())
	}
	if page == "signin" {
		if site, ok := data["SiteDate"].(siteDateFormat); ok {
			data["PageBackground"], data["PageForeground"] = site.LoginColors()
		}
	}

	if u != nil {
		notice, version := s.siteAnnouncement(r)
		if version != "" && version != u.Profile.DismissedAnnouncementVersion {
			data["SiteAnnouncement"] = notice.Body
			data["SiteAnnouncementTitle"] = notice.Title
			data["SiteAnnouncementVersion"] = version
		}
		var support struct {
			Enabled bool `bson:"supportPageEnabled"`
		}
		_ = s.db.Collection("settings").FindOne(r.Context(), bson.M{}, options.FindOne().SetProjection(bson.M{"supportPageEnabled": 1})).Decode(&support)
		data["SupportEnabled"] = support.Enabled
		data["DateSettings"] = dateSettingsOf(u, lang.Tag)
		data["Unread"] = s.unreadNotifications(r.Context(), u.ID)
		data["Drawer"] = s.drawerGroups(r.Context(), u, s.drawerItems(r.Context(), u, lang.Tag), lang.Tag)
		data["CloudMenu"] = s.cloudOn() && u.IsAdmin
		// The header's Create Board icon: for whoever may make a board -
		// checked, not attempted, so nothing is recorded (boardpolicy.go).
		data["MayCreateBoard"] = u.IsAdmin || !s.tableSetting(r.Context(), "tableVisibilityMode-boardCreationAdminOnly")
		data["PanelMenu"] = s.panelAllowed(r, u)
		data["AllowEmailChange"] = s.accountSetting(r.Context(), "accounts-allowEmailChange")
		data["AllowUsernameChange"] = s.accountSetting(r.Context(), "accounts-allowUserNameChange")
		data["Email"] = ""
		if len(u.Emails) > 0 {
			data["Email"] = u.Emails[0].Address
		}
	}
	t := s.pages[page]
	if t == nil {
		http.Error(w, "no page "+page, http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", data); err != nil {
		s.log.Error("render", "page", page, "error", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// ServeHTTP answers a request of this domain.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setFramingHeaders(w, s.framing)
	s.mux.ServeHTTP(w, r)
}

func (s *Server) accessibilityPage(w http.ResponseWriter, r *http.Request, u *User) {
	var settings accessibilitySettings
	_ = s.db.Collection("accessibilitySettings").FindOne(r.Context(), bson.M{}).Decode(&settings)
	lang := languageOf(r, u).Tag
	message := tr(lang, "accessibility-info-not-added-yet")
	if message == "accessibility-info-not-added-yet" {
		message = "Accessibility info has not been added yet"
	}
	data := map[string]any{"Title": tr(lang, "accessibility"), "User": u, "Message": message}
	if settings.Enabled {
		data["Title"] = orDefault(settings.Title, tr(lang, "accessibility"))
		data["Body"] = orDefault(settings.Body, tr(lang, "accessibility-content"))
		data["Message"] = ""
	}
	w.Header().Set("Cache-Control", "private, no-store")
	s.render(w, r, "accessibility", http.StatusOK, data)
}

func (s *Server) supportPage(w http.ResponseWriter, r *http.Request, u *User) {
	var settings struct {
		Enabled bool   `bson:"supportPageEnabled"`
		Public  bool   `bson:"supportPagePublic"`
		Title   string `bson:"supportTitle"`
		Text    string `bson:"supportPageText"`
	}
	_ = s.db.Collection("settings").FindOne(r.Context(), bson.M{}).Decode(&settings)
	lang := languageOf(r, u).Tag
	empty := tr(lang, "support-info-not-added-yet")
	if empty == "support-info-not-added-yet" {
		empty = "Support info has not been added yet"
	}
	message := ""
	switch {
	case u == nil && !settings.Public:
		message = tr(lang, "support-info-only-for-logged-in-users")
		if message == "support-info-only-for-logged-in-users" {
			message = "Support info is only for logged in users."
		}
	case !settings.Enabled:
		message = empty
	}
	w.Header().Set("Cache-Control", "private, no-store")
	data := map[string]any{"Title": tr(lang, "support"), "User": u, "Message": message}
	if message == "" {
		data["SupportText"] = orDefault(settings.Text, empty)
		data["Title"] = orDefault(settings.Title, tr(lang, "support"))
	}
	s.render(w, r, "support", http.StatusOK, data)
}

func (s *Server) healthProbe(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	w.Header().Set("Cache-Control", "no-store")
	if err := s.db.RunCommand(ctx, bson.D{{Key: "ping", Value: 1}}).Err(); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) routes() {
	m := http.NewServeMux()
	static, _ := fs.Sub(staticFiles, "static")
	m.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	m.HandleFunc("GET /healthz", s.healthProbe)
	m.HandleFunc("GET /accessibility", s.page(s.accessibilityPage))
	m.HandleFunc("GET /support", s.pageWithGuest(s.supportPage, true))
	m.HandleFunc("GET /sign-in", s.signInPage)
	m.HandleFunc("POST /sign-in", s.signIn)
	m.HandleFunc("POST /logout", s.logout)
	m.HandleFunc("GET /{$}", s.page(s.allBoards))
	m.Handle("GET /templates", http.RedirectHandler("/allboards/templates", http.StatusFound))
	m.Handle("GET /remaining", http.RedirectHandler("/allboards/remaining", http.StatusFound))
	m.HandleFunc("GET /allboards/{section...}", s.page(s.allBoards))
	m.HandleFunc("GET /global-search", s.page(s.globalSearch))
	m.HandleFunc("GET /public", s.page(s.publicBoards))
	m.HandleFunc("GET /_public-count", s.publicBoardRead(s.publicBoards))
	m.HandleFunc("GET /_board-snapshot", s.publicBoardRead(s.boardSnapshot))
	m.HandleFunc("POST /boards", s.page(s.createBoard))
	m.HandleFunc("GET /b/{board}/filter-presets", s.page(s.boardFilterPresets))
	m.HandleFunc("POST /b/{board}/filter-presets", s.page(s.boardFilterPresets))
	m.HandleFunc("GET /b/{board}/{slug}", s.publicBoardRead(s.boardPage))
	m.HandleFunc("GET /b/{board}/{slug}/{card}", s.publicBoardRead(s.boardPage))
	m.HandleFunc("GET /b/{board}/{slug}/rules", s.page(s.rulesPage))
	m.HandleFunc("POST /b/{board}/{slug}/shop/order", s.submitShopOrder)
	m.HandleFunc("POST /b/{board}/{slug}/shop/cart", s.updateShopCart)
	m.HandleFunc("GET /b/{board}/{slug}/shop/settings", s.page(s.shopSettingsPage))
	m.HandleFunc("POST /b/{board}/{slug}/shop/settings", s.page(s.shopSettingsPage))
	m.HandleFunc("GET /b/{board}/{slug}/scrum", s.page(s.scrumPage))
	m.HandleFunc("GET /b/{board}/{slug}/notifications", s.page(s.boardNotificationsPage))
	m.HandleFunc("GET /b/{board}/{slug}/webhooks", s.page(s.boardWebhooksPage))
	m.HandleFunc("POST /admin/settings/global-webhooks/internal", s.page(s.saveWebhookInternalHosts))
	m.HandleFunc("POST /admin/settings/global-webhooks/account", s.page(s.saveAccountWebhook))
	m.HandleFunc("GET /admin/settings/global-webhooks", s.page(s.globalWebhooksPage))
	m.HandleFunc("POST /b/{board}/notifications", s.page(s.saveBoardDelivery))
	m.HandleFunc("GET /b/{board}/{slug}/lists/{list}/permissions", s.page(s.listPermissionsPage))
	m.HandleFunc("POST /b/{board}/lists/{list}/permissions", s.page(s.saveListPermissions))
	m.HandleFunc("POST /b/{board}/integrations/{hook}/notifications", s.page(s.saveHookDelivery))
	m.HandleFunc("GET /admin/settings/security", s.page(s.adminImportSecurityPage))
	m.HandleFunc("POST /announcement/dismiss", s.page(s.dismissSiteAnnouncement))
	m.HandleFunc("POST /admin/settings/announcement", s.page(s.saveAnnouncementSettings))
	m.HandleFunc("POST /admin/settings/board-creation", s.page(s.saveBoardCreationSetting))
	m.HandleFunc("POST /admin/settings/private-boards", s.page(s.savePrivateBoardsSetting))
	m.HandleFunc("POST /admin/settings/accessibility", s.page(s.saveAccessibilitySettings))
	m.HandleFunc("POST /admin/settings/comment-editor-hint", s.page(s.saveCommentEditorHint))
	m.HandleFunc("POST /admin/settings/card-details-width", s.page(s.saveCardDetailsDefaultWidth))
	m.HandleFunc("POST /admin/settings/support", s.page(s.saveSupportAppearance))
	m.HandleFunc("POST /admin/settings/legal-notice", s.page(s.saveLegalNoticeAppearance))
	m.HandleFunc("GET /admin/settings/appearance", s.page(s.adminAppearancePage))
	m.HandleFunc("GET /admin/settings/login", s.page(s.adminLoginSettingsPage))
	m.HandleFunc("GET /admin/settings/email", s.page(s.adminMeetingFeaturesPage))
	m.HandleFunc("GET /admin/settings/features", s.page(s.adminMeetingFeaturesPage))
	m.HandleFunc("GET /admin/notifications", s.page(s.adminNotificationsPage))
	m.HandleFunc("POST /admin/notifications", s.page(s.saveAdminDelivery))
	m.HandleFunc("GET /b/{board}/{slug}/rules/export", s.page(s.rulesExport))
	m.HandleFunc("POST /b/{board}/cards/{card}/people", s.page(s.cardPeoplePage))
	m.HandleFunc("POST /b/{board}/cards/{card}/archive", s.page(s.archiveCardPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/title", s.page(s.cardTitlePage))
	m.HandleFunc("POST /b/{board}/cards/{card}/map-position", s.page(s.cardMapPositionPage))
	m.HandleFunc("POST /b/{board}/map-image", s.page(s.boardMapImagePage))
	m.HandleFunc("POST /b/{board}/cards/{card}/color", s.page(s.cardColorPage))
	s.registerChecklistWrites(m)
	s.cardDateRoutes(m)
	m.HandleFunc("POST /b/{board}/cards/{card}/flowtime/{action}", s.page(s.cardFlowtimePage))
	m.HandleFunc("POST /b/{board}/cards/{card}/pomodoro/{action}", s.page(s.cardPomodoroPage))
	s.cardCustomFieldRoutes(m)
	s.boardAnnouncementRoutes(m)
	m.HandleFunc("POST /b/{board}/lists/stop-sync", s.page(s.stopListSync))
	m.HandleFunc("POST /b/{board}/lists/github-file", s.page(s.importRepositoryFile))
	m.HandleFunc("POST /b/{board}/lists/github-issue", s.page(s.importGitHubIssue))
	m.HandleFunc("POST /b/{board}/lists/github-sync", s.page(s.saveGitHubSync))
	m.HandleFunc("POST /b/{board}/list-counters", s.page(s.saveBoardListCounters))
	m.HandleFunc("POST /b/{board}/tile-members", s.page(s.saveBoardTileMembers))
	m.HandleFunc("POST /b/{board}/auto-archive", s.page(s.saveAutoArchiveDays))
	m.HandleFunc("POST /b/{board}/retrospective", s.page(s.createRetrospective))
	m.HandleFunc("GET /b/{board}/meeting-features", s.page(s.meetingAvailability))
	m.HandleFunc("POST /b/{board}/cards/{card}/complete", s.page(s.cardCompletePage))
	m.HandleFunc("POST /b/{board}/title", s.page(s.renameBoardPage))
	m.HandleFunc("POST /b/{board}/restore", s.page(s.restoreBoardPage))
	m.HandleFunc("POST /b/{board}/visibility", s.page(s.visibilityPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/labels/{label}", s.page(s.toggleCardLabelPage))
	m.HandleFunc("POST /b/{board}/labels", s.page(s.createLabelPage))
	m.HandleFunc("POST /b/{board}/archive/restore", s.page(s.restoreArchivedPage))
	m.HandleFunc("POST /b/{board}/archive/restore-all-cards", s.page(s.restoreAllArchivedCardsPage))
	m.HandleFunc("POST /b/{board}/lists", s.page(s.addList))
	m.HandleFunc("POST /b/{board}/swimlanes/color", s.page(s.swimlaneColorPage))
	m.HandleFunc("POST /b/{board}/lists/title", s.page(s.listTitlePage))
	m.HandleFunc("POST /b/{board}/swimlanes/title", s.page(s.swimlaneTitlePage))
	m.HandleFunc("POST /b/{board}/swimlanes/archive", s.page(s.archiveSwimlanePage))
	m.HandleFunc("POST /b/{board}/swimlanes", s.page(s.addSwimlanePage))
	m.HandleFunc("POST /b/{board}/cards", s.page(s.addCard))
	m.HandleFunc("POST /b/{board}/lists/{list}/linked-cards", s.page(s.apiAddCard))
	m.HandleFunc("POST /b/{board}/lists/{list}/linked-boards", s.page(s.addLinkedBoard))
	m.HandleFunc("POST /b/{board}/cards/{card}/comments", s.page(s.addCommentPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/comments/{comment}/edit", s.page(s.editCommentPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/comments/{comment}/delete", s.page(s.deleteCommentPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/members/{user}", s.page(s.toggleCardMemberPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/vote", s.page(s.votePage))
	m.HandleFunc("POST /b/{board}/cards/{card}/poker", s.page(s.pokerPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/watch", s.page(s.watchCardPage))
	m.HandleFunc("POST /b/{board}/watch", s.page(s.watchBoardPage))
	m.HandleFunc("POST /b/{board}/move", s.page(s.moveCards))
	m.HandleFunc("GET /b/{board}/search/matches", s.publicBoardRead(s.boardSearchMatches))
	m.HandleFunc("GET /b/{board}/live", s.publicBoardRead(s.live))
	m.HandleFunc("GET /shortcuts", s.page(func(w http.ResponseWriter, r *http.Request, u *User) {
		s.render(w, r, "shortcuts", http.StatusOK, map[string]any{
			"Title": tr(languageOf(r, u).Tag, "keyboard-shortcuts"), "User": u,
		})
	}))
	m.HandleFunc("GET /language", s.page(s.languagePage))
	s.notificationRoutes(m)
	s.methodRoutes(m)
	s.problemsRoutes(m)
	s.historyViewRoutes(m)
	m.HandleFunc("POST /language", s.page(s.setLanguage))
	s.apiRoutes(m)
	s.cloudRoutes(m)
	s.attachmentRoutes(m)
	s.avatarRoutes(m)
	s.userRoutes(m)
	s.oidcRoutes(m)
	s.mux = m
}

type pageHandler func(w http.ResponseWriter, r *http.Request, u *User)

// page requires a signed-in user; others go to the sign-in page (or get 401 for
// a script's request).
func (s *Server) page(h pageHandler) http.HandlerFunc {
	return s.pageWithGuest(h, false)
}

// publicBoardRead permits an absent session only on the board, card and live
// GET routes. The handler must still authorize the board through boardFor.
func (s *Server) publicBoardRead(h pageHandler) http.HandlerFunc {
	return s.pageWithGuest(h, true)
}

func (s *Server) pageWithGuest(h pageHandler, allowGuest bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		u := s.currentUser(r)
		if u == nil {
			if allowGuest && r.Method == http.MethodGet {
				w.Header().Set("Cache-Control", "private, no-store")
				h(w, r, nil)
				return
			}
			if r.Method == http.MethodGet && r.Header.Get("Accept") != "text/event-stream" {
				http.Redirect(w, r, "/sign-in", http.StatusSeeOther)
				return
			}
			http.Error(w, "sign in first", http.StatusUnauthorized)
			return
		}
		// A short password while the minimum is enforced: the change first.
		if s.passwordChangeGate(w, r, u) {
			return
		}
		h(w, r, u)
	}
}

// languagePage is WeKan's Change Language: every language, named in itself.
func (s *Server) languagePage(w http.ResponseWriter, r *http.Request, u *User) {
	lang := languageOf(r, u)
	languages := slices.Clone(Languages())
	sort.SliceStable(languages, func(i, j int) bool { return languages[i].Name < languages[j].Name })
	s.render(w, r, "language", http.StatusOK, map[string]any{"Title": tr(lang.Tag, "changeLanguagePopup-title"),
		"User": u, "Languages": languages, "Current": lang.Tag})
}

// setLanguage keeps the choice in profile.language, as WeKan does - only a
// language WeKan has.
func (s *Server) setLanguage(w http.ResponseWriter, r *http.Request, u *User) {
	l := translations.lookup(r.FormValue("language"))
	if l == nil || !strings.EqualFold(langKey(l.Tag), langKey(r.FormValue("language"))) && !strings.EqualFold(langKey(l.Code), langKey(r.FormValue("language"))) {
		http.Error(w, "no such language", http.StatusBadRequest)
		return
	}
	if _, err := s.db.Collection("users").UpdateOne(r.Context(), bson.M{"_id": eq(u.ID)},
		bson.M{"$set": bson.M{"profile.language": l.Code}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// msg names a translation key a page shows later ({{t $.L .Error}}), so that
// cmd/sync-i18n copies it.
func msg(key string) string { return key }

// sameOrigin refuses a state-changing request a page of another site sent
// (CSRF): its Origin, when the browser gives one, must be this host.
func sameOrigin(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true // not a browser's cross-site form: curl, a script with a token
	}
	u, err := url.Parse(o)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

func (s *Server) signInPage(w http.ResponseWriter, r *http.Request) {
	if s.currentUser(r) != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, r, "signin", http.StatusOK, map[string]any{"Title": tr(languageOf(r, nil).Tag, "log-in"), "OIDC": s.OIDC != nil})
}

func (s *Server) signIn(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	name, password := r.FormValue("username"), r.FormValue("password")
	key, now := clientKey(r), time.Now()
	if s.throttle.blocked(key, now) {
		s.render(w, r, "signin", http.StatusTooManyRequests, map[string]any{"Title": tr(languageOf(r, nil).Tag, "log-in"), "Error": msg("account-locked"), "Username": name})
		return
	}
	u, err := s.findLoginUser(r.Context(), name)
	if err == nil && u.LoginDisabled {
		err = errBadPassword
	}
	if err == nil {
		err = CheckPassword(u, password)
	}
	if err != nil {
		s.throttle.failed(key, now)
		s.render(w, r, "signin", http.StatusUnauthorized, map[string]any{"Title": tr(languageOf(r, nil).Tag, "log-in"), "Error": msg("error-ldap-login"), "Username": name})
		return
	}
	s.throttle.succeeded(key)
	s.noteSignInPassword(r, u, password)
	token, expires, err := s.newLoginToken(r.Context(), u.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.reportAccountEvent("login", u.ID, r.RemoteAddr)
	setSessionCookie(w, token, expires)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.dropToken(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/sign-in", http.StatusSeeOther)
}

func (s *Server) boardsOf(ctx context.Context, userID string) ([]Board, error) {
	cur, err := s.db.Collection("boards").Find(ctx, bson.M{"archived": false, "members": bson.M{"$elemMatch": bson.M{"userId": eq(userID), "isActive": true}},
		"type": bson.M{"$nin": []string{"template-container", "template-board"}}}, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}, {Key: "title", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var boards []Board
	return boards, cur.All(ctx, &boards)
}

// starredBoards are the user's favorites they may still see: an active
// member's, or a public board's - a stale star never brings back a board that
// turned private (WeKan's starredPublicBoardSelector, #6713).
func (s *Server) starredBoards(ctx context.Context, u *User) ([]Board, error) {
	ids := bson.A{}
	for _, id := range u.Profile.StarredBoards {
		ids = append(ids, id)
	}
	cur, err := s.db.Collection("boards").Find(ctx, bson.M{"_id": dbIn(ids), "archived": false},
		options.Find().SetSort(bson.D{{Key: "sort", Value: 1}, {Key: "title", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var all, out []Board
	if err := cur.All(ctx, &all); err != nil {
		return nil, err
	}
	for _, b := range all {
		if b.MemberOf(u.ID) || b.Permission == "public" {
			out = append(out, b)
		}
	}
	return out, nil
}

// allBoards is All Boards: the user's boards, and the public boards they
// starred; /allboards/starred only the starred ones (WeKan's sections).
type boardListCounter struct {
	Title string
	Count int
}

func (s *Server) boardListCounters(ctx context.Context, b *Board, u *User) []boardListCounter {
	if !b.AllowsCardCounterList || b.Archived || (b.Type != "" && b.Type != "board") {
		return nil
	}
	lists, err := s.db.Collection("lists").Find(ctx, bson.M{"boardId": b.ID, "archived": false, "deletedAt": nil},
		options.Find().SetSort(bson.D{{Key: "sort", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil
	}
	defer lists.Close(ctx)
	match := bson.M{"boardId": b.ID, "archived": false, "deletedAt": nil}
	if assignedOnlyOn(b, u) {
		match["assignees"] = eq(u.ID)
	}
	rows, err := s.db.Collection("cards").Aggregate(ctx, mongo.Pipeline{
		bson.D{{Key: "$match", Value: match}},
		bson.D{{Key: "$group", Value: bson.M{"_id": "$listId", "count": bson.M{"$sum": 1}}}}, // document, not a filter
	})
	if err != nil {
		return nil
	}
	var counts []struct {
		ID    string `bson:"_id"`
		Count int
	}
	if err := rows.All(ctx, &counts); err != nil {
		return nil
	}
	byList := make(map[string]int, len(counts))
	for _, row := range counts {
		byList[row.ID] = row.Count
	}
	var result []boardListCounter
	for lists.Next(ctx) {
		var list List
		if lists.Decode(&list) == nil {
			result = append(result, boardListCounter{list.Title, byList[list.ID]})
		}
	}
	return result
}

func (s *Server) allBoards(w http.ResponseWriter, r *http.Request, u *User) {
	boards, err := s.boardsOf(r.Context(), u.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	starred, err := s.starredBoards(r.Context(), u)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	listed := map[string]bool{}
	for _, b := range boards {
		listed[b.ID] = true
	}
	remaining := slices.Clone(boards)
	for _, b := range starred {
		if !listed[b.ID] && b.Type != "template-container" && b.Type != "template-board" {
			remaining = append(remaining, b)
		}
	}
	templates, _ := s.templateBoardsOf(r.Context(), u.ID)
	archived, _ := s.archivedBoardsOf(r.Context(), u.ID)
	section := strings.SplitN(r.PathValue("section"), "/", 2)[0]
	if !slices.Contains([]string{"starred", "templates", "remaining", "archive", "home"}, section) {
		section = "remaining"
		if len(starred) > 0 {
			section = "starred" // WeKan opens on the starred boards when there are some
		}
	}
	boards = map[string][]Board{"starred": starred, "templates": templates, "remaining": remaining, "archive": archived}[section]
	if section == "home" {
		for _, board := range remaining {
			if board.ID == u.Profile.DefaultBoardID && !board.Archived {
				boards = []Board{board}
				break
			}
		}
	}
	sections := []boardSection{{"starred", msg("allboards.starred"), "fa-star", len(starred)},
		{"templates", msg("allboards.templates"), "fa-clone", len(templates)},
		{"remaining", msg("allboards.remaining"), "fa-th-large", len(remaining)}}
	counters := map[string][]boardListCounter{}
	site := s.siteDateFormat(r.Context())
	if !site.HideCardCounterList {
		for _, board := range boards {
			counters[board.ID] = s.boardListCounters(r.Context(), &board, u)
		}
	}
	members := map[string][]sidebarMember{}
	if !site.HideBoardMemberList && section != "archive" {
		for _, board := range boards {
			if board.AllowsBoardMemberList {
				members[board.ID] = s.sidebarMembers(r, &board, u)
			}
		}
	}
	s.render(w, r, "boards", http.StatusOK, map[string]any{"Title": tr(languageOf(r, u).Tag, "all-boards"), "User": u, "Boards": boards, "SiteDate": site, "BoardListCounters": counters, "BoardTileMembers": members,
		"Sections": sections, "Section": section, "MassExportFormats": exportFormatsForMenu, "ExportDisabled": s.exportDisabled(r.Context()),
		"ImportDisabled": s.importDisabled(r.Context())})
}

// boardSection is one of All Boards' sections.
type boardSection struct {
	Type, Label, Icon string
	Count             int
}

// archivedBoardsOf are the archived boards the user is an active member of.
func (s *Server) archivedBoardsOf(ctx context.Context, userID string) ([]Board, error) {
	cur, err := s.db.Collection("boards").Find(ctx, bson.M{"archived": true, "members": bson.M{"$elemMatch": bson.M{"userId": eq(userID), "isActive": true}}},
		options.Find().SetSort(bson.D{{Key: "title", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var boards []Board
	return boards, cur.All(ctx, &boards)
}

// restoreBoardPage brings a board back from the Archive, for its admin.
func (s *Server) restoreBoardPage(w http.ResponseWriter, r *http.Request, u *User) {
	id := r.PathValue("board")
	var b Board
	if !validID(id) || s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(id), "archived": true}).Decode(&b) != nil || !b.AdminOf(u.ID) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if _, err := s.db.Collection("boards").UpdateOne(r.Context(), bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"archived": false, "modifiedAt": time.Now().UTC()}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
}

// templateBoardsOf are the user's template boards.
func (s *Server) templateBoardsOf(ctx context.Context, userID string) ([]Board, error) {
	cur, err := s.db.Collection("boards").Find(ctx, bson.M{"archived": false, "members": bson.M{"$elemMatch": bson.M{"userId": eq(userID), "isActive": true}},
		"type": "template-container"}, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}, {Key: "title", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var boards []Board
	return boards, cur.All(ctx, &boards)
}

func slugify(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "board"
	}
	return out
}

// CreateBoard makes a board with WeKan's default swimlane, owned by u.
func (s *Server) CreateBoard(ctx context.Context, u *User, title string) (*Board, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, errors.New("a board needs a title")
	}
	if err := s.mayCreateBoard(ctx, u, "board", "createBoard"); err != nil {
		return nil, err
	}
	b, err := s.insertBoard(ctx, u, title, "board", s.boardPermission(ctx, "private", "createBoard"))
	if err != nil {
		return nil, err
	}
	sw := Swimlane{ID: randomID(), Title: "Default", BoardID: b.ID, Type: "swimlane"}
	if _, err := s.db.Collection("swimlanes").InsertOne(ctx, sw); err != nil {
		return nil, err
	}
	s.activity(ctx, u.ID, "createBoard", bson.M{"type": "board", "activityTypeId": b.ID, "boardId": b.ID})
	return b, nil
}

// insertBoard makes the board itself: its maker its admin, WeKan's six
// default labels, unnamed. The caller has decided that u may make it.
func (s *Server) insertBoard(ctx context.Context, u *User, title, typ, permission string) (*Board, error) {
	return s.insertColoredBoard(ctx, u, title, typ, permission, "")
}

func (s *Server) insertColoredBoard(ctx context.Context, u *User, title, typ, permission, color string) (*Board, error) {
	now := time.Now().UTC()
	b := &Board{ID: randomID(), Title: title, Slug: slugify(title), Permission: permission, Type: typ, Color: color, CreatedAt: now,
		Members: []Member{{UserID: u.ID, IsAdmin: true, IsActive: true}}}
	// WeKan's six default labels, unnamed.
	for _, color := range []string{"green", "yellow", "orange", "red", "purple", "blue"} {
		b.Labels = append(b.Labels, Label{ID: randomString(idAlphabet, 6), Color: color})
	}
	if _, err := s.db.Collection("boards").InsertOne(ctx, b); err != nil {
		return nil, err
	}
	return b, nil
}

func (s *Server) createBoard(w http.ResponseWriter, r *http.Request, u *User) {
	// WeKan's createBoardForm with its multiline title choice: one board, or
	// - "Many" chosen - one a line, in order; the page goes to the last made.
	titles := creationTitles(r.FormValue("title"), r.FormValue("titleMode") == "separate")
	if len(titles) == 0 {
		http.Error(w, "a board needs a title", http.StatusBadRequest)
		return
	}
	var b *Board
	for _, title := range titles {
		var err error
		b, err = s.CreateBoard(r.Context(), u, title)
		if errors.Is(err, errBoardCreation) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
}

// creationTitles is WeKan's models/lib/multilineTitles.js creationTitles: the
// text as one title, or one a line with blank lines left out.
func creationTitles(value string, separate bool) []string {
	title := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n"))
	if !separate {
		if title == "" {
			return nil
		}
		return []string{title}
	}
	var out []string
	for _, line := range strings.Split(title, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// boardFor is the board, if u may see it: an active member, or a public board.
func (s *Server) boardFor(ctx context.Context, id string, u *User) (*Board, error) {
	if !validID(id) {
		return nil, mongo.ErrNoDocuments
	}
	var b Board
	if err := s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&b); err != nil {
		return nil, err
	}
	// #3249: an instance board is read by every signed-in user - u is one -
	// and a public board by anybody; changing either still needs membership.
	if u == nil {
		if b.Permission == "public" && !b.Archived {
			return &b, nil
		}
		return nil, mongo.ErrNoDocuments
	}
	if !b.MemberOf(u.ID) && b.Permission != "public" && b.Permission != "instance" {
		return nil, mongo.ErrNoDocuments // not yours: as if it did not exist
	}
	return &b, nil
}

// visibilityIcon is WeKan's Board.visibilityIcon.
func visibilityIcon(permission string) string {
	switch permission {
	case "public":
		return "fa-globe"
	case "instance":
		return "fa-users"
	}
	return "fa-lock"
}

// visibilityPage is WeKan's boardChangeVisibilityPopup: a board admin makes
// the board private, visible to signed-in users, or public - never open while
// Admin Panel allows only private boards (refused and recorded).
func (s *Server) visibilityPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil || !b.AdminOf(u.ID) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	perm := r.FormValue("visibility")
	if perm != "private" && perm != "instance" && perm != "public" {
		http.Error(w, "private, instance or public", http.StatusBadRequest)
		return
	}
	if s.boardPermission(r.Context(), perm, "boardChangeVisibility") != perm {
		http.Error(w, "only private boards are allowed", http.StatusForbidden)
		return
	}
	if perm != "private" {
		destination, err := s.shopUsesPrivateDestination(r.Context(), b.ID)
		if err != nil {
			http.Error(w, "Could not check Shop order destinations", http.StatusInternalServerError)
			return
		}
		if destination {
			http.Error(w, tr(languageOf(r, u).Tag, msg("shop-orders-private")), http.StatusConflict)
			return
		}
	}
	filter := bson.M{"_id": b.ID}
	if perm != "private" {
		filter["shopOrderPrivacy"] = bson.M{"$ne": true}
	}
	result, err := s.db.Collection("boards").UpdateOne(r.Context(), filter, bson.M{"$set": bson.M{"permission": perm, "modifiedAt": time.Now().UTC()}})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if result.MatchedCount == 0 {
		http.Error(w, tr(languageOf(r, u).Tag, msg("shop-orders-private")), http.StatusConflict)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
}

// lane is a swimlane with its lists, and each list with its cards in that lane.
type lane struct {
	Swimlane
	Lists []laneList
	// Collapsed: the user folded the swimlane (profile.collapsedSwimlanes).
	Collapsed bool
	// Height is the user's own height of it in pixels, or 0 (resize.go).
	Height int
	// First: the board's first swimlane, whose list headers are the shared
	// row when the board has one (#6902).
	First bool
}

type laneList struct {
	VisibleCardCount bool
	CardCount        int
	WipGroups        []wipGroupBadge
	WipExceeded      bool
	List
	Lane                                 string // the swimlane this list is shown in
	NumericFieldTotal, NumericFieldStats string
	FirstFieldDate, LastFieldDate        listDateLabel
	DateFieldStats                       string
	Cards                                []Card
	Collapsed                            bool // folded by this user, in this swimlane (#6712)
	CanAdd                               bool // this user may add a card here: the list's rule, else the board's (#4527)
	Width                                int  // drawn at this width in pixels, or the stylesheet's (resize.go)
}

func (l lane) ColorHex() string {
	if hexColor.MatchString(l.Color) {
		return l.Color
	}
	if argb := xLabelColors[l.Color]; len(argb) == 8 {
		return "#" + argb[2:]
	}
	return ""
}

func (s *Server) boardData(ctx context.Context, b *Board) ([]lane, []List, error) {
	find := func(coll string, filter bson.M, out any) error {
		cur, err := s.db.Collection(coll).Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}, {Key: "_id", Value: 1}}))
		if err != nil {
			return err
		}
		return cur.All(ctx, out)
	}
	var swimlanes []Swimlane
	var lists []List
	var cards []Card
	if err := find("swimlanes", bson.M{"boardId": b.ID, "archived": false, "deletedAt": nil}, &swimlanes); err != nil {
		return nil, nil, err
	}
	if err := find("lists", bson.M{"boardId": b.ID, "archived": false, "deletedAt": nil}, &lists); err != nil {
		return nil, nil, err
	}
	if err := find("cards", bson.M{"boardId": b.ID, "archived": false, "deletedAt": nil}, &cards); err != nil {
		return nil, nil, err
	}
	out := make([]lane, 0, len(swimlanes))
	for i, sw := range swimlanes {
		l := lane{Swimlane: sw, First: i == 0}
		for _, li := range lists {
			// #6902, One shared list header row: every swimlane shows every
			// list of the board, each with the cards of the swimlane it is
			// shown in; nothing is written to a list.
			if !b.SharedListHeaders && li.SwimlaneID != "" && li.SwimlaneID != sw.ID {
				continue
			}
			ll := laneList{List: li, Lane: sw.ID}
			for _, c := range cards {
				if c.ListID == li.ID && (c.SwimlaneID == sw.ID || (c.SwimlaneID == "" && len(swimlanes) == 1)) {
					ll.Cards = append(ll.Cards, c)
				}
			}
			sort.SliceStable(ll.Cards, func(i, j int) bool { return ll.Cards[i].Sort < ll.Cards[j].Sort })
			l.Lists = append(l.Lists, ll)
		}
		out = append(out, l)
	}
	return out, lists, nil
}

// flattenBoardLists groups the visible cards by list, across swimlanes.
func flattenBoardLists(lanes []lane, lists []List) []lane {
	if len(lanes) == 0 {
		return lanes
	}
	flat := lane{Swimlane: lanes[0].Swimlane, First: true}
	columns := map[string]laneList{}
	seen := map[string]bool{}
	for _, group := range lanes {
		for _, list := range group.Lists {
			column := columns[list.ID]
			column.CardCount += list.CardCount
			column.VisibleCardCount = column.VisibleCardCount || list.VisibleCardCount
			for _, card := range list.Cards {
				if !seen[card.ID] {
					column.Cards = append(column.Cards, card)
					seen[card.ID] = true
				}
			}
			columns[list.ID] = column
		}
	}
	for _, list := range lists {
		destination := list.SwimlaneID
		if destination == "" {
			destination = flat.ID
		}
		column := columns[list.ID]
		column.List, column.Lane = list, destination
		flat.Lists = append(flat.Lists, column)
	}
	return []lane{flat}
}

func (s *Server) boardPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		s.render(w, r, "notfound", http.StatusNotFound, map[string]any{"Title": tr(languageOf(r, u).Tag, "board-not-found"), "User": u})
		return
	}
	if (b.Permission == "public" || b.Permission == "instance") && s.tableSetting(r.Context(), "tableVisibilityMode-allowPrivateOnly") {
		http.Error(w, tr(languageOf(r, u).Tag, "tableVisibilityMode-allowPrivateOnly"), http.StatusForbidden)
		return
	}
	viewer := u
	guest := u == nil
	if guest {
		// The zero-value profile is used for display defaults only.
		u = &User{}
	}
	lanes, lists, err := s.boardData(r.Context(), b)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	switch s.requestedContentView(r, b) {
	case "website":
		s.boardWebsite(w, r, b, viewer, lanes, lists)
		return
	case "shop":
		s.boardShop(w, r, b, viewer, lanes)
		return
	}
	siteDate := s.siteDateFormat(r.Context())
	dateFormat := boardDateFormat(u, b, siteDate)
	// The Filter sidebar's Advanced Filter: the typed one when it parses, else
	// the last that did (?last=), as WeKan's sidebar keeps its last selector.
	typed, applied := strings.TrimSpace(r.URL.Query().Get("advanced")), ""
	if guest {
		typed = ""
	} else if len(typed) > 2000 {
		typed = typed[:2000]
	}
	var shown map[string]bool
	advancedFilters := []string{typed, strings.TrimSpace(r.URL.Query().Get("last"))}
	if guest {
		advancedFilters = nil
	}
	for _, f := range advancedFilters {
		if f == "" {
			continue
		}
		if ids, ok := s.filteredCardIDs(r.Context(), b.ID, f); ok {
			shown, applied = ids, f
			break
		}
	}
	// The sidebar's card text and label filters (board_filter.go), with the
	// Advanced Filter: a card is shown when it matches both.
	query := r.URL.Query()
	clean := r.URL.Query()
	changed := false
	for _, key := range []string{"assignee", "member", "label"} {
		raw := query.Get(key)
		if raw == "" {
			continue
		}
		var ids []string
		for _, value := range strings.Split(raw, ",") {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if key == "label" {
				for _, label := range b.Labels {
					if strings.EqualFold(value, label.Name) {
						ids = append(ids, label.ID)
						break
					}
				}
			} else if value == noLabel {
				ids = append(ids, value)
			} else if member := b.member(value); member != nil && member.IsActive {
				ids = append(ids, value)
			} else {
				var user User
				if s.db.Collection("users").FindOne(r.Context(), bson.M{"username": eq(value)}).Decode(&user) == nil && b.MemberOf(user.ID) {
					ids = append(ids, user.ID)
				}
			}
		}
		if len(ids) == 0 {
			clean.Del(key)
			changed = true
			continue
		}
		if key == "label" {
			if existing := query.Get("labels"); existing != "" {
				ids = append(ids, existing)
			}
			query.Set("labels", strings.Join(ids, ","))
		} else {
			query.Set(key, strings.Join(ids, ","))
		}
	}
	if changed {
		target := *r.URL
		target.RawQuery = clean.Encode()
		http.Redirect(w, r, target.RequestURI(), http.StatusSeeOther)
		return
	}
	cardFilter := parseBoardFilter(query, b)
	if days := columnAgeDays(query.Get("columnAgeDays")); days > 0 {
		for _, list := range lists {
			if list.ID == query.Get("columnAgeList") {
				cardFilter.ColumnAgeList, cardFilter.ColumnAgeDays = list.ID, days
				break
			}
		}
	}
	restrictedParentView := viewer != nil && !viewer.IsAdmin && assignedOnlyOn(b, viewer)
	parentIDs := map[string]bool{}
	for _, lane := range lanes {
		for _, list := range lane.Lists {
			for _, card := range list.Cards {
				if !restrictedParentView || slices.Contains(card.Assignees, viewer.ID) {
					parentIDs[card.ParentID] = true
					for _, id := range card.ParentIDs {
						parentIDs[id] = true
					}
				}
			}
		}
	}
	var parentChoices []Card
	selectedParents := strings.Split(query.Get("parent"), ",")
	for _, lane := range lanes {
		for _, list := range lane.Lists {
			for _, card := range list.Cards {
				if (parentIDs[card.ID] || slices.Contains(selectedParents, card.ID)) && (!restrictedParentView || slices.Contains(card.Assignees, viewer.ID)) {
					parentChoices = append(parentChoices, card)
					delete(parentIDs, card.ID)
					if slices.Contains(selectedParents, card.ID) {
						cardFilter.Parents = append(cardFilter.Parents, card.ID)
					}
				}
			}
		}
	}
	var movementHistoryStamp string
	if cardFilter.MovementBounds != nil {
		movementHistoryStamp = s.movementHistoryStamp(r.Context(), b.ID)
	}
	if cardFilter.active() {
		ids := s.boardFilterCardIDs(r.Context(), b.ID, cardFilter)
		if shown != nil {
			for id := range shown {
				if !ids[id] {
					delete(shown, id)
				}
			}
		} else {
			shown = ids
		}
	}
	annotateWipGroupBadges(b, viewer, lanes)
	// A search can draw one readable card through the display filter and
	// temporarily unfold its lane and list without changing saved folds.
	revealID := r.URL.Query().Get("searchReveal")
	revealLane, revealList := "", ""
	restricted := viewer != nil && !viewer.IsAdmin && assignedOnlyOn(b, viewer)
	if validID(revealID) {
	findReveal:
		for _, lane := range lanes {
			for _, list := range lane.Lists {
				for _, card := range list.Cards {
					if card.ID == revealID && (!restricted || slices.Contains(card.Assignees, viewer.ID)) {
						revealLane, revealList = lane.ID, list.ID
						break findReveal
					}
				}
			}
		}
	}
	if revealList == "" {
		revealID = ""
	}
	// The Calendar view: the same cards, on a calendar (calendar_view.go).
	current := ""
	view := r.URL.Query().Get("view")
	if view == "" && r.PathValue("card") != "" {
		view = storedCalendarView(u, b.ID)
	} else if view == "" {
		state := boardViewStateOf(s.boardDoc(r, b))
		side := boardViewAudience(b, viewer)
		key := u.Profile.BoardViews[b.ID]
		if !isKnownBoardView(key) {
			key = u.Profile.BoardView
		}
		if !isKnownBoardView(key) || !state.shown(key, side) {
			key = state.defaultView(side)
		}
		if state.shown(key, side) {
			view = boardViewSlug(key)
		}
	}
	if view == "lists" && b.Type != "template-board" &&
		boardViewStateOf(s.boardDoc(r, b)).shown("board-view-lists", boardViewAudience(b, viewer)) {
		current = "lists"
		lanes = flattenBoardLists(lanes, lists)
	}
	s.annotateListFieldTotals(r.Context(), b, u, lanes, dateFormat)

	if viewer != nil && viewer.Profile.ShowCardsCountAt != nil && *viewer.Profile.ShowCardsCountAt >= 0 {
		total := map[string]int{}
		for i := range lanes {
			for j := range lanes[i].Lists {
				list := &lanes[i].Lists[j]
				for _, card := range list.Cards {
					if !restricted || slices.Contains(card.Assignees, viewer.ID) {
						list.CardCount++
					}
				}
				total[list.ID] += list.CardCount
			}
		}
		for i := range lanes {
			for j := range lanes[i].Lists {
				list := &lanes[i].Lists[j]
				list.VisibleCardCount = float64(total[list.ID]) > *viewer.Profile.ShowCardsCountAt
			}
		}
	}
	if shown != nil || restricted {
		for i := range lanes {
			for j := range lanes[i].Lists {
				ll := &lanes[i].Lists[j]
				kept := ll.Cards[:0]
				for _, c := range ll.Cards {
					if (!restricted || slices.Contains(c.Assignees, viewer.ID)) &&
						(shown == nil || shown[c.ID] || c.ID == revealID) {
						kept = append(kept, c)
					}
				}
				ll.Cards = kept
			}
		}
	}
	// cardsSortPopup's display order (board_sort.go).
	cardSort := parseCardSort(r.URL.Query())
	s.sortLaneCards(r.Context(), b, lanes, cardSort)
	s.annotateMinicards(r.Context(), b, viewer, lanes, dateFormat)
	s.annotateScrumMinicards(r.Context(), b, languageOf(r, u).Tag, lanes)
	starred := slices.Contains(u.Profile.StarredBoards, b.ID)
	invited := slices.Contains(u.Profile.InvitedBoards, b.ID)
	folded := s.collapsedLists(r.Context(), u.ID, b.ID)
	folds := s.foldsOf(r.Context(), u.ID, b.ID)
	for i := range lanes {
		lanes[i].Collapsed = current != "lists" && folds.Swimlanes[lanes[i].ID] && lanes[i].ID != revealLane
		for j := range lanes[i].Lists {
			ll := &lanes[i].Lists[j]
			for k := range ll.Cards {
				c := &ll.Cards[k]
				c.MinicardCollapsed = c.MinicardCanCollapse && folds.Cards[c.ID]
				for x := range c.MinicardChecklists {
					c.MinicardChecklists[x].Collapsed = folds.Sections[c.ID]["checklist-"+c.MinicardChecklists[x].ID]
				}
			}
			v, ok := folded[ll.ID+":"+ll.Lane]
			if !ok {
				v = folded[ll.ID]
			}
			ll.Collapsed = v && (ll.ID != revealList || ll.Lane != revealLane)
			ll.CanAdd = s.canAddCardIn(r.Context(), b, ll.ID, u)
		}
	}
	data := map[string]any{"Title": b.Title, "User": viewer, "Board": b, "Lanes": lanes, "ListsView": current == "lists", "CanEdit": b.Writable(u, "write", nil), "CanSetBoardDates": canSetBoardDates(b, u), "DueDateEnabled": s.boardAllows(r.Context(), b.ID, "allowsDueDate"), "Starred": starred, "Invited": invited,
		"SearchReveal": revealID, "AdvancedFilter": typed, "AppliedFilter": applied, "FilterActive": applied != "" || cardFilter.active(),
		"CardSort": cardSort, "CardSorts": cardSorts, "FilterText": cardFilter.Text, "DateFields": boardDateFields, "DateField": cardFilter.DateField, "DateFrom": cardFilter.DateFrom, "DateTo": cardFilter.DateTo, "DateMissing": cardFilter.DateMissing, "DuePreset": cardFilter.DuePreset, "CreatedRecency": cardFilter.CreatedRecency, "ModifiedRecency": cardFilter.ModifiedRecency, "FilterNoLabel": cardFilter.NoLabel, "FilterLabelAnd": cardFilter.And, "FilterLabels": cardFilter.sidebarLabels(b)}
	// WeKan's sidebar: the board menu for a member who is not comment-only or a
	// worker; its Export for whoever may export the board (models/lib/exportAccess.js).
	m := b.member(u.ID)
	if u.ID != "" {
		var accessibility struct{ Enabled bool }
		_ = s.db.Collection("accessibilitySettings").FindOne(r.Context(), bson.M{}, options.FindOne().SetProjection(bson.M{"enabled": 1})).Decode(&accessibility)
		data["AccessibilityEnabled"] = accessibility.Enabled
	}
	if b.Writable(u, "write", nil) {
		data["LinkSourceBoards"] = s.targetBoards(r, u, b)
	}
	data["MenuOn"] = m != nil && !m.IsCommentOnly && !m.IsWorker
	data["CanExport"] = (m != nil && !m.AssignedOnly()) || (m == nil && b.Permission == "public")
	data["ExportTools"] = exportTools
	data["ScopedExportTools"] = scopedExportTools
	lang := languageOf(r, u).Tag
	// What to include: every section, as WeKan's selection starts.
	data["ExportFields"], data["ExportFieldsAll"] = exportFieldRows(lang), strings.Join(exportFieldKeys, ",")
	data["WatchLevel"] = s.watchLevel(r.Context(), b.ID, u.ID)
	data["MovementFrom"], data["MovementTo"] = cardFilter.MovementFrom, cardFilter.MovementTo
	data["PeopleFilterGroups"] = peopleFilterGroups
	data["PeopleFilterValues"] = cardFilter.People
	data["ParentFilterChoices"] = parentChoices
	data["ParentFilter"] = cardFilter.Parents
	data["ColumnAgeLists"] = lists
	data["ColumnAgeList"] = cardFilter.ColumnAgeList
	data["ColumnAgeDays"] = cardFilter.ColumnAgeDays
	data["SidebarMembers"] = s.sidebarMembers(r, b, u)
	data["Archived"] = s.archivedItems(r, b, lang)
	// A restore its list refused: that card's popup, opened on load.
	if id := r.URL.Query().Get("restoreBlocked"); validID(id) {
		data["RestoreBlocked"] = id
	}
	// Restore all left cards out: WeKan's restoreAllSkippedPopup, opened on load.
	if n, err := strconv.Atoi(r.URL.Query().Get("restoreSkipped")); err == nil && n > 0 {
		data["RestoreSkipped"] = strings.ReplaceAll(tr(lang, "restore-all-skipped-wip-limit"), "__count__", strconv.Itoa(n))
	}
	data["CanInvite"] = canInviteToBoard(u, b, s.inviteRoles(r))
	data["SiteDate"] = siteDate
	data["ShowWeekOfYear"] = viewer.showsWeekOfYear()
	data["CardMaximized"] = u.Profile.CardMaximized
	data["DesktopDragHandles"] = u.Profile.ShowDesktopDragHandles
	boardFormat := b.DateFormat
	if !slices.Contains(dateFormats, boardFormat) {
		boardFormat = dateFormats[0]
	}
	var boardFormats []dateOption
	for _, f := range dateFormats {
		boardFormats = append(boardFormats, dateOption{Value: f, Name: f, Selected: f == boardFormat})
	}
	data["BoardDateFormats"] = boardFormats
	data["IsBoardAdmin"] = b.AdminOf(u.ID)
	if b.AdminOf(u.ID) {
		groups := append([]wipLimitGroup(nil), b.WipLimitGroups...)
		data["WipGroups"] = append(groups, wipLimitGroup{Limit: 1})
	}

	webhooksOff := s.webhooksOff(r.Context())
	data["WebhooksOff"] = webhooksOff
	data["ShowBoardWebhooks"] = b.AdminOf(u.ID) && !webhooksOff
	data["CardSettings"] = s.cardSettingsPanes(r.Context(), b, u, lang)
	data["CardSettingsSplit"] = cardSettingsSplitOf(u)
	// Card's hamburger is every member's to read (WeKan's
	// cardSettingsInlinePanel: what is not a field), a board admin's to change.
	var rawB bson.M
	_ = s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(b.ID)}).Decode(&rawB)
	if !guest {
		scrum := asM(rawB["scrum"])
		data["MeetingMenu"] = true
		minutes := scrum["standupMinutes"]
		if minutes == nil {
			minutes = 2
		}
		data["StandupMinutes"] = minutes
	}
	if days := autoArchiveDays(rawB["autoArchiveInactiveDays"]); days > 0 {
		data["AutoArchiveDays"] = days
	}
	data["SettingsAdmin"] = b.AdminOf(u.ID) || u.IsAdmin
	// Swimlane and list resizing (resize.go): the sizes, and the handles for
	// whoever may use them - a list's for who may change the board, a
	// swimlane's for the user - unless Board Settings locks them.
	sizes := s.resizeOf(r.Context(), u.ID, b.ID, rawB)
	// The board's announcement (#1566): shown until dismissed at its version;
	// the board admin's pop-over edits it.
	data["Announcement"] = boardAnnouncementShown(rawB, b.ID, u.Profile.DismissedBoardAnnouncements)
	if a := announcementOf(rawB); a != nil {
		data["AnnouncementBody"], data["AnnouncementEnabled"] = a.Body, a.Enabled
	}
	for i := range lanes {
		lanes[i].Height = sizes.laneHeight(lanes[i].ID)
		for j := range lanes[i].Lists {
			lanes[i].Lists[j].Width = sizes.listWidth(lanes[i].Lists[j].ID, lanes[i].Lists[j].List.Width)
		}
	}
	data["SameWidthOn"], data["FixedWidthOn"], data["PersonalWidthOn"] = sizes.SameWidth, sizes.Fixed, sizes.Personal
	// #6409: who may switch automatic width - the viewer in personal mode,
	// else who may write the board.
	data["AutoWidthOn"] = sizes.Auto
	data["CanChangeAutoWidth"] = !guest && (sizes.Personal || b.Writable(u, "write", nil))
	data["CanResizeLists"] = sizes.canResize(b.Writable(u, "write", nil))
	data["CanResizeLanes"] = !guest && !sizes.LaneLocked
	data["CardDragOff"] = rawB["allowsCardDragging"] == false
	data["SwimlaneDragOff"] = rawB["allowsSwimlaneDragging"] == false
	if b.MemberOf(u.ID) || u.IsAdmin { // not a write: what Card's hamburger shows
		data["AskForMoveReason"] = rawB["askForMoveReason"] == true
		data["CardDragRows"] = cardDragRowsOf(rawB, lang)
	}
	if b.AdminOf(u.ID) || u.IsAdmin {
		data["BoardViewRows"] = s.boardViewRows(r.Context(), b, u, lang)
		data["SwimlaneDragRows"], data["ListDragRows"] = dragRowsOf(rawB, "swimlane", lang), dragRowsOf(rawB, "list", lang)
		data["SwimlaneHeightLocked"] = rawB["swimlaneHeightResizeLocked"] == true
		data["ListWidthLocked"], data["SameWidthLists"] = rawB["listWidthResizeLocked"] == true, rawB["sameWidthForAllLists"] == true
		data["SubtaskPanel"] = s.subtaskPanelOf(r.Context(), b, u, rawB)
	}
	// The board as this page draws it, for its live connection (board_watch.go).
	data["BoardStamp"] = s.boardStampWithDateFormat(r.Context(), b.ID, siteDate)
	data["MovementHistoryStamp"] = movementHistoryStamp
	data["LinkedContextStamp"] = s.linkedContextStamp(r.Context(), b.ID, u)
	data["UserStamp"] = s.userStamp(r.Context(), u.ID)
	if !guest && r.PathValue("card") == "" && slices.ContainsFunc(scrumViews, func(entry struct{ Slug, Key, Icon string }) bool {
		return entry.Slug == view
	}) {
		query := r.URL.Query()
		query.Set("view", view)
		http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/scrum?"+query.Encode(), http.StatusSeeOther)
		return
	}
	switch view {
	case "map":
		if boardViewStateOf(rawB).shown("board-view-map", boardViewAudience(b, viewer)) {
			current = "map"
			data["MapView"] = s.boardMapData(r.Context(), b, u, rawB, lanes, lang)
		}
	case "table":
		state := boardViewStateOf(s.boardDoc(r, b))
		if state.shown("board-view-table", boardViewAudience(b, viewer)) {
			current = "table"
			data["TableView"] = true
			type tableRow struct {
				ID, Title, List, Lane             string
				Start, Due, Received, End         string
				Members, Assignees, Labels        string
				StartAt, DueAt, ReceivedAt, EndAt *time.Time
				LaneIndex                         int
				ListID, LaneID                    string
				CanEditDates                      bool
				CanMove                           bool
				GroupStart                        bool
			}
			data["TableStartEditable"] = s.boardAllows(r.Context(), b.ID, "allowsStartDate")
			data["TableDueEditable"] = data["DueDateEnabled"]
			data["TableReceivedEditable"] = s.boardAllows(r.Context(), b.ID, "allowsReceivedDate")
			data["TableEndEditable"] = s.boardAllows(r.Context(), b.ID, "allowsEndDate")
			query := r.URL.Query()
			search := strings.TrimSpace(query.Get("tableSearch"))
			needle := strings.ToLower(search)
			data["TableSearch"] = search
			labelNames := make(map[string]string, len(b.Labels))
			for _, label := range b.Labels {
				labelNames[label.ID] = label.Name
				if label.Name == "" {
					labelNames[label.ID] = label.Color
				}
			}
			userIDs := make(map[string]bool)
			for _, lane := range lanes {
				for _, list := range lane.Lists {
					for _, card := range list.Cards {
						for _, ids := range [][]string{card.Members, card.Assignees} {
							for _, id := range ids {
								userIDs[id] = true
							}
						}
					}
				}
			}
			userNames := make(map[string]string, len(userIDs))
			if len(userIDs) > 0 {
				ids := make(bson.A, 0, len(userIDs))
				for id := range userIDs {
					ids = append(ids, id)
				}
				if cursor, err := s.db.Collection("users").Find(r.Context(), bson.M{"_id": dbIn(ids)},
					options.Find().SetProjection(bson.M{"username": 1})); err == nil {
					var users []User
					if cursor.All(r.Context(), &users) == nil {
						for _, user := range users {
							userNames[user.ID] = user.Username
							if user.Username == "" {
								userNames[user.ID] = user.ID
							}
						}
					}
				}
			}
			names := func(ids []string, values map[string]string) string {
				var names []string
				for _, id := range ids {
					if name, ok := values[id]; ok {
						names = append(names, name)
					}
				}
				sort.Strings(names)
				return strings.Join(names, ", ")
			}
			var rows []tableRow
			for laneIndex, lane := range lanes {
				for _, list := range lane.Lists {
					for _, card := range list.Cards {
						row := tableRow{ID: card.ID, Title: card.Title, List: list.Title, Lane: lane.Title, LaneIndex: laneIndex, StartAt: card.StartAt, DueAt: card.DueAt, ReceivedAt: card.ReceivedAt, EndAt: card.EndAt}
						if row.StartAt != nil {
							row.Start = jsISO(*row.StartAt)
						}
						if row.DueAt != nil {
							row.Due = jsISO(*row.DueAt)
						}
						if row.ReceivedAt != nil {
							row.Received = jsISO(*row.ReceivedAt)
						}
						if row.EndAt != nil {
							row.End = jsISO(*row.EndAt)
						}
						row.ListID, row.LaneID = list.ID, lane.ID
						row.CanMove = b.Writable(u, "write", nil) && b.WritableIn(r.Context(), s, u, "write", &card)
						row.CanEditDates = u != nil && canSetBoardDates(b, u) && s.canSetCardDates(r.Context(), b, u, &card)
						row.Members = names(card.Members, userNames)
						row.Assignees = names(card.Assignees, userNames)
						row.Labels = names(card.LabelIDs, labelNames)
						if needle != "" &&
							!strings.Contains(strings.ToLower(row.Title), needle) &&
							!strings.Contains(strings.ToLower(row.List), needle) &&
							!strings.Contains(strings.ToLower(row.Lane), needle) &&
							!slices.ContainsFunc(card.LabelIDs, func(id string) bool {
								return strings.Contains(strings.ToLower(labelNames[id]), needle)
							}) {
							continue
						}
						rows = append(rows, row)
					}
				}
			}
			grouped := query.Get("tableGroup") == "1"
			query.Set("view", "table")
			query.Del("tablePage")
			query.Del("tableSearch")
			fields := r.URL.Query()
			fields.Set("view", "table")
			fields.Del("tablePage")
			fields.Del("tableSearch")
			var hidden []struct{ Name, Value string }
			for name, values := range fields {
				for _, value := range values {
					hidden = append(hidden, struct{ Name, Value string }{name, value})
				}
			}
			data["TableSearchFields"] = hidden
			data["TablePageLabel"] = tr(lang, "page")
			if search != "" {
				query.Set("tableSearch", search)
			}
			if grouped {
				query.Set("tableGroup", "0")
			} else {
				query.Set("tableGroup", "1")
			}
			data["TableGroupURL"], data["TableGrouped"] = "?"+query.Encode(), grouped
			query = r.URL.Query()
			column := query.Get("tableSort")
			descending := query.Get("tableDirection") == "desc"
			value := func(row tableRow) string {
				switch column {
				case "0":
					return row.Title
				case "1":
					return row.List
				case "5":
					return row.Members
				case "6":
					return row.Assignees
				case "7":
					return row.Labels
				default:
					return row.Lane
				}
			}
			compareDates := func(a, b *time.Time) int {
				switch {
				case a == nil && b == nil:
					return 0
				case a == nil:
					return -1
				case b == nil:
					return 1
				default:
					return a.Compare(*b)
				}
			}
			keys := []string{"title", "list", "swimlane", "card-start", "card-due", "members", "assignees", "labels", "card-received", "card-end"}
			boardSettings := s.boardDoc(r, b)
			data["TableAllowsDrag"] = boardFlag(boardSettings, "allowsCardDragging", true)
			visible := map[int]bool{
				3: data["TableStartEditable"] == true || boardFlag(boardSettings, "allowsStartDateOnMinicard", false),
				4: data["TableDueEditable"] == true || boardFlag(boardSettings, "allowsDueDateOnMinicard", false),
				8: data["TableReceivedEditable"] == true || boardFlag(boardSettings, "allowsReceivedDateOnMinicard", false),
				9: data["TableEndEditable"] == true || boardFlag(boardSettings, "allowsEndDateOnMinicard", false),
			}
			data["TableStartVisible"], data["TableDueVisible"] = visible[3], visible[4]
			data["TableReceivedVisible"], data["TableEndVisible"] = visible[8], visible[9]
			isVisible := func(index int) bool {
				enabled, isDate := visible[index]
				return !isDate || enabled
			}
			columnCount := len(keys)
			for _, enabled := range visible {
				if !enabled {
					columnCount--
				}
			}
			index, err := strconv.Atoi(column)
			if err == nil && index >= 0 && index < len(keys) && isVisible(index) && strconv.Itoa(index) == column {
				sort.SliceStable(rows, func(i, j int) bool {
					if grouped && rows[i].LaneIndex != rows[j].LaneIndex {
						return rows[i].LaneIndex < rows[j].LaneIndex
					}
					order := strings.Compare(strings.ToLower(value(rows[i])), strings.ToLower(value(rows[j])))
					switch column {
					case "3":
						order = compareDates(rows[i].StartAt, rows[j].StartAt)
					case "4":
						order = compareDates(rows[i].DueAt, rows[j].DueAt)
					case "8":
						order = compareDates(rows[i].ReceivedAt, rows[j].ReceivedAt)
					case "9":
						order = compareDates(rows[i].EndAt, rows[j].EndAt)
					}
					if order == 0 {
						return rows[i].ID < rows[j].ID
					}
					if descending {
						return order > 0
					}
					return order < 0
				})
			}
			const pageSize = 25
			totalPages := max(1, (len(rows)+pageSize-1)/pageSize)
			page, _ := strconv.Atoi(query.Get("tablePage"))
			page = max(1, min(page, totalPages))
			pageURL := func(number int) string {
				query.Set("view", "table")
				query.Set("tablePage", strconv.Itoa(number))
				return "?" + query.Encode()
			}
			if page > 1 {
				data["TablePrevious"] = pageURL(page - 1)
			}
			if page < totalPages {
				data["TableNext"] = pageURL(page + 1)
			}
			cardQuery := pageURL(page)
			var writableLists []List
			for _, list := range lists {
				if s.canAddCardIn(r.Context(), b, list.ID, u) {
					if b.SharedListHeaders {
						list.SwimlaneID = ""
					}
					writableLists = append(writableLists, list)
				}
			}
			if len(lanes) > 0 && len(writableLists) > 0 {
				data["TableAddLists"] = writableLists

			}
			data["TableCardQuery"] = cardQuery
			data["TableFormQuery"] = strings.TrimPrefix(cardQuery, "?")
			if b.Writable(u, "write", nil) && len(lists) > 0 && len(lanes) > 0 {
				moveLists := slices.Clone(lists)
				if b.SharedListHeaders {
					for i := range moveLists {
						moveLists[i].SwimlaneID = ""
					}
				}
				data["TableMoveLists"] = moveLists
				data["TableColumnCount"] = columnCount + 1
			} else {
				data["TableColumnCount"] = columnCount
			}
			data["TableReturnURL"] = "/b/" + b.ID + "/" + b.Slug + cardQuery
			query.Del("tablePage")
			data["TablePageInfo"] = fmt.Sprintf("%d / %d", page, totalPages)
			rows = rows[(page-1)*pageSize : min(page*pageSize, len(rows))]
			if grouped {
				for i := range rows {
					rows[i].GroupStart = i == 0 || rows[i].LaneIndex != rows[i-1].LaneIndex
				}
			}
			var headings []map[string]any
			for index, key := range keys {
				if !isVisible(index) {
					continue
				}
				nextColumn := strconv.Itoa(index)
				direction, aria := "asc", "none"
				if nextColumn == column {
					if descending {
						aria = "descending"
					} else {
						aria, direction = "ascending", "desc"
					}
				}
				query.Set("tableSort", nextColumn)
				query.Set("tableDirection", direction)
				query.Set("view", "table")
				headings = append(headings, map[string]any{"Label": tr(lang, key), "Aria": aria, "URL": "?" + query.Encode(), "Secondary": index >= 3})
			}
			data["TableHeadings"], data["TableRows"] = headings, rows
		}
	case "time":
		current = "time"
		cards, err := s.chartCards(r.Context(), b)
		if err != nil {
			http.Error(w, "Could not load Time report", http.StatusInternalServerError)
			return
		}
		limited := assignedOnlyOn(b, u)
		visible := make([]chartCard, 0, len(cards))
		var total float64
		for _, card := range cards {
			if (shown != nil && !shown[card.ID]) || (limited && !slices.Contains(card.Assignees, u.ID)) {
				continue
			}
			visible = append(visible, card)
			if !card.Archived {
				total += card.SpentTime
			}
		}
		page := map[string]any{"Total": round2(total), "Full": !limited && !guest}
		if !limited && !guest {
			page["Report"] = s.boardTimeReport(r.Context(), b, visible, cards)
			page["Export"] = !s.exportDisabled(r.Context()) && s.fieldExportAllowed(r.Context(), b, u)
		}
		data["Time"] = page
	case "cal":
		current = "cal"
		data["Calendar"] = calendarData(b, lanes, lang)
	case "calendar-mode":
		current = "calendar-mode"
		data["CalendarMode"] = calendarModeData(b, lanes, lang)
	case "multiboard-cal":
		current = "multiboard-cal"
		if !guest {
			data["Calendar"] = s.multiboardCalendarData(r.Context(), u, cardFilter, lang)
		}
	}
	for _, report := range weeklyFlowViews {
		if view != report.slug || !boardViewStateOf(rawB).shown(report.title, boardViewAudience(b, viewer)) {
			continue
		}
		if assignedOnlyOn(b, u) {
			http.Error(w, "Unauthorized", http.StatusForbidden)
			return
		}
		headers, rows, ok := s.chartRows(r.Context(), b, report.key, lang)
		now := time.Now().UTC()
		var forecastError bool
		if slices.Contains(flowCharts, report.key) {
			var err error
			query := r.URL.Query()
			if report.key == "sizeCycleTime" && query.Get("sizeField") != "" && query.Get("sizeField") != "poker" &&
				(viewer == nil || !b.AdminOf(viewer.ID)) && !s.fieldExportAllowed(r.Context(), b, viewer) {
				http.Error(w, "Invalid sizeField", http.StatusBadRequest)
				return
			}
			headers, rows, err = s.flowAnalyticsRows(r.Context(), b, report.key, query, now, lang)
			forecastError = report.key == "monteCarlo" && err != nil
			ok = err == nil || forecastError
		}
		if !ok {
			http.Error(w, "Could not load board report", http.StatusInternalServerError)
			return
		}
		current = report.slug
		if report.key == "leadTime" || report.key == "cycleTime" || report.key == "controlChart" || report.key == "processBehavior" {
			for _, row := range rows {
				row[1] = row[1].(time.Time).UTC().Format("2006-01-02T15:04:05.000Z")
			}
		}
		if report.key == "sizeCycleTime" {
			for _, row := range rows {
				row[4] = row[4].(time.Time).UTC().Format("2006-01-02T15:04:05.000Z")
			}
		}
		var detailHeaders []any
		var details [][]any
		detailTitle := "flow-episodes"
		if report.key == "monteCarlo" {
			detailTitle = "flow-history-days"
		}
		if report.key == "blockerAnalysis" || report.key == "monteCarlo" {
			for i, row := range rows {
				if len(row) == 0 {
					detailHeaders, details = rows[i+1], rows[i+2:]
					rows = rows[:i]
					break
				}
			}
			for _, row := range details {
				for column := range row {
					if date, ok := row[column].(time.Time); ok {
						row[column] = date.UTC().Format("2006-01-02T15:04:05.000Z")
					}
				}
			}
		}
		var bars []weeklyFlowBar
		if report.column >= 0 {
			bars = weeklyFlowBars(rows, report.column, report.key)
		}
		percentage := report.key == "dueDatePerformance" || report.key == "epicProgress" || report.key == "flowEfficiency"
		weeklyFlow := map[string]any{
			"Title": tr(lang, report.title), "ChartKey": report.key, "Headers": headers, "Rows": rows, "Bars": bars, "Percentage": percentage,
			"Export": !s.exportDisabled(r.Context()) && s.fieldExportAllowed(r.Context(), b, u),
			"DetailTitle": detailTitle, "DetailHeaders": detailHeaders, "Details": details,
		}
		if report.key == "monteCarlo" {
			defaults, _ := flowOptionsOf(nil, now)
			query := r.URL.Query()
			values := map[string]string{
				"TargetCount": strconv.Itoa(defaults.TargetCount),
				"TargetDate": defaults.TargetDate,
				"HistoryDays": strconv.Itoa(defaults.HistoryDays),
				"MinDate": now.Format(time.DateOnly),
				"MaxDate": now.AddDate(0, 0, 3650).Format(time.DateOnly),
			}
			for field, parameter := range map[string]string{
				"TargetCount": "targetCount", "TargetDate": "targetDate", "HistoryDays": "historyDays",
			} {
				if value := query.Get(parameter); value != "" {
					values[field] = value
				}
			}
			weeklyFlow["ForecastOptions"] = values
			weeklyFlow["ForecastError"] = forecastError
			if forecastError {
				weeklyFlow["Export"] = false
			}
		}
		if report.key == "sizeCycleTime" {
			fields := []map[string]any{{"ID": "poker", "Name": tr(lang, "poker-question")}}
			filter := bson.M{"boardIds": b.ID, "type": "number"}
			if viewer == nil || !b.AdminOf(viewer.ID) {
				filter["adminOnly"] = bson.M{"$ne": true}
			}
			if cursor, err := s.db.Collection("customFields").Find(r.Context(), filter,
				options.Find().SetSort(bson.D{{Key: "name", Value: 1}, {Key: "_id", Value: 1}})); err == nil {
				var definitions []bson.M
				if cursor.All(r.Context(), &definitions) == nil {
					for _, field := range definitions {
						id := strOf(field["_id"])
						fields = append(fields, map[string]any{
							"ID": id, "Name": strOf(field["name"]), "Selected": id == r.URL.Query().Get("sizeField"),
						})
					}
				}
			}
			weeklyFlow["SizeFields"] = fields
		}
		data["WeeklyFlow"] = weeklyFlow
		break
	}
	data["Views"] = s.boardViewEntries(r, b, u, lang, current)
	// A stopped Scrum History operation blocks the board's Scrum writes
	// (historyRecoveryNotice.jade): who may resolve it, and how.
	if cp, err := s.inspectCheckpointFor(r.Context(), u, b.ID); err == nil && cp != nil && cp["stuck"] == true {
		if cp["canResolve"] == true {
			cp["Counts"] = strings.NewReplacer("__applied__", scrumNum(cp["applied"]), "__total__", scrumNum(cp["total"]),
				"__pending__", scrumNum(cp["pending"]), "__conflicted__", scrumNum(cp["conflicted"])).Replace(tr(lang, msg("scrum-history-checkpoint-counts")))
		}
		data["HistoryCheckpoint"] = cp
	}
	data["PrivateOnly"] = s.tableSetting(r.Context(), "tableVisibilityMode-allowPrivateOnly")
	if b.Writable(u, "write", nil) || (m != nil && b.Can(u.ID, "write")) {
		data["BoardButtons"] = s.buttonRules(r.Context(), b.ID, "board")
		data["CardButtons"] = s.buttonRules(r.Context(), b.ID, "card")
		if b.AllowsCardButtonsOnMinicard {
			data["MinicardRuleButtons"] = data["CardButtons"]
		}
	}
	// sidebar.jade: the board's activities, for a board admin.
	if b.AdminOf(u.ID) && !siteDate.HideBoardActivities {
		data["BoardActivities"] = s.activityRows(r.Context(), b, bson.M{"boardId": b.ID}, lang, 50)
	}
	if id := r.PathValue("card"); validID(id) {
		var c Card
		query := bson.M{"_id": eq(id), "boardId": b.ID}
		if guest {
			query["archived"] = false
			query["deletedAt"] = nil
		}
		if err := s.db.Collection("cards").FindOne(r.Context(), query).Decode(&c); err == nil {
			data["Card"] = c
			data["CardDetailsDefaultWidth"] = s.cardDetailsDefaultWidth(r)
			if width := normalizedCardDetailsWidth(u.Profile.CardDetailsWidth); width > 0 {
				data["CardDetailsUserWidth"] = width
			}
			// The card's Scrum fields, and their editor for whoever may change it.
			if n := s.scrumNamesOf(r.Context(), b.ID); len(n.visibility) > 0 {
				lang := languageOf(r, u).Tag
				data["CardScrum"] = n.rows(lang, "card", plainScrum(c.Scrum), false)
				if b.Writable(u, "write", &c) && !s.listRefuses(r.Context(), b, c.ListID, u.ID, "write") {
					data["CardScrumEditors"] = n.rows(lang, "card", plainScrum(c.Scrum), true)
				}
			}
			attachments := s.cardAttachments(r, b, c.ID)
			data["Attachments"] = attachments
			data["CanAddAttachment"] = b.WritableIn(r.Context(), s, u, "write", &c)
			data["Comments"] = s.cardComments(r.Context(), b, c.ID)
			data["Checklists"] = s.cardChecklists(r.Context(), c.ID)
			data["Subtasks"], data["SubtaskCount"] = s.cardSubtasks(r.Context(), u, c.ID)
			data["CanModifyCard"] = b.WritableIn(r.Context(), s, u, "write", &c)
			data["CanCheckItems"] = s.canCheckChecklistItem(r.Context(), b, u, &c)
			// The board's Draggable setting of checklist items (DRAG_SETTINGS).
			data["ItemDragOff"] = !s.boardAllows(r.Context(), b.ID, "allowsChecklistItemDragging")
			data["ChecklistDue"] = s.boardAllows(r.Context(), b.ID, "allowsChecklistDueDate")
			data["DateFormat"] = dateFormat
			var rawCard, rawBoard bson.M
			_ = s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(c.ID)}).Decode(&rawCard)
			_ = s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(b.ID)}).Decode(&rawBoard)
			if boardFlag(rawBoard, "allowsCoverAttachmentOnCard", true) {
				data["CardCoverURL"] = s.openedCardCoverURL(r.Context(), b, viewer, &c, docString(rawCard, "linkedId"))
			}
			if len(attachments) > 0 && boardFlag(rawBoard, "allowsAttachmentCountOnCard", false) {
				data["CardAttachmentCount"] = len(attachments)
			}
			data["CardChecklistTitle"] = boardFlag(rawBoard, "allowsChecklistTitle", true)
			if lists, ok := data["Checklists"].([]cardChecklist); ok && len(lists) > 0 &&
				boardFlag(rawBoard, "allowsChecklistCountBadgeOnCard", false) {
				done, total := 0, 0
				for _, list := range lists {
					done += list.FinishedCount
					total += list.ItemCount
				}
				data["CardChecklistCount"] = fmt.Sprintf("%d/%d", done, total)
			}
			if boardFlag(rawBoard, "allowsSpentTime", true) {
				data["CardSpentDuration"] = minicardSpentDuration(rawCard["spentTime"])
				data["CardSpentOvertime"], _ = rawCard["isOvertime"].(bool)
			}
			fillCardExtras(&c, rawCard)
			data["CardColor"] = c.Color
			data["CustomCardColor"] = "#ffffff"
			if hexColor.MatchString(c.Color) {
				data["CustomCardColor"] = c.Color
			}
			dates := s.cardDates(r.Context(), b.ID, rawCard)
			if !guest && boardFlag(rawBoard, "allowsForecastOnCard", true) && rawCard["deletedAt"] == nil {
				site := s.findDoc(r.Context(), "settings", bson.M{})
				if boardFlag(asM(site["cardFieldStates"]), "forecast", true) {
					if estimate, ok := s.cardForecasts(r.Context(), b, u, []*Card{&c}, time.Now())[c.ID]; ok {
						row := cardDateRow{cardDateKind: cardDateKind{Kind: "forecast"}}
						if !estimate.p85.IsZero() {
							row.ForecastP50 = formatDateByUserPreference(estimate.p50, dateFormat, false, "")
							row.ForecastP85 = formatDateByUserPreference(estimate.p85, dateFormat, false, "")
						}
						dates = append(dates, row)
					}
				}
			}
			if boardFlag(rawBoard, "allowsAtRiskOnCard", true) && rawCard["deletedAt"] == nil {
				if risk := s.cardRisks(r.Context(), b, viewer, []*Card{&c}, time.Now(), true)[c.ID]; len(risk) != 0 {
					dates = append(dates, cardDateRow{cardDateKind: cardDateKind{Kind: "atRisk"}, Risk: risk})
				}
			}
			data["CardDates"] = orderCardDates(dates, rawBoard)
			if b.WritableIn(r.Context(), s, u, "write", &c) {
				targetID, shown := c.ID, c.minicardListRequested
				switch c.Type {
				case "cardType-linkedCard":
					targetID = ""
					if id := docString(rawCard, "linkedId"); validID(id) {
						var target Card
						if s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "deletedAt": nil, "archived": bson.M{"$ne": true}}).Decode(&target) == nil {
							if sourceBoard, err := s.boardFor(r.Context(), target.BoardID, u); err == nil && sourceBoard.WritableIn(r.Context(), s, u, "write", &target) {
								s.fillCardsExtras(r.Context(), []*Card{&target})
								targetID, shown = target.ID, target.minicardListRequested
							}
						}
					}
				case "cardType-linkedBoard":
					targetID = ""
				}
				data["MinicardListPreferenceCard"], data["MinicardListPreferenceShown"] = targetID, shown
			}
			flowFields := s.siteMinicardFields(r.Context())
			showBlocked := boardFlag(rawBoard, "allowsBlockedOnCard", false) && boardFlag(flowFields, "blocked", true)
			showMoscow := boardFlag(rawBoard, "allowsMoscowOnCard", false) && boardFlag(flowFields, "moscow", true)
			showWSJF := boardFlag(rawBoard, "allowsWsjfOnCard", false) && boardFlag(flowFields, "wsjf", true)
			showClass := boardFlag(rawBoard, "allowsClassOfServiceOnCard", false) && boardFlag(flowFields, "classOfService", true)
			if showBlocked || showMoscow || showWSJF || showClass {
				if target, raw, source := s.flowCardSource(r.Context(), &c, rawCard, viewer); target != nil {
					flow := asM(raw["flow"])
					data["ShowCardBlocked"] = showBlocked
					data["ShowCardMoscow"] = showMoscow
					data["ShowCardClass"] = showClass
					data["CardClassChoices"] = classOfServiceChoices
					if value := docString(flow, "classOfService"); slices.Contains(classOfServiceChoices, value) {
						data["CardClass"] = value
					}
					data["ShowCardWSJF"] = showWSJF
					if showWSJF {
						fields := asM(flow["wsjf"])
						points := make(map[string]int, len(wsjfParts))
						for _, part := range wsjfParts {
							points[part.Key] = wsjfPoints(fields[part.Key])
						}
						data["CardWSJFParts"], data["CardWSJFScale"] = wsjfParts, wsjfScale
						data["CardWSJFPoints"], data["CardWSJFScore"] = points, minicardWSJF(fields)
					}
					data["MoscowChoices"] = moscowChoices
					if value := docString(flow, "moscow"); slices.Contains(moscowChoices, value) {
						data["CardMoscow"] = value
					}
					data["CanEditCardFlow"] = source.WritableIn(r.Context(), s, u, "write", target)
					data["CardBlocked"] = flow["blocked"] == true
					data["CardBlockedReason"] = docString(flow, "blockedReason")
					if stamp, ok := customFieldSummaryDate(flow["blockedAt"]); ok {
						data["CardBlockedSince"] = stamp.UTC().Format(time.RFC3339)
					}
				}
			}
			data["CardKind"] = docString(rawCard, "cardKind")
			data["RecurrenceInterval"] = docString(rawCard, "recurrenceInterval")
			data["CanSetCardKind"] = !c.Archived && c.Type != "cardType-linkedCard" && c.Type != "cardType-linkedBoard" &&
				b.WritableIn(r.Context(), s, u, "write", &c)
			data["ShowCardFlowtime"] = boardFlag(rawBoard, "allowsFlowtime", true)
			data["ShowCardPomodoro"] = boardFlag(rawBoard, "allowsPomodoro", true)
			data["CardPomodoro"] = pomodoroOf(rawCard)
			data["CanControlCardTimers"] = data["CanSetCardKind"]
			data["FlowInterruptions"] = intOf(rawCard["flowInterruptions"])
			if started, active := customFieldSummaryDate(rawCard["flowStartAt"]); active {
				data["FlowStarted"] = started.UTC().Format(time.RFC3339)
			}
			data["CardSides"] = s.sidesOfOpenedCard(r.Context(), b, &c, u)
			data["CanSetDates"] = s.canSetCardDates(r.Context(), b, u, &c)
			// cardFieldSectionDescription: shown to an editor always, to anyone
			// else when there is a description; its title and text as the
			// board allows (allowsDescriptionTitle, allowsDescriptionText).
			canDesc := s.canSetCardDates(r.Context(), b, u, &c)
			data["CanEditDescription"] = canDesc
			descriptionTitle := rawBoardAllows(rawBoard, "allowsDescriptionTitle")
			descriptionText := rawBoardAllows(rawBoard, "allowsDescriptionText")
			data["DescriptionTitle"] = descriptionTitle
			data["DescriptionText"] = descriptionText
			data["DescriptionShown"] = (descriptionTitle || descriptionText) && (canDesc || c.Description != "")
			// cardFieldSectionCustomFields: for whoever may change the card, on
			// a board that allows custom fields (canShowCustomFieldsOnCard).
			if c.Type == "cardType-linkedCard" {
				ctx := r.Context()
				id := docString(rawCard, "linkedId")
				if validID(id) {
					source := s.minicardDependencyCards(ctx, bson.A{id})[id]
					if source.ID != "" {
						sourceBoard, _ := s.boardFor(ctx, source.BoardID, u)
						if source.readable(sourceBoard, u) {
							var doc bson.M
							_ = s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(id), "boardId": eq(source.BoardID), "archived": bson.M{"$ne": true}, "deletedAt": nil}).Decode(&doc)
							fields, _ := s.cardCustomFields(ctx, sourceBoard, u, doc, dateFormat, false)
							for i := range fields {
								fields[i].Editable = false
							}
							data["CardFieldsShown"], data["CardFields"] = len(fields) > 0, fields
							data["LinkedReadOnlyFields"] = true
						}
					}
				}
			} else if b.WritableIn(r.Context(), s, u, "write", &c) && rawBoardAllows(rawBoard, "allowsCustomFields") {
				data["CardFieldsShown"] = true
				data["CardFields"], data["BoardFields"] = s.cardCustomFields(r.Context(), b, u, rawCard, dateFormat, true)
			}
			data["CardActivities"] = s.activityRows(r.Context(), b, bson.M{"boardId": b.ID, "cardId": c.ID}, lang, 100)
			data["CardMembersEnabled"] = boardFlag(rawBoard, "allowsMembers", true)
			data["CardAvatarNames"] = boardFlag(rawBoard, "showCardAvatarFullNames", siteDate.CardAvatarNames)
			data["CardMembers"], data["BoardMembers"] = s.cardMemberChoices(r.Context(), b, &c)
			data["CanEditCardMembers"] = data["CanEdit"]
			if c.Type == "cardType-linkedCard" {
				if target, _, source := s.flowCardSource(r.Context(), &c, rawCard, viewer); target != nil {
					data["CardMembers"], _ = s.cardMemberChoices(r.Context(), source, target)
					data["CanEditCardMembers"] = false
				}
			}
			if cls, ok := data["Checklists"].([]cardChecklist); ok {
				bm, _ := data["BoardMembers"].([]memberChoice)
				nameChecklistAssignees(cls, bm)
			}
			vote := s.cardVote(r.Context(), b, u, c.ID)
			if b.AdminOf(u.ID) && boardFlag(rawBoard, "allowsVote", true) {
				if vote == nil {
					vote = &voteView{CanSetup: true}
				}
				vote.CanEdit = true
			}
			data["Vote"] = vote
			data["Poker"] = s.cardPoker(r.Context(), b, u, c.ID, lang)
			data["People"] = s.cardPeople(r.Context(), b, u, &c)
			if c.Type == "cardType-linkedCard" {
				if target, sourceRaw, source := s.flowCardSource(r.Context(), &c, rawCard, viewer); target != nil {
					if boardFlag(rawBoard, "allowsStickers", true) {
						data["CardStickers"] = minicardStickersOf(sourceRaw["stickers"])
					}
					if boardFlag(rawBoard, "allowsLocation", true) {
						fillCardExtras(target, sourceRaw)
						data["CardLocations"] = target.Locations
					}
					data["CardLabels"] = cardLabels(source, target)
					data["CanEditCardLabels"] = data["CanModifyCard"] == true &&
						source.WritableIn(r.Context(), s, u, "write", target)
					data["CanCreateCardLabel"] = source.ID == b.ID && b.AdminOf(u.ID)
				}
			} else {
				data["CardLabels"] = cardLabels(b, &c)
				data["CanEditCardLabels"] = data["CanEdit"]
				data["CanCreateCardLabel"] = data["IsBoardAdmin"]
			}
			data["TargetBoards"] = s.targetBoards(r, u, b)
			data["Lists"], data["Swimlanes"] = s.boardPlaces(r, b.ID)
			data["LabelPalette"] = labelPalette
			data["WatchingCard"] = slices.Contains(s.cardWatchers(r.Context(), c.ID), u.ID)
			data["CanComment"] = s.canCommentIn(r.Context(), b, u, &c)
			if data["CanComment"] == true {
				members, _ := data["BoardMembers"].([]memberChoice)
				mentions := make([]map[string]string, 0, len(members))
				for _, member := range members {
					if !member.LoginDisabled {
						mentions = append(mentions, map[string]string{"u": member.Username, "f": member.Fullname})
					}
				}
				encoded, _ := json.Marshal(mentions)
				data["CommentMentions"] = string(encoded)
				var settings struct {
					Hints map[string]string `bson:"commentEditorHints"`
				}
				if s.db.Collection("settings").FindOne(r.Context(), bson.M{}, options.FindOne().
					SetProjection(bson.M{"commentEditorHints": 1})).Decode(&settings) == nil {
					base := strings.FieldsFunc(lang, func(r rune) bool { return r == '-' || r == '_' })
					hint := settings.Hints[lang]
					if hint == "" && len(base) > 0 {
						hint = settings.Hints[base[0]]
					}
					data["CommentEditorHint"] = orDefault(hint, settings.Hints["default"])
				}
			}
			data["CardSections"] = cardSectionsOf(data, rawBoard, lang)
		}
	}
	if data["Card"] == nil && u != nil && b.Writable(u, "write", nil) {
		var rawBoard bson.M
		if s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(b.ID)}).Decode(&rawBoard) == nil &&
			rawBoardAllows(rawBoard, "allowsCustomFields") {
			_, data["BoardFields"] = s.cardCustomFields(r.Context(), b, u, nil, dateFormat, true)
		}
	}
	s.render(w, r, "board", http.StatusOK, data)
}

// memberChoice is a board member in the card's members pop-over.
type memberChoice struct {
	ID, Username, Fullname, Avatar string
	Selected, LoginDisabled        bool
}

// cardMemberChoices are the card's members, and every active board member with
// whether they are one of them.
func (s *Server) cardMemberChoices(ctx context.Context, b *Board, c *Card) ([]memberChoice, []memberChoice) {
	var card, board []memberChoice
	for _, m := range b.Members {
		if !m.IsActive {
			continue
		}
		var u User
		if s.db.Collection("users").FindOne(ctx, bson.M{"_id": eq(m.UserID)}).Decode(&u) != nil {
			continue
		}
		ch := memberChoice{ID: u.ID, Username: u.Username, Fullname: u.Profile.Fullname, Selected: slices.Contains(c.Members, u.ID), LoginDisabled: u.LoginDisabled}
		avatar := avatarDisplayURL(u.Profile.AvatarURL)
		if strings.HasPrefix(avatar, "/cdn/storage/avatars/") || strings.HasPrefix(avatar, "/cfs/files/avatars/") {
			ch.Avatar = avatar
		}
		board = append(board, ch)
		if ch.Selected {
			card = append(card, ch)
		}
	}
	return card, board
}

// toggleCardMemberPage adds a board member to the card, or takes them off it.
func (s *Server) toggleCardMemberPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	var c Card
	id, who := r.PathValue("card"), r.PathValue("user")
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&c) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", &c) {
		http.Error(w, "your role on this board cannot change this card", http.StatusForbidden)
		return
	}
	update, kind := bson.M{"$pull": bson.M{"members": who}}, "unjoinMember"
	if !slices.Contains(c.Members, who) {
		if !validID(who) || !b.MemberOf(who) {
			http.Error(w, "only a member of the board can be a card member", http.StatusBadRequest)
			return
		}
		update, kind = bson.M{"$addToSet": bson.M{"members": who}}, "joinMember"
	}
	result, err := s.cardsUpdateOne(r.Context(), u.ID, bson.M{"_id": c.ID, "boardId": b.ID, "listId": c.ListID, "deletedAt": nil}, update)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if result.ModifiedCount > 0 {
		s.activity(r.Context(), u.ID, kind, bson.M{"boardId": b.ID, "cardId": c.ID, "memberId": who, "listId": c.ListID, "swimlaneId": c.SwimlaneID})
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

// voteView is a card's vote as the card details show it.
type voteView struct {
	Question, Deadline                         string
	Public, CanVote, CanSetup, CanEdit, Guests bool
	Positive, Negative                         int
	For, Against                               bool
	PositiveVoters, NegativeVoters             []string
}

// cardVote is the card's vote, nil when it has none. WeKan's showVotingButtons:
// a board member - or anybody, when the vote allows non-members - until it ends.
func (s *Server) cardVote(ctx context.Context, b *Board, u *User, cardID string) *voteView {
	var c struct {
		Vote *struct {
			Question             string     `bson:"question"`
			Public               bool       `bson:"public"`
			AllowNonBoardMembers bool       `bson:"allowNonBoardMembers"`
			Positive             []string   `bson:"positive"`
			Negative             []string   `bson:"negative"`
			End                  *time.Time `bson:"end"`
		} `bson:"vote"`
	}
	if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID)}).Decode(&c) != nil || c.Vote == nil || c.Vote.Question == "" {
		return nil
	}
	v := c.Vote
	expired := v.End != nil && v.End.Before(time.Now())
	deadline := ""
	if v.End != nil {
		deadline = v.End.UTC().Format(time.RFC3339Nano)
	}
	result := &voteView{Deadline: deadline, Question: v.Question, Public: v.Public, Guests: v.AllowNonBoardMembers, Positive: len(v.Positive), Negative: len(v.Negative),
		For: slices.Contains(v.Positive, u.ID), Against: slices.Contains(v.Negative, u.ID),
		CanVote: (b.MemberOf(u.ID) || v.AllowNonBoardMembers) && !expired}
	if v.Public && b.MemberOf(u.ID) {
		ids := bson.A{}
		for _, group := range [][]string{v.Positive, v.Negative} {
			for _, id := range group {
				ids = append(ids, id)
			}
		}
		names := map[string]string{}
		if len(ids) != 0 {
			for _, voter := range s.findDocs(ctx, "users", bson.M{"_id": dbIn(ids)},
				options.Find().SetProjection(bson.M{"username": 1})) {
				names[docString(voter, "_id")] = docString(voter, "username")
			}
		}
		for _, id := range v.Positive {
			if name := names[id]; name != "" {
				result.PositiveVoters = append(result.PositiveVoters, name)
			}
		}
		for _, id := range v.Negative {
			if name := names[id]; name != "" {
				result.NegativeVoters = append(result.NegativeVoters, name)
			}
		}
	}
	return result
}

// votePage is WeKan's cards.vote from a click: the other side, or no vote yet,
// votes for that side; one's own side again takes the vote back.
func (s *Server) votePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	id := r.PathValue("card")
	var c Card
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&c) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	v := s.cardVote(r.Context(), b, u, c.ID)
	if v == nil || !v.CanVote {
		http.Error(w, "this vote is not open to you", http.StatusForbidden)
		return
	}
	forIt := r.FormValue("vote") == "positive"
	update := bson.M{"$pull": bson.M{"vote.positive": u.ID, "vote.negative": u.ID}}
	if (!v.For && !v.Against) || (v.Against && forIt) || (v.For && !forIt) {
		add, pull := "vote.negative", "vote.positive"
		if forIt {
			add, pull = "vote.positive", "vote.negative"
		}
		update = bson.M{"$pull": bson.M{pull: u.ID}, "$addToSet": bson.M{add: u.ID}}
	}
	if _, err := s.cardsUpdateOne(r.Context(), u.ID, bson.M{"_id": c.ID}, update); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

// boardWatcher is one of a board's watchers: WeKan's complexWatchable.
type boardWatcher struct {
	UserID string `bson:"userId"`
	Level  string `bson:"level"`
}

var watchLevels = []string{"watching", "tracking", "muted"}

// watchLevel is u's level on the board; "muted" - WeKan's default - without one.
func (s *Server) watchLevel(ctx context.Context, boardID, userID string) string {
	var b struct {
		Watchers []boardWatcher `bson:"watchers"`
	}
	_ = s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(boardID)}).Decode(&b)
	for _, w := range b.Watchers {
		if w.UserID == userID {
			return w.Level
		}
	}
	return "muted"
}

// watchBoardPage sets u's level on a board they may see; muted, the default,
// takes their entry away. The list is written whole: the embedded FerretDB has
// no positional $ operator.
func (s *Server) watchBoardPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	level := r.FormValue("level")
	if !slices.Contains(watchLevels, level) {
		http.Error(w, "watching, tracking or muted", http.StatusBadRequest)
		return
	}
	var doc struct {
		Watchers []boardWatcher `bson:"watchers"`
	}
	_ = s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": b.ID}).Decode(&doc)
	list := []boardWatcher{}
	for _, x := range doc.Watchers {
		if x.UserID != u.ID {
			list = append(list, x)
		}
	}
	if level != "muted" {
		list = append(list, boardWatcher{UserID: u.ID, Level: level})
	}
	if _, err := s.db.Collection("boards").UpdateOne(r.Context(), bson.M{"_id": b.ID}, bson.M{"$set": bson.M{"watchers": list}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
}

func (s *Server) cardWatchers(ctx context.Context, cardID string) []string {
	var c struct {
		Watchers []string `bson:"watchers"`
	}
	_ = s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID)}).Decode(&c)
	return c.Watchers
}

// watchCardPage starts or stops u watching a card; an assigned-only member
// watches only their own cards (GHSA-r4gm-mjj9-g3x8), and trying another is
// recorded as WeKan does.
func (s *Server) watchCardPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	id := r.PathValue("card")
	var c Card
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&c) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if m := b.member(u.ID); m != nil && m.AssignedOnly() && !slices.Contains(c.Assignees, u.ID) {
		s.recordSecurity(r, securityEvent{Key: "authz.assigned", Action: "blocked", Source: "watch:card", UserID: u.ID,
			Detail: "Assigned-only member tried to watch a card not assigned to them."})
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	update := bson.M{"$addToSet": bson.M{"watchers": u.ID}}
	if slices.Contains(s.cardWatchers(r.Context(), c.ID), u.ID) {
		update = bson.M{"$pull": bson.M{"watchers": u.ID}}
	}
	if _, err := s.db.Collection("cards").UpdateOne(r.Context(), bson.M{"_id": c.ID}, update); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

// pokerFields are WeKan's Planning Poker cards, in the deck's order: the
// field, the class suffix and the translation key of each.
var pokerFields = [][3]string{{"one", "one", msg("poker-one")}, {"two", "two", msg("poker-two")}, {"three", "three", msg("poker-three")},
	{"five", "five", msg("poker-five")}, {"eight", "eight", msg("poker-eight")}, {"thirteen", "thirteen", msg("poker-thirteen")},
	{"twenty", "twenty", msg("poker-twenty")}, {"forty", "forty", msg("poker-forty")}, {"oneHundred", "one-hundred", msg("poker-oneHundred")},
	{"unsure", "unsure", msg("poker-unsure")}}

type pokerCard struct {
	Field, Class, Label string
	Voted               bool
	Count               int
	Voters              []string
}

type pokerView struct {
	Question                                        string
	Estimate, Winner, Deadline                      string
	CanVote, CanReplay, CanFinish, CanEnable, Ended bool
	AllowGuests, CanEditGuests                      bool
	Cards                                           []pokerCard
}

// cardPoker is the card's Planning Poker, nil when it has none or the board
// does not allow it (allowsPoker, on unless turned off). WeKan's
// showPlanningPokerButtons: a member, or anybody when it allows non-members,
// until it ends.
func (s *Server) cardPoker(ctx context.Context, b *Board, u *User, cardID, lang string) *pokerView {
	var board struct {
		AllowsPoker *bool `bson:"allowsPoker"`
	}
	_ = s.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&board)
	if board.AllowsPoker != nil && !*board.AllowsPoker {
		return nil
	}
	var c struct {
		Poker bson.M `bson:"poker"`
	}
	if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID)}).Decode(&c) != nil {
		return nil
	}
	q, _ := c.Poker["question"].(string)
	if c.Poker["question"] == true {
		q = tr(lang, "poker-question")
	}
	if q == "" {
		if b.AdminOf(u.ID) {
			return &pokerView{Question: tr(lang, "poker-question"), CanEnable: true}
		}
		return nil
	}
	expired := false
	if end, ok := c.Poker["end"].(bson.DateTime); ok && end.Time().Before(time.Now()) {
		expired = true
	}
	p := &pokerView{Question: q, Ended: expired, CanReplay: expired && b.AdminOf(u.ID), CanFinish: !expired && b.AdminOf(u.ID), CanVote: (b.MemberOf(u.ID) || c.Poker["allowNonBoardMembers"] == true) && !expired}
	if end, ok := c.Poker["end"].(bson.DateTime); ok {
		p.Deadline = end.Time().UTC().Format(time.RFC3339Nano)
	}
	p.CanEditGuests = c.Poker["question"] == true && b.AdminOf(u.ID)
	p.AllowGuests = c.Poker["allowNonBoardMembers"] == true
	p.Estimate = formatFieldNumber(c.Poker["estimation"])
	voters := map[string]string{}
	if expired && b.MemberOf(u.ID) {
		ids := bson.A{}
		for _, choice := range pokerFields {
			for _, id := range stringsOf(c.Poker[choice[0]]) {
				ids = append(ids, id)
			}
		}
		if len(ids) != 0 {
			for _, voter := range s.findDocs(ctx, "users", bson.M{"_id": dbIn(ids)},
				options.Find().SetProjection(bson.M{"username": 1})) {
				voters[docString(voter, "_id")] = docString(voter, "username")
			}
		}
	}
	for _, f := range pokerFields {
		ballots := stringsOf(c.Poker[f[0]])
		choice := pokerCard{Field: f[0], Class: f[1], Label: tr(lang, f[2]), Voted: slices.Contains(ballots, u.ID), Count: len(ballots)}
		for _, id := range ballots {
			if name := voters[id]; name != "" {
				choice.Voters = append(choice.Voters, name)
			}
		}
		p.Cards = append(p.Cards, choice)
	}

	if expired {
		best := 0
		for _, choice := range p.Cards {
			if choice.Count > best || (choice.Count == best && best > 0 && choice.Field != "unsure") {
				best, p.Winner = choice.Count, choice.Field
			}
		}
	}
	return p
}

// setPoker is WeKan's: u's choice is that card, and no other.
func (s *Server) setPoker(ctx context.Context, cardID, userID, state string) error {
	pull := bson.M{}
	for _, f := range pokerFields {
		if f[0] != state {
			pull["poker."+f[0]] = userID
		}
	}
	update := bson.M{"$pull": pull, "$set": bson.M{"modifiedAt": time.Now().UTC(), "dateLastActivity": time.Now().UTC()}}
	if slices.ContainsFunc(pokerFields, func(f [3]string) bool { return f[0] == state }) {
		update["$addToSet"] = bson.M{"poker." + state: userID}
	}
	_, err := s.cardsUpdateOne(ctx, userID, bson.M{"_id": eq(cardID)}, update)
	return err
}

func (s *Server) pokerPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	id := r.PathValue("card")
	var c Card
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&c) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if p := s.cardPoker(r.Context(), b, u, c.ID, "en"); p == nil || !p.CanVote {
		http.Error(w, "this Planning Poker is not open to you", http.StatusForbidden)
		return
	}
	if err := s.setPoker(r.Context(), c.ID, u.ID, r.FormValue("state")); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

// addCommentPage is the card details' comment form.
func (s *Server) addCommentPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	var c Card
	id := r.PathValue("card")
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&c) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if _, err := s.AddComment(r.Context(), b, u, &c, r.FormValue("comment")); err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errForbidden) {
			code = http.StatusForbidden
		}
		http.Error(w, err.Error(), code)
		return
	}
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

// editableBoard is the board when u's role may change it: add lists and cards.
func (s *Server) editableBoard(w http.ResponseWriter, r *http.Request, u *User) *Board {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return nil
	}
	if !b.Writable(u, "write", nil) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return nil
	}
	return b
}

func (s *Server) nextSort(ctx context.Context, coll string, filter bson.M) float64 {
	var last struct {
		Sort float64 `bson:"sort"`
	}
	err := s.db.Collection(coll).FindOne(ctx, filter, options.FindOne().SetSort(bson.D{{Key: "sort", Value: -1}})).Decode(&last)
	if err != nil {
		return 0
	}
	return last.Sort + 1
}

// AddList adds a list at the end of the board.
func (s *Server) AddList(ctx context.Context, b *Board, title string, lane ...string) (*List, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, errors.New("a list needs a title")
	}
	l := &List{ID: randomID(), SyncCredentialIncarnation: randomID(), Title: title, BoardID: b.ID, Type: "list",
		Sort: s.nextSort(ctx, "lists", bson.M{"boardId": b.ID})}
	if len(lane) != 0 {
		l.SwimlaneID = lane[0]
	}
	_, err := s.db.Collection("lists").InsertOne(ctx, l)
	return l, err
}

func (s *Server) addList(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.editableBoard(w, r, u)
	if b == nil {
		return
	}
	l, err := s.AddList(r.Context(), b, r.FormValue("title"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.activity(r.Context(), u.ID, "createList", bson.M{"boardId": b.ID, "listId": l.ID, "title": l.Title})
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
}

// AddCard adds a card at the end of a list in a swimlane.
func (s *Server) AddCard(ctx context.Context, b *Board, u *User, listID, swimlaneID, title string) (*Card, error) {
	return s.AddCardWith(ctx, b, u, listID, swimlaneID, title, nil)
}

// AddCardWith is AddCard with more of the card's fields - a due date, a sort -
// stored before its createCard activity, so the rules see the card whole.
func (s *Server) AddCardWith(ctx context.Context, b *Board, u *User, listID, swimlaneID, title string, extra bson.M) (*Card, error) {
	return s.insertCard(ctx, b, u, listID, swimlaneID, title, "cardType-card", "", extra)
}

func (s *Server) insertCard(ctx context.Context, b *Board, u *User, listID, swimlaneID, title, cardType, linkedID string, extra bson.M) (*Card, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, errors.New("a card needs a title")
	}
	for coll, id := range map[string]string{"lists": listID, "swimlanes": swimlaneID} {
		if !validID(id) {
			return nil, fmt.Errorf("no such %s on this board", strings.TrimSuffix(coll, "s"))
		}
		if n, _ := s.db.Collection(coll).CountDocuments(ctx, bson.M{"_id": eq(id), "boardId": b.ID}); n == 0 {
			return nil, fmt.Errorf("no such %s on this board", strings.TrimSuffix(coll, "s"))
		}
	}
	number, err := s.nextCardNumber(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	c := &Card{ID: randomID(), Title: title, BoardID: b.ID, ListID: listID, SwimlaneID: swimlaneID, UserID: u.ID,
		Members: []string{}, Assignees: []string{}, LabelIDs: []string{}, CardNumber: number,
		Type: cardType, LinkedID: linkedID, CreatedAt: time.Now().UTC(),
		Sort: s.nextSort(ctx, "cards", bson.M{"boardId": b.ID, "listId": eq(listID), "swimlaneId": eq(swimlaneID)})}
	c.ListEnteredAt = c.CreatedAt
	if sort, ok := extra["sort"].(float64); ok {
		c.Sort = sort
		extra = maps.Clone(extra)
		delete(extra, "sort")
	}
	if labels, ok := extra["labelIds"].([]string); ok {
		c.LabelIDs = labels
		extra = maps.Clone(extra)
		delete(extra, "labelIds")
	}
	if _, err := s.db.Collection("cards").InsertOne(ctx, c); err != nil {
		return nil, err
	}
	if len(extra) > 0 {
		if _, err := s.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": c.ID}, bson.M{"$set": extra}); err != nil {
			return nil, err
		}
	}
	s.activity(ctx, u.ID, "createCard", bson.M{"boardId": b.ID, "listId": listID, "swimlaneId": swimlaneID, "cardId": c.ID, // inserted, not a filter
		"cardTitle": c.Title, "listName": s.titleOfID(ctx, "lists", listID), "swimlaneName": s.titleOfID(ctx, "swimlanes", swimlaneID)})
	return c, nil
}

func tableReturnURL(b *Board, raw string) string {
	submitted, _ := url.ParseQuery(raw)
	query := url.Values{"view": {"table"}}
	for _, key := range []string{"text", "labels", "xlabels", "labelMode", "advanced", "last", "sort",
		"tableSearch", "tableSort", "tableDirection", "tablePage", "tableGroup"} {
		if values := submitted[key]; len(values) > 0 {
			query[key] = values
		}
	}
	return "/b/" + b.ID + "/" + b.Slug + "?" + query.Encode()
}

func (s *Server) addCard(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	b, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	// The list's rule for the user's role, else the board's: a list may grant
	// a role the board does not let write (#4527), or refuse one it does.
	if !s.canAddCardIn(ctx, b, r.FormValue("listId"), u) {
		if s.refuseInList(ctx, b, r.FormValue("listId"), u, "write", "page:add-card") {
			http.Error(w, "this list does not let your role add cards", http.StatusForbidden)
			return
		}
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	listID, laneID := r.FormValue("listId"), r.FormValue("swimlaneId")
	back := "/b/" + b.ID + "/" + b.Slug
	if r.FormValue("returnTable") == "1" {
		listFilter := bson.M{"_id": eq(listID), "boardId": b.ID, "archived": false, "deletedAt": nil}
		laneFilter := bson.M{"_id": eq(laneID), "boardId": b.ID, "archived": false, "deletedAt": nil}
		var list List
		listErr := s.db.Collection("lists").FindOne(ctx, listFilter).Decode(&list)
		laneErr := s.db.Collection("swimlanes").FindOne(ctx, laneFilter).Err()
		if listErr != nil || laneErr != nil || (!b.SharedListHeaders && list.SwimlaneID != "" && list.SwimlaneID != laneID) {
			http.Error(w, "choose an active list in the selected swimlane", http.StatusBadRequest)
			return
		}
		back = tableReturnURL(b, r.FormValue("tableQuery"))
	}
	titles := creationTitles(r.FormValue("title"), r.FormValue("titleMode") == "separate")
	if len(titles) == 0 {
		http.Error(w, "a card needs a title", http.StatusBadRequest)
		return
	}
	atTop := r.FormValue("position") == "top"
	top := s.topSort(ctx, b.ID, listID) - float64(len(titles)-1)
	for i, title := range titles {
		var extra bson.M
		if atTop {
			extra = bson.M{"sort": top + float64(i)}
		}
		var err error
		if u.Profile.TitleBracketLabel {
			var parsed, label string
			parsed, label, err = s.quickAddLabel(ctx, b, u, title)
			if label != "" {
				title = parsed
				if extra == nil {
					extra = bson.M{}
				}
				extra["labelIds"] = []string{label}
			}
		}
		if err == nil {
			_, err = s.AddCardWith(ctx, b, u, listID, laneID, title, extra)
		}
		if err != nil {
			if i > 0 {
				w.Header().Set("X-Weddy-Cards-Saved", strconv.Itoa(i))
				s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
				err = fmt.Errorf("%d cards saved before the error: %w", i, err)
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// Move is one card's new place.
type Move struct {
	CardID     string  `json:"cardId"`
	ListID     string  `json:"listId"`
	SwimlaneID string  `json:"swimlaneId"`
	Sort       float64 `json:"sort"`
	reason     *string
}

// MoveCards moves many cards at once - MultiDrag: every finger its own card - each
// only within the board and to a list and swimlane of it.
func (s *Server) MoveCards(ctx context.Context, b *Board, u *User, moves []Move) error {
	if len(moves) == 0 || len(moves) > 500 {
		return errors.New("1 to 500 moves")
	}
	for _, m := range moves {
		if !validID(m.CardID) {
			return fmt.Errorf("no card %q on this board", m.CardID)
		}
		for coll, id := range map[string]string{"lists": m.ListID, "swimlanes": m.SwimlaneID} {
			if !validID(id) {
				return fmt.Errorf("no such %s on this board", strings.TrimSuffix(coll, "s"))
			}
			if n, _ := s.db.Collection(coll).CountDocuments(ctx, bson.M{"_id": eq(id), "boardId": b.ID}); n == 0 {
				return fmt.Errorf("no such %s on this board", strings.TrimSuffix(coll, "s"))
			}
		}
		var old Card
		_ = s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(m.CardID), "boardId": b.ID}).Decode(&old)
		// The list it leaves and the list it goes to (list_permissions.go).
		if old.ID != "" && (s.refuseInList(ctx, b, old.ListID, u, "moveCard", "list-locked:move-out") ||
			old.ListID != m.ListID && s.refuseInList(ctx, b, m.ListID, u, "moveCard", "list-locked:move-into")) {
			return errForbidden
		}
		now := time.Now().UTC()
		set := bson.M{"listId": m.ListID, "swimlaneId": m.SwimlaneID, "sort": m.Sort, "modifiedAt": now}
		scope := bson.M{"_id": eq(m.CardID), "boardId": b.ID, "listId": old.ListID}
		if old.ListID != m.ListID {
			set["listEnteredAt"] = now
		}
		reason := ""
		if m.reason != nil {
			reason = *m.reason
			set["lastMoveReason"] = reason
		}
		res, err := s.cardsUpdateOne(ctx, u.ID, scope, bson.M{"$set": set})
		if err != nil {
			return err
		}
		if res.MatchedCount == 0 {
			return fmt.Errorf("no card %s on this board", m.CardID)
		}
		if old.ListID != m.ListID || old.SwimlaneID != m.SwimlaneID {
			s.activity(ctx, u.ID, "moveCard", bson.M{"boardId": b.ID, "cardId": old.ID, "cardTitle": old.Title,
				"oldListId": old.ListID, "listId": m.ListID, "listName": s.titleOfID(ctx, "lists", m.ListID),
				"oldSwimlaneId": old.SwimlaneID, "swimlaneId": m.SwimlaneID, "swimlaneName": s.titleOfID(ctx, "swimlanes", m.SwimlaneID),
				"moveReason": reason})
		}
	}
	return nil
}

// moveCards: the moveCard capability, which a Worker has too; an assigned-only
// member moves only the cards assigned to them.
func (s *Server) moveCards(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	var req struct {
		Moves []Move `json:"moves"`
		Drag  bool   `json:"drag"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Drag && !s.boardAllows(r.Context(), b.ID, "allowsCardDragging") {
		http.Error(w, "drag-disabled", http.StatusForbidden)
		return
	}
	for _, m := range req.Moves {
		var c Card
		if validID(m.CardID) {
			_ = s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(m.CardID), "boardId": b.ID}).Decode(&c)
		}
		if !b.WritableIn(r.Context(), s, u, "moveCard", &c) {
			http.Error(w, "your role on this board cannot move this card", http.StatusForbidden)
			return
		}
	}
	if err := s.MoveCards(r.Context(), b, u, req.Moves); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	w.WriteHeader(http.StatusNoContent)
}

// live streams "board-changed" to every open page of the board (Server-Sent
// Events); the page then reloads its board with Unpoly.
func (s *Server) live(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	// A ResponseController, not w.(http.Flusher): inside Caddy, w is Caddy's
	// wrapper, and the controller reaches the connection's Flush through it.
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	ch := s.hub.subscribe(b.ID)
	defer s.hub.unsubscribe(b.ID, ch)
	s.liveSince(r.Context(), b.ID, r.URL.Query().Get("v"), ch)
	if u != nil {
		s.liveAs(r.Context(), u.ID, r.URL.Query().Get("u"), r.URL.Query().Get("p"), ch)
	}
	fmt.Fprint(w, ": connected\n\n")
	if err := rc.Flush(); err != nil {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	linked := r.URL.Query().Get("l")
	movement := r.URL.Query().Get("m")
	linkedPoll := time.NewTicker(boardWatchEvery)
	defer linkedPoll.Stop()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	guestCanRead := func() bool {
		if u != nil {
			return true
		}
		_, err := s.boardFor(r.Context(), b.ID, nil)
		if errors.Is(err, mongo.ErrNoDocuments) {
			fmt.Fprint(w, "event: board-unavailable\ndata: unavailable\n\n")
			_ = rc.Flush()
		}
		return err == nil
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open || !guestCanRead() {
				return
			}
			// An event a page caused itself names that page (publishFrom), so
			// it can skip the echo of a change it already shows.
			name, from, _ := strings.Cut(ev, "\x00")
			data := b.ID
			if from != "" {
				data += " " + from
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
			rc.Flush()
		case <-linkedPoll.C:
			updated := s.linkedContextStamp(r.Context(), b.ID, u)
			movementChanged := false
			if movement != "" {
				if stamp := s.movementHistoryStamp(r.Context(), b.ID); stamp != "" && stamp != movement {
					movement, movementChanged = stamp, true
				}
			}
			if updated != linked || movementChanged {
				if !guestCanRead() {
					return
				}
				linked = updated
				fmt.Fprintf(w, "event: board-changed\ndata: %s\n\n", b.ID)
				if rc.Flush() != nil {
					return
				}
			}
		case <-ping.C:
			if !guestCanRead() {
				return
			}
			fmt.Fprint(w, ": ping\n\n")
			rc.Flush()
		}
	}
}

// hub sends a board's events to its open pages.
type hub struct {
	mu   sync.Mutex
	subs map[string]map[chan string]bool
	// seen is the board stamp each page shows - as drawn, or as the board
	// watch or Weddy's own last announcement left it; stamp reads one
	// (board_watch.go).
	seen  map[chan string]string
	stamp func(board string) string
	// owner is the signed-in user of each page's channel, and seenUsers the
	// profile stamp each such page shows (board_watch.go).
	owner     map[chan string]string
	seenUsers map[chan string]string
	// pageOf is each channel's page id (its X-Weddy-Live on method calls).
	pageOf map[chan string]string
}

func newHub() *hub {
	return &hub{subs: map[string]map[chan string]bool{}, seen: map[chan string]string{}, owner: map[chan string]string{}, seenUsers: map[chan string]string{}, pageOf: map[chan string]string{}}
}

func (h *hub) subscribe(board string) chan string {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan string, 8)
	if h.subs[board] == nil {
		h.subs[board] = map[chan string]bool{}
	}
	h.subs[board][ch] = true
	return ch
}

func (h *hub) unsubscribe(board string, ch chan string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.owner, ch)
	delete(h.seenUsers, ch)
	delete(h.pageOf, ch)
	delete(h.seen, ch)
	if h.subs[board][ch] {
		delete(h.subs[board], ch)
		close(ch)
	}
}

// publishFrom is publish, naming the page (its X-Weddy-Page header) whose
// own change it is: that page already shows it and skips the refresh.
func (h *hub) publishFrom(board, ev, page string) {
	if !validID(page) {
		h.publish(board, ev)
		return
	}
	h.publish(board, ev+"\x00"+page)
}

func (h *hub) publish(board, ev string) {
	// The board as Weddy's own change left it, for the board watch: read
	// before the lock, and only for a board somebody has open.
	h.mu.Lock()
	open := len(h.subs[board]) > 0
	h.mu.Unlock()
	if open && h.stamp != nil {
		if st := h.stamp(board); st != "" {
			h.mu.Lock()
			for ch := range h.subs[board] {
				h.seen[ch] = st // each page now reloads to it, or made it
			}
			h.mu.Unlock()
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[board] {
		select {
		case ch <- ev:
		default: // a slow page gets the next one; it reloads the whole board anyway
		}
	}
}

func (h *hub) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for board, chans := range h.subs {
		for ch := range chans {
			close(ch)
		}
		delete(h.subs, board)
	}
}

// cardPerson is the card's Requested By or Assigned By (cardDetails.jade): who,
// as free text, on a board that shows it.
type cardPerson struct {
	Field, Label, Icon, Value, Role string
	Editable                        bool
	Selected                        []cardPersonChoice
	Choices                         []memberChoice
}

type cardPersonChoice struct {
	memberChoice
	Role string
}

// cardPeopleTarget resolves the real card while enforcing access to its board.
func (s *Server) cardPeopleTarget(ctx context.Context, b *Board, u *User, c *Card, raw bson.M) (*Board, *Card, bson.M) {
	if raw == nil || raw["deletedAt"] != nil || c.Archived || b.Archived {
		return nil, nil, nil
	}
	if c.Type == "cardType-linkedCard" {
		id := docString(raw, "linkedId")
		if !validID(id) {
			return nil, nil, nil
		}
		raw = s.findDoc(ctx, "cards", bson.M{"_id": eq(id), "archived": false, "deletedAt": nil})
		var err error
		b, err = s.boardFor(ctx, docString(raw, "boardId"), u)
		if err != nil {
			return nil, nil, nil
		}
		c = &Card{}
		if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(id), "boardId": b.ID, "archived": false, "deletedAt": nil}).Decode(c) != nil {
			return nil, nil, nil
		}
	}
	if b.Archived || c.Archived || raw["deletedAt"] != nil || (c.Type != "" && c.Type != "cardType-card") ||
		(u != nil && assignedOnlyOn(b, u) && !slices.Contains(c.Assignees, u.ID)) {
		return nil, nil, nil
	}
	return b, c, raw
}

func (s *Server) canEditCardPeopleList(ctx context.Context, b *Board, u *User, c *Card, setting string) bool {
	if !b.Writable(u, "write", nil) {
		return false
	}
	m := b.member(u.ID)
	return (m == nil || !m.IsWorker) && !s.listRefuses(ctx, b, c.ListID, u.ID, "write") &&
		boardFlag(s.findDoc(ctx, "boards", bson.M{"_id": eq(b.ID)}), setting, true)
}

// cardPeopleFields are WeKan's two, each with the board setting that shows it.
var cardPeopleFields = []struct{ Field, Allows, Label, Icon string }{
	{"requestedBy", "allowsRequestedBy", msg("requested-by"), "fa-shopping-cart"},
	{"assignedBy", "allowsAssignedBy", msg("assigned-by"), "fa-user-plus"},
}

// cardPeople are the card's Requested By and Assigned By that its board
// shows - both by default - editable for whoever may change the card but a
// worker (WeKan's canModifyCard, unless isWorker).
func (s *Server) cardPeople(ctx context.Context, b *Board, u *User, c *Card) []cardPerson {
	var board, card bson.M
	_ = s.db.Collection("boards").FindOne(ctx, bson.M{"_id": b.ID}).Decode(&board)
	_ = s.db.Collection("cards").FindOne(ctx, bson.M{"_id": c.ID}).Decode(&card)
	m := b.member(u.ID)
	editable := b.Writable(u, "write", c) && (m == nil || !m.IsWorker) && !s.listRefuses(ctx, b, c.ListID, u.ID, "write")
	targetBoard, target, raw := s.cardPeopleTarget(ctx, b, u, c, card)
	var people []memberChoice
	if target != nil {
		_, people = s.cardMemberChoices(ctx, targetBoard, target)
	}
	var out []cardPerson
	for _, f := range cardPeopleFields {
		if board[f.Allows] == false {
			continue
		}
		v, _ := card[f.Field].(string)
		person := cardPerson{Field: f.Field, Label: f.Label, Icon: f.Icon, Value: v, Editable: editable}
		person.Role = "assigner"
		if f.Field == "requestedBy" {
			person.Role = "requester"
		}
		if target != nil {
			picked := minicardBoardPeople(targetBoard, raw[person.Role+"s"])
			canPick := s.canEditCardPeopleList(ctx, b, u, c, f.Allows) && s.canEditCardPeopleList(ctx, targetBoard, u, target, f.Allows)
			for _, member := range people {
				if member.LoginDisabled {
					continue
				}
				if slices.Contains(picked, member.ID) {
					member.Selected = canPick
					person.Selected = append(person.Selected, cardPersonChoice{memberChoice: member, Role: person.Role})
				} else if canPick {
					person.Choices = append(person.Choices, member)
				}
			}
		}
		out = append(out, person)
	}
	return out
}

// cardPeoplePage saves the card's Requested By or Assigned By.
func (s *Server) cardPeoplePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	id := r.PathValue("card")
	var c Card
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&c) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if s.refuseInList(r.Context(), b, c.ListID, u, "write", "page:card-people") {
		http.Error(w, "this list does not let your role change its cards", http.StatusForbidden)
		return
	}
	field, value := r.FormValue("field"), strings.TrimSpace(r.FormValue("value"))
	var arrayField, setting string
	switch field {
	case "requester-add", "requester-remove":
		arrayField, setting = "requesters", "allowsRequestedBy"
	case "assigner-add", "assigner-remove":
		arrayField, setting = "assigners", "allowsAssignedBy"
	}
	if arrayField != "" {
		ctx := r.Context()
		raw := s.findDoc(ctx, "cards", bson.M{"_id": eq(c.ID), "boardId": b.ID, "deletedAt": nil})
		targetBoard, target, _ := s.cardPeopleTarget(ctx, b, u, &c, raw)
		if target == nil || !s.canEditCardPeopleList(ctx, b, u, &c, setting) || !s.canEditCardPeopleList(ctx, targetBoard, u, target, setting) {
			http.Error(w, "this field is not yours to change", http.StatusForbidden)
			return
		}
		if !validID(value) {
			http.Error(w, "member not found", http.StatusNotFound)
			return
		}
		update := bson.M{"$pull": bson.M{arrayField: value}}
		if strings.HasSuffix(field, "-add") {
			user := s.findDoc(ctx, "users", bson.M{"_id": eq(value)})
			if !targetBoard.MemberOf(value) || user == nil || user["loginDisabled"] == true {
				http.Error(w, "only an active board member can be picked", http.StatusBadRequest)
				return
			}
			update = bson.M{"$addToSet": bson.M{arrayField: value}}
		}
		filter := bson.M{"_id": eq(target.ID), "boardId": eq(targetBoard.ID), "archived": false, "deletedAt": nil}
		result, err := s.cardsUpdateOne(ctx, u.ID, filter, update)
		if err != nil || result.MatchedCount != 1 {
			http.Error(w, "could not update card people list", http.StatusConflict)
			return
		}
		if result.ModifiedCount != 0 {
			s.hub.publishFrom(targetBoard.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		}
		http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
		return
	}
	var person *cardPerson
	for _, p := range s.cardPeople(r.Context(), b, u, &c) {
		if p.Field == field {
			person = &p
		}
	}
	if person == nil || !person.Editable || len(value) > 1000 {
		http.Error(w, "this field is not yours to change", http.StatusForbidden)
		return
	}
	if _, err := s.cardsUpdateOne(r.Context(), u.ID, bson.M{"_id": c.ID},
		bson.M{"$set": bson.M{person.Field: value, "modifiedAt": time.Now().UTC()}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

// addSwimlanePage is WeKan's swimlaneAddPopup: a swimlane below - or above -
// the chosen one, sorted between it and its neighbour; at the end without one.
func (s *Server) addSwimlanePage(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.editableBoard(w, r, u)
	if b == nil {
		return
	}
	titles := creationTitles(r.FormValue("title"), r.FormValue("titleMode") == "separate")
	if len(titles) == 0 || len(titles) > 100 || slices.ContainsFunc(titles, func(title string) bool {
		return len(title) > 1000 || strings.ContainsRune(title, 0)
	}) {
		http.Error(w, "Invalid swimlane titles", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	cur, err := s.db.Collection("swimlanes").Find(ctx, bson.M{"boardId": b.ID, "archived": false}, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var lanes []Swimlane
	if err := cur.All(ctx, &lanes); err != nil {
		http.Error(w, "Could not read swimlane order", http.StatusInternalServerError)
		return
	}
	at := len(lanes)
	if anchor := r.FormValue("after"); anchor != "" {
		at = slices.IndexFunc(lanes, func(l Swimlane) bool { return l.ID == anchor })
		if at < 0 {
			http.NotFound(w, r)
			return
		}
		if r.FormValue("placement") != "above" {
			at++
		}
	}
	start, step := 0.0, 1.0
	switch {
	case len(lanes) == 0:
	case at == 0:
		start = lanes[0].Sort - float64(len(titles))
	case at == len(lanes):
		start = lanes[at-1].Sort + 1
	default:
		step = (lanes[at].Sort - lanes[at-1].Sort) / float64(len(titles)+1)
		start = lanes[at-1].Sort + step
	}
	now := time.Now().UTC()
	docs := make([]bson.M, 0, len(titles))
	for i, title := range titles {
		docs = append(docs, bson.M{"_id": randomID(), "title": title, "boardId": b.ID,
			"archived": false, "type": "swimlane", "sort": start + float64(i)*step, "createdAt": now, "modifiedAt": now})
	}
	if _, err := s.db.Collection("swimlanes").InsertMany(ctx, docs); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for _, doc := range docs {
		s.activity(ctx, u.ID, "createSwimlane", bson.M{"boardId": b.ID, "swimlaneId": doc["_id"]})
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
}

// archiveCardPage is cardDetailsActionsPopup's Archive: the card archived by
// whoever may change it, and closed.
func (s *Server) archiveCardPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	id := r.PathValue("card")
	var c Card
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&c) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", &c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	if !c.Archived {
		now := time.Now().UTC()
		if _, err := s.cardsUpdateOne(r.Context(), u.ID, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{"archived": true, "archivedAt": now, "modifiedAt": now}}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.activity(r.Context(), u.ID, "archivedCard", bson.M{"boardId": b.ID, "cardId": c.ID, "listId": c.ListID, "swimlaneId": c.SwimlaneID, "cardTitle": c.Title})
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
}

// renameBoardPage is WeKan's boardChangeTitlePopup: a board admin sets the
// board's title and description.
func (s *Server) renameBoardPage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil || !b.AdminOf(u.ID) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	title, desc := strings.TrimSpace(r.FormValue("title")), strings.TrimSpace(r.FormValue("description"))
	if title == "" || len(title) > 1000 || len(desc) > 100000 {
		http.Error(w, "a board needs a title", http.StatusBadRequest)
		return
	}
	slug := slugify(title)
	if _, err := s.db.Collection("boards").UpdateOne(r.Context(), bson.M{"_id": b.ID}, bson.M{"$set": bson.M{
		"title": title, "description": desc, "slug": slug, "modifiedAt": time.Now().UTC()}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if title != b.Title {
		s.activity(r.Context(), u.ID, "changedBoardTitle", bson.M{"boardId": b.ID, "title": title})
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+slug, http.StatusSeeOther)
}

// archivedItem is one thing in the board's Archive.
type archivedItem struct {
	Kind, ID, Title string
	// Blocked: a card whose list is gone, or full at a hard WIP limit, is
	// restored into a list chosen from these (wip_limits.go).
	Blocked *restoreBlocked
}

// archivedItems are the board's archived cards, lists and swimlanes.
func (s *Server) archivedItems(r *http.Request, b *Board, lang string) []archivedItem {
	var out []archivedItem
	var targets []wipList
	targetsOnce := false
	lazyTargets := func() []wipList {
		if !targetsOnce {
			targets, targetsOnce = s.listsWithRoom(r.Context(), b.ID), true
		}
		return targets
	}
	for _, kind := range []string{"cards", "lists", "swimlanes"} {
		cur, err := s.db.Collection(kind).Find(r.Context(), bson.M{"boardId": b.ID, "archived": true},
			options.Find().SetProjection(bson.M{"title": 1, "listId": 1}).SetLimit(200))
		if err != nil {
			continue
		}
		var docs []bson.M
		_ = cur.All(r.Context(), &docs)
		for _, d := range docs {
			it := archivedItem{Kind: kind, ID: docString(d, "_id"), Title: docString(d, "title")}
			if kind == "cards" {
				it.Blocked = s.restoreBlockFor(r.Context(), b.ID, docString(d, "listId"), lang, lazyTargets)
			}
			out = append(out, it)
		}
	}
	return out
}

func (s *Server) restoredCardActivity(ctx context.Context, actorID, boardID, cardID string) {
	var card Card
	if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID), "boardId": eq(boardID)}).Decode(&card) == nil {
		s.activity(ctx, actorID, "restoredCard", bson.M{"boardId": boardID, "cardId": card.ID, // document, not a filter
			"listId": card.ListID, "swimlaneId": card.SwimlaneID, "cardTitle": card.Title})
	}
}

// restoreArchivedPage brings an archived card, list or swimlane back, for
// whoever may change the board.
func (s *Server) restoreArchivedPage(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.editableBoard(w, r, u)
	if b == nil {
		return
	}
	kind, id := r.FormValue("kind"), r.FormValue("id")
	if !slices.Contains([]string{"cards", "lists", "swimlanes"}, kind) || !validID(id) {
		http.Error(w, "nothing to restore", http.StatusBadRequest)
		return
	}
	if kind == "swimlanes" {
		s.swimlaneArchiveResponse(w, r, u, b, id, false)
		return
	}
	set := bson.M{"archived": false, "modifiedAt": time.Now().UTC()}
	if kind == "cards" {
		// #6772: a card goes back to its own list only when it has room;
		// else to the open list with room it was given.
		var c struct {
			ListID     string `bson:"listId"`
			SwimlaneID string `bson:"swimlaneId"`
		}
		if s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID, "archived": true}).Decode(&c) != nil {
			http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
			return
		}
		listID := c.ListID
		if to := r.FormValue("toList"); to != "" {
			listID = to
		}
		l, room := s.listHasRoom(r.Context(), b.ID, listID)
		if !room && r.FormValue("toList") == "" {
			// Its own list filled up since the page was drawn: the board
			// again, opening the card's "restore it to another list".
			http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"?restoreBlocked="+url.QueryEscape(id), http.StatusSeeOther)
			return
		}
		if !room {
			http.Error(w, "that list has reached its WIP limit", http.StatusConflict)
			return
		}
		if listID != c.ListID {
			set["listId"] = l.ID
			if l.Swimlane != "" {
				set["swimlaneId"] = l.Swimlane
			} else if s.db.Collection("swimlanes").FindOne(r.Context(), bson.M{"_id": eq(c.SwimlaneID), "boardId": b.ID, "archived": false}).Err() != nil {
				var sw struct {
					ID string `bson:"_id"`
				}
				if s.db.Collection("swimlanes").FindOne(r.Context(), bson.M{"boardId": b.ID, "archived": false},
					options.FindOne().SetSort(bson.D{{Key: "sort", Value: 1}})).Decode(&sw) == nil {
					set["swimlaneId"] = sw.ID
				}
			}
		}
	}
	scope := bson.M{"_id": eq(id), "boardId": b.ID, "archived": true}
	scope["deletedAt"] = nil
	update := bson.M{"$set": set, "$unset": bson.M{"archivedAt": ""}}
	entity := "list"
	if kind == "cards" {
		entity = "card"
	}
	res, err := s.entityUpdateOne(r.Context(), u.ID, entity, scope, update)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if res.ModifiedCount > 0 {
		switch kind {
		case "cards":
			s.restoredCardActivity(r.Context(), u.ID, b.ID, id)
		case "lists":
			s.activity(r.Context(), u.ID, "restoredList", bson.M{"boardId": b.ID, "listId": id}) // document, not a filter
		}
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug, http.StatusSeeOther)
}

// restoreAllArchivedCardsPage is the Archive's Restore all: every archived
// card that has room goes back to its list - counted as it goes, a restored
// card filling the list for the next - and the board says how many were left
// out (#6772).
func (s *Server) restoreAllArchivedCardsPage(w http.ResponseWriter, r *http.Request, u *User) {
	b := s.editableBoard(w, r, u)
	if b == nil {
		return
	}
	ctx := r.Context()
	cur, err := s.db.Collection("cards").Find(ctx, bson.M{"boardId": b.ID, "archived": true},
		options.Find().SetProjection(bson.M{"listId": 1}).SetSort(bson.D{{Key: "sort", Value: 1}}))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var cards []struct {
		ID     string `bson:"_id"`
		ListID string `bson:"listId"`
	}
	_ = cur.All(ctx, &cards)
	skipped := 0
	for _, c := range cards {
		if _, room := s.listHasRoom(ctx, b.ID, c.ListID); !room {
			skipped++
			continue
		}
		res, err := s.cardsUpdateOne(ctx, u.ID, bson.M{"_id": eq(c.ID), "boardId": b.ID, "archived": true},
			bson.M{"$set": bson.M{"archived": false, "modifiedAt": time.Now().UTC()}})
		if err == nil && res.ModifiedCount > 0 {
			s.restoredCardActivity(ctx, u.ID, b.ID, c.ID)
		}
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	to := "/b/" + b.ID + "/" + b.Slug
	if skipped > 0 {
		to += "?restoreSkipped=" + strconv.Itoa(skipped)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) cardColorPage(w http.ResponseWriter, r *http.Request, u *User) {
	ctx := r.Context()
	b, err := s.boardFor(ctx, r.PathValue("board"), u)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	id := r.PathValue("card")
	scope := bson.M{"_id": eq(id), "boardId": b.ID, "deletedAt": nil}
	var card Card
	var raw bson.M
	if !validID(id) || s.db.Collection("cards").FindOne(ctx, scope).Decode(&raw) != nil {
		http.NotFound(w, r)
		return
	}
	encoded, err := bson.Marshal(raw)
	if err != nil || bson.Unmarshal(encoded, &card) != nil {
		http.NotFound(w, r)
		return
	}
	if !b.WritableIn(ctx, s, u, "write", &card) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	color := r.FormValue("color")
	if r.FormValue("clear") == "1" {
		color = ""
	} else if r.FormValue("useCustom") == "1" {
		color = strings.ToLower(r.FormValue("customColor"))
		if !hexColor.MatchString(color) {
			http.Error(w, "invalid card color", http.StatusBadRequest)
			return
		}
	} else if !r.PostForm.Has("color") || (color != "" && !cardColors[color]) {
		http.Error(w, "invalid card color", http.StatusBadRequest)
		return
	}
	if color != docString(raw, "color") {
		if _, err := s.cardsUpdateOne(ctx, u.ID, scope, bson.M{"$set": bson.M{"color": color, "modifiedAt": time.Now().UTC()}}); err != nil {
			http.Error(w, "could not save card color", http.StatusInternalServerError)
			return
		}
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+id, http.StatusSeeOther)
}

// cardTitlePage saves the card's title, for whoever may change the card.
func (s *Server) cardTitlePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	id := r.PathValue("card")
	var c Card
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&c) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	if !b.WritableIn(r.Context(), s, u, "write", &c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	if !r.PostForm.Has("title") || len(title) > 10000 {
		http.Error(w, "invalid card title", http.StatusBadRequest)
		return
	}
	if c.Type == "cardType-linkedCard" {
		ctx := r.Context()
		var raw bson.M
		if err := s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(c.ID), "boardId": b.ID}).Decode(&raw); err != nil {
			http.NotFound(w, r)
			return
		}
		source, _, sourceBoard := s.flowCardSource(ctx, &c, raw, u)
		if source == nil || !sourceBoard.WritableIn(ctx, s, u, "write", source) {
			http.Error(w, "source card cannot be changed", http.StatusForbidden)
			return
		}
		if source.Title != title {
			filter := bson.M{"_id": eq(source.ID), "boardId": sourceBoard.ID, "deletedAt": nil, "archived": bson.M{"$ne": true}}
			result, err := s.cardsUpdateOne(ctx, u.ID, filter, bson.M{"$set": bson.M{"title": title, "modifiedAt": time.Now().UTC()}})
			if err != nil || result.MatchedCount != 1 {
				http.Error(w, "could not rename source card", http.StatusConflict)
				return
			}
			s.cardTextActivities(ctx, u, source, bson.M{"title": title})
			s.hub.publishFrom(sourceBoard.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
		}
	}
	if title != c.Title {
		if _, err := s.cardsUpdateOne(r.Context(), u.ID, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{"title": title, "modifiedAt": time.Now().UTC()}}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.cardTextActivities(r.Context(), u, &c, bson.M{"title": title})
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

// cardCompletePage is the minicard's "Mark as complete" (WeKan's
// setDueComplete): for whoever may change the card.
func (s *Server) cardCompletePage(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	id := r.PathValue("card")
	var c Card
	if !validID(id) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Decode(&c) != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !b.WritableIn(r.Context(), s, u, "write", &c) {
		http.Error(w, "your role on this board cannot change it", http.StatusForbidden)
		return
	}
	done := r.FormValue("complete") == "true"
	if done != c.DueComplete {
		if _, err := s.cardsUpdateOne(r.Context(), u.ID, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{"dueComplete": done, "modifiedAt": time.Now().UTC()}}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	w.WriteHeader(http.StatusNoContent)
}
