package abs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// absAccountUser is Audiobookshelf's User.toOldJSONForBrowser for a Silo
// account. The minimal form of the user list leaves out mediaProgress and
// bookmarks; latestSession is set only when the list asks for it.
type absAccountUser struct {
	ID                              string            `json:"id"`
	Username                        string            `json:"username"`
	Email                           *string           `json:"email"`
	Type                            string            `json:"type"`
	Token                           string            `json:"token"`
	MediaProgress                   *[]map[string]any `json:"mediaProgress,omitempty"`
	SeriesHideFromContinueListening []string          `json:"seriesHideFromContinueListening"`
	Bookmarks                       *[]absBookmark    `json:"bookmarks,omitempty"`
	IsActive                        bool              `json:"isActive"`
	IsLocked                        bool              `json:"isLocked"`
	LastSeen                        *int64            `json:"lastSeen"`
	CreatedAt                       int64             `json:"createdAt"`
	Permissions                     absPermissions    `json:"permissions"`
	LibrariesAccessible             []string          `json:"librariesAccessible"`
	ItemTagsSelected                []string          `json:"itemTagsSelected"`
	HasOpenIDLink                   bool              `json:"hasOpenIDLink"`
	LatestSession                   any               `json:"latestSession,omitempty"`
}

// jsonNull is an explicit JSON null for an omitempty field of type any.
var jsonNull = json.RawMessage("null")

// accountUser builds the user object of an account, which on this listener
// acts as its primary profile: progress, bookmarks, hidden series and
// library access are that profile's. full adds mediaProgress and bookmarks.
// Silo keeps no item tags and no OpenID link here, so those keep
// Audiobookshelf's defaults.
func (h *Handler) accountUser(ctx context.Context, acct AdminAccount, full bool) absAccountUser {
	return h.accountUserWithLibs(ctx, acct, full, nil, false)
}

func (h *Handler) accountUserWithLibs(ctx context.Context, acct AdminAccount, full bool, preloaded []AudiobookLibrary, havePreloaded bool) absAccountUser {
	a := acct.principal()
	scope := h.resolveUserScopeWithLibs(ctx, a, preloaded, havePreloaded)
	user := absAccountUser{
		ID:                              acct.ID,
		Username:                        acct.Username,
		Type:                            acct.absType(),
		SeriesHideFromContinueListening: h.seriesHiddenFromContinue(ctx, a),
		IsActive:                        acct.Enabled,
		CreatedAt:                       acct.CreatedAt.UnixMilli(),
		Permissions:                     h.userPermissions(ctx, a, Account{ActingAdmin: acct.Admin, Owner: acct.Owner}, scope),
		LibrariesAccessible:             scope.librariesAccessible(),
		ItemTagsSelected:                []string{},
	}
	if acct.Email != "" {
		user.Email = &acct.Email
	}
	if acct.LastSeen != nil {
		lastSeen := acct.LastSeen.UnixMilli()
		user.LastSeen = &lastSeen
	}
	if full {
		progress := []map[string]any{}
		if scope.known {
			if rows := h.userMediaProgress(ctx, a, scope.access); rows != nil {
				progress = rows
			}
		}
		bookmarks := h.userBookmarks(ctx, a, scope)
		user.MediaProgress, user.Bookmarks = &progress, &bookmarks
	}
	return user
}

