package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const testAdminPassword = "correct horse"

// newAuthServer returns a server guarding a library with one video in it,
// and a clock the test can move.
func newAuthServer(t *testing.T) (*VideoServer, *time.Time) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "film.mp4"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	auth, err := OpenAuth(filepath.Join(t.TempDir(), "kaiten.db"), testAdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auth.Close() })

	now := time.Unix(1_800_000_000, 0)
	auth.now = func() time.Time { return now }
	auth.failDelay = 0

	server := NewVideoServer("0", dir)
	server.auth = auth
	return server, &now
}

func do(server *VideoServer, method, target string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	var req *http.Request
	if form != nil {
		req = httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req = httptest.NewRequest(method, target, nil)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	return rec
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// adminLogin signs in and returns the session cookie and its CSRF token.
func adminLogin(t *testing.T, server *VideoServer) (*http.Cookie, string) {
	t.Helper()
	rec := do(server, http.MethodPost, "/admin/login", url.Values{"password": {testAdminPassword}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login: expected 303, got %d", rec.Code)
	}
	session := cookieNamed(rec, adminCookie)
	if session == nil {
		t.Fatal("login: no admin cookie set")
	}
	page := do(server, http.MethodGet, "/admin", nil, session)
	m := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`).FindStringSubmatch(page.Body.String())
	if m == nil {
		t.Fatal("admin page: no CSRF token found")
	}
	return session, m[1]
}

func TestPassLifecycle(t *testing.T) {
	server, now := newAuthServer(t)
	auth := server.auth

	token, pass, err := auth.CreatePass("guest")
	if err != nil {
		t.Fatal(err)
	}
	if got := pass.ExpiresAt.Sub(pass.CreatedAt); got != 24*time.Hour {
		t.Errorf("expected a 24h pass, got %v", got)
	}
	if _, ok := auth.CheckPass(token); !ok {
		t.Error("fresh pass should be accepted")
	}
	if _, ok := auth.CheckPass("not-a-pass"); ok {
		t.Error("unknown token should be rejected")
	}
	if _, ok := auth.CheckPass(""); ok {
		t.Error("empty token should be rejected")
	}

	*now = now.Add(24*time.Hour - time.Second)
	if _, ok := auth.CheckPass(token); !ok {
		t.Error("pass should still work one second before expiry")
	}
	*now = now.Add(time.Second)
	if _, ok := auth.CheckPass(token); ok {
		t.Error("pass should stop working at 24 hours")
	}
}

func TestPassRevoke(t *testing.T) {
	server, now := newAuthServer(t)
	auth := server.auth

	token, pass, err := auth.CreatePass("")
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.RevokePass(pass.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := auth.CheckPass(token); ok {
		t.Error("revoked pass should be rejected")
	}
	passes, err := auth.ListPasses()
	if err != nil {
		t.Fatal(err)
	}
	if len(passes) != 1 || passes[0].Status(*now) != "revoked" {
		t.Errorf("expected one revoked pass, got %+v", passes)
	}
}

func TestPassTokenIsNotStored(t *testing.T) {
	server, _ := newAuthServer(t)
	token, _, err := server.auth.CreatePass("")
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := server.auth.db.QueryRow(`SELECT token_hash FROM passes`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == token || stored != hashToken(token) {
		t.Errorf("expected only the token hash in the database, got %q", stored)
	}
}

func TestLibraryRequiresPass(t *testing.T) {
	server, _ := newAuthServer(t)

	for _, target := range []string{"/", "/film.mp4", "/?pass=wrong", "/film.mp4?pass="} {
		rec := do(server, http.MethodGet, target, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: expected 401 without a pass, got %d", target, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "film.mp4") || strings.Contains(rec.Body.String(), "0123456789") {
			t.Errorf("%s: library content leaked in the 401 response", target)
		}
	}

	if rec := do(server, http.MethodGet, "/health", nil); rec.Code != http.StatusOK {
		t.Errorf("/health should stay open, got %d", rec.Code)
	}
}

func TestPassInURLServesPlayersAndBrowsers(t *testing.T) {
	server, _ := newAuthServer(t)
	token, _, err := server.auth.CreatePass("")
	if err != nil {
		t.Fatal(err)
	}

	// A media player carries no cookie: the URL alone must work, with ranges.
	req := httptest.NewRequest(http.MethodGet, "/film.mp4?pass="+token, nil)
	req.Header.Set("Range", "bytes=2-5")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "2345" {
		t.Fatalf("range request with pass: got %d %q", rec.Code, rec.Body.String())
	}

	// A browser gets a cookie from the link and then needs no query string.
	rec = do(server, http.MethodGet, "/?pass="+token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("listing with pass: expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `href="/film.mp4?pass=`+token+`"`) {
		t.Error("listing links should carry the pass so they can be pasted into a player")
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Error("expected Referrer-Policy: no-referrer on pass-protected responses")
	}
	cookie := cookieNamed(rec, passCookie)
	if cookie == nil || !cookie.HttpOnly {
		t.Fatalf("expected an HttpOnly pass cookie, got %+v", cookie)
	}
	if rec := do(server, http.MethodGet, "/film.mp4", nil, cookie); rec.Code != http.StatusOK {
		t.Errorf("cookie alone should serve the file, got %d", rec.Code)
	}
}

func TestPassCookieSecureBehindHTTPSProxy(t *testing.T) {
	server, _ := newAuthServer(t)
	token, _, _ := server.auth.CreatePass("")

	req := httptest.NewRequest(http.MethodGet, "/?pass="+token, nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if c := cookieNamed(rec, passCookie); c == nil || !c.Secure {
		t.Errorf("expected a Secure cookie behind an HTTPS proxy, got %+v", c)
	}
}

func TestAdminLogin(t *testing.T) {
	server, now := newAuthServer(t)

	rec := do(server, http.MethodPost, "/admin/login", url.Values{"password": {"wrong"}})
	if rec.Code != http.StatusUnauthorized || cookieNamed(rec, adminCookie) != nil {
		t.Errorf("wrong password: expected 401 and no cookie, got %d", rec.Code)
	}

	session, _ := adminLogin(t, server)
	if rec := do(server, http.MethodGet, "/", nil, session); rec.Code != http.StatusOK {
		t.Errorf("admin session should open the library, got %d", rec.Code)
	}

	*now = now.Add(adminSessionTTL)
	rec = do(server, http.MethodGet, "/admin", nil, session)
	if strings.Contains(rec.Body.String(), "Create 24-hour pass") {
		t.Error("expired admin session should fall back to the login form")
	}
}

func TestAdminMintsAndRevokesPass(t *testing.T) {
	server, _ := newAuthServer(t)
	session, csrf := adminLogin(t, server)

	rec := do(server, http.MethodPost, "/admin/passes", url.Values{"csrf": {csrf}, "label": {"<b>guest</b>"}}, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("create pass: expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "<b>guest</b>") {
		t.Error("label should be escaped in the admin page")
	}
	m := regexp.MustCompile(`http://example\.com/\?pass=([0-9a-f]{32})`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("create pass: no pass link in the response")
	}
	token := m[1]

	if rec := do(server, http.MethodGet, "/film.mp4?pass="+token, nil); rec.Code != http.StatusOK {
		t.Fatalf("minted pass should open the library, got %d", rec.Code)
	}
	if page := do(server, http.MethodGet, "/admin", nil, session); strings.Contains(page.Body.String(), token) {
		t.Error("the pass token should not be shown again after creation")
	}

	passes, _ := server.auth.ListPasses()
	if len(passes) != 1 {
		t.Fatalf("expected one pass, got %d", len(passes))
	}
	id := url.Values{"csrf": {csrf}, "id": {"1"}}
	if rec := do(server, http.MethodPost, "/admin/revoke", id, session); rec.Code != http.StatusSeeOther {
		t.Fatalf("revoke: expected 303, got %d", rec.Code)
	}
	if rec := do(server, http.MethodGet, "/film.mp4?pass="+token, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("revoked pass should be refused, got %d", rec.Code)
	}
}

func TestAdminActionsNeedSessionAndCSRF(t *testing.T) {
	server, _ := newAuthServer(t)
	session, csrf := adminLogin(t, server)

	// No session: nothing is created, whatever the form says.
	do(server, http.MethodPost, "/admin/passes", url.Values{"csrf": {csrf}})
	// Session but a forged form.
	if rec := do(server, http.MethodPost, "/admin/passes", url.Values{"csrf": {"forged"}}, session); rec.Code != http.StatusForbidden {
		t.Errorf("wrong CSRF token: expected 403, got %d", rec.Code)
	}
	if rec := do(server, http.MethodGet, "/admin/passes", nil, session); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET on an action: expected 405, got %d", rec.Code)
	}
	if passes, _ := server.auth.ListPasses(); len(passes) != 0 {
		t.Errorf("expected no passes to be created, got %d", len(passes))
	}

	// A pass holder is not an admin.
	token, _, _ := server.auth.CreatePass("")
	page := do(server, http.MethodGet, "/admin?pass="+token, nil)
	if strings.Contains(page.Body.String(), "Create 24-hour pass") {
		t.Error("a pass must not open the admin page")
	}
}

func TestNoAuthServesOpenly(t *testing.T) {
	server, _ := newAuthServer(t)
	server.auth = nil
	if rec := do(server, http.MethodGet, "/film.mp4", nil); rec.Code != http.StatusOK {
		t.Errorf("expected open access without auth, got %d", rec.Code)
	}
	if rec := do(server, http.MethodGet, "/admin", nil); rec.Code != http.StatusNotFound {
		t.Errorf("expected no admin page without auth, got %d", rec.Code)
	}
}
