package httpapi

import (
	"bytes"
	"crypto/tls"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests drive the admin login through the real router, except where a
// test needs to move the clock or shorten the failure delay; those build an
// adminAuth directly.

func loginReq(user, pass string) *http.Request {
	form := url.Values{"username": {user}, "password": {pass}}
	req := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

// login posts the correct credentials and returns the session cookie.
func login(t *testing.T, h http.Handler) *http.Cookie {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, loginReq(testAdminUser, testAdminPass))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("login: got %d, want 303 (body %q)", w.Code, w.Body.String())
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	t.Fatalf("login set no %s cookie", sessionCookieName)
	return nil
}

func withCookie(req *http.Request, c *http.Cookie) *http.Request {
	req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	return req
}

func TestLoginPageIsPublic(t *testing.T) {
	f := newFixture(t)

	w := f.do(httptest.NewRequest(http.MethodGet, "/admin/login", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/login: got %d, want 200", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{`action="/admin/login"`, `name="username"`, `name="password"`, `/admin/admin.css`} {
		if !strings.Contains(body, want) {
			t.Errorf("login page lacks %q", want)
		}
	}

	// The page's stylesheet must load before login. The zero UI answers with
	// its placeholder, which proves the request reached the UI handler rather
	// than a redirect to the login page.
	w = f.do(httptest.NewRequest(http.MethodGet, "/admin/admin.css", nil))
	if !strings.Contains(w.Body.String(), "admin UI not loaded") {
		t.Errorf("GET /admin/admin.css without login: got %d %q, want the UI handler", w.Code, w.Body.String())
	}
}

func TestLoginSetsSessionCookie(t *testing.T) {
	f := newFixture(t)

	w := f.do(loginReq(testAdminUser, testAdminPass))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("login: got %d, want 303", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/admin/" {
		t.Errorf("Location = %q, want /admin/", loc)
	}
	var c *http.Cookie
	for _, x := range w.Result().Cookies() {
		if x.Name == sessionCookieName {
			c = x
		}
	}
	if c == nil {
		t.Fatal("no session cookie")
	}
	if !c.HttpOnly {
		t.Error("cookie is not HttpOnly")
	}
	if c.SameSite != http.SameSiteStrictMode {
		t.Errorf("SameSite = %v, want Strict", c.SameSite)
	}
	if c.Path != "/admin" {
		t.Errorf("Path = %q, want /admin", c.Path)
	}
	if c.Secure {
		t.Error("cookie is Secure on a plain-HTTP request")
	}
	if c.MaxAge != int(sessionLifetime/time.Second) {
		t.Errorf("MaxAge = %d, want %d", c.MaxAge, int(sessionLifetime/time.Second))
	}

	// The cookie authenticates the API.
	w = f.do(withCookie(httptest.NewRequest(http.MethodGet, "/admin/api/channels", nil), c))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/channels with session: got %d, want 200", w.Code)
	}
	// And the admin pages.
	w = f.do(withCookie(httptest.NewRequest(http.MethodGet, "/admin/", nil), c))
	if !strings.Contains(w.Body.String(), "admin UI not loaded") {
		t.Errorf("GET /admin/ with session: got %d %q, want the UI handler", w.Code, w.Body.String())
	}
}

func TestLoginCookieSecureOverTLS(t *testing.T) {
	f := newFixture(t)

	req := loginReq(testAdminUser, testAdminPass)
	req.TLS = &tls.ConnectionState{}
	w := f.do(req)
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookieName && !c.Secure {
			t.Error("cookie set over TLS is not Secure")
		}
	}
}

func TestLoginRejectsWrongCredentials(t *testing.T) {
	f := newFixture(t)

	w := f.do(loginReq(testAdminUser, "nope"))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: got %d, want 401", w.Code)
	}
	if !strings.Contains(w.Body.String(), "帳號或密碼錯誤") {
		t.Errorf("wrong password: page lacks the error message")
	}
	if !strings.Contains(w.Body.String(), `name="password"`) {
		t.Errorf("wrong password: response is not the login form")
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookieName && c.MaxAge >= 0 && c.Value != "" {
			t.Errorf("wrong password set a session cookie")
		}
	}
}