// handleListUsers — GET /api/users (admin)
// UserController.findAll: every account, minimal, with ?include=latestSession
// adding each account's most recently updated listening session.
func (h *Handler) handleListUsers(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	accounts, err := h.deps.Admin.ListAccounts(r.Context())
	if err != nil {
		adminFailed(w, r, "list users", err)
		return
	}
	preloadedLibs, libsErr := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), emptyAccessFilter())
	havePreloaded := libsErr == nil
	if libsErr != nil {
		slog.WarnContext(r.Context(), "abs users: preload libraries failed", "component", "audiobooks", "err", libsErr)
	}
	includes := strings.Split(r.URL.Query().Get("include"), ",")
	for i := range includes {
		includes[i] = strings.TrimSpace(includes[i])
	}
	withLatest := slices.Contains(includes, "latestSession")
	baseURL := h.absBaseURL(r)
	users := make([]absAccountUser, 0, len(accounts))
	for _, acct := range accounts {
		user := h.accountUserWithLibs(r.Context(), acct, false, preloadedLibs, havePreloaded)
		if withLatest {
			user.LatestSession = h.latestSession(r.Context(), acct, baseURL)
		}
		users = append(users, user)
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

// latestSession is the account's most recently updated listening session,
// or null.
func (h *Handler) latestSession(ctx context.Context, acct AdminAccount, baseURL string) any {
	if h.deps.PlaybackSessionStore == nil {
		return jsonNull
	}
	a := acct.principal()
	sessions, _, err := h.deps.PlaybackSessionStore.ListListeningSessions(ctx, ListeningSessionQuery{UserID: a.UserID, ProfileID: a.ProfileID, Limit: 1})
	if err != nil {
		slog.WarnContext(ctx, "abs users: latest session unavailable", "component", "audiobooks", "user", acct.ID, "err", err)
		return jsonNull
	}
	if len(sessions) == 0 {
		return jsonNull
	}
	items := h.sessionItems(ctx, a, sessions)
	return sessionJSON(sessions[0], items[sessions[0].ContentID], baseURL)
}

// handleGetUser — GET /api/users/{id} (admin)
// UserController.findOne: the full user object, each mediaProgress entry
// with its book's displayTitle, coverPath and mediaUpdatedAt.
func (h *Handler) handleGetUser(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	acct, ok := h.adminTarget(w, r)
	if !ok {
		return
	}
	user := h.accountUser(r.Context(), acct, true)
	h.decorateProgress(r.Context(), acct, *user.MediaProgress, h.absBaseURL(r))
	writeJSON(w, http.StatusOK, user)
}

// decorateProgress adds the book fields findOne reports to progress rows.
func (h *Handler) decorateProgress(ctx context.Context, acct AdminAccount, rows []map[string]any, baseURL string) {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if id, ok := row["libraryItemId"].(string); ok {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	items, err := h.deps.MediaStore.GetAudiobooksByIDs(ctx, ids, emptyAccessFilter())
	if err != nil {
		slog.WarnContext(ctx, "abs users: progress books unavailable", "component", "audiobooks", "user", acct.ID, "err", err)
	}
	for _, row := range rows {
		id, _ := row["libraryItemId"].(string)
		item := items[id]
		if item == nil {
			continue
		}
		row["displayTitle"] = item.Title
		row["coverPath"] = baseURL + "/api/items/" + id + "/cover"
		row["mediaUpdatedAt"] = item.UpdatedAt.UTC().Format(absISOTime)
	}
}

// absISOTime is how a JavaScript Date serializes to JSON.
const absISOTime = "2006-01-02T15:04:05.000Z"

// adminTarget loads the account the {id} route parameter names, answering
// 404 when there is none.
func (h *Handler) adminTarget(w http.ResponseWriter, r *http.Request) (AdminAccount, bool) {
	acct, err := h.deps.Admin.GetAccount(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusNotFound)
		return AdminAccount{}, false
	}
	if err != nil {
		adminFailed(w, r, "get user", err)
		return AdminAccount{}, false
	}
	return acct, true
}

// readABSObjectBody reads a JSON object body as Express's JSON parser hands
// it to a controller; anything else is an empty object.
func readABSObjectBody(r *http.Request) map[string]json.RawMessage {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return map[string]json.RawMessage{}
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil || body == nil {
		return map[string]json.RawMessage{}
	}
	return body
}

// jsValue decodes a body member; ok is false when the member is absent
// (JavaScript's undefined).
func jsValue(raw json.RawMessage) (any, bool) {
	if raw == nil {
		return nil, false
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil, false
	}
	return v, true
}

// jsStringList returns a body member that is an array of strings; ok is
// false for anything else, which Audiobookshelf treats as not sent.
func jsStringList(raw json.RawMessage) ([]string, bool) {
	v, _ := jsValue(raw)
	list, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		s, ok := e.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// absPermissionKeys are the boolean permissions a user body may set
// (User.getDefaultPermissionsForUserType).
var absPermissionKeys = []string{"download", "update", "delete", "upload", "createEreader",
	"accessAllLibraries", "accessAllTags", "accessExplicitContent", "selectedTagsNotAccessible"}

// userPermissionsBody is the permissions object of a user body, its boolean
// members only, as Audiobookshelf skips the rest.
func userPermissionsBody(raw json.RawMessage) map[string]bool {
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil {
		return nil
	}
	out := map[string]bool{}
	for _, key := range absPermissionKeys {
		if v, ok := jsValue(members[key]); ok {
			if b, isBool := v.(bool); isBool {
				out[key] = b
			}
		}
	}
	return out
}

// listMember reads librariesAccessible or itemTagsSelected, which a user body
// carries at the top level or inside permissions.
func listMember(body map[string]json.RawMessage, key string) ([]string, bool) {
	if jsTruthy(body[key]) {
		return jsStringList(body[key])
	}
	var perms map[string]json.RawMessage
	if json.Unmarshal(body["permissions"], &perms) == nil && jsTruthy(perms[key]) {
		return jsStringList(perms[key])
	}
	return nil, false
}

// textTagsUnsupported refuses an item tag restriction, which Silo cannot
// enforce: it keeps no item tags.
const textTagsUnsupported = "Item tag permissions are not supported: accessAllTags must stay true and itemTagsSelected empty"

// tagRestriction reports whether a user body asks to restrict access by item
// tags.
func tagRestriction(perms map[string]bool, tags []string) bool {
	if all, ok := perms["accessAllTags"]; ok && !all {
		return true
	}
	return len(tags) > 0
}

// handleCreateUser — POST /api/users (admin)
// UserController.create on a Silo account with a default profile, as Silo's
// account administration creates one. type admin needs the server Owner,
// Silo's rule for granting the admin role; Audiobookshelf's guest type has no
// Silo counterpart. permissions.download sets the account's download
// permission; accessAllLibraries and librariesAccessible set which
// audiobook libraries it may open; update, delete, upload, createEreader and
// accessExplicitContent follow from the account type and its profile, as the
// user object reports them.
func (h *Handler) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	a, _, ok := h.requireAdmin(w, r, http.StatusForbidden)
	if !ok {
		return
	}
	body := readABSObjectBody(r)
	username, okName := jsString(body["username"])
	password, okPassword := jsString(body["password"])
	if !okName || !okPassword || username == "" || password == "" {
		writeABSText(w, http.StatusBadRequest, "Username and password are required")
		return
	}
	userType := absTypeUser
	if jsTruthy(body["type"]) {
		t, _ := jsString(body["type"])
		if !validUserType(t) {
			writeABSText(w, http.StatusBadRequest, "Invalid account type")
			return
		}
		userType = t
	}
	perms := userPermissionsBody(body["permissions"])
	tags, _ := listMember(body, "itemTagsSelected")
	if tagRestriction(perms, tags) {
		writeABSText(w, http.StatusBadRequest, textTagsUnsupported)
		return
	}
	in := NewAccount{Username: username, Password: password, Admin: userType == absTypeAdmin, Disabled: !jsTruthy(body["isActive"])}
	if email, ok := jsString(body["email"]); ok {
		in.Email = email
	}
	if download, ok := perms["download"]; ok {
		in.DownloadAllowed = &download
	}
	accessAll, sent := perms["accessAllLibraries"]
	if sent && !accessAll {
		libraries, _ := listMember(body, "librariesAccessible")
		libs, err := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), emptyAccessFilter())
		if err != nil {
			adminFailed(w, r, "create user libraries", err)
			return
		}
		selected := []int{}
		for _, lib := range libs {
			if lib.ID > 0 && slices.Contains(libraries, audiobookLibraryID(lib)) {
				selected = append(selected, int(lib.ID))
			}
		}
		slices.Sort(selected)
		in.LibraryIDs = selected
	}
	if h.accounts == nil {
		writeABSText(w, http.StatusInternalServerError, "Failed to save new user")
		return
	}
	id, err := h.accounts.CreateAccount(r.Context(), a.UserID, in)
	if err != nil {
		writeAccountError(w, r, "create user", err)
		return
	}
	acct, err := h.deps.Admin.GetAccount(r.Context(), id)
	if err != nil {
		adminFailed(w, r, "read new user", err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		User absAccountUser `json:"user"`
	}{h.accountUser(r.Context(), acct, true)})
}

