package web

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// WeKan's Meteor methods that the browser - WeKan's scripts and tests - calls
// with Meteor.call / Meteor.callAsync: POST /_methods/{name} with the
// arguments as a JSON array, answering the result, or {error, reason} as a
// Meteor.Error does. A method Weddy has not got answers 404, never a guess.
type methodFunc func(r *http.Request, u *User, args []json.RawMessage) (any, error)

// methodError is a Meteor.Error: its error code and reason.
type methodError struct{ Code, Reason string }

// collectionWrite is a Meteor collection's own client write method.
var collectionWrite = regexp.MustCompile(`^/[A-Za-z0-9_.-]+/(insert|update|remove|upsert)$`)

func (e *methodError) Error() string { return e.Code }

func (s *Server) methods() map[string]methodFunc {
	m := map[string]methodFunc{
		"cardTitleDraft":                    s.methodCardTitleDraft,
		"addWipLimitGroup":                  s.methodWipLimitGroup("add"),
		"updateWipLimitGroup":               s.methodWipLimitGroup("update"),
		"removeWipLimitGroup":               s.methodWipLimitGroup("remove"),
		"boardChartData":                    s.methodBoardChartData,
		"setBoardView":                      s.methodSetBoardView,
		"setLanguage":                       s.methodSetLanguage,
		"cards.unsetPokerEstimation":        s.methodUnsetPokerEstimation,
		"cards.setPokerEstimation":          s.methodSetPokerEstimation,
		"cards.setPokerQuestion":            s.methodSetPokerQuestion,
		"cards.setPokerEnd":                 s.methodSetVotingEnd("poker.end"),
		"cards.setVoteEnd":                  s.methodSetVotingEnd("vote.end"),
		"cards.unsetPokerEnd":               s.methodUnsetVoting("poker.end"),
		"cards.unsetVoteEnd":                s.methodUnsetVoting("vote.end"),
		"cards.unsetPoker":                  s.methodUnsetVoting("poker"),
		"cards.unsetVote":                   s.methodUnsetVoting("vote"),
		"cards.setVoteQuestion":             s.methodSetVoteQuestion,
		"cards.replayPoker":                 s.methodReplayPoker,
		"cards.pokerVote":                   s.methodPokerVote,
		"setListCollapsedState":             s.methodSetListCollapsedState,
		"applyListWidth":                    s.methodApplyListWidth,
		"applyListWidthToStorage":           s.methodApplyListWidthToStorage,
		"setFixedListWidthEnabled":          s.methodSetFixedListWidthEnabled,
		"setBoardAutoWidth":                 s.methodSetBoardAutoWidth,
		"setBoardDateFormat":                s.methodSetBoardDateFormat,
		"toggleShowWeekOfYear":              s.methodToggleShowWeekOfYear,
		"changeDateFormat":                  s.methodChangeDateFormat,
		"dismissBoardAnnouncement":          s.methodDismissBoardAnnouncement,
		"changeStartDayOfWeek":              s.methodChangeStartDayOfWeek,
		"changeLimitToShowCardsCount":       s.methodChangeListCountLimit,
		"changeCalendarSystem":              s.methodChangeCalendarSystem,
		"setPersonalAutoWidth":              s.methodSetPersonalAutoWidth,
		"setFixedListWidth":                 s.methodSetFixedListWidth,
		"applySwimlaneHeightToStorage":      s.methodApplySwimlaneHeight("applySwimlaneHeightToStorage"),
		"applySwimlaneHeight":               s.methodApplySwimlaneHeight("applySwimlaneHeight"),
		"setSwimlaneCollapsedState":         s.methodSetSwimlaneCollapsedState,
		"setCardCollapsedState":             s.methodSetCardCollapsedState,
		"setCollapsedCardSection":           s.methodSetCollapsedCardSection,
		"toggleBoardStar":                   s.methodToggleBoardStar,
		"/checklists/remove":                s.methodRemoveChecklist,
		"updateListSort":                    s.methodUpdateListSort,
		"/lists/update":                     s.methodUpdateList,
		"moveList":                          s.methodMoveList,
		"/card_comments/insert":             s.methodInsertComment,
		"sendInvitation":                    s.methodSendInvitation,
		"acceptInvite":                      s.methodAcceptInvite,
		"quitBoard":                         s.methodQuitBoard,
		"/users/update":                     s.methodUpdateUser,
		"setEmail":                          s.methodSetEmail,
		"setUsername":                       s.methodSetUsername,
		"searchAttachmentDocumentText":      s.methodSearchDocumentText,
		"rules.runButton":                   s.methodRunButton,
		"setNotificationDelivery":           s.methodSetNotificationDelivery,
		"lists.setRoleExceptions":           s.methodSetListExceptions,
		"botDispatch":                       s.methodBotDispatch,
		"botAnswer":                         s.methodBotAnswer,
		"botReply":                          s.methodBotReply,
		"botStop":                           s.methodBotStop,
		"/integrations/insert":              s.methodInsertIntegration,
		"/integrations/remove":              s.methodRemoveIntegration,
		"/integrations/update":              s.methodUpdateIntegration,
		"/customFields/update":              s.methodUpdateCustomField,
		"rules.createRule":                  s.methodCreateRule,
		"rules.deleteRule":                  s.methodDeleteRule,
		"rules.updateRule":                  s.methodUpdateRule,
		"rules.importWrikeWorkflow":         s.methodImportWrikeWorkflow,
		"createCardWithDueDate":             s.methodCreateCardWithDueDate,
		"rules.setEnabled":                  s.methodSetRuleEnabled,
		"toggleCardMaximized":               s.methodToggleCardMaximized,
		"setMobileMode":                     s.methodSetMobileMode,
		"setCardCollapsed":                  s.methodSetCardCollapsed,
		"setBoardDragging":                  s.methodSetBoardDragging,
		"setPassword":                       s.methodSetPassword,
		"setBoardSettingsColumn":            s.methodSetBoardSettingsColumn,
		"toggleTitleBracketLabel":           s.methodToggleTitleBracketLabel,
		"toggleKeepAddCardFormOpen":         s.methodToggleKeepAddCardFormOpen,
		"toggleRescueCardDescription":       s.methodToggleRescueCardDescription,
		"toggleChecklistDingSound":          s.methodToggleChecklistDingSound,
		"toggleHideFocusOutline":            s.methodToggleHideFocusOutline,
		"toggleDesktopDragHandles":          s.methodToggleDesktopDragHandles,
		"setCardDetailsWidth":               s.methodSetCardDetailsWidth,
		"toggleSubmitOnEnter":               s.methodToggleSubmitOnEnter,
		"toggleCustomFieldsGrid":            s.methodToggleCustomFieldsGrid,
		"api.attachment.delete":             s.methodAttachmentDelete,
		"createBoardFromCard":               s.methodCreateBoardFromCard,
		"archiveSelectedCards":              s.methodArchiveSelectedCards,
		"/cards/update":                     s.methodCardsUpdate,
		"/boards/update":                    s.methodBoardsUpdate,
		"setAllowEmailChange":               s.accountChangeMethod("accounts-allowEmailChange"),
		"setAllowUserNameChange":            s.accountChangeMethod("accounts-allowUserNameChange"),
		"/settings/update":                  s.methodSettingsUpdate,
		"/checklists/insert":                s.methodInsertChecklist,
		"_FilesCollectionStart_attachments": s.methodFilesStart,
		"_FilesCollectionWrite_attachments": s.methodFilesWrite,
		"_FilesCollectionAbort_attachments": s.methodFilesAbort,
		"setBoardTeams":                     s.methodSetBoardTeams,
		"createListAfter":                   s.methodCreateListAfter,
		"addSubtaskCard":                    s.methodAddSubtaskCard,
		"setSubtaskDone":                    s.methodSetSubtaskDone,
		"setBoardOrgs":                      s.methodSetBoardOrgs,
		"setBoardDomains":                   s.methodSetBoardDomains,
		"addBoardDomain":                    s.methodAddBoardDomain,
		"removeBoardDomain":                 s.methodRemoveBoardDomain,
		"watch":                             s.methodWatch,
		"currentBoardTemplates":            s.methodCurrentBoardTemplates,
		"ensureTemplatesBoard":              s.methodEnsureTemplatesBoard,
		"createBoardWithInitialSwimlanes":   s.methodCreateBoardWithInitialSwimlanes,
		"importBoard":                       s.methodImportBoard,
		"importScoped":                      s.methodImportScoped,
		"importReportForBoard":              s.methodImportReportForBoard,
		"outgoingWebhooks":                  s.methodOutgoingWebhooks,
		"/boards/remove":                    s.methodRemoveBoard,
		"archiveBoard":                      s.boardArchiveMethod(true),
		"restoreBoard":                      s.boardArchiveMethod(false),
		"copyBoard":                         s.methodCopyBoard,
		"copyCard":                          s.methodCopyCard,
		"repositoryLinkedCards":             s.methodRepositoryLinkedCards,
		"repositoryIssuePage":               s.methodRepositoryIssuePage,
		"hasListSyncCredential":             s.methodHasListSyncCredential,
		"apiImportList":                     s.methodImportTaskLists,
		"setListSyncSource":                 s.methodSetListSyncSource,
		"copyList":                          s.methodCopyList,
		"copySwimlane":                      s.methodCopySwimlane,
		"moveSwimlane":                      s.methodMoveSwimlane,
		"inviteUserToBoard":                 s.methodInviteUserToBoard,
		"searchUsers":                       s.methodSearchUsers,
		"moveBoardObjects":                  s.methodMoveBoardObjects,
		"structuralMoveOptions":             s.methodStructuralMoveOptions,
		"setShowLabelTextOverride":          s.methodSetShowLabelTextOverride,
		"shortPasswordLoginsPage":           s.methodShortPasswordLoginsPage,
		"webhooksReportPage":                s.methodWebhooksReportPage,
	}
	for k, v := range s.customFieldMethods() {
		m[k] = v
	}
	for k, v := range s.orgTeamMethods() {
		m[k] = v
	}
	for k, v := range s.orgTeamAdminMethods() {
		m[k] = v
	}
	for k, v := range s.activityRecoveryMethods() {
		m[k] = v
	}
	for k, v := range s.emailRecoveryMethods() {
		m[k] = v
	}
	for k, v := range s.wipMethods() {
		m[k] = v
	}
	for k, v := range s.importRecoveryMethods() {
		m[k] = v
	}
	for k, v := range s.checkpointMethods() {
		m[k] = v
	}
	for k, v := range s.scrumMethods() {
		m[k] = v
	}
	m["checklists.editItemsAsText"] = s.methodChecklistText
	for k, v := range s.historyMethods() {
		m[k] = v
	}
	return m
}

