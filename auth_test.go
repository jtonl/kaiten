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
	if err := os.MkdirAll(filepath.Join(dir, "shows"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"film.mp4":       "0123456789",
		"other.mp4":      "abcdefghij",
		"shows/ep 1.mkv": "episode-one",
	} {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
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
	auth.library = server.videoFiles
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

// createLegacyPass inserts a pass the way the build before opaque addresses
// did: old-style, with no video hashes.
func createLegacyPass(t *testing.T, auth *Auth, label string, files ...string) string {
	t.Helper()
	token, err := randomToken()
	if err != nil {
		t.Fatal(err)
	}
	now := auth.now()
	res, err := auth.db.Exec(`INSERT INTO passes (token_hash, label, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		hashToken(token), label, now.Unix(), now.Add(passTTL).Unix())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	for _, f := range files {
		if _, err := auth.db.Exec(`INSERT INTO pass_files (pass_id, path) VALUES (?, ?)`, id, f); err != nil {
			t.Fatal(err)
		}
	}
	return token
}

func TestPassLifecycle(t *testing.T) {
	server, now := newAuthServer(t)
	auth := server.auth

	token, pass, err := auth.CreatePass("guest", []string{"film.mp4"})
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

	token, pass, err := auth.CreatePass("", []string{"film.mp4"})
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
	token, _, err := server.auth.CreatePass("", []string{"film.mp4"})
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
	token := createLegacyPass(t, server.auth, "", "film.mp4")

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
		t.Error("direct links should carry the pass so they can be pasted into a player")
	}
	if !strings.Contains(rec.Body.String(), `href="/film.mp4?watch=1"`) {
		t.Error("listing should link each file to the web player")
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
	token := createLegacyPass(t, server.auth, "", "film.mp4")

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

	rec := do(server, http.MethodPost, "/admin/passes", url.Values{"csrf": {csrf}, "label": {"<b>guest</b>"}, "file": {"film.mp4", "other.mp4"}}, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("create pass: expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "<b>guest</b>") {
		t.Error("label should be escaped in the admin page")
	}
	m := regexp.MustCompile(`http://example\.com/([0-9a-f]{32})/<`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("create pass: no pass link in the response")
	}
	token := m[1]

	if rec := do(server, http.MethodGet, "/"+token+"/", nil); rec.Code != http.StatusOK {
		t.Fatalf("minted pass should open its list, got %d", rec.Code)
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
	if rec := do(server, http.MethodGet, "/"+token+"/", nil); rec.Code != http.StatusNotFound {
		t.Errorf("revoked pass should be refused, got %d", rec.Code)
	}
}

func TestAdminActionsNeedSessionAndCSRF(t *testing.T) {
	server, _ := newAuthServer(t)
	session, csrf := adminLogin(t, server)

	// No session: nothing is created, whatever the form says.
	do(server, http.MethodPost, "/admin/passes", url.Values{"csrf": {csrf}, "file": {"film.mp4"}})
	// Session but a forged form.
	if rec := do(server, http.MethodPost, "/admin/passes", url.Values{"csrf": {"forged"}, "file": {"film.mp4"}}, session); rec.Code != http.StatusForbidden {
		t.Errorf("wrong CSRF token: expected 403, got %d", rec.Code)
	}
	if rec := do(server, http.MethodGet, "/admin/passes", nil, session); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET on an action: expected 405, got %d", rec.Code)
	}
	if passes, _ := server.auth.ListPasses(); len(passes) != 0 {
		t.Errorf("expected no passes to be created, got %d", len(passes))
	}

	// A pass holder is not an admin.
	token, _, _ := server.auth.CreatePass("", []string{"film.mp4"})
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

func TestPassOnlyOpensItsFiles(t *testing.T) {
	server, _ := newAuthServer(t)
	token := createLegacyPass(t, server.auth, "", "film.mp4", "shows/ep 1.mkv")
	q := "?pass=" + token

	for target, want := range map[string]string{
		"/film.mp4" + q:         "0123456789",
		"/shows/ep%201.mkv" + q: "episode-one",
	} {
		rec := do(server, http.MethodGet, target, nil)
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("%s: expected the file, got %d %q", target, rec.Code, rec.Body.String())
		}
	}

	for _, target := range []string{
		"/other.mp4" + q,
		"/other.mp4?watch=1&pass=" + token,
		"/shows/../other.mp4" + q,
		"/film.mp4/../other.mp4" + q,
		"/shows" + q,
		"/admin/../other.mp4" + q,
	} {
		rec := do(server, http.MethodGet, target, nil)
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "abcdefghij") {
			t.Errorf("%s: a file outside the pass was served (%d)", target, rec.Code)
		}
	}

	// The same holds when the pass arrives by cookie.
	cookie := cookieNamed(do(server, http.MethodGet, "/"+q, nil), passCookie)
	if rec := do(server, http.MethodGet, "/other.mp4", nil, cookie); rec.Code != http.StatusNotFound {
		t.Errorf("cookie pass: expected 404 for a file outside the pass, got %d", rec.Code)
	}
}

func TestListingShowsOnlyPassFiles(t *testing.T) {
	server, _ := newAuthServer(t)
	token := createLegacyPass(t, server.auth, "", "shows/ep 1.mkv")

	body := do(server, http.MethodGet, "/?pass="+token, nil).Body.String()
	if !strings.Contains(body, "shows/ep 1.mkv") {
		t.Error("listing should show the file the pass covers")
	}
	if strings.Contains(body, "film.mp4") || strings.Contains(body, "other.mp4") {
		t.Error("listing leaked files the pass does not cover")
	}

	session, _ := adminLogin(t, server)
	body = do(server, http.MethodGet, "/", nil, session).Body.String()
	for _, name := range []string{"film.mp4", "other.mp4", "shows/ep 1.mkv"} {
		if !strings.Contains(body, name) {
			t.Errorf("admin listing should show %s", name)
		}
	}
}

func TestPlayerPage(t *testing.T) {
	server, _ := newAuthServer(t)
	token := createLegacyPass(t, server.auth, "", "shows/ep 1.mkv")

	rec := do(server, http.MethodGet, "/shows/ep%201.mkv?watch=1&pass="+token, nil)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("player: expected an HTML page, got %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	body := rec.Body.String()
	if !strings.Contains(body, `{"label":"Original","src":"/shows/ep%201.mkv?pass=`+token+`","type":"video/webm"}`) {
		t.Errorf("player should stream the file with the pass in its source:\n%s", body)
	}
	if strings.Contains(body, "episode-one") {
		t.Error("player page should not contain the file body")
	}
	if !strings.Contains(body, "skipButtons: { backward: skipSeconds, forward: skipSeconds }") {
		t.Error("player should have the skip buttons turned on")
	}
	// A size rule on the bare <video> element outranks Video.js's fullscreen
	// styles and leaves the picture small inside a fullscreen player.
	if regexp.MustCompile(`(?m)^\s*video\s*\{`).MatchString(body) {
		t.Error("player page must not style the bare video element")
	}

	if rec := do(server, http.MethodGet, "/missing.mp4?watch=1&pass="+token, nil); rec.Code != http.StatusNotFound {
		t.Errorf("player for a missing file: expected 404, got %d", rec.Code)
	}
}

func TestPassWithoutFilesOpensNothing(t *testing.T) {
	server, _ := newAuthServer(t)
	if _, _, err := server.auth.CreatePass("", nil); err == nil {
		t.Error("creating a pass with no files should fail")
	}

	// A pass made before passes were scoped has no files recorded.
	token := "0123456789abcdef0123456789abcdef"
	now := server.auth.now()
	_, err := server.auth.db.Exec(`INSERT INTO passes (token_hash, label, created_at, expires_at) VALUES (?, '', ?, ?)`,
		hashToken(token), now.Unix(), now.Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if rec := do(server, http.MethodGet, "/film.mp4?pass="+token, nil); rec.Code != http.StatusNotFound {
		t.Errorf("unscoped pass: expected 404 for a file, got %d", rec.Code)
	}
	if body := do(server, http.MethodGet, "/?pass="+token, nil).Body.String(); strings.Contains(body, "film.mp4") {
		t.Error("unscoped pass should list nothing")
	}
}

func TestAdminPassNeedsLibraryFiles(t *testing.T) {
	server, _ := newAuthServer(t)
	session, csrf := adminLogin(t, server)

	for _, files := range [][]string{nil, {"../outside.mp4"}, {"nope.mp4"}} {
		rec := do(server, http.MethodPost, "/admin/passes", url.Values{"csrf": {csrf}, "file": files}, session)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("files %v: expected 400, got %d", files, rec.Code)
		}
	}
	if passes, _ := server.auth.ListPasses(); len(passes) != 0 {
		t.Errorf("expected no passes, got %d", len(passes))
	}

	// One file: the link opens the player for it.
	rec := do(server, http.MethodPost, "/admin/passes", url.Values{"csrf": {csrf}, "file": {"shows/ep 1.mkv"}}, session)
	if !regexp.MustCompile(`http://example\.com/[0-9a-f]{32}/[A-Za-z0-9_-]{12}<`).MatchString(rec.Body.String()) {
		t.Errorf("single-file pass should link to the player:\n%s", rec.Body.String())
	}
	passes, _ := server.auth.ListPasses()
	if len(passes) != 1 || len(passes[0].Files) != 1 || passes[0].Files[0] != "shows/ep 1.mkv" {
		t.Errorf("expected the pass to record its file, got %+v", passes)
	}
}
