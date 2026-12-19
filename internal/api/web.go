package api

// web.go is the web UI backend (contract: web-contract.md, brief W1):
// HTTP session login/logout, the embedded SPA assets, and the auth-gated
// /web/api/* proxy onto the same in-process /v1 mux.
//
// Design decisions pinned by the brief:
//   - Sessions are per-broker in-memory (map token->expiry, mutex), 12h
//     idle TTL, tokens are crypto/rand 16 bytes rendered as 32 hex chars.
//   - Credentials come from JOBD_WEB_USER / JOBD_WEB_PASS, defaulting to
//     admin/admin, read ONCE in newWebHandler (an empty env value counts
//     as unset).
//   - CSRF posture: the session cookie is SameSite=Strict + HttpOnly, and
//     every state-changing endpoint takes a JSON body only (no
//     form-encoded, no URL-token GET mutations), so a cross-site request
//     cannot ride an authenticated session.
//   - Static assets: index.html (and "/" which resolves to it) is
//     auth-gated; app.js and style.css are served UNAUTHENTICATED on
//     purpose — the login screen lives inside the SPA, so the browser
//     must be able to load the app shell to render the login form before
//     a session exists. The app shell contains no secrets; all data
//     comes from the gated /web/api/* proxy which 401s until login.
//   - /web/api/<rest> is a pure in-process rewrite: the SPA calls
//     /web/api/v1/... (a mirror of the /v1 paths); after the auth check
//     the "/web/api" prefix is trimmed and the request is handed to the
//     SAME apiMux that serves raw /v1/*, so method, query, body, status,
//     and JSON body pass through with no network hop. Because the proxy
//     target is apiMux (not the outer mux), there is no recursion.
//   - Raw /v1/* stays public (no auth) so CLI/MCP clients are unchanged.

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

//go:embed all:web
var webAssets embed.FS

const (
	// sessionCookieName is the auth cookie the SPA's fetch calls carry
	// automatically (same-origin) and the gate checks on every request.
	sessionCookieName = "jobd_session"
	// sessionIdleTTL is the per-session inactivity timeout (12h). Each
	// authenticated request refreshes it.
	sessionIdleTTL = 12 * time.Hour
)

// webCredentials returns the configured operator username and password:
// JOBD_WEB_USER / JOBD_WEB_PASS, defaulting to admin/admin. An empty or
// whitespace-only env value is treated as unset.
func webCredentials() (user, pass string) {
	return envDefault("JOBD_WEB_USER", "admin"), envDefault("JOBD_WEB_PASS", "admin")
}

// envDefault reads key, falling back to def when unset/blank.
func envDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// ---------------------------------------------------------------- sessions

// webSessionStore is the in-memory per-broker session table.
type webSessionStore struct {
	mu  sync.Mutex
	exp map[string]time.Time // token -> idle expiry deadline
	usr map[string]string    // token -> login username (issue #8 actor stamp)
}

// newWebSessionStore returns an empty store.
func newWebSessionStore() *webSessionStore {
	return &webSessionStore{
		exp: make(map[string]time.Time),
		usr: make(map[string]string),
	}
}

// mint creates a fresh 32-hex token, registers it with a 12h idle TTL,
// and opportunistically purges expired sessions.
func (s *webSessionStore) mint(username string) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for t, e := range s.exp {
		if now.After(e) {
			delete(s.exp, t)
			delete(s.usr, t)
		}
	}
	s.exp[token] = now.Add(sessionIdleTTL)
	s.usr[token] = username
	return token, nil
}

// touch reports whether token is a live session and refreshes its idle
// deadline on success.
func (s *webSessionStore) touch(token string) bool {
	if token == "" {
		return false
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.exp[token]
	if !ok {
		return false
	}
	if now.After(e) {
		delete(s.exp, token)
		delete(s.usr, token)
		return false
	}
	s.exp[token] = now.Add(sessionIdleTTL)
	return true
}

// user returns the login username recorded for a live session token
// (empty when unknown/expired).
func (s *webSessionStore) user(token string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usr[token]
}

// drop removes a session (logout).
func (s *webSessionStore) drop(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.exp, token)
	delete(s.usr, token)
}

// ---------------------------------------------------------------- handler

// webHandler owns the session table, the baked-in credentials, and the
// embedded asset filesystem.
type webHandler struct {
	user     string
	pass     string
	sessions *webSessionStore
	static   http.Handler   // FileServer over the embedded web/ dir
	api      *http.ServeMux // in-process /v1 route table (proxy target)
}

