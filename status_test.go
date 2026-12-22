package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// newStatusServer returns a server with admin access and a transcoder, the
// admin session and its form token.
func newStatusServer(t *testing.T) (*VideoServer, *http.Cookie, string) {
	t.Helper()
	server := newTranscodeServer(t)
	auth, err := OpenAuth(filepath.Join(t.TempDir(), "kaiten.db"), testAdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auth.Close() })
	auth.failDelay = 0
	server.auth = auth
	auth.library = server.videoFiles
	session, csrf := adminLogin(t, server)
	return server, session, csrf
}

func getStatus(t *testing.T, server *VideoServer, session *http.Cookie) (adminStatus, string) {
	t.Helper()
	rec := do(server, http.MethodGet, "/admin/status.json", nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("status.json: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("status.json Content-Type: got %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("status.json Cache-Control: got %q", cc)
	}
	var st adminStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("status.json is not JSON: %v", err)
	}
	return st, rec.Body.String()
}

func TestStatusRefusesWithoutSession(t *testing.T) {
	server, _ := newAuthServer(t)
	createLegacyPass(t, server.auth, "secret-label", "film.mp4")
	session, _ := adminLogin(t, server)

	for name, cookie := range map[string]*http.Cookie{
		"no cookie":    nil,
		"wrong cookie": {Name: adminCookie, Value: "nope"},
	} {
		var rec = do(server, http.MethodGet, "/admin/status.json", nil)
		if cookie != nil {
			rec = do(server, http.MethodGet, "/admin/status.json", nil, cookie)
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: expected 401, got %d", name, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "secret-label") || strings.Contains(rec.Body.String(), "film.mp4") {
			t.Errorf("%s: refusal reveals data: %s", name, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: refusal Cache-Control: got %q", name, cc)
		}
	}
	if rec := do(server, http.MethodPost, "/admin/status.json", nil, session); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: expected 405, got %d", rec.Code)
	}
}

func TestStatusPasses(t *testing.T) {
	server, _ := newAuthServer(t)
	session, _ := adminLogin(t, server)

	st, body := getStatus(t, server, session)
	if st.Passes == nil || st.Jobs == nil || st.Prepared == nil || !strings.Contains(body, `"passes":[]`) {
		t.Errorf("empty arrays should be [], got %s", body)
	}

	label := `</script><b>"quoted" & Co`
	token := createLegacyPass(t, server.auth, label, "film.mp4", "other.mp4")
	st, body = getStatus(t, server, session)
	if len(st.Passes) != 1 {
		t.Fatalf("expected one pass, got %s", body)
	}
	p := st.Passes[0]
	if p.Label != label || p.Status != "active" || len(p.Files) != 2 || p.LastUsed != nil || p.ID == 0 {
		t.Errorf("unexpected pass: %+v", p)
	}
	if p.Created == "" || p.Expires == "" {
		t.Errorf("created and expires should be set: %+v", p)
	}
	if strings.Contains(body, "<") || strings.Contains(body, ">") {
		t.Errorf("JSON should escape markup characters: %s", body)
	}
	for _, secret := range []string{token, hashToken(token)} {
		if strings.Contains(body, secret) {
			t.Errorf("body contains a pass token or hash: %s", body)
		}
	}

	// Using the pass sets its last-used time.
	if rec := do(server, http.MethodGet, "/?pass="+token, nil); rec.Code != http.StatusOK {
		t.Fatalf("using the pass: got %d", rec.Code)
	}
	st, _ = getStatus(t, server, session)
	if st.Passes[0].LastUsed == nil {
		t.Error("last_used should be set after the pass is used")
	}

	// Revoking changes the status.
	if err := server.auth.RevokePass(p.ID); err != nil {
		t.Fatal(err)
	}
	st, _ = getStatus(t, server, session)
	if st.Passes[0].Status != "revoked" {
		t.Errorf("expected revoked, got %q", st.Passes[0].Status)
	}
}