// publicMethods answer without a login: what the sign-up page needs to know
// before anybody has signed in, and nothing that reads a user's data.
func (s *Server) publicMethods() map[string]func(r *http.Request) (any, error) {
	return map[string]func(r *http.Request) (any, error){
		// server/lib/passwordPolicy.js: the policy the form checks against.
		"getPasswordPolicy": func(r *http.Request) (any, error) { return s.passwordPolicy(r.Context()), nil },
	}
}

// loggedOutError is the error a WeKan method throws when nobody is logged
// in, where it is not "not-authorized" - a caller tells the two apart
// (ImportBleed's spec does): models/import.js, server/models/users.js.
var loggedOutError = map[string]string{
	"importBoard":              "error-notAuthorized",
	"importScoped":             "error-notAuthorized",
	"setListCollapsedState":    "not-logged-in",
	"applyListWidth":           "not-logged-in",
	"setFixedListWidthEnabled": "not-logged-in",
	"setBoardAutoWidth":        "not-logged-in",
	"changeDateFormat":         "not-authorized",
	"dismissBoardAnnouncement": "not-logged-in",
	"changeStartDayOfWeek":     "not-authorized",
	"changeCalendarSystem":     "not-authorized",
	"setPersonalAutoWidth":     "not-logged-in",
	"setFixedListWidth":        "not-logged-in",
	"toggleBoardStar":          "not-logged-in",
}