// writeAccountError answers an AccountManager refusal as Audiobookshelf
// answers the closest refusal it has.
func writeAccountError(w http.ResponseWriter, r *http.Request, op string, err error) {
	var input AccountInputError
	switch {
	case errors.Is(err, ErrUsernameTaken):
		writeABSText(w, http.StatusBadRequest, "Username already taken")
	case errors.Is(err, ErrAccountTaken):
		writeABSText(w, http.StatusBadRequest, "Username or email already taken")
	case errors.Is(err, ErrAdminForbidden):
		writeABSStatus(w, http.StatusForbidden)
	case errors.Is(err, ErrNotFound):
		writeABSStatus(w, http.StatusNotFound)
	case errors.As(err, &input):
		writeABSText(w, http.StatusBadRequest, input.Error())
	default:
		adminFailed(w, r, op, err)
	}
}

// libraryChange maps an Audiobookshelf library permission onto a Silo
// account's library allowance. This listener shows audiobook libraries
// only, so the change touches only those: the account keeps the other
// libraries it may open, and gets every audiobook library (accessAll) or
// the listed ones that exist. The returned function takes the account's
// current allowance (nil: every library) and returns the new one and whether
// it differs.
func (h *Handler) libraryChange(ctx context.Context, accessAll bool, requested []string) (func([]int) ([]int, bool), error) {
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(ctx, emptyAccessFilter())
	if err != nil {
		return nil, err
	}
	all, err := h.deps.Admin.ListLibraryIDs(ctx)
	if err != nil {
		return nil, err
	}
	audio := map[int]bool{}
	if audioStore, ok := h.deps.Admin.(interface {
		ListAudiobookLibraryIDs(context.Context) ([]int, error)
	}); ok {
		audioIDs, aerr := audioStore.ListAudiobookLibraryIDs(ctx)
		if aerr != nil {
			return nil, aerr
		}
		for _, id := range audioIDs {
			if id > 0 {
				audio[id] = true
			}
		}
	}
	wanted := map[int]bool{}
	for _, lib := range libs {
		if lib.ID <= 0 {
			continue
		}
		audio[int(lib.ID)] = true
		if accessAll || slices.Contains(requested, audiobookLibraryID(lib)) {
			wanted[int(lib.ID)] = true
		}
	}
	return func(current []int) ([]int, bool) {
		if accessAll && current == nil {
			return nil, false
		}
		source := current
		if source == nil {
			source = all
		}
		preservedNonAudio := map[int]bool{}
		next := []int{}
		for _, id := range source {
			if !audio[id] && !preservedNonAudio[id] {
				preservedNonAudio[id] = true
				next = append(next, id)
			}
		}
		if accessAll {
			hasAllNonAudio := true
			for _, id := range all {
				if !audio[id] && !preservedNonAudio[id] {
					hasAllNonAudio = false
					break
				}
			}
			if hasAllNonAudio {
				return nil, true
			}
		}
		for id := range wanted {
			if !slices.Contains(next, id) {
				next = append(next, id)
			}
		}
		slices.Sort(next)
		if current != nil {
			sorted := slices.Clone(current)
			slices.Sort(sorted)
			if slices.Equal(sorted, next) {
				return current, false
			}
		}
		return next, true
	}, nil
}

