package main

import (
	"bytes"
	"database/sql"
	"log"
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

// newOpaquePass makes a new-style pass for files and returns its token and
// the video hash of each file.
func newOpaquePass(t *testing.T, server *VideoServer, files ...string) (string, map[string]string) {
	t.Helper()
	token, pass, err := server.auth.CreatePass("", files)
	if err != nil {
		t.Fatal(err)
	}
	return token, pass.Hashes
}

func TestMigrationFromOldDatabase(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "kaiten.db")
	old, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// The schema of the build before opaque addresses, holding one pass.
	for _, stmt := range []string{
		`CREATE TABLE passes (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			token_hash   TEXT    NOT NULL UNIQUE,
			label        TEXT    NOT NULL DEFAULT '',
			created_at   INTEGER NOT NULL,
			expires_at   INTEGER NOT NULL,
			revoked_at   INTEGER,
			last_used_at INTEGER
		)`,
		`CREATE TABLE pass_files (
			pass_id INTEGER NOT NULL REFERENCES passes(id) ON DELETE CASCADE,
			path    TEXT    NOT NULL,
			PRIMARY KEY (pass_id, path)
		)`,
	} {
		if _, err := old.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	const oldToken = "0123456789abcdef0123456789abcdef"
	now := time.Now()
	if _, err := old.Exec(`INSERT INTO passes (token_hash, label, created_at, expires_at) VALUES (?, 'old', ?, ?)`,
		hashToken(oldToken), now.Unix(), now.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`INSERT INTO pass_files (pass_id, path) VALUES (1, 'film.mp4')`); err != nil {
		t.Fatal(err)
	}
	old.Close()

	for round := 0; round < 2; round++ { // the second open finds the columns already there
		auth, err := OpenAuth(dbPath, testAdminPassword)
		if err != nil {
			t.Fatalf("open %d: %v", round, err)
		}
		g, ok := auth.CheckPass(oldToken)
		if !ok || g.Hashes != nil || !g.Files["film.mp4"] {
			t.Errorf("old pass should survive as it was, got %+v ok=%v", g, ok)
		}
		if _, ok := auth.checkPass(oldToken, true); ok {
			t.Error("a pass from before the migration must not be new-style")
		}
		passes, err := auth.ListPasses()
		if err != nil || len(passes) != 1+round || passes[len(passes)-1].Opaque || (round == 1 && !passes[0].Opaque) {
			t.Errorf("expected the old pass to stay old-style, got %+v (%v)", passes, err)
		}
		if round == 0 {
			token, pass, err := auth.CreatePass("new", []string{"film.mp4"})
			if err != nil || !pass.Opaque {
				t.Fatalf("create on a migrated database: %+v %v", pass, err)
			}
			if g, ok := auth.checkPass(token, true); !ok || len(g.Hashes) != 1 {
				t.Errorf("new pass on a migrated database: %+v ok=%v", g, ok)
			}
		}
		auth.Close()
	}
}

func TestVideoHashes(t *testing.T) {
	server, _ := newAuthServer(t)
	_, hashes := newOpaquePass(t, server, "film.mp4", "other.mp4", "shows/ep 1.mkv")
	if len(hashes) != 3 {
		t.Fatalf("expected a hash per file, got %v", hashes)
	}
	seen := map[string]bool{}
	for f, h := range hashes {
		if !videoHashPattern.MatchString(h) {
			t.Errorf("%s: hash %q is not 12 characters of [A-Za-z0-9_-]", f, h)
		}
		if seen[h] {
			t.Errorf("hash %q repeated within a pass", h)
		}
		seen[h] = true
	}
	_, again := newOpaquePass(t, server, "film.mp4")
	if again["film.mp4"] == hashes["film.mp4"] {
		t.Error("hashes should be random per pass")
	}
}

func TestOpaqueRoutes(t *testing.T) {
	server, _ := newAuthServer(t)
	token, hashes := newOpaquePass(t, server, "film.mp4", "shows/ep 1.mkv")
	P := "/" + token

	rec := do(server, http.MethodGet, P+"/", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("list: got %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Error("expected Referrer-Policy: no-referrer")
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Error("new-style addresses need no cookie")
	}
	for _, f := range []string{"film.mp4", "shows/ep 1.mkv"} {
		h := hashes[f]
		// The direct link moved from the list to the player page, so that a card is one link.
		if !strings.Contains(body, `href="`+P+"/"+h+`"`) || strings.Contains(body, "/file"+filepath.Ext(f)) {
			t.Errorf("list should link %s by hash:\n%s", f, body)
		}
	}
	if !strings.Contains(body, ">ep 1<") || strings.Contains(body, "shows") || strings.Contains(body, "other.mp4") {
		t.Errorf("list should show titles, not paths, and only the pass's files:\n%s", body)
	}

	if rec := do(server, http.MethodGet, P, nil); rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") != P+"/" {
		t.Errorf("list without slash: got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Player.
	ep := hashes["shows/ep 1.mkv"]
	rec = do(server, http.MethodGet, P+"/"+ep, nil)
	body = rec.Body.String()
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("player: got %d", rec.Code)
	}
	if !strings.Contains(body, `{"label":"Original","src":"`+P+"/"+ep+`/file.mkv","type":"video/webm"}`) {
		t.Errorf("player should source the original from its hash address:\n%s", body)
	}
	for _, leak := range []string{"shows", "ep%201", "pass="} {
		if strings.Contains(body, leak) {
			t.Errorf("player page contains %q", leak)
		}
	}
	if !strings.Contains(body, `<a class="player-back" href="`+P+`/"`) {
		t.Error("the back link should return to the pass's list")
	}
	checkPlayerChrome(t, body, "ep 1")

	// Original file, with and without a range.
	rec = do(server, http.MethodGet, P+"/"+ep+"/file.mkv", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "episode-one" {
		t.Errorf("file: got %d %q", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest(http.MethodGet, P+"/"+ep+"/file.mkv", nil)
	req.Header.Set("Range", "bytes=0-6")
	rec = httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "episode" || rec.Header().Get("Content-Range") != "bytes 0-6/11" {
		t.Errorf("ranged file: got %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Range"))
	}
}

func TestOpaqueRefusals(t *testing.T) {
	server, now := newAuthServer(t)
	token, hashes := newOpaquePass(t, server, "film.mp4", "shows/ep 1.mkv")
	otherToken, otherHashes := newOpaquePass(t, server, "other.mp4")
	film := hashes["film.mp4"]
	P := "/" + token

	revoked, revokedHashes := newOpaquePass(t, server, "film.mp4")
	if err := server.auth.RevokePass(3); err != nil {
		t.Fatal(err)
	}
	expired, expiredHashes := newOpaquePass(t, server, "film.mp4")

	for target, why := range map[string]string{
		P + "/AAAAAAAAAAAA":                                           "unknown hash",
		P + "/" + otherHashes["other.mp4"]:                            "another pass's hash",
		P + "/" + otherHashes["other.mp4"] + "/file.mp4":              "another pass's file",
		"/" + otherToken + "/" + film:                                 "this pass's hash under another pass",
		"/" + strings.Repeat("ab", 16) + "/":                          "unknown pass",
		"/" + strings.Repeat("ab", 16) + "/" + film:                   "unknown pass with a real hash",
		"/" + revoked + "/":                                           "revoked pass list",
		"/" + revoked + "/" + revokedHashes["film.mp4"] + "/file.mp4": "revoked pass file",
		P + "/" + film + "/":                                          "trailing slash on a player",
		P + "/" + film + "/file.mkv":                                  "wrong extension",
		P + "/" + film + "/file":                                      "no extension",
		P + "/" + film + "/film.mp4":                                  "file name",
		P + "/" + film + "/../" + hashes["shows/ep 1.mkv"]:            "dot segments",
		P + "/" + film + "/../../film.mp4":                            "dot segments to a library path",
		P + "/film.mp4":                                               "library path under a pass",
		P + "/shows/ep%201.mkv":                                       "library folder under a pass",
		P + "/" + film + "/480/9.ts":                                  "unplayable rendition",
		P + "/" + film + "/480/x.ts":                                  "malformed segment",
		P + "/" + film + "/480/index.m3u9":                            "malformed playlist",
		P + "/" + film + "/480":                                       "rendition without a file",
		P + "/" + film + "/thumb.jpg":                                 "not yet served",
		P + "//":                                                      "empty segment",
		P + "/" + film + "/file.mp4/x":                                "below the file",
	} {
		rec := do(server, http.MethodGet, target, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s (%s): expected 404, got %d", target, why, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "pass") || strings.Contains(rec.Body.String(), "hash") {
			t.Errorf("%s: a refusal should carry no detail, got %q", target, rec.Body.String())
		}
	}

	*now = now.Add(48 * time.Hour)
	if rec := do(server, http.MethodGet, "/"+expired+"/"+expiredHashes["film.mp4"]+"/file.mp4", nil); rec.Code != http.StatusNotFound {
		t.Errorf("expired pass: expected 404, got %d", rec.Code)
	}
}

func TestOpaquePassRefusedOnOldAddresses(t *testing.T) {
	server, _ := newAuthServer(t)
	token, _ := newOpaquePass(t, server, "film.mp4")
	session, _ := adminLogin(t, server)
	_ = session
	cookie := &http.Cookie{Name: passCookie, Value: token}

	for _, target := range []string{"/?pass=" + token, "/film.mp4?pass=" + token, "/film.mp4?watch=1&pass=" + token, "/film.mp4?hls=480&pass=" + token} {
		rec := do(server, http.MethodGet, target, nil)
		if rec.Code == http.StatusOK || rec.Body.String() == "0123456789" || cookieNamed(rec, passCookie) != nil {
			t.Errorf("%s: a new-style pass was served on an old-style address (%d)", target, rec.Code)
		}
	}
	for _, target := range []string{"/", "/film.mp4"} {
		if rec := do(server, http.MethodGet, target, nil, cookie); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with the pass as a cookie: expected 401, got %d", target, rec.Code)
		}
	}
	passes, _ := server.auth.ListPasses()
	if len(passes) != 1 || passes[0].LastUsedAt != nil {
		t.Errorf("a refused request should not count as use: %+v", passes)
	}
}

func TestOldPassesKeepOldAddresses(t *testing.T) {
	server, _ := newAuthServer(t)
	token := createLegacyPass(t, server.auth, "old", "film.mp4")
	if rec := do(server, http.MethodGet, "/"+token+"/", nil); rec.Code != http.StatusNotFound {
		t.Errorf("an old-style pass has no new-style list, got %d", rec.Code)
	}
	if rec := do(server, http.MethodGet, "/film.mp4?pass="+token, nil); rec.Code != http.StatusOK || rec.Body.String() != "0123456789" {
		t.Errorf("old-style file address: got %d", rec.Code)
	}
	if rec := do(server, http.MethodGet, "/film.mp4?watch=1&pass="+token, nil); rec.Code != http.StatusOK {
		t.Errorf("old-style player address: got %d", rec.Code)
	}
}

func TestAdminLinkShapes(t *testing.T) {
	for _, public := range []string{"", "https://example.com"} {
		server, _ := newAuthServer(t)
		if public != "" {
			u, _ := url.Parse(public)
			server.publicURL = u
		}
		session, csrf := adminLogin(t, server)
		base := "http://example.com"
		if public != "" {
			base = public
		}
		link := func(files ...string) string {
			rec := do(server, http.MethodPost, "/admin/passes", url.Values{"csrf": {csrf}, "file": files}, session)
			m := regexp.MustCompile(`id="new-link">([^<]+)<`).FindStringSubmatch(rec.Body.String())
			if m == nil {
				t.Fatalf("no link in the response: %s", rec.Body.String())
			}
			return m[1]
		}
		if got := link("film.mp4", "other.mp4"); !regexp.MustCompile("^" + regexp.QuoteMeta(base) + `/[0-9a-f]{32}/$`).MatchString(got) {
			t.Errorf("public %q: several files should link to the list, got %s", public, got)
		}
		got := link("film.mp4")
		if !regexp.MustCompile("^" + regexp.QuoteMeta(base) + `/[0-9a-f]{32}/[A-Za-z0-9_-]{12}$`).MatchString(got) {
			t.Errorf("public %q: one file should link to its player, got %s", public, got)
		}
		if strings.Contains(got, "film") || strings.Contains(got, "pass=") {
			t.Errorf("link carries a library path: %s", got)
		}
		if !strings.Contains(do(server, http.MethodGet, "/admin", nil, session).Body.String(), "shows/ep 1.mkv") {
			t.Error("the admin page should still show real paths")
		}
	}
}

func TestLogMasksPassTokens(t *testing.T) {
	for in, want := range map[string]string{
		"/":                                  "/",
		"/film.mp4":                          "/film.mp4",
		"/0123456789abcdef0123456789abcdef":  "/<pass>",
		"/0123456789abcdef0123456789abcdef/": "/<pass>/",
		"/0123456789abcdef0123456789abcdef/AAAAAAAAAAAA/file.mp4": "/<pass>/AAAAAAAAAAAA/file.mp4",
		"/0123456789abcdef0123456789abcde/x":                      "/0123456789abcdef0123456789abcde/x",
	} {
		if got := maskPassPath(in); got != want {
			t.Errorf("maskPassPath(%q) = %q, want %q", in, got, want)
		}
	}

	server, _ := newAuthServer(t)
	token, hashes := newOpaquePass(t, server, "film.mp4")
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	do(server, http.MethodGet, "/"+token+"/", nil)
	do(server, http.MethodGet, "/"+token+"/"+hashes["film.mp4"]+"/file.mp4", nil)
	do(server, http.MethodGet, "/"+token+"/nope", nil)
	if buf.Len() == 0 || !strings.Contains(buf.String(), "/<pass>/") {
		t.Errorf("requests should be logged with the token masked:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), token) {
		t.Errorf("the log holds a pass token:\n%s", buf.String())
	}
}

func TestOpaqueRenditions(t *testing.T) {
	server := newTranscodeServer(t)
	auth, err := OpenAuth(filepath.Join(t.TempDir(), "kaiten.db"), testAdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auth.Close() })
	server.auth = auth
	token, pass, _ := auth.CreatePass("", []string{"clip.mp4"})
	base := "/" + token + "/" + pass.Hashes["clip.mp4"]

	rec := do(server, http.MethodGet, base+"/480/index.m3u8", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "mpegurl") {
		t.Fatalf("playlist: got %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	segments := regexp.MustCompile(`(?m)^\d+\.ts$`).FindAllString(rec.Body.String(), -1)
	if len(segments) != 4 || strings.Contains(rec.Body.String(), "clip") || strings.Contains(rec.Body.String(), "pass=") {
		t.Fatalf("expected 4 plain segment lines, got:\n%s", rec.Body.String())
	}
	seg := do(server, http.MethodGet, base+"/480/"+segments[1], nil)
	if seg.Code != http.StatusOK || seg.Header().Get("Content-Type") != "video/mp2t" || seg.Body.Len() < 1000 || seg.Body.Bytes()[0] != 0x47 {
		t.Errorf("segment: got %d %s %d bytes", seg.Code, seg.Header().Get("Content-Type"), seg.Body.Len())
	}
	for target, want := range map[string]int{
		base + "/480/4.ts":        http.StatusNotFound,
		base + "/1080/index.m3u8": http.StatusNotFound,
		base + "/333/index.m3u8":  http.StatusNotFound,
	} {
		if rec := do(server, http.MethodGet, target, nil); rec.Code != want {
			t.Errorf("%s: expected %d, got %d", target, want, rec.Code)
		}
	}
	page := do(server, http.MethodGet, base, nil).Body.String()
	if !strings.Contains(page, `"label":"480p","src":"`+base+`/480/index.m3u8"`) || strings.Contains(page, "/clip.mp4") {
		t.Errorf("player should offer the rendition by hash address:\n%s", page)
	}
}