func (s *Server) methodRoutes(m *http.ServeMux) {
	// Whether the page's session still signs it in - 204, or 401 when it has
	// ended elsewhere - for the page's own look (weddy.js); nothing else.
	m.HandleFunc("GET /_session", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if s.currentUser(r) == nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	m.HandleFunc("POST /_methods/{name}", func(w http.ResponseWriter, r *http.Request) {
		// The few methods a signed-out page asks, as WeKan's sign-up does.
		if fn := s.publicMethods()[r.PathValue("name")]; fn != nil {
			out, _ := fn(r)
			writeJSON(w, http.StatusOK, map[string]any{"result": out})
			return
		}
		u := s.currentUser(r)
		if u == nil {
			code := loggedOutError[r.PathValue("name")]
			if code == "" {
				code = "not-authorized"
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": code, "reason": "You must be logged in."})
			return
		}
		// JSON only: a form on another site cannot send it without a CORS
		// preflight, on top of the session cookie's SameSite=Lax.
		if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "415", "reason": "application/json only"})
			return
		}
		fn := s.methods()[r.PathValue("name")]
		if fn == nil && collectionWrite.MatchString(r.PathValue("name")) {
			// Meteor's answer to a client write of a restricted collection
			// with no allow rule: Weddy writes nothing through these, so every
			// one it has no method for is denied - never a 404 that says
			// whether the collection exists. What it tried is recorded when it
			// is an attack WeKan records (security_attempts.go).
			var denied []json.RawMessage
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&denied) == nil {
				s.noteDeniedCollectionWrite(r, u, r.PathValue("name"), denied)
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": 403, "reason": "Access denied"})
			return
		}
		if fn == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "404", "reason": "Method '" + r.PathValue("name") + "' not found"})
			return
		}
		var args []json.RawMessage
		r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
		if err := json.NewDecoder(r.Body).Decode(&args); err != nil && r.ContentLength > 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Match.Error", "reason": "the arguments are a JSON array"})
			return
		}
		if r.PathValue("name") == "repositoryIssuePage" {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		out, err := fn(r, u, args)
		if err != nil {
			var me *methodError
			if errors.As(err, &me) {
				// A numeric code is a number, as a collection's own 403 is in Meteor.
				var code any = me.Code
				if n, err := strconv.Atoi(me.Code); err == nil {
					code = n
				}
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": code, "reason": me.Reason})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "500", "reason": "Internal server error"})
			return
		}
		// A change the page made to its own user is on it already: that page's
		// profile baseline moves with it (board_watch.go), so the user watch
		// does not redraw it - the user's other pages are still told.
		if page := r.Header.Get("X-Weddy-Live"); validID(page) {
			s.pageSawItsUser(r.Context(), u.ID, page)
		}
		writeJSON(w, http.StatusOK, map[string]any{"result": out})
	})
}

// stringArg is argument i as text, or a Match.Error.
func stringArg(args []json.RawMessage, i int) (string, error) {
	var s string
	if i >= len(args) || json.Unmarshal(args[i], &s) != nil {
		return "", &methodError{"Match.Error", "Expected string"}
	}
	return s, nil
}

func (s *Server) methodSetPokerEstimation(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	cardID, err := stringArg(args, 0)
	var estimate *float64
	if err != nil || len(args) != 2 || json.Unmarshal(args[1], &estimate) != nil || estimate == nil {
		return nil, &methodError{"Match.Error", "Expected a card ID and numeric estimate"}
	}
	return s.savePokerEstimation(r, u, cardID, estimate)
}

func (s *Server) methodUnsetPokerEstimation(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	cardID, err := stringArg(args, 0)
	if err != nil || len(args) != 1 {
		return nil, &methodError{"Match.Error", "Expected a card ID"}
	}
	return s.savePokerEstimation(r, u, cardID, nil)
}

func (s *Server) savePokerEstimation(r *http.Request, u *User, cardID string, estimate *float64) (any, error) {
	now := time.Now().UTC()
	set := bson.M{"modifiedAt": now, "dateLastActivity": now}
	update := bson.M{"$set": set}
	if estimate == nil {
		update["$unset"] = bson.M{"poker.estimation": ""}
	} else {
		set["poker.estimation"] = *estimate
	}
	return s.saveCardVotingSettings(r, u, cardID, update)
}

func (s *Server) methodSetPokerQuestion(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	cardID, err := stringArg(args, 0)
	var enabled, guests *bool
	if err != nil || len(args) != 3 || json.Unmarshal(args[1], &enabled) != nil || enabled == nil ||
		json.Unmarshal(args[2], &guests) != nil || guests == nil {
		return nil, &methodError{"Match.Error", "Expected a card ID and two booleans"}
	}
	now := time.Now().UTC()
	return s.saveCardVotingSettings(r, u, cardID, bson.M{"$set": bson.M{
		"poker.question": *enabled, "poker.allowNonBoardMembers": *guests,
		"modifiedAt": now, "dateLastActivity": now,
	}})
}

func (s *Server) methodSetVoteQuestion(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	cardID, err := stringArg(args, 0)
	var question *string
	var public, guests *bool
	if err != nil || len(args) != 4 || json.Unmarshal(args[1], &question) != nil || question == nil ||
		strings.ContainsRune(*question, 0) || json.Unmarshal(args[2], &public) != nil || public == nil ||
		json.Unmarshal(args[3], &guests) != nil || guests == nil {
		return nil, &methodError{"Match.Error", "Expected a card ID, question and two booleans"}
	}
	now := time.Now().UTC()
	return s.saveCardVotingSettings(r, u, cardID, bson.M{"$set": bson.M{
		"vote.question": *question, "vote.public": *public, "vote.allowNonBoardMembers": *guests,
		"modifiedAt": now, "dateLastActivity": now,
	}})
}

