package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	passTTL         = 24 * time.Hour
	adminSessionTTL = 12 * time.Hour
	passRetention   = 7 * 24 * time.Hour
	passCookie      = "kaiten_pass"
	adminCookie     = "kaiten_admin"
	passParam       = "pass"
	loginFailDelay  = time.Second
)

// Pass is a time-limited credential that grants read access to the library.
// Only the SHA-256 of its token is stored, so a pass link can be shown once.
type Pass struct {
	ID         int64
	Label      string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	RevokedAt  *time.Time
	LastUsedAt *time.Time
}

// Status reports whether the pass is usable at the given time.
func (p Pass) Status(now time.Time) string {
	switch {
	case p.RevokedAt != nil:
		return "revoked"
	case !now.Before(p.ExpiresAt):
		return "expired"
	default:
		return "active"
	}
}

type adminSession struct {
	expires time.Time
	csrf    string
}

// Auth guards the library with passes minted from a password-protected admin page.
type Auth struct {
	db            *sql.DB
	adminPassword string
	now           func() time.Time
	failDelay     time.Duration

	mu       sync.Mutex
	sessions map[string]adminSession
}

type ctxKey int

const passTokenKey ctxKey = iota

// passTokenFrom returns the pass token the request was authorised with, if any.
func passTokenFrom(ctx context.Context) string {
	t, _ := ctx.Value(passTokenKey).(string)
	return t
}

// OpenAuth opens (creating if needed) the SQLite database at dbPath.
func OpenAuth(dbPath, adminPassword string) (*Auth, error) {
	if adminPassword == "" {
		return nil, errors.New("admin password is empty")
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS passes (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		token_hash   TEXT    NOT NULL UNIQUE,
		label        TEXT    NOT NULL DEFAULT '',
		created_at   INTEGER NOT NULL,
		expires_at   INTEGER NOT NULL,
		revoked_at   INTEGER,
		last_used_at INTEGER
	)`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Auth{
		db:            db,
		adminPassword: adminPassword,
		now:           time.Now,
		failDelay:     loginFailDelay,
		sessions:      make(map[string]adminSession),
	}, nil
}

func (a *Auth) Close() error { return a.db.Close() }

func randomToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreatePass mints a pass valid for passTTL from now and returns its token.
func (a *Auth) CreatePass(label string) (string, Pass, error) {
	token, err := randomToken()
	if err != nil {
		return "", Pass{}, err
	}
	now := a.now()
	p := Pass{Label: label, CreatedAt: now, ExpiresAt: now.Add(passTTL)}

	// Drop passes that stopped working long enough ago to be of no interest.
	if _, err := a.db.Exec(`DELETE FROM passes WHERE expires_at < ?`, now.Add(-passRetention).Unix()); err != nil {
		return "", Pass{}, err
	}
	res, err := a.db.Exec(`INSERT INTO passes (token_hash, label, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		hashToken(token), label, p.CreatedAt.Unix(), p.ExpiresAt.Unix())
	if err != nil {
		return "", Pass{}, err
	}
	p.ID, _ = res.LastInsertId()
	return token, p, nil
}

// CheckPass returns the expiry of the pass for token if it is currently usable.
func (a *Auth) CheckPass(token string) (time.Time, bool) {
	if token == "" {
		return time.Time{}, false
	}
	now := a.now().Unix()
	var id, expires int64
	err := a.db.QueryRow(`SELECT id, expires_at FROM passes WHERE token_hash = ? AND revoked_at IS NULL AND expires_at > ?`,
		hashToken(token), now).Scan(&id, &expires)
	if err != nil {
		return time.Time{}, false
	}
	// A seeking player sends many requests; record use at most once a minute.
	a.db.Exec(`UPDATE passes SET last_used_at = ? WHERE id = ? AND (last_used_at IS NULL OR last_used_at < ?)`, now, id, now-60)
	return time.Unix(expires, 0), true
}

// RevokePass stops a pass from working. Revoking twice keeps the first time.
func (a *Auth) RevokePass(id int64) error {
	_, err := a.db.Exec(`UPDATE passes SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, a.now().Unix(), id)
	return err
}

// ListPasses returns passes newest first.
func (a *Auth) ListPasses() ([]Pass, error) {
	rows, err := a.db.Query(`SELECT id, label, created_at, expires_at, revoked_at, last_used_at FROM passes ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var passes []Pass
	for rows.Next() {
		var p Pass
		var created, expires int64
		var revoked, used sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Label, &created, &expires, &revoked, &used); err != nil {
			return nil, err
		}
		p.CreatedAt, p.ExpiresAt = time.Unix(created, 0), time.Unix(expires, 0)
		if revoked.Valid {
			t := time.Unix(revoked.Int64, 0)
			p.RevokedAt = &t
		}
		if used.Valid {
			t := time.Unix(used.Int64, 0)
			p.LastUsedAt = &t
		}
		passes = append(passes, p)
	}
	return passes, rows.Err()
}

// requestIsHTTPS reports whether the client reached us over TLS, directly or
// through a reverse proxy that terminates it.
func requestIsHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (a *Auth) adminSessionFor(r *http.Request) (adminSession, bool) {
	c, err := r.Cookie(adminCookie)
	if err != nil || c.Value == "" {
		return adminSession{}, false
	}
	key := hashToken(c.Value)
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[key]
	if !ok {
		return adminSession{}, false
	}
	if !a.now().Before(s.expires) {
		delete(a.sessions, key)
		return adminSession{}, false
	}
	return s, true
}

// Require wraps next so that it only runs for a request carrying a usable pass
// (as ?pass= or the pass cookie) or an admin session.
func (a *Auth) Require(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			next(w, r)
			return
		}
		// A pass in the URL must not leak to other sites through Referer.
		w.Header().Set("Referrer-Policy", "no-referrer")

		token, fromQuery := r.URL.Query().Get(passParam), true
		if token == "" {
			fromQuery = false
			if c, err := r.Cookie(passCookie); err == nil {
				token = c.Value
			}
		}
		if expires, ok := a.CheckPass(token); ok {
			if fromQuery {
				http.SetCookie(w, &http.Cookie{
					Name:     passCookie,
					Value:    token,
					Path:     "/",
					Expires:  expires,
					HttpOnly: true,
					Secure:   requestIsHTTPS(r),
					SameSite: http.SameSiteLaxMode,
				})
			}
			next(w, r.WithContext(context.WithValue(r.Context(), passTokenKey, token)))
			return
		}
		if _, ok := a.adminSessionFor(r); ok {
			next(w, r)
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusUnauthorized)
		gateTmpl.Execute(w, token != "")
	}
}