func TestLoginFailureIsDelayedAndLogged(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	a := newAdminAuth(testAdminUser, testAdminPass)
	a.failDelay = 80 * time.Millisecond

	req := loginReq("mallory", "nope")
	req.RemoteAddr = "203.0.113.9:4444"
	start := time.Now()
	w := httptest.NewRecorder()
	a.handleLogin(w, req)
	if elapsed := time.Since(start); elapsed < a.failDelay {
		t.Errorf("failed login answered after %v, want at least %v", elapsed, a.failDelay)
	}
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", w.Code)
	}
	logged := buf.String()
	for _, want := range []string{"level=WARN", "203.0.113.9", "mallory"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log %q lacks %q", logged, want)
		}
	}
	if strings.Contains(logged, "nope") {
		t.Errorf("log %q contains the attempted password", logged)
	}

	// A correct login is not delayed.
	start = time.Now()
	a.handleLogin(httptest.NewRecorder(), loginReq(testAdminUser, testAdminPass))
	if elapsed := time.Since(start); elapsed >= a.failDelay {
		t.Errorf("correct login took %v, want no delay", elapsed)
	}
}

// lockedBuffer is a log sink that background goroutines of a running gateway
// may write to while a test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestWrongBasicCredentialsAreDelayedAndLogged(t *testing.T) {
	f := newFixture(t)
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	req := httptest.NewRequest(http.MethodGet, "/admin/api/channels", nil)
	req.SetBasicAuth(testAdminUser, "wrong")
	req.RemoteAddr = "203.0.113.9:4444"
	start := time.Now()
	w := f.do(req)
	if elapsed := time.Since(start); elapsed < loginFailDelay {
		t.Errorf("wrong Basic password answered after %v, want at least %v", elapsed, loginFailDelay)
	}
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", w.Code)
	}
	if got := w.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("401 carries WWW-Authenticate %q", got)
	}
	logged := logs.String()
	for _, want := range []string{"level=WARN", "203.0.113.9", testAdminUser} {
		if !strings.Contains(logged, want) {
			t.Errorf("log %q lacks %q", logged, want)
		}
	}
	if strings.Contains(logged, "wrong") {
		t.Errorf("log %q contains the attempted password", logged)
	}
}