// keysThatCannotBeUpdated are the user members PATCH refuses, in
// Audiobookshelf's order.
var keysThatCannotBeUpdated = []string{"id", "pash", "token", "extraData", keyBookmarks}

// handleUpdateUser — PATCH /api/users/{id} (admin)
// UserController.update under Silo's account rules: only the Owner changes
// another admin account or grants the admin role, and the Owner is never
// demoted, disabled or deleted. As in Audiobookshelf the root user's type
// cannot change, and only root may change root. Permissions map as in
// handleCreateUser; an item tag restriction is refused, as Silo has no tags.
func (h *Handler) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	a, caller, ok := h.requireAdmin(w, r, http.StatusForbidden)
	if !ok {
		return
	}
	target, ok := h.adminTarget(w, r)
	if !ok {
		return
	}
	if target.root() && !caller.root {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	body := readABSObjectBody(r)
	if target.root() {
		delete(body, "type")
	}
	if refusal := userUpdateRefusal(body); refusal != "" {
		writeABSText(w, http.StatusBadRequest, refusal)
		return
	}
	changes, changed, err := h.userChanges(r.Context(), target, body)
	if errors.Is(err, errTagRestriction) {
		writeABSText(w, http.StatusBadRequest, textTagsUnsupported)
		return
	}
	if err != nil {
		adminFailed(w, r, "update user libraries", err)
		return
	}
	if changed {
		if h.accounts == nil {
			adminFailed(w, r, "update user", errors.New("account administration unavailable"))
			return
		}
		if err := h.accounts.UpdateAccount(r.Context(), a.UserID, target.ID, changes); err != nil {
			writeAccountError(w, r, "update user", err)
			return
		}
		if target, ok = h.adminTarget(w, r); !ok {
			return
		}
	}
	writeJSON(w, http.StatusOK, userUpdated{Success: true, User: h.accountUser(r.Context(), target, true)})
}