func (s *Server) methodSetVotingEnd(field string) methodFunc {
	return func(r *http.Request, u *User, args []json.RawMessage) (any, error) {
		cardID, err := stringArg(args, 0)
		badDate := &methodError{"Match.Error", "Expected a card ID and date"}
		if err != nil || len(args) != 2 {
			return nil, badDate
		}
		raw := args[1]
		var wrapped map[string]json.RawMessage
		if json.Unmarshal(raw, &wrapped) == nil && len(wrapped) == 1 && wrapped["$date"] != nil {
			raw = wrapped["$date"]
		}
		var stamp string
		var millis int64
		var end time.Time
		if json.Unmarshal(raw, &stamp) == nil && stamp != "" {
			end, err = time.Parse(time.RFC3339Nano, stamp)
		} else if len(wrapped) == 1 && wrapped["$date"] != nil && string(raw) != "null" &&
			json.Unmarshal(raw, &millis) == nil && millis >= -62135596800000 && millis <= 253402300799999 {
			end = time.UnixMilli(millis)
		} else {
			return nil, badDate
		}
		end = end.UTC()
		if err != nil || end.Year() < 1 || end.Year() > 9999 {
			return nil, badDate
		}
		now := time.Now().UTC()
		return s.saveCardVotingSettings(r, u, cardID, bson.M{"$set": bson.M{
			field: end, "modifiedAt": now, "dateLastActivity": now,
		}})
	}
}

func (s *Server) methodReplayPoker(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	cardID, err := stringArg(args, 0)
	if err != nil || len(args) != 1 {
		return nil, &methodError{"Match.Error", "Expected a card ID"}
	}
	now := time.Now().UTC()
	set := bson.M{"modifiedAt": now, "dateLastActivity": now}
	for _, card := range pokerFields {
		set["poker."+card[0]] = bson.A{}
	}
	return s.saveCardVotingSettings(r, u, cardID, bson.M{
		"$set": set, "$unset": bson.M{"poker.end": ""},
	})
}

func (s *Server) methodUnsetVoting(field string) methodFunc {
	return func(r *http.Request, u *User, args []json.RawMessage) (any, error) {
		cardID, err := stringArg(args, 0)
		if err != nil || len(args) != 1 {
			return nil, &methodError{"Match.Error", "Expected a card ID"}
		}
		now := time.Now().UTC()
		return s.saveCardVotingSettings(r, u, cardID, bson.M{
			"$unset": bson.M{field: ""},
			"$set":   bson.M{"modifiedAt": now, "dateLastActivity": now},
		})
	}
}

func (s *Server) saveCardVotingSettings(r *http.Request, u *User, cardID string, update bson.M) (any, error) {
	ctx := r.Context()
	var card Card
	if !validID(cardID) || s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID)}).Decode(&card) != nil {
		return nil, &methodError{"not-found", "Card not found"}
	}
	board, err := s.boardFor(ctx, card.BoardID, u)
	if err != nil || !board.WritableIn(ctx, s, u, "write", &card) {
		return nil, &methodError{"not-authorized", "Access denied"}
	}
	result, err := s.cardsUpdateOne(ctx, u.ID, bson.M{"_id": eq(cardID), "boardId": eq(card.BoardID), "deletedAt": nil}, update)
	if err != nil {
		return nil, err
	}
	return result.ModifiedCount, nil
}

// methodPokerVote is WeKan's cards.pokerVote: a member - or anybody when the
// poker allows non-members - chooses one card of the deck.
func (s *Server) methodPokerVote(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	cardID, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	state, _ := stringArg(args, 1)
	var c Card
	if !validID(cardID) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(cardID)}).Decode(&c) != nil {
		return nil, &methodError{"not-found", "not-found"}
	}
	b, err := s.boardFor(r.Context(), c.BoardID, u)
	if err != nil {
		return nil, &methodError{"not-found", "not-found"}
	}
	if p := s.cardPoker(r.Context(), b, u, c.ID, "en"); p == nil || !p.CanVote {
		return nil, &methodError{"not-authorized", "not-authorized"}
	}
	return 1, s.setPoker(r.Context(), c.ID, u.ID, state)
}

func (s *Server) methodSetBoardView(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	view, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	var boardID string
	if len(args) > 2 || (len(args) == 2 && json.Unmarshal(args[1], &boardID) != nil) {
		return nil, &methodError{"invalid-arguments", "Expected a view and optional board ID"}
	}
	if !isKnownBoardView(view) {
		return nil, &methodError{"invalid-board-view", "Unknown board view"}
	}
	field := "profile.boardView"
	if boardID != "" {
		if s.refuseMapKeys(r, u, "setBoardView", boardID) || strings.ContainsRune(boardID, 0) {
			return nil, &methodError{"invalid-map-key", "Invalid board ID"}
		}
		field = "profile.boardViews." + boardID
	}
	_, err = s.db.Collection("users").UpdateOne(r.Context(), bson.M{"_id": eq(u.ID)}, bson.M{"$set": bson.M{field: view}})
	return nil, err
}

// methodSetLanguage is WeKan's setLanguage: one of WeKan's languages, kept in
// profile.language.
func (s *Server) methodSetLanguage(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	code, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	l := translations.lookup(code)
	if l == nil || !strings.EqualFold(langKey(l.Tag), langKey(code)) && !strings.EqualFold(langKey(l.Code), langKey(code)) {
		return nil, &methodError{"invalid-language", "no such language"}
	}
	_, err = s.db.Collection("users").UpdateOne(r.Context(), bson.M{"_id": eq(u.ID)}, bson.M{"$set": bson.M{"profile.language": l.Code}})
	return nil, err
}

// collapsedLists is the user's folded lists of the board, as WeKan's
// profile.collapsedLists[boardId]: "listId:swimlaneId" (or "listId") -> folded.
func (s *Server) collapsedLists(ctx context.Context, userID, boardID string) map[string]bool {
	var u struct {
		Profile struct {
			CollapsedLists map[string]map[string]bool `bson:"collapsedLists"`
		} `bson:"profile"`
	}
	_ = s.db.Collection("users").FindOne(ctx, bson.M{"_id": eq(userID)},
		options.FindOne().SetProjection(bson.M{"profile.collapsedLists": 1})).Decode(&u)
	return u.Profile.CollapsedLists[boardID]
}

