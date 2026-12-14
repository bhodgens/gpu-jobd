// web_test.go pins the web-contract.md behaviours of web.go: session
// login/logout, the auth gate on the SPA + /web/api proxy, the ungated
// app-shell assets, and the unchanged public /v1 surface.
package api_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/store"
)

// newWebHost returns an in-process handler over a bare Service (no
// store/scheduler) — enough for routes that never reach the backend.
func newWebHost(t *testing.T) http.Handler {
	t.Helper()
	svc := api.NewService(nil, nil)
	return api.NewServer(svc, "127.0.0.1:0").Handler
}

// newWebStoreHost returns a handler over a Service with an empty in-memory
// store, so proxied /v1 reads (hosts list) succeed end to end.
func newWebStoreHost(t *testing.T) http.Handler {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	svc := api.NewService(st, nil)
	return api.NewServer(svc, "127.0.0.1:0").Handler
}

// login POSTs /login and returns the jobd_session cookie value, failing
// the test unless the response is 200 {"ok":true}.
func login(t *testing.T, h http.Handler, user, pass string) string {
	t.Helper()
	body, err := json.Marshal(map[string]string{"user": user, "pass": pass})
	if err != nil {
		t.Fatalf("marshal login body: %v", err)
	}
	req := httptest.NewRequest("POST", "/login", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login(%s): status = %d, want 200 (body %s)", user, rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("login(%s): decode body: %v", user, err)
	}
	if out["ok"] != true {
		t.Fatalf("login(%s): ok = %v, want true", user, out["ok"])
	}
	return readSessionCookie(t, rec).Value
}

// readSessionCookie pulls the jobd_session Set-Cookie off a recorder.
func readSessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == "jobd_session" {
			return c
		}
	}
	t.Fatalf("no jobd_session cookie set (headers: %v)", rec.Header())
	return nil
}

// get performs a GET with an optional session cookie.
func get(h http.Handler, path, cookie string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "jobd_session", Value: cookie})
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWebLoginBadCredentials(t *testing.T) {
	h := newWebHost(t)
	req := httptest.NewRequest("POST", "/login", strings.NewReader(`{"user":"admin","pass":"wrong"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad login: status = %d, want 401", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"error":"invalid credentials"`) {
		t.Fatalf("bad login: body = %s, want invalid credentials JSON", rec.Body.String())
	}
	// Malformed/non-JSON bodies are also a 401, never a 500.
	req = httptest.NewRequest("POST", "/login", strings.NewReader("not json"))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("garbage login: status = %d, want 401", rec.Code)
	}
}