// userUpdated is PATCH /api/users/{id}'s answer.
type userUpdated struct {
	Success bool           `json:"success"`
	User    absAccountUser `json:"user"`
}

// userUpdateRefusal is UserController.update's validation of a body, as the
// text of its 400; "" when the body passes.
func userUpdateRefusal(body map[string]json.RawMessage) string {
	for _, key := range keysThatCannotBeUpdated {
		if _, sent := body[key]; sent {
			return `Key "` + key + `" cannot be updated`
		}
	}
	if _, ok := jsString(body["email"]); jsTruthy(body["email"]) && !ok {
		return "Invalid email"
	}
	if _, ok := jsString(body["username"]); jsTruthy(body["username"]) && !ok {
		return "Invalid username"
	}
	if t, _ := jsString(body["type"]); jsTruthy(body["type"]) && !validUserType(t) {
		return "Invalid account type"
	}
	if v, _ := jsValue(body["permissions"]); jsTruthy(body["permissions"]) {
		if _, ok := v.(map[string]any); !ok {
			return "Invalid permissions"
		}
	}
	return ""
}

// validUserType reports whether t is an Audiobookshelf user type Silo
// accounts take. Silo has no counterpart of guest, and root is the Owner.
func validUserType(t string) bool { return t == absTypeAdmin || t == absTypeUser }

// errTagRestriction: a user body asks for an item tag restriction.
var errTagRestriction = errors.New("item tag restriction")

// userChanges maps a validated PATCH body onto account changes, leaving out
// what already holds.
func (h *Handler) userChanges(ctx context.Context, target AdminAccount, body map[string]json.RawMessage) (AccountChanges, bool, error) {
	var changes AccountChanges
	changed := false
	if username, _ := jsString(body["username"]); username != "" && username != target.Username {
		changes.Username, changed = &username, true
	}
	if password, _ := jsString(body["password"]); password != "" {
		changes.Password, changed = &password, true
	}
	if email, _ := jsString(body["email"]); email != "" && email != target.Email {
		changes.Email, changed = &email, true
	}
	if t, _ := jsString(body["type"]); t != "" && t != target.absType() {
		admin := t == absTypeAdmin
		changes.Admin, changed = &admin, true
	}
	if _, sent := body["isActive"]; sent {
		if active := jsTruthy(body["isActive"]); active != target.Enabled {
			changes.Enabled, changed = &active, true
		}
	}
	if v, _ := jsValue(body["permissions"]); v != nil {
		if _, ok := v.(map[string]any); ok {
			permsChanged, err := h.permissionChanges(ctx, target, body, &changes)
			if err != nil {
				return AccountChanges{}, false, err
			}
			changed = changed || permsChanged
		}
	}
	return changes, changed, nil
}