// methodSetListCollapsedState is WeKan's setListCollapsedState: the user folds
// or unfolds a list - in one swimlane, "listId:swimlaneId" - in their own
// profile, on a board they can see. The keys are ids, so never a "$" or a "."
// that would make the path something else (WeKan's assertSafeMapKey).
func (s *Server) methodSetListCollapsedState(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	boardID, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	key, err := stringArg(args, 1)
	if err != nil {
		return nil, err
	}
	var collapsed bool
	if len(args) < 3 || json.Unmarshal(args[2], &collapsed) != nil {
		return nil, &methodError{"Match.Error", "Expected boolean"}
	}
	list, lane, inLane := strings.Cut(key, ":")
	// PrototypeBleed: these become keys of the user's collapsed lists map.
	if s.refuseMapKeys(r, u, "setListCollapsedState", boardID, list) || (inLane && s.refuseMapKeys(r, u, "setListCollapsedState", lane)) {
		return nil, &methodError{"invalid-map-key", "invalid-map-key"}
	}
	if !validID(boardID) || !validID(list) || (inLane && !validID(lane)) {
		return nil, &methodError{"Match.Error", "Expected ids"}
	}
	if _, err := s.boardFor(r.Context(), boardID, u); err != nil {
		return nil, &methodError{"not-found", "Board not found"}
	}
	path := "profile.collapsedLists." + boardID + "." + key
	if _, err := s.db.Collection("users").UpdateOne(r.Context(), bson.M{"_id": eq(u.ID)}, bson.M{"$set": bson.M{path: collapsed}}); err != nil {
		return nil, err
	}
	return nil, nil
}

// methodToggleBoardStar is WeKan's toggleBoardStar: the board becomes one of
// the user's favorites, or stops being one. A star is only given to a board
// the user can see; taking one away is always possible, a stale one too.
func (s *Server) methodToggleBoardStar(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	boardID, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	if !validID(boardID) {
		return nil, &methodError{"Match.Error", "Expected an id"}
	}
	update := bson.M{"$pull": bson.M{"profile.starredBoards": boardID}}
	if !slices.Contains(u.Profile.StarredBoards, boardID) {
		if _, err := s.boardFor(r.Context(), boardID, u); err != nil {
			return nil, &methodError{"not-found", "Board not found"}
		}
		update = bson.M{"$addToSet": bson.M{"profile.starredBoards": boardID}}
	}
	if _, err := s.db.Collection("users").UpdateOne(r.Context(), bson.M{"_id": eq(u.ID)}, update); err != nil {
		return nil, err
	}
	return nil, nil
}

// methodRemoveChecklist is WeKan's /checklists/remove, the collection's own
// method: a checklist, by its id only, removed by whoever may edit its card
// (server/permissions/checklists.js) - with its items, never anybody else's
// (#6816). It answers how many it removed, as a Meteor mutator does.
func (s *Server) methodRemoveChecklist(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	var sel struct {
		ID string `json:"_id"`
	}
	var keys map[string]json.RawMessage
	if len(args) < 1 || json.Unmarshal(args[0], &keys) != nil || len(keys) != 1 || json.Unmarshal(args[0], &sel) != nil || !validID(sel.ID) {
		return nil, &methodError{"403", "Not permitted. Untrusted code may only remove documents by ID."}
	}
	ctx := r.Context()
	var cl bson.M
	if s.db.Collection("checklists").FindOne(ctx, bson.M{"_id": eq(sel.ID)}).Decode(&cl) != nil {
		return 0, nil
	}
	var c Card
	var b Board
	if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(docString(cl, "cardId"))}).Decode(&c) != nil ||
		s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(c.BoardID)}).Decode(&b) != nil || !b.WritableIn(ctx, s, u, "write", &c) {
		return nil, &methodError{"403", "Access denied"}
	}
	res, err := s.deleteChecklist(ctx, u.ID, &c, cl)
	if err != nil {
		return nil, err
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return res.DeletedCount, nil
}

// listOnWritableBoard is the list by id, on a board the user may change
// (WeKan's allowIsBoardMemberWithWriteAccess), or the error to answer.
func (s *Server) listOnWritableBoard(r *http.Request, u *User, listID string, denied error) (*List, *Board, error) {
	var l List
	var b Board
	if !validID(listID) || s.db.Collection("lists").FindOne(r.Context(), bson.M{"_id": eq(listID)}).Decode(&l) != nil {
		return nil, nil, &methodError{"list-not-found", "List not found"}
	}
	if s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(l.BoardID)}).Decode(&b) != nil || !b.Writable(u, "write", nil) {
		return nil, nil, denied
	}
	return &l, &b, nil
}

// listSet checks a change of a list's sort or swimlane: a number, and a
// swimlane of the same board ("" for every swimlane).
func (s *Server) listSet(r *http.Request, b *Board, field string, raw json.RawMessage) (any, error) {
	switch field {
	case "sort":
		var n float64
		if json.Unmarshal(raw, &n) != nil {
			return nil, &methodError{"Match.Error", "sort is a number"}
		}
		return n, nil
	case "swimlaneId":
		var id string
		if json.Unmarshal(raw, &id) != nil || (id != "" && (!validID(id) ||
			s.db.Collection("swimlanes").FindOne(r.Context(), bson.M{"_id": eq(id), "boardId": b.ID}).Err() != nil)) {
			return nil, &methodError{"invalid-swimlane", "Invalid swimlane for this board"}
		}
		return id, nil
	case "title":
		var t string
		if json.Unmarshal(raw, &t) != nil || strings.TrimSpace(t) == "" || len(t) > 1000 {
			return nil, &methodError{"Match.Error", "title is text"}
		}
		return t, nil
	}
	if field == "roleExceptions" {
		s.recordListExceptionsCanary(r, nil)
	}
	return nil, &methodError{"invalid-field", "Field " + field + " is not allowed"}
}

// recordListExceptionsCanary: only lists.setRoleExceptions changes a list's
// exceptions; a direct write is an attempt to grant oneself access (WeKan's
// canary list.role-exceptions-direct), in Admin Panel / Problems.
func (s *Server) recordListExceptionsCanary(r *http.Request, u *User) {
	defer func() { _ = recover() }() // logging must never break the guard
	e := securityEvent{Key: "authz.canary", Action: "detected", Source: "canary:list.role-exceptions-direct",
		Detail: "A list's exceptions written directly instead of through lists.setRoleExceptions."}
	if u != nil {
		e.UserID = u.ID
	}
	s.recordSecurity(r, e)
}