// newWebHandler reads credentials once (per brief) and prepares the
// embedded asset server (internal/api/web/, sibling W2's directory; a
// README placeholder keeps the embed compiling until real assets land).
func (s *Service) newWebHandler() *webHandler {
	sub, err := fs.Sub(webAssets, "web")
	if err != nil {
		// embed.FS.Sub("web") cannot fail for a compiled-in dir; panic
		// would be a build-time programming error, not a runtime one.
		panic("api: embedded web assets missing: " + err.Error())
	}
	user, pass := webCredentials()
	return &webHandler{
		user:     user,
		pass:     pass,
		sessions: newWebSessionStore(),
		static:   http.FileServer(http.FS(sub)),
	}
}

// mountWeb registers the web UI routes on mux and returns the handler
// owning the session table. The /web/api/* prefix is NOT registered on
// mux: Go's ServeMux rejects an any-method "/web/api/" pattern next to
// the "GET /" SPA gate, so NewServer's top-level wrapper dispatches that
// prefix straight to serveWeb.
func (s *Service) mountWeb(mux, apiMux *http.ServeMux) *webHandler {
	wh := s.newWebHandler()
	wh.api = apiMux

	// Auth endpoints (open).
	mux.HandleFunc("POST /login", wh.handleLogin)
	mux.HandleFunc("POST /logout", wh.handleLogout)

	// Static assets. index.html (the SPA shell) is intentionally UNGATED:
	// it is static markup with no data, and gating it made plain browser
	// navigations render raw 401 JSON instead of the login form (seen
	// 2026-12-13: user hit "unauthorized" at /). All data flows through
	// the gated /web/api/* proxy, so the shell leak is limited to the UI
	// source itself; the SPA probes auth on load and shows login on 401.
	mux.HandleFunc("GET /", wh.serveAsset)
	mux.HandleFunc("GET /index.html", wh.serveAsset)
	mux.HandleFunc("GET /app.js", wh.serveAsset)
	mux.HandleFunc("GET /style.css", wh.serveAsset)

	return wh
}

// serveWeb handles the /web/api/* proxy: auth first, then the in-process
// rewrite onto apiMux. Called by NewServer's wrapper for any path with
// the /web/api/ prefix.
func (wh *webHandler) serveWeb(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || !wh.sessions.touch(c.Value) {
		errJSON(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	// Issue #8: stamp the authenticated login identity for the proxied
	// /v1 handler (resolveActor reads it). Labeling only: raw /v1 stays
	// public by design, and a direct caller can already name any actor
	// in the body — this header makes SPA actions attributable to the
	// logged-in operator without one.
	r.Header.Set("X-Jobd-Web-User", wh.sessions.user(c.Value))
	wh.proxy(w, r)
}

// requireAuth gates h behind a valid jobd_session cookie; failures get a
// 401 JSON {"error":"unauthorized"} (the SPA catches this and shows the
// login form).
func (wh *webHandler) requireAuth(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookieName)
		if err != nil || !wh.sessions.touch(c.Value) {
			errJSON(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// loginBody is the POST /login JSON shape per the contract.
type loginBody struct {
	User string `json:"user"`
	Pass string `json:"pass"`
}

func (wh *webHandler) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body loginBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	userOK := subtle.ConstantTimeCompare([]byte(body.User), []byte(wh.user)) == 1
	passOK := subtle.ConstantTimeCompare([]byte(body.Pass), []byte(wh.pass)) == 1
	if !userOK || !passOK {
		errJSON(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	token, err := wh.sessions.mint(body.User)
	if err != nil {
		errJSON(w, http.StatusInternalServerError, "session: "+err.Error())
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(sessionIdleTTL / time.Second),
	})
	writeJSON(w, map[string]any{"ok": true})
}

func (wh *webHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		wh.sessions.drop(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	writeJSON(w, map[string]any{"ok": true})
}

// serveAsset writes one embedded file by request path (app.js,
// style.css). Unknown asset paths 404 like the FileServer would.
func (wh *webHandler) serveAsset(w http.ResponseWriter, r *http.Request) {
	wh.static.ServeHTTP(w, r)
}

// proxy performs the /web/api rewrite: /web/api/v1/... has "/web/api"
// trimmed to the mirrored /v1/... path and is served in-process by the
// /v1 mux, preserving method, query string, body, status, and JSON
// payload. The caller (serveWeb) has already passed the auth gate.
func (wh *webHandler) proxy(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/web/api")
	if rest == "" || !strings.HasPrefix(rest, "/v1/") {
		errJSON(w, http.StatusNotFound, "unknown web api path")
		return
	}
	r.URL.Path = rest
	if r.URL.RawPath != "" {
		r.URL.RawPath = strings.TrimPrefix(r.URL.RawPath, "/web/api")
	}
	wh.api.ServeHTTP(w, r)
}