// permissionChanges maps a PATCH body's permissions object onto the
// account: download, and the audiobook libraries it may open. As in
// Audiobookshelf, library and tag lists apply only with a permissions
// object.
func (h *Handler) permissionChanges(ctx context.Context, target AdminAccount, body map[string]json.RawMessage, changes *AccountChanges) (bool, error) {
	perms := userPermissionsBody(body["permissions"])
	tags, _ := listMember(body, "itemTagsSelected")
	if tagRestriction(perms, tags) {
		return false, errTagRestriction
	}
	changed := false
	current := h.accountUser(ctx, target, false)
	if download, ok := perms["download"]; ok && download != current.Permissions.Download {
		changes.DownloadAllowed, changed = &download, true
	}
	accessAll, sent := perms["accessAllLibraries"]
	if !sent {
		accessAll = current.Permissions.AccessAllLibraries
	}
	libraries, listed := listMember(body, "librariesAccessible")
	if !listed {
		libraries = current.LibrariesAccessible
	}
	if accessAll == current.Permissions.AccessAllLibraries && (accessAll || sameStrings(libraries, current.LibrariesAccessible)) {
		return changed, nil
	}
	change, err := h.libraryChange(ctx, accessAll, libraries)
	if err != nil {
		return false, err
	}
	changes.Libraries = change
	return true, nil
}

// sameStrings reports whether a and b hold the same strings in any order.
func sameStrings(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

// handleDeleteUser — DELETE /api/users/{id} (admin)
// UserController.delete: deletes the Silo account, its profiles and
// everything stored for them. Never the caller's own account (400) or the
// server Owner (403); Silo's account rules refuse the rest they refuse, such
// as another admin for anyone but the Owner.
func (h *Handler) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	a, _, ok := h.requireAdmin(w, r, http.StatusForbidden)
	if !ok {
		return
	}
	target, ok := h.adminTarget(w, r)
	if !ok {
		return
	}
	if target.ID == a.UserID {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	if target.root() {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	if h.accounts == nil {
		adminFailed(w, r, "delete user", errors.New("account administration unavailable"))
		return
	}
	if err := h.accounts.DeleteAccount(r.Context(), a.UserID, target.ID); err != nil {
		writeAccountError(w, r, "delete user", err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Success bool `json:"success"`
	}{true})
}

// handleUnlinkOpenID — PATCH /api/users/{id}/openid-unlink (admin)
// No account is linked to an Audiobookshelf OpenID login here, so, as for an
// Audiobookshelf user without one, there is nothing to unlink. Silo's own
// external sign-in links are managed in Silo.
func (h *Handler) handleUnlinkOpenID(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	if _, ok := h.adminTarget(w, r); !ok {
		return
	}
	writeABSOK(w)
}

// onlineWindow is how recently an Audiobookshelf access token must have been
// used for its account to count as online. Token use is recorded at most
// every five minutes (absTokenTouchThrottle).
const onlineWindow = 10 * time.Minute

// onlineUser is User.toJSONForPublic with its connection count.
type onlineUser struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	Type        string `json:"type"`
	Session     any    `json:"session"`
	LastSeen    *int64 `json:"lastSeen"`
	CreatedAt   int64  `json:"createdAt"`
	Connections int    `json:"connections"`
}

// sessionForClientJSON is PlaybackSession.toJSONForClient without a library
// item.
type sessionForClientJSON struct {
	playbackSessionJSON
	AudioTracks []any `json:"audioTracks"`
	LibraryItem any   `json:"libraryItem"`
}

// handleOnlineUsers — GET /api/users/online (admin)
// UserController.getOnlineUsers. Audiobookshelf counts socket connections
// on its one server; Silo counts, on any replica, the accounts whose
// Audiobookshelf access tokens were used in the last onlineWindow, and lists
// every open /play session.
func (h *Handler) handleOnlineUsers(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	ctx := r.Context()
	online, err := h.deps.Admin.OnlineAccounts(ctx, time.Now().Add(-onlineWindow))
	if err != nil {
		adminFailed(w, r, "online users", err)
		return
	}
	open, err := h.deps.Admin.ListOpenSessions(ctx)
	if err != nil {
		adminFailed(w, r, "open sessions", err)
		return
	}
	accounts, err := h.deps.Admin.ListAccounts(ctx)
	if err != nil {
		adminFailed(w, r, "list users", err)
		return
	}
	baseURL := h.absBaseURL(r)
	items := h.adminSessionItems(ctx, open)
	users := []onlineUser{}
	for _, acct := range accounts {
		n := online[acct.ID]
		if n == 0 {
			continue
		}
		user := onlineUser{ID: acct.ID, Username: acct.Username, Type: acct.absType(), Session: jsonNull, CreatedAt: acct.CreatedAt.UnixMilli(), Connections: n}
		if acct.LastSeen != nil {
			lastSeen := acct.LastSeen.UnixMilli()
			user.LastSeen = &lastSeen
		}
		for _, s := range open {
			if s.UserID == acct.ID {
				user.Session = sessionForClientJSON{playbackSessionJSON: sessionJSON(s.ABSPlaybackSession, items[s.ContentID], baseURL), AudioTracks: []any{}, LibraryItem: nil}
				break
			}
		}
		users = append(users, user)
	}
	sessions := make([]playbackSessionJSON, 0, len(open))
	for _, s := range open {
		sessions = append(sessions, sessionJSON(s.ABSPlaybackSession, items[s.ContentID], baseURL))
	}
	writeJSON(w, http.StatusOK, struct {
		UsersOnline  []onlineUser          `json:"usersOnline"`
		OpenSessions []playbackSessionJSON `json:"openSessions"`
	}{users, sessions})
}

// userActivityTarget authorizes /users/{id}/listening-sessions and
// /listening-stats: an admin reads any account, anyone else only their own
// account while acting as it (its primary profile), since the account's
// activity here is its primary profile's. Others get 403, an unknown
// account 404.
func (h *Handler) userActivityTarget(w http.ResponseWriter, r *http.Request) (AdminAccount, bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return AdminAccount{}, false
	}
	caller, ok := h.adminCaller(w, r, a)
	if !ok {
		return AdminAccount{}, false
	}
	if !caller.admin && a.UserID != chi.URLParam(r, "id") {
		writeABSStatus(w, http.StatusForbidden)
		return AdminAccount{}, false
	}
	if h.deps.Admin == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return AdminAccount{}, false
	}
	target, ok := h.adminTarget(w, r)
	if !ok {
		return AdminAccount{}, false
	}
	if !caller.admin && a.ProfileID != target.PrimaryProfileID {
		writeABSStatus(w, http.StatusForbidden)
		return AdminAccount{}, false
	}
	return target, true
}