// methodUpdateListSort is WeKan's updateListSort: a list's place - its sort,
// its swimlane - changed by whoever may change the board, for a list of that
// board only (#5462, #5997).
func (s *Server) methodUpdateListSort(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	listID, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	boardID, err := stringArg(args, 1)
	if err != nil {
		return nil, err
	}
	var data map[string]json.RawMessage
	if len(args) < 3 || json.Unmarshal(args[2], &data) != nil || data == nil {
		return nil, &methodError{"Match.Error", "Expected object"}
	}
	denied := &methodError{"permission-denied", "User does not have permission to modify this board"}
	l, b, err := s.listOnWritableBoard(r, u, listID, denied)
	if err != nil {
		return nil, err
	}
	if b.ID != boardID {
		return nil, &methodError{"permission-denied", "List does not belong to this board"}
	}
	set := bson.M{"modifiedAt": time.Now().UTC()}
	for field, raw := range data {
		if field == "updatedAt" || field == "modifiedAt" {
			continue // the server's own time
		}
		if field == "title" {
			return nil, &methodError{"invalid-field", "Field title is not allowed"}
		}
		v, err := s.listSet(r, b, field, raw)
		if err != nil {
			return nil, err
		}
		set[field] = v
	}
	if _, err := s.entityUpdateOne(r.Context(), u.ID, "list", bson.M{"_id": l.ID}, bson.M{"$set": set}); err != nil {
		return nil, err
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return nil, nil
}

// methodUpdateList is the lists collection's own /lists/update, as WeKan's
// allow and deny rules let it through (server/permissions/lists.js): by id,
// a $set of its title, sort or swimlane, by whoever may change its board -
// anybody else gets the 403 "Access denied" of #5462.
func (s *Server) methodUpdateList(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	var sel struct {
		ID string `json:"_id"`
	}
	var keys map[string]json.RawMessage
	if len(args) < 2 || json.Unmarshal(args[0], &keys) != nil || len(keys) != 1 || json.Unmarshal(args[0], &sel) != nil || !validID(sel.ID) {
		return nil, &methodError{"403", "Not permitted. Untrusted code may only update documents by ID."}
	}
	var mod map[string]map[string]json.RawMessage
	if json.Unmarshal(args[1], &mod) != nil || len(mod) != 1 || mod["$set"] == nil {
		return nil, &methodError{"403", "Access denied"}
	}
	// WeKan's Lists.deny: a list's exceptions are only lists.setRoleExceptions',
	// whoever writes them directly - an attempt, seen before anything else.
	if _, direct := mod["$set"]["roleExceptions"]; direct {
		s.recordListExceptionsCanary(r, u)
		return nil, &methodError{"403", "Access denied"}
	}
	l, b, err := s.listOnWritableBoard(r, u, sel.ID, &methodError{"403", "Access denied"})
	if err != nil {
		var me *methodError
		if errors.As(err, &me) && me.Code == "list-not-found" {
			return 0, nil
		}
		return nil, err
	}
	set := bson.M{"modifiedAt": time.Now().UTC()}
	for field, raw := range mod["$set"] {
		v, err := s.listSet(r, b, field, raw)
		if err != nil {
			return nil, &methodError{"403", "Access denied"}
		}
		set[field] = v
	}
	if _, err := s.entityUpdateOne(r.Context(), u.ID, "list", bson.M{"_id": l.ID}, bson.M{"$set": set}); err != nil {
		return nil, err
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return 1, nil
}

// optionalString is argument i as text, "" when it is null or missing, or a
// Match.Error for anything else.
func optionalString(args []json.RawMessage, i int) (string, error) {
	if i >= len(args) || string(args[i]) == "null" {
		return "", nil
	}
	return stringArg(args, i)
}

// methodMoveList is WeKan's moveList(listId, boardId, swimlaneId,
// neighborListId, position, title): the list to a board - its own or
// another - by whoever may change both (requireBoardMutation): anybody else,
// a comment-only member too, gets not-authorized. A swimlane is one of the
// destination board's, or "" for every swimlane.
func (s *Server) methodMoveList(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	var str [3]string
	for i := range str {
		v, err := stringArg(args, i)
		if err != nil {
			return nil, err
		}
		str[i] = v
	}
	listID, boardID, swimlaneID := str[0], str[1], str[2]
	var opt [3]string
	for i := range opt {
		v, err := optionalString(args, 3+i)
		if err != nil {
			return nil, err
		}
		opt[i] = v
	}
	ctx := r.Context()
	var raw bson.M
	if !validID(listID) || s.db.Collection("lists").FindOne(ctx, bson.M{"_id": eq(listID)}).Decode(&raw) != nil {
		return nil, &methodError{"list-not-found", "List not found"}
	}
	source, _ := raw["boardId"].(string)
	var b, to Board
	if s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(source)}).Decode(&b) != nil || !b.Writable(u, "write", nil) {
		return nil, &methodError{"not-authorized", "You cannot move this list."}
	}
	if !validID(boardID) || s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(boardID)}).Decode(&to) != nil {
		return nil, &methodError{"board-not-found", "Target board not found"}
	}
	if !to.Writable(u, "write", nil) {
		return nil, &methodError{"not-authorized", "You cannot move a list to this board."}
	}
	if swimlaneID != "" && (!validID(swimlaneID) || s.db.Collection("swimlanes").FindOne(ctx, bson.M{"_id": eq(swimlaneID), "boardId": to.ID}).Err() != nil) {
		return nil, &methodError{"swimlane-not-found", "That swimlane is not on the board the list is being moved to."}
	}
	req := &laneRequest{ToBoardID: to.ID, ToSwimlaneID: swimlaneID, Title: opt[2]}
	// Next to a neighbour list of the destination board, before or after it:
	// its 0-based place among the other lists there.
	if validID(opt[0]) {
		cur, err := s.db.Collection("lists").Find(ctx, bson.M{"boardId": to.ID, "archived": false}, options.Find().SetSort(bson.D{{Key: "sort", Value: 1}}))
		if err == nil {
			var lists []List
			_ = cur.All(ctx, &lists)
			lists = slices.DeleteFunc(lists, func(x List) bool { return x.ID == listID })
			if i := slices.IndexFunc(lists, func(x List) bool { return x.ID == opt[0] }); i >= 0 {
				pos := float64(i + 1)
				if opt[1] == "before" {
					pos = float64(i)
				}
				req.Position = &pos
			}
		}
	}
	if err := s.moveListTo(ctx, u, &b, &to, raw, req); err != nil {
		return nil, &methodError{"move-failed", err.msg}
	}
	return nil, nil
}

