package httpapi

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/a840817a/sluice/internal/errkind"
)

const (
	// sessionCookieName names the cookie that carries an admin session.
	sessionCookieName = "sluice_admin"
	// sessionLifetime is how long a login lasts. Using the admin page does not
	// extend it: the page polls every two seconds, so a sliding window would
	// never expire while a tab stays open.
	sessionLifetime = 7 * 24 * time.Hour
	// loginFailDelay slows each failed login so that guessing the password
	// through the form costs at least this long per attempt.
	loginFailDelay = time.Second
)

// adminAuth guards the admin page and API. It accepts either a session cookie
// set by the login page or HTTP Basic credentials, the latter so that scripts
// and curl keep working. Sessions live in memory: restarting the gateway logs
// everyone out, which is also how a changed password takes effect.
type adminAuth struct {
	username, password string

	now       func() time.Time
	failDelay time.Duration

	mu       sync.Mutex
	sessions map[string]time.Time // token → expiry
}

func newAdminAuth(username, password string) *adminAuth {
	return &adminAuth{
		username:  username,
		password:  password,
		now:       time.Now,
		failDelay: loginFailDelay,
		sessions:  make(map[string]time.Time),
	}
}

func (a *adminAuth) credentialsMatch(user, pass string) bool {
	u := subtle.ConstantTimeCompare([]byte(user), []byte(a.username))
	p := subtle.ConstantTimeCompare([]byte(pass), []byte(a.password))
	return u&p == 1
}

// newSession records a new session and returns its token.
func (a *adminAuth) newSession() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b)

	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	// Sessions are only created here, so pruning here keeps the map bounded
	// by the logins of the last sessionLifetime.
	for t, exp := range a.sessions {
		if !now.Before(exp) {
			delete(a.sessions, t)
		}
	}
	a.sessions[token] = now.Add(sessionLifetime)
	return token, nil
}

// hasSession reports whether r carries a session cookie that is still valid.
func (a *adminAuth) hasSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[c.Value]
	if !ok {
		return false
	}
	if !a.now().Before(exp) {
		delete(a.sessions, c.Value)
		return false
	}
	return true
}

func (a *adminAuth) endSession(r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		a.mu.Lock()
		delete(a.sessions, c.Value)
		a.mu.Unlock()
	}
}

// refuse records a failed credential guess from r and waits failDelay, so
// guessing the password is slow. It holds no lock while it waits.
func (a *adminAuth) refuse(r *http.Request, user string) {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	slog.Warn("admin login failed", "remote", ip, "username", user)
	time.Sleep(a.failDelay)
}

// crossOriginWrite reports whether r changes state and was sent by a page on
// another origin. The session cookie is SameSite=Strict, which already keeps
// it off cross-site requests; this also covers a browser that still holds
// Basic credentials, and other origins on the same site. A request without an
// Origin header (curl, scripts) is not a cross-origin browser request.
func crossOriginWrite(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return true // includes "null"
	}
	return !strings.EqualFold(u.Host, r.Host)
}

// middleware lets authenticated requests through. Anything else is sent to
// the login page if it is a browser asking for an admin page, and answered 401
// otherwise. The 401 carries no WWW-Authenticate challenge, which would make
// the browser pop its own login dialog.
func (a *adminAuth) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if crossOriginWrite(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		user, pass, hasBasic := r.BasicAuth()
		if (hasBasic && a.credentialsMatch(user, pass)) || a.hasSession(r) {
			next.ServeHTTP(w, r)
			return
		}
		if hasBasic {
			a.refuse(r, user)
			writeError(w, errkind.New(errkind.Unauthorized, "unauthorized", "unauthorized"))
			return
		}
		if r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/admin/api/") {
			http.Redirect(w, r, "/admin/login", http.StatusFound)
			return
		}
		writeError(w, errkind.New(errkind.Unauthorized, "unauthorized", "unauthorized"))
	})
}

// handleLoginPage serves the login form, or sends an already logged-in
// browser back to the admin page.
func (a *adminAuth) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if a.hasSession(r) {
		http.Redirect(w, r, "/admin/", http.StatusFound)
		return
	}
	renderLoginPage(w, http.StatusOK, "", "")
}

// handleLogin checks the submitted credentials. On success it starts a
// session and returns the browser to the admin page; on failure it logs the
// attempt, waits failDelay, and shows the form again.
func (a *adminAuth) handleLogin(w http.ResponseWriter, r *http.Request) {
	if crossOriginWrite(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	user := r.PostFormValue("username")
	pass := r.PostFormValue("password")
	if !a.credentialsMatch(user, pass) {
		a.refuse(r, user)
		renderLoginPage(w, http.StatusUnauthorized, user, "帳號或密碼錯誤")
		return
	}
	token, err := a.newSession()
	if err != nil {
		slog.Error("admin session creation failed", "err", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/admin",
		MaxAge:   int(sessionLifetime / time.Second),
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/admin/", http.StatusSeeOther)
}

// handleLogout ends this browser's session only.
func (a *adminAuth) handleLogout(w http.ResponseWriter, r *http.Request) {
	if crossOriginWrite(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	a.endSession(r)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/admin",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

func renderLoginPage(w http.ResponseWriter, status int, username, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := loginTmpl.Execute(w, struct{ Username, Error string }{username, errMsg}); err != nil {
		slog.Error("login page render failed", "err", err)
	}
}

var loginTmpl = template.Must(template.New("login").Parse(`<!DOCTYPE html>
<html lang="zh-Hant">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sluice — 登入</title>
<link rel="stylesheet" href="/admin/admin.css">
</head>
<body>
<main class="login-wrap">
  <form class="login-card" method="post" action="/admin/login">
    <div class="brand">
      <span class="brand-mark" aria-hidden="true">
        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round"><path d="M4 8h16"/><path d="M4 16h16"/><path d="M9 4v16"/></svg>
      </span>
      <span class="brand-name">SLUICE</span>
    </div>
    <h1>後台登入</h1>
    {{if .Error}}<p class="login-err" role="alert">{{.Error}}</p>{{end}}
    <div class="field">
      <label for="username">帳號</label>
      <input id="username" name="username" autocomplete="username" required value="{{.Username}}"{{if not .Username}} autofocus{{end}}>
    </div>
    <div class="field">
      <label for="password">密碼</label>
      <input id="password" name="password" type="password" autocomplete="current-password" required{{if .Username}} autofocus{{end}}>
    </div>
    <button class="btn btn-primary btn-lg" type="submit">登入</button>
  </form>
</main>
</body>
</html>
`))