// handleUserListeningSessions — GET /api/users/{id}/listening-sessions
// UserController.getListeningSessions: the account's listening sessions,
// paged like /me/listening-sessions, each with its user.
func (h *Handler) handleUserListeningSessions(w http.ResponseWriter, r *http.Request) {
	target, ok := h.userActivityTarget(w, r)
	if !ok {
		return
	}
	itemsPerPage, page := readListeningPage(r)
	var sessions []ABSPlaybackSession
	total := 0
	a := target.principal()
	if h.deps.PlaybackSessionStore != nil {
		if offset, ok := pageOffset(page, itemsPerPage); ok {
			var err error
			sessions, total, err = h.deps.PlaybackSessionStore.ListListeningSessions(r.Context(), ListeningSessionQuery{
				UserID: a.UserID, ProfileID: a.ProfileID, Limit: itemsPerPage, Offset: offset,
			})
			if err != nil {
				adminFailed(w, r, "user listening sessions", err)
				return
			}
		}
	}
	items := h.sessionItems(r.Context(), a, sessions)
	baseURL := h.absBaseURL(r)
	out := make([]adminSessionJSON, 0, len(sessions))
	for _, s := range sessions {
		out = append(out, newAdminSessionJSON(sessionJSON(s, items[s.ContentID], baseURL), target.ID, target.Username))
	}
	writeJSON(w, http.StatusOK, adminSessionsPage{
		Total:        total,
		NumPages:     pageCount(total, itemsPerPage),
		Page:         page,
		ItemsPerPage: itemsPerPage,
		Sessions:     out,
	})
}