// methodInsertComment is the card_comments collection's own insert, as
// WeKan's deny and allow rules let it through (server/permissions/
// cardComments.js): a comment's text, on a card of the board it names - else
// CommentBoundaryBleed - by whoever may comment there, an assigned-only member
// only on a card assigned to them (AssignedBleed). Its author is always the
// caller. Anything else is the numeric 403 "Access denied".
func (s *Server) methodInsertComment(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	denied := &methodError{"403", "Access denied"}
	var doc map[string]json.RawMessage
	if len(args) < 1 || json.Unmarshal(args[0], &doc) != nil {
		return nil, &methodError{"Match.Error", "Expected object"}
	}
	for k := range doc {
		if k != "boardId" && k != "cardId" && k != "userId" && k != "text" {
			return nil, denied
		}
	}
	var boardID, cardID, text string
	_ = json.Unmarshal(doc["boardId"], &boardID)
	_ = json.Unmarshal(doc["cardId"], &cardID)
	_ = json.Unmarshal(doc["text"], &text)
	ctx := r.Context()
	var c Card
	if !validID(cardID) || !validID(boardID) || s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID)}).Decode(&c) != nil || c.BoardID != boardID {
		// As WeKan records it: no user, so the attempt never disables an account.
		s.recordSecurity(r, securityEvent{Key: "authz.comment-card", Action: "blocked", Source: "ddp:comment-insert",
			Detail: "Comment refused because its card does not belong to the requested board."})
		return nil, denied
	}
	var b Board
	if s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(boardID)}).Decode(&b) != nil {
		return nil, denied
	}
	if m := b.member(u.ID); m != nil && m.AssignedOnly() && !u.IsAdmin && !slices.Contains(c.Assignees, u.ID) {
		s.recordSecurity(r, securityEvent{Key: "authz.assigned", Action: "blocked", Source: "ddp:comment-insert", UserID: u.ID,
			Detail: "Assigned-only member commented on a card not assigned to them."})
		return nil, denied
	}
	id, err := s.AddComment(ctx, &b, u, &c, text)
	if err != nil {
		if errors.Is(err, errForbidden) {
			return nil, denied
		}
		return nil, &methodError{"Match.Error", err.Error()}
	}
	return id, nil
}

// methodSetUsername is WeKan's setUsername(username, userId).
func (s *Server) methodSetUsername(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	username, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	userID, err := stringArg(args, 1)
	if err != nil {
		return nil, err
	}
	return nil, s.setUsername(r.Context(), u, userID, username)
}

// methodSetEmail is WeKan's setEmail(email, userId).
func (s *Server) methodSetEmail(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	email, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	userID, err := stringArg(args, 1)
	if err != nil {
		return nil, err
	}
	return nil, s.setEmail(r.Context(), u, userID, email)
}

// methodToggleCardMaximized is WeKan's toggleCardMaximized: the user's own
// choice of opening a card full-screen, turned over.
func (s *Server) methodToggleCardMaximized(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	_, err := s.db.Collection("users").UpdateOne(r.Context(), bson.M{"_id": eq(u.ID)},
		bson.M{"$set": bson.M{"profile.cardMaximized": !u.Profile.CardMaximized}})
	return nil, err
}

// methodToggleCustomFieldsGrid is WeKan's toggleCustomFieldsGrid: the
// member's own profile.customFieldsGrid, flipped.
func (s *Server) methodToggleCustomFieldsGrid(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	_, err := s.db.Collection("users").UpdateOne(r.Context(), bson.M{"_id": eq(u.ID)},
		bson.M{"$set": bson.M{"profile.customFieldsGrid": !u.Profile.CustomFieldsGrid}})
	return nil, err
}

func (s *Server) methodToggleTitleBracketLabel(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	if len(args) != 0 {
		return nil, &methodError{"Match.Error", "Expected no arguments"}
	}
	on := !u.Profile.TitleBracketLabel
	return on, s.setProfileFields(r, u, bson.M{"profile.titleBracketLabel": on})
}

func (s *Server) methodToggleKeepAddCardFormOpen(r *http.Request, u *User, _ []json.RawMessage) (any, error) {
	on := !u.Profile.KeepAddCardFormOpen
	_, err := s.db.Collection("users").UpdateOne(r.Context(), bson.M{"_id": eq(u.ID)},
		bson.M{"$set": bson.M{"profile.keepAddCardFormOpen": on}})
	return on, err
}

func (s *Server) methodToggleRescueCardDescription(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	if len(args) != 0 {
		return nil, &methodError{"Match.Error", "Expected no arguments"}
	}
	on := !u.Profile.RescueCardDescription
	return on, s.setProfileFields(r, u, bson.M{"profile.rescueCardDescription": on})
}

func (s *Server) methodToggleChecklistDingSound(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	if len(args) != 0 {
		return nil, &methodError{"Match.Error", "Expected no arguments"}
	}
	on := !u.Profile.ChecklistDingSound
	return on, s.setProfileFields(r, u, bson.M{"profile.checklistDingSound": on})
}

func (s *Server) methodToggleHideFocusOutline(r *http.Request, u *User, _ []json.RawMessage) (any, error) {
	hide := !u.Profile.HideFocusOutline
	_, err := s.db.Collection("users").UpdateOne(r.Context(), bson.M{"_id": eq(u.ID)},
		bson.M{"$set": bson.M{"profile.hideFocusOutline": hide}})
	return hide, err
}