// Routes registers the admin page on mux.
func (a *Auth) Routes(mux *http.ServeMux, wrap func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("/admin", wrap(a.handleAdmin))
	mux.HandleFunc("/admin/login", wrap(a.handleLogin))
	mux.HandleFunc("/admin/logout", wrap(a.adminAction(a.handleLogout)))
	mux.HandleFunc("/admin/passes", wrap(a.adminAction(a.handleCreate)))
	mux.HandleFunc("/admin/revoke", wrap(a.adminAction(a.handleRevoke)))
}

type adminView struct {
	CSRF    string
	Now     time.Time
	Passes  []Pass
	NewLink string
	Error   string
}

func (a *Auth) renderAdmin(w http.ResponseWriter, s adminSession, newLink string) {
	passes, err := a.ListPasses()
	if err != nil {
		http.Error(w, "Error reading passes", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	adminTmpl.Execute(w, adminView{CSRF: s.csrf, Now: a.now(), Passes: passes, NewLink: newLink})
}

func renderLogin(w http.ResponseWriter, status int, failed bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	loginTmpl.Execute(w, failed)
}

func (a *Auth) handleAdmin(w http.ResponseWriter, r *http.Request) {
	s, ok := a.adminSessionFor(r)
	if !ok {
		renderLogin(w, http.StatusOK, false)
		return
	}
	a.renderAdmin(w, s, "")
}

func (a *Auth) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	// Compare digests so the comparison time does not depend on length.
	got := sha256.Sum256([]byte(r.FormValue("password")))
	want := sha256.Sum256([]byte(a.adminPassword))
	if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		time.Sleep(a.failDelay)
		renderLogin(w, http.StatusUnauthorized, true)
		return
	}

	token, err := randomToken()
	if err != nil {
		http.Error(w, "Error creating session", http.StatusInternalServerError)
		return
	}
	csrf, err := randomToken()
	if err != nil {
		http.Error(w, "Error creating session", http.StatusInternalServerError)
		return
	}
	now := a.now()
	a.mu.Lock()
	for k, s := range a.sessions {
		if !now.Before(s.expires) {
			delete(a.sessions, k)
		}
	}
	a.sessions[hashToken(token)] = adminSession{expires: now.Add(adminSessionTTL), csrf: csrf}
	a.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     adminCookie,
		Value:    token,
		Path:     "/",
		Expires:  now.Add(adminSessionTTL),
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// adminAction runs next only for a POST from a signed-in admin carrying the
// session's CSRF token.
func (a *Auth) adminAction(next func(http.ResponseWriter, *http.Request, adminSession)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s, ok := a.adminSessionFor(r)
		if !ok {
			http.Redirect(w, r, "/admin", http.StatusSeeOther)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf")), []byte(s.csrf)) != 1 {
			http.Error(w, "Invalid form token", http.StatusForbidden)
			return
		}
		next(w, r, s)
	}
}

func (a *Auth) handleCreate(w http.ResponseWriter, r *http.Request, s adminSession) {
	label := strings.TrimSpace(r.FormValue("label"))
	if len(label) > 80 {
		label = label[:80]
	}
	token, _, err := a.CreatePass(label)
	if err != nil {
		http.Error(w, "Error creating pass", http.StatusInternalServerError)
		return
	}
	scheme := "http"
	if requestIsHTTPS(r) {
		scheme = "https"
	}
	// Rendered directly rather than after a redirect: this response is the
	// only place the token ever appears.
	a.renderAdmin(w, s, scheme+"://"+r.Host+"/?"+passParam+"="+token)
}