// handleUserListeningStats — GET /api/users/{id}/listening-stats
// UserController.getListeningStats: /me/listening-stats for the account.
func (h *Handler) handleUserListeningStats(w http.ResponseWriter, r *http.Request) {
	target, ok := h.userActivityTarget(w, r)
	if !ok {
		return
	}
	a := target.principal()
	var sessions []ABSPlaybackSession
	if h.deps.PlaybackSessionStore != nil {
		var err error
		sessions, _, err = h.deps.PlaybackSessionStore.ListListeningSessions(r.Context(), ListeningSessionQuery{UserID: a.UserID, ProfileID: a.ProfileID})
		if err != nil {
			adminFailed(w, r, "user listening stats", err)
			return
		}
	}
	items := h.sessionItems(r.Context(), a, sessions)
	writeJSON(w, http.StatusOK, listeningStats(sessions, items, h.absBaseURL(r), time.Now()))
}

// handleChangePassword — PATCH /api/me/password
// MeController.updatePassword: replaces the account password after checking
// the current one, under Silo's password policy, and signs the account out
// everywhere, this client included. Only the account itself may change it:
// its primary profile, signed in with a password (not an API key); a
// household member is refused as Audiobookshelf refuses a guest. Silo has
// no empty passwords, so root may not set one either. Shares the sign-in
// rate limit, as Audiobookshelf does.
func (h *Handler) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return
	}
	if !h.allowAuthAttempt(w, r) {
		return
	}
	if a.JTI == "" || h.deps.Admin == nil {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	acct, err := h.deps.Admin.GetAccount(r.Context(), a.UserID)
	if err != nil {
		adminFailed(w, r, "change password", err)
		return
	}
	if a.ProfileID != acct.PrimaryProfileID {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	if restricted, derr := h.demoRestricted(r.Context(), a.UserID); derr != nil || restricted {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	body := readABSObjectBody(r)
	current, currentOK := passwordMember(body["password"])
	next, nextOK := passwordMember(body["newPassword"])
	if !currentOK || !nextOK {
		writeABSText(w, http.StatusBadRequest, "Missing or invalid password or new password")
		return
	}
	if next == "" && !acct.root() {
		writeABSText(w, http.StatusBadRequest, "Invalid new password - Only root can have an empty password")
		return
	}
	if h.accounts == nil {
		adminFailed(w, r, "change password", errors.New("account administration unavailable"))
		return
	}
	err = h.accounts.ChangePassword(r.Context(), a.UserID, current, next)
	switch {
	case err == nil:
		writeABSOK(w)
	case errors.Is(err, ErrCurrentPassword):
		writeABSText(w, http.StatusBadRequest, "Invalid password")
	default:
		writeAccountError(w, r, "change password", err)
	}
}

// passwordMember reads password or newPassword, which must be a string or
// null.
func passwordMember(raw json.RawMessage) (string, bool) {
	v, ok := jsValue(raw)
	if !ok {
		return "", false
	}
	if v == nil {
		return "", true
	}
	s, isString := v.(string)
	return s, isString
}

// bookmarksBody is the {bookmarks} answer of the /me/bookmarks routes.
type bookmarksBody struct {
	Bookmarks []absBookmark `json:"bookmarks"`
}

// keyBookmarks is the user object member holding bookmarks.
const keyBookmarks = "bookmarks"

// handleMyBookmarks — GET /api/me/bookmarks
// MeController.getAllBookmarks.
func (h *Handler) handleMyBookmarks(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	bookmarks, err := h.accessibleBookmarks(r.Context(), a, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "list bookmarks", err)
		return
	}
	writeJSON(w, http.StatusOK, bookmarksBody{Bookmarks: bookmarks})
}

// handleMyItemBookmarks — GET /api/me/bookmarks/{libraryItemId}
// MeController.getBookmarksForLibraryItem: 404 when the book is unknown or
// outside the caller's access (avoiding an existence oracle on hidden books).
func (h *Handler) handleMyItemBookmarks(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	id := chi.URLParam(r, "libraryItemId")
	item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), id, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "item lookup", err)
		return
	}
	if item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	out := []absBookmark{}
	if h.deps.BookmarkStore != nil {
		rows, err := h.deps.BookmarkStore.ListForUser(r.Context(), a.UserID, a.ProfileID)
		if err != nil {
			absError(w, r, http.StatusInternalServerError, "list bookmarks", err)
			return
		}
		for _, b := range rows {
			if b.LibraryItemID == id {
				out = append(out, bookmarkToABS(b))
			}
		}
	}
	writeJSON(w, http.StatusOK, bookmarksBody{Bookmarks: out})
}