// methodToggleDesktopDragHandles switches the member's own drag handles.
func (s *Server) methodToggleDesktopDragHandles(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	on := !u.Profile.ShowDesktopDragHandles
	_, err := s.db.Collection("users").UpdateOne(r.Context(), bson.M{"_id": eq(u.ID)},
		bson.M{"$set": bson.M{"profile.showDesktopDragHandles": on}})
	return on, err
}

// methodToggleSubmitOnEnter is WeKan's toggleSubmitOnEnter: the user's own
// profile.submitOnEnter, flipped.
func (s *Server) methodToggleSubmitOnEnter(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	_, err := s.db.Collection("users").UpdateOne(r.Context(), bson.M{"_id": eq(u.ID)},
		bson.M{"$set": bson.M{"profile.submitOnEnter": !u.Profile.SubmitOnEnter}})
	return nil, err
}

// methodArchiveSelectedCards is WeKan's archiveSelectedCards(boardId, cardIds):
// a Multi-Selection to the Archive, by whoever may change the board - every
// card of the board and open, and, for an assigned-only member, every card
// assigned to them (GHSA-6xqf-jh8x-4wxc, UnassignedArchiveBleed). The whole
// selection is checked before the first card is archived.
func (s *Server) methodArchiveSelectedCards(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	boardID, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	var ids []string
	if len(args) < 2 || json.Unmarshal(args[1], &ids) != nil {
		return nil, &methodError{"Match.Error", "Expected [String]"}
	}
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	if len(ids) == 0 || len(ids) > 5000 {
		return nil, &methodError{"invalid-card-selection", "invalid-card-selection"}
	}
	ctx := r.Context()
	var b Board
	if !validID(boardID) || s.db.Collection("boards").FindOne(ctx, bson.M{"_id": eq(boardID)}).Decode(&b) != nil || !b.Can(u.ID, "write") {
		return nil, &methodError{"not-authorized", "not-authorized"}
	}
	in, ok := inIDs(ids)
	if !ok {
		return nil, &methodError{"invalid-card-selection", "invalid-card-selection"}
	}
	cur, err := s.db.Collection("cards").Find(ctx, bson.M{"_id": in, "boardId": b.ID, "archived": false})
	if err != nil {
		return nil, err
	}
	var cards []Card
	_ = cur.All(ctx, &cards)
	if len(cards) != len(ids) {
		return nil, &methodError{"invalid-card-selection", "invalid-card-selection"}
	}
	for i := range cards {
		if !b.WritableIn(ctx, s, u, "write", &cards[i]) {
			s.recordSecurity(r, securityEvent{Key: "authz.assigned-card-write", Action: "blocked", Source: "method:archiveSelectedCards", UserID: u.ID,
				Detail: "Assigned-only member changed a card not assigned to them."})
			return nil, &methodError{"not-authorized", "not-authorized"}
		}
	}
	now := time.Now().UTC()
	for _, c := range cards {
		if _, err := s.cardsUpdateOne(ctx, u.ID, bson.M{"_id": c.ID}, bson.M{"$set": bson.M{"archived": true, "archivedAt": now, "modifiedAt": now}}); err != nil {
			return nil, err
		}
		s.activity(ctx, u.ID, "archivedCard", bson.M{"boardId": b.ID, "cardId": c.ID, "listId": c.ListID, "swimlaneId": c.SwimlaneID, "cardTitle": c.Title})
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return map[string]int{"archived": len(cards)}, nil
}

// methodWatch is WeKan's watch(watchableType, id, level) for a list or a
// card: the user, who may read its board, watches it ('watching') or stops
// (null). Only their own watching changes.
func (s *Server) methodWatch(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	kind, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	id, err := stringArg(args, 1)
	if err != nil {
		return nil, err
	}
	var level *string
	if len(args) < 3 || json.Unmarshal(args[2], &level) != nil || (level != nil && *level != "watching") {
		return nil, &methodError{"Match.Error", "watching or null"}
	}
	coll := map[string]string{"list": "lists", "card": "cards"}[kind]
	if coll == "" {
		return nil, &methodError{"error-json-schema", "a list or a card"}
	}
	ctx := r.Context()
	var doc struct {
		BoardID string `bson:"boardId"`
	}
	if !validID(id) || s.db.Collection(coll).FindOne(ctx, bson.M{"_id": eq(id)}).Decode(&doc) != nil {
		return nil, &methodError{"error-" + kind + "-doesNotExist", "not found"}
	}
	if _, err := s.boardFor(ctx, doc.BoardID, u); err != nil {
		return nil, &methodError{"error-board-notAMember", "error-board-notAMember"}
	}
	update := bson.M{"$pull": bson.M{"watchers": u.ID}}
	if level != nil {
		update = bson.M{"$addToSet": bson.M{"watchers": u.ID}}
	}
	if _, err := s.db.Collection(coll).UpdateOne(ctx, bson.M{"_id": eq(id)}, update); err != nil {
		return nil, err
	}
	s.hub.publishFrom(doc.BoardID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return true, nil
}

func (s *Server) boardArchiveMethod(archive bool) methodFunc {
	return func(r *http.Request, u *User, args []json.RawMessage) (any, error) {
		id, err := stringArg(args, 0)
		if err != nil {
			return nil, err
		}
		boards := s.db.Collection("boards")
		filter := bson.M{"_id": eq(id)}
		if !u.IsAdmin {
			filter["members"] = bson.M{"$elemMatch": bson.M{"userId": eq(u.ID), "isAdmin": true, "isActive": true}}
		}
		now := time.Now().UTC()
		set := bson.M{"archived": archive, "modifiedAt": now}
		update := bson.M{"$set": set}
		if archive {
			set["archivedAt"] = now
		} else {
			update["$unset"] = bson.M{"archivedAt": ""}
		}
		result, err := boards.UpdateOne(r.Context(), filter, update)
		if err != nil {
			return nil, err
		}
		if result.MatchedCount == 0 {
			if errors.Is(boards.FindOne(r.Context(), bson.M{"_id": eq(id)}).Err(), mongo.ErrNoDocuments) {
				return nil, &methodError{"error-board-doesNotExist", "Board not found"}
			}
			return nil, &methodError{"error-board-notAdmin", "Board administration required"}
		}
		return true, nil
	}
}