func TestStatusJobsAndPrepared(t *testing.T) {
	server, session, _ := newStatusServer(t)
	tr := server.transcoder
	q, _ := qualityByHeight(480)
	tr.mu.Lock()
	tr.jobs = append(tr.jobs,
		&PrepareJob{Name: "<b>queued</b>.mkv", Quality: q, State: "queued"},
		&PrepareJob{Name: "bad.mkv", Quality: q, State: "failed", Error: `ffmpeg said "no" <script>`},
	)
	tr.mu.Unlock()
	dir := filepath.Join(tr.cacheDir, "aaaa", "bbbb")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker, _ := json.Marshal(Prepared{Name: "done.mkv", Height: 720})
	if err := os.WriteFile(filepath.Join(dir, completeMarker), marker, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "0.ts"), make([]byte, 2<<20), 0o644); err != nil {
		t.Fatal(err)
	}

	st, body := getStatus(t, server, session)
	if len(st.Jobs) != 2 || st.Jobs[0].State != "queued" || st.Jobs[0].Quality != "480p" || st.Jobs[0].Name != "<b>queued</b>.mkv" {
		t.Errorf("unexpected jobs: %+v", st.Jobs)
	}
	if st.Jobs[1].State != "failed" || st.Jobs[1].Error != `ffmpeg said "no" <script>` {
		t.Errorf("unexpected failed job: %+v", st.Jobs[1])
	}
	if len(st.Prepared) != 1 {
		t.Fatalf("expected one prepared copy: %s", body)
	}
	if pr := st.Prepared[0]; pr.Name != "done.mkv" || pr.Height != 720 || pr.Key != "aaaa/bbbb" || pr.SizeMB < 1.9 || pr.SizeMB > 2.1 {
		t.Errorf("unexpected prepared copy: %+v", pr)
	}
	if strings.Contains(body, "<") {
		t.Errorf("JSON should escape markup characters: %s", body)
	}
}

func TestAdminPageHooks(t *testing.T) {
	server, session, csrf := newStatusServer(t)
	createLegacyPass(t, server.auth, "viewer", "clip.mp4")
	st, _ := getStatus(t, server, session)
	id := st.Passes[0].ID
	page := do(server, http.MethodGet, "/admin", nil, session).Body.String()
	for _, want := range []string{
		`<table id="passes">`,
		`<tr data-pass-id="` + strconv.FormatInt(id, 10) + `">`,
		`<td class="last-used">never</td>`,
		`<table id="prepared" hidden>`,
		`<h1 id="prepared-title"`,
		`<body data-csrf="` + csrf + `">`,
		`/admin/status.json`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("admin page should contain %s", want)
		}
	}
	if strings.Contains(page, "<table id=\"prepared\">") {
		t.Error("prepared table should be hidden while it has no rows")
	}

	q, _ := qualityByHeight(480)
	tr := server.transcoder
	tr.mu.Lock()
	tr.jobs = append(tr.jobs, &PrepareJob{Name: "clip.mp4", Quality: q, State: "running"})
	tr.mu.Unlock()
	page = do(server, http.MethodGet, "/admin", nil, session).Body.String()
	for _, want := range []string{
		`<table id="prepared">`,
		`<tr class="job" data-state="running"`,
		`<span class="percent">0%</span>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("admin page with a running job should contain %s", want)
		}
	}
}

func TestAdminPageWithoutTranscoder(t *testing.T) {
	server, _ := newAuthServer(t)
	session, _ := adminLogin(t, server)
	page := do(server, http.MethodGet, "/admin", nil, session).Body.String()
	if !strings.Contains(page, `id="passes"`) || strings.Contains(page, `id="prepared"`) {
		t.Error("without a transcoder the page has a passes table and no prepared table")
	}
	st, _ := getStatus(t, server, session)
	if len(st.Jobs) != 0 || len(st.Prepared) != 0 {
		t.Errorf("no jobs or prepared copies expected: %+v", st)
	}
}