func (a *Auth) handleRevoke(w http.ResponseWriter, r *http.Request, _ adminSession) {
	id, err := strconv.ParseInt(r.FormValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid pass id", http.StatusBadRequest)
		return
	}
	if err := a.RevokePass(id); err != nil {
		http.Error(w, "Error revoking pass", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (a *Auth) handleLogout(w http.ResponseWriter, r *http.Request, _ adminSession) {
	if c, err := r.Cookie(adminCookie); err == nil {
		a.mu.Lock()
		delete(a.sessions, hashToken(c.Value))
		a.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: adminCookie, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

const pageStyle = `
        body { font-family: Arial, sans-serif; margin: 40px; color: #222; }
        h1 { color: #333; }
        input[type=text], input[type=password] { padding: 6px 8px; font-size: 15px; width: 280px; }
        button { padding: 6px 12px; font-size: 15px; cursor: pointer; }
        table { border-collapse: collapse; margin-top: 20px; }
        th, td { text-align: left; padding: 6px 16px 6px 0; border-bottom: 1px solid #ddd; font-size: 14px; }
        .error { color: #b00020; }
        .muted { color: #666; }
        .link { font-family: monospace; font-size: 14px; background: #f3f3f3; padding: 8px; display: inline-block; word-break: break-all; }
        .active { color: #1a7f37; } .expired, .revoked { color: #888; }
        form.inline { display: inline; }`

var gateTmpl = template.Must(template.New("gate").Parse(`<!DOCTYPE html>
<html>
<head>
    <title>kaiten</title>
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <style>` + pageStyle + `</style>
</head>
<body>
    <h1>Pass required</h1>
    {{if .}}<p class="error">That pass is not valid or has expired.</p>{{end}}
    <form method="get" action="/">
        <input type="text" name="pass" placeholder="Pass" autocomplete="off" autofocus required>
        <button type="submit">Enter</button>
    </form>
</body>
</html>`))

var loginTmpl = template.Must(template.New("login").Parse(`<!DOCTYPE html>
<html>
<head>
    <title>kaiten admin</title>
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <style>` + pageStyle + `</style>
</head>
<body>
    <h1>kaiten admin</h1>
    {{if .}}<p class="error">Wrong password.</p>{{end}}
    <form method="post" action="/admin/login">
        <input type="password" name="password" placeholder="Admin password" autocomplete="current-password" autofocus required>
        <button type="submit">Sign in</button>
    </form>
</body>
</html>`))

var adminTmpl = template.Must(template.New("admin").Funcs(template.FuncMap{
	"stamp": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
	"stampPtr": func(t *time.Time) string {
		if t == nil {
			return "never"
		}
		return t.UTC().Format("2006-01-02 15:04 UTC")
	},
}).Parse(`<!DOCTYPE html>
<html>
<head>
    <title>kaiten admin</title>
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <style>` + pageStyle + `</style>
</head>
<body>
    <h1>Passes</h1>
    {{if .NewLink}}
    <p>New pass link. It is shown only this once:</p>
    <p><span class="link" id="new-link">{{.NewLink}}</span></p>
    {{end}}
    <form method="post" action="/admin/passes">
        <input type="hidden" name="csrf" value="{{.CSRF}}">
        <input type="text" name="label" placeholder="Who is it for? (optional)" maxlength="80" autocomplete="off">
        <button type="submit">Create 24-hour pass</button>
    </form>
    {{if .Passes}}
    <table>
        <tr><th>Label</th><th>Status</th><th>Created</th><th>Expires</th><th>Last used</th><th></th></tr>
        {{range .Passes}}{{$status := .Status $.Now}}
        <tr>
            <td>{{if .Label}}{{.Label}}{{else}}<span class="muted">(no label)</span>{{end}}</td>
            <td class="{{$status}}">{{$status}}</td>
            <td>{{stamp .CreatedAt}}</td>
            <td>{{stamp .ExpiresAt}}</td>
            <td>{{stampPtr .LastUsedAt}}</td>
            <td>{{if eq $status "active"}}<form class="inline" method="post" action="/admin/revoke">
                <input type="hidden" name="csrf" value="{{$.CSRF}}">
                <input type="hidden" name="id" value="{{.ID}}">
                <button type="submit">Revoke</button>
            </form>{{end}}</td>
        </tr>
        {{end}}
    </table>
    {{else}}
    <p class="muted">No passes yet.</p>
    {{end}}
    <p style="margin-top: 30px;"><a href="/">Library</a></p>
    <form method="post" action="/admin/logout">
        <input type="hidden" name="csrf" value="{{.CSRF}}">
        <button type="submit">Sign out</button>
    </form>
</body>
</html>`))