func TestWebLoginGoodCredentialsAndGate(t *testing.T) {
	h := newWebStoreHost(t)
	tok := login(t, h, "admin", "admin")
	if len(tok) != 32 {
		t.Fatalf("session token %q: want 32 chars", tok)
	}
	if _, err := hex.DecodeString(tok); err != nil {
		t.Fatalf("session token %q: not hex: %v", tok, err)
	}
	// Gated index resolves (embedded assets — placeholder dir yields the
	// FileServer listing, which is NOT a 401 with a live session).
	if rec := get(h, "/", tok); rec.Code == http.StatusUnauthorized {
		t.Fatalf("gated / with valid cookie: got 401")
	}
	if rec := get(h, "/index.html", tok); rec.Code == http.StatusUnauthorized {
		t.Fatalf("gated /index.html with valid cookie: got 401")
	}
	// Proxy with cookie -> JSON 200 from the store-backed hosts handler.
	rec := get(h, "/web/api/v1/hosts", tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy /web/api/v1/hosts with cookie: status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var hosts []any
	if err := json.Unmarshal(rec.Body.Bytes(), &hosts); err != nil {
		t.Fatalf("proxy hosts body %q not JSON: %v", rec.Body.String(), err)
	}
}

func TestWebGatedPathsUnauthorized(t *testing.T) {
	h := newWebHost(t)
	for _, p := range []string{"/", "/index.html", "/web/api/v1/hosts", "/web/api/v1/jobs?state=queued"} {
		rec := get(h, p, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("ungated request %s: status = %d, want 401", p, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"error":"unauthorized"`) {
			t.Fatalf("ungated request %s: body = %s, want unauthorized JSON", p, rec.Body.String())
		}
		// Bogus cookie behaves the same as none.
		rec = get(h, p, "deadbeefdeadbeefdeadbeefdeadbeef")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("bogus cookie %s: status = %d, want 401", p, rec.Code)
		}
	}
	// The app shell assets render the login form, so they are intentionally
	// public (documented in web.go): NOT 401.
	for _, p := range []string{"/app.js", "/style.css"} {
		rec := get(h, p, "")
		if rec.Code == http.StatusUnauthorized {
			t.Fatalf("public asset %s must not require auth", p)
		}
	}
}

func TestWebProxyPassesThrough(t *testing.T) {
	h := newWebStoreHost(t)
	tok := login(t, h, "admin", "admin")

	// Query string + status pass through: /v1/events needs
	// entity_type+entity_id, missing params -> 400 JSON, raw and proxied.
	rec := get(h, "/web/api/v1/events", tok)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("proxy /web/api/v1/events: status = %d, want 400 (pass-through)", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("proxy content-type = %q, want JSON", ct)
	}
	// 404 for unknown job id proves path rewriting is exact.
	rec = get(h, "/web/api/v1/jobs/99999", tok)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("proxy unknown job: status = %d, want 404", rec.Code)
	}
	// A non-v1 rest is rejected by the proxy itself, not the api mux.
	rec = get(h, "/web/api/nope", tok)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("proxy bad rest: status = %d, want 404", rec.Code)
	}
	// Same endpoint, raw: identical status (proxy fidelity).
	rec = get(h, "/v1/events", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("raw /v1/events: status = %d, want 400", rec.Code)
	}
}

func TestWebLogoutKillsSession(t *testing.T) {
	h := newWebStoreHost(t)
	tok := login(t, h, "admin", "admin")
	if rec := get(h, "/web/api/v1/hosts", tok); rec.Code != http.StatusOK {
		t.Fatalf("before logout: proxy status = %d, want 200", rec.Code)
	}
	req := httptest.NewRequest("POST", "/logout", nil)
	req.AddCookie(&http.Cookie{Name: "jobd_session", Value: tok})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout: status = %d, want 200", rec.Code)
	}
	// Cookie is expired in the response...
	c := readSessionCookie(t, rec)
	if c.MaxAge != -1 {
		t.Fatalf("logout cookie Max-Age = %d, want -1", c.MaxAge)
	}
	// ...and the server-side session is dead.
	if rec := get(h, "/web/api/v1/hosts", tok); rec.Code != http.StatusUnauthorized {
		t.Fatalf("after logout: status = %d, want 401 (session must be killed)", rec.Code)
	}
}

func TestWebRawAPIStaysPublic(t *testing.T) {
	h := newWebHost(t)
	// CLI/MCP clients keep working with no cookie: raw /v1/* is not gated.
	rec := get(h, "/v1/events", "")
	if rec.Code == http.StatusUnauthorized {
		t.Fatalf("raw /v1/events without cookie: got 401, raw API must stay public")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("raw /v1/events: status = %d, want 400 (missing params, not auth)", rec.Code)
	}
}

func TestWebCredentialsFromEnv(t *testing.T) {
	t.Setenv("JOBD_WEB_USER", "ops")
	t.Setenv("JOBD_WEB_PASS", "s3cret!")
	h := newWebHost(t)
	// Defaults must NOT work once env overrides them.
	req := httptest.NewRequest("POST", "/login", strings.NewReader(`{"user":"admin","pass":"admin"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("admin/admin with env creds set: status = %d, want 401", rec.Code)
	}
	login(t, h, "ops", "s3cret!")
}