func TestBasicAuthWithoutAGuessIsNotDelayed(t *testing.T) {
	f := newFixture(t)

	start := time.Now()
	w := f.do(httptest.NewRequest(http.MethodGet, "/admin/api/channels", nil))
	if elapsed := time.Since(start); elapsed >= loginFailDelay/2 {
		t.Errorf("request without credentials took %v, want no delay", elapsed)
	}
	if w.Code != http.StatusUnauthorized {
		t.Errorf("no credentials: got %d, want 401", w.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/api/channels", nil)
	req.SetBasicAuth(testAdminUser, testAdminPass)
	start = time.Now()
	w = f.do(req)
	if elapsed := time.Since(start); elapsed >= loginFailDelay/2 {
		t.Errorf("correct Basic credentials took %v, want no delay", elapsed)
	}
	if w.Code != http.StatusOK {
		t.Errorf("correct Basic credentials: got %d, want 200", w.Code)
	}
}

func TestUnauthenticatedAdminRequests(t *testing.T) {
	f := newFixture(t)

	for _, p := range []string{"/admin", "/admin/", "/admin/index.html"} {
		w := f.do(httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusFound {
			t.Errorf("GET %s: got %d, want 302", p, w.Code)
		}
		if loc := w.Header().Get("Location"); loc != "/admin/login" {
			t.Errorf("GET %s: Location = %q, want /admin/login", p, loc)
		}
	}

	// A bogus cookie is no session.
	req := httptest.NewRequest(http.MethodGet, "/admin/api/channels", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "forged"})
	if w := f.do(req); w.Code != http.StatusUnauthorized {
		t.Errorf("forged cookie: got %d, want 401", w.Code)
	}
}

func TestLoggedInLoginPageRedirects(t *testing.T) {
	f := newFixture(t)
	c := login(t, f.router)

	w := f.do(withCookie(httptest.NewRequest(http.MethodGet, "/admin/login", nil), c))
	if w.Code != http.StatusFound {
		t.Fatalf("GET /admin/login while logged in: got %d, want 302", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/admin/" {
		t.Errorf("Location = %q, want /admin/", loc)
	}
}

func TestLogout(t *testing.T) {
	f := newFixture(t)
	c := login(t, f.router)
	other := login(t, f.router)

	w := f.do(withCookie(httptest.NewRequest(http.MethodPost, "/admin/logout", nil), c))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("logout: got %d, want 303", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/admin/login" {
		t.Errorf("Location = %q, want /admin/login", loc)
	}
	cleared := false
	for _, x := range w.Result().Cookies() {
		if x.Name == sessionCookieName && x.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Error("logout did not clear the cookie")
	}

	// The server forgot the session, so replaying the old cookie fails.
	w = f.do(withCookie(httptest.NewRequest(http.MethodGet, "/admin/api/channels", nil), c))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("old cookie after logout: got %d, want 401", w.Code)
	}
	// Another browser's session survives.
	w = f.do(withCookie(httptest.NewRequest(http.MethodGet, "/admin/api/channels", nil), other))
	if w.Code != http.StatusOK {
		t.Errorf("other session after logout: got %d, want 200", w.Code)
	}
}

func TestSessionExpiresAfterLifetimeEvenWhenUsed(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := newAdminAuth(testAdminUser, testAdminPass)
	a.now = func() time.Time { return now }
	h := a.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	c := login(t, http.HandlerFunc(a.handleLogin))
	get := func() int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, withCookie(httptest.NewRequest(http.MethodGet, "/admin/api/channels", nil), c))
		return w.Code
	}

	now = now.Add(sessionLifetime - time.Hour)
	if code := get(); code != http.StatusOK {
		t.Fatalf("just before expiry: got %d, want 200", code)
	}
	now = now.Add(2 * time.Hour)
	if code := get(); code != http.StatusUnauthorized {
		t.Fatalf("after expiry despite recent use: got %d, want 401", code)
	}
}

func TestCrossOriginWritesRejected(t *testing.T) {
	f := newFixture(t)
	c := login(t, f.router)

	// httptest requests carry Host example.com.
	post := func(path, origin string, cookie *http.Cookie, basic bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if cookie != nil {
			withCookie(req, cookie)
		}
		if basic {
			req.SetBasicAuth(testAdminUser, testAdminPass)
		}
		return f.do(req)
	}

	if w := post("/admin/api/channels", "http://evil.test", c, false); w.Code != http.StatusForbidden {
		t.Errorf("cookie write from foreign origin: got %d, want 403", w.Code)
	}
	if w := post("/admin/api/channels", "null", c, false); w.Code != http.StatusForbidden {
		t.Errorf("cookie write from null origin: got %d, want 403", w.Code)
	}
	if w := post("/admin/api/channels", "http://evil.test", nil, true); w.Code != http.StatusForbidden {
		t.Errorf("basic-auth write from foreign origin: got %d, want 403", w.Code)
	}
	// Same origin, and no Origin at all (curl), reach the handler.
	if w := post("/admin/api/channels", "http://example.com", c, false); w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized {
		t.Errorf("same-origin write: got %d, want the handler", w.Code)
	}
	if w := post("/admin/api/channels", "", nil, true); w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized {
		t.Errorf("curl-style write: got %d, want the handler", w.Code)
	}

	// Login and logout are writes too.
	req := loginReq(testAdminUser, testAdminPass)
	req.Header.Set("Origin", "http://evil.test")
	if w := f.do(req); w.Code != http.StatusForbidden {
		t.Errorf("login from foreign origin: got %d, want 403", w.Code)
	}
	if w := post("/admin/logout", "http://evil.test", c, false); w.Code != http.StatusForbidden {
		t.Errorf("logout from foreign origin: got %d, want 403", w.Code)
	}
	w := f.do(withCookie(httptest.NewRequest(http.MethodGet, "/admin/api/channels", nil), c))
	if w.Code != http.StatusOK {
		t.Errorf("session after rejected cross-origin logout: got %d, want 200", w.Code)
	}
}
