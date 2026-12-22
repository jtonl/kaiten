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
	"log"
	"net/http"
	"net/url"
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
	Files      []string          // library paths the pass can open
	Opaque     bool              // addressed as /{pass}/{video_hash}; false for passes from before that existed
	Hashes     map[string]string // library path to video hash; set when the pass is created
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
	library       func() []FileInfo // videos a pass can be scoped to
	transcoder    *Transcoder       // nil when ffmpeg is not installed
	resolve       func(name string) (string, bool)
	publicURL     *url.URL // base of pass links; nil uses the address of the request

	mu       sync.Mutex
	sessions map[string]adminSession
}

type ctxKey int

const grantKey ctxKey = iota

// Grant is what a usable pass allows: its files, until it expires.
type Grant struct {
	Token   string
	Expires time.Time
	Files   map[string]bool
	Hashes  map[string]string // video hash to library path; only for an opaque pass
}

// grantFrom returns the grant the request was authorised with. There is none
// for an admin session or when access control is off; both see the whole library.
func grantFrom(ctx context.Context) (Grant, bool) {
	g, ok := ctx.Value(grantKey).(Grant)
	return g, ok
}

// passTokenFrom returns the pass token the request was authorised with, if any.
func passTokenFrom(ctx context.Context) string {
	g, _ := grantFrom(ctx)
	return g.Token
}

// OpenAuth opens (creating if needed) the SQLite database at dbPath.
func OpenAuth(dbPath, adminPassword string) (*Auth, error) {
	if adminPassword == "" {
		return nil, errors.New("admin password is empty")
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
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
		last_used_at INTEGER,
		opaque       INTEGER NOT NULL DEFAULT 0
	)`)
	if err == nil {
		_, err = db.Exec(`CREATE TABLE IF NOT EXISTS pass_files (
			pass_id    INTEGER NOT NULL REFERENCES passes(id) ON DELETE CASCADE,
			path       TEXT    NOT NULL,
			video_hash TEXT,
			PRIMARY KEY (pass_id, path)
		)`)
	}
	if err == nil {
		_, err = db.Exec(`CREATE TABLE IF NOT EXISTS titles (
			path  TEXT PRIMARY KEY,
			title TEXT NOT NULL
		)`)
	}
	// A database made before opaque addresses has neither column: its passes
	// become old-style and its files have no hash.
	if err == nil {
		err = addColumn(db, "passes", "opaque", "INTEGER NOT NULL DEFAULT 0")
	}
	if err == nil {
		err = addColumn(db, "pass_files", "video_hash", "TEXT")
	}
	if err == nil {
		_, err = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS pass_files_video_hash ON pass_files (pass_id, video_hash)`)
	}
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

// addColumn adds a column to a table that lacks it.
func addColumn(db *sql.DB, table, column, definition string) error {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := db.Exec("ALTER TABLE " + table + " ADD COLUMN " + column + " " + definition)
	return err
}

const videoHashAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-"

// randomVideoHash returns 12 random characters from [A-Za-z0-9_-].
func randomVideoHash() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = videoHashAlphabet[b[i]&63]
	}
	return string(b), nil
}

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

// CreatePass mints a new-style pass for the given library paths, valid for
// passTTL from now, and returns its token. Each file gets a random video hash,
// returned in the pass's Hashes.
func (a *Auth) CreatePass(label string, files []string) (string, Pass, error) {
	if len(files) == 0 {
		return "", Pass{}, errors.New("a pass needs at least one file")
	}
	token, err := randomToken()
	if err != nil {
		return "", Pass{}, err
	}
	now := a.now()
	p := Pass{Label: label, Files: files, Opaque: true, Hashes: make(map[string]string), CreatedAt: now, ExpiresAt: now.Add(passTTL)}
	used := make(map[string]bool)

	tx, err := a.db.Begin()
	if err != nil {
		return "", Pass{}, err
	}
	defer tx.Rollback()

	// Drop passes that stopped working long enough ago to be of no interest.
	if _, err := tx.Exec(`DELETE FROM passes WHERE expires_at < ?`, now.Add(-passRetention).Unix()); err != nil {
		return "", Pass{}, err
	}
	res, err := tx.Exec(`INSERT INTO passes (token_hash, label, created_at, expires_at, opaque) VALUES (?, ?, ?, ?, 1)`,
		hashToken(token), label, p.CreatedAt.Unix(), p.ExpiresAt.Unix())
	if err != nil {
		return "", Pass{}, err
	}
	p.ID, _ = res.LastInsertId()
	for _, f := range files {
		if _, dup := p.Hashes[f]; dup {
			continue
		}
		hash, err := randomVideoHash()
		for err == nil && used[hash] {
			hash, err = randomVideoHash()
		}
		if err != nil {
			return "", Pass{}, err
		}
		used[hash] = true
		p.Hashes[f] = hash
		if _, err := tx.Exec(`INSERT INTO pass_files (pass_id, path, video_hash) VALUES (?, ?, ?)`, p.ID, f, hash); err != nil {
			return "", Pass{}, err
		}
	}
	return token, p, tx.Commit()
}

// CheckPass returns what the pass for token grants, if it is currently usable,
// whichever way it is addressed.
func (a *Auth) CheckPass(token string) (Grant, bool) {
	return a.lookupPass(token, nil)
}

// checkPass is CheckPass for a pass of one style only: the new-style routes
// accept only opaque passes and the old-style ones only the others.
func (a *Auth) checkPass(token string, opaque bool) (Grant, bool) {
	return a.lookupPass(token, &opaque)
}

func (a *Auth) lookupPass(token string, opaque *bool) (Grant, bool) {
	if token == "" {
		return Grant{}, false
	}
	now := a.now().Unix()
	var id, expires int64
	var isOpaque bool
	err := a.db.QueryRow(`SELECT id, expires_at, opaque FROM passes WHERE token_hash = ? AND revoked_at IS NULL AND expires_at > ?`,
		hashToken(token), now).Scan(&id, &expires, &isOpaque)
	if err != nil || (opaque != nil && isOpaque != *opaque) {
		return Grant{}, false
	}
	g := Grant{Token: token, Expires: time.Unix(expires, 0), Files: make(map[string]bool)}
	if isOpaque {
		g.Hashes = make(map[string]string)
	}
	rows, err := a.db.Query(`SELECT path, video_hash FROM pass_files WHERE pass_id = ?`, id)
	if err != nil {
		return Grant{}, false
	}
	defer rows.Close()
	for rows.Next() {
		var f string
		var hash sql.NullString
		if err := rows.Scan(&f, &hash); err != nil {
			return Grant{}, false
		}
		g.Files[f] = true
		if isOpaque && hash.Valid {
			g.Hashes[hash.String] = f
		}
	}
	// A seeking player sends many requests; record use at most once a minute.
	a.db.Exec(`UPDATE passes SET last_used_at = ? WHERE id = ? AND (last_used_at IS NULL OR last_used_at < ?)`, now, id, now-60)
	return g, true
}

// RevokePass stops a pass from working. Revoking twice keeps the first time.
func (a *Auth) RevokePass(id int64) error {
	_, err := a.db.Exec(`UPDATE passes SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, a.now().Unix(), id)
	return err
}

// ListPasses returns passes newest first.
func (a *Auth) ListPasses() ([]Pass, error) {
	rows, err := a.db.Query(`SELECT id, label, created_at, expires_at, revoked_at, last_used_at, opaque FROM passes ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var passes []Pass
	for rows.Next() {
		var p Pass
		var created, expires int64
		var revoked, used sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Label, &created, &expires, &revoked, &used, &p.Opaque); err != nil {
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
	if err := rows.Err(); err != nil {
		return nil, err
	}

	fileRows, err := a.db.Query(`SELECT pass_id, path FROM pass_files ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer fileRows.Close()
	byPass := make(map[int64][]string)
	for fileRows.Next() {
		var id int64
		var f string
		if err := fileRows.Scan(&id, &f); err != nil {
			return nil, err
		}
		byPass[id] = append(byPass[id], f)
	}
	for i := range passes {
		passes[i].Files = byPass[passes[i].ID]
	}
	return passes, fileRows.Err()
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
		// New-style passes are refused here: they are only valid on their own addresses.
		if g, ok := a.checkPass(token, false); ok {
			// The listing is open to any pass and shows only its files.
			// Anything else has to be one of them; the rest do not exist
			// as far as this pass is concerned.
			if r.URL.Path != "/" && !g.Files[libraryPath(r.URL.Path)] {
				http.Error(w, "File not found", http.StatusNotFound)
				return
			}
			if fromQuery {
				http.SetCookie(w, &http.Cookie{
					Name:     passCookie,
					Value:    token,
					Path:     "/",
					Expires:  g.Expires,
					HttpOnly: true,
					Secure:   requestIsHTTPS(r),
					SameSite: http.SameSiteLaxMode,
				})
			}
			next(w, r.WithContext(context.WithValue(r.Context(), grantKey, g)))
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
	mux.HandleFunc("/admin/status.json", wrap(a.handleStatus))
	mux.HandleFunc("/admin/login", wrap(a.handleLogin))
	mux.HandleFunc("/admin/logout", wrap(a.adminAction(a.handleLogout)))
	mux.HandleFunc("/admin/passes", wrap(a.adminAction(a.handleCreate)))
	mux.HandleFunc("/admin/revoke", wrap(a.adminAction(a.handleRevoke)))
	mux.HandleFunc("/admin/prepare", wrap(a.adminAction(a.handlePrepare)))
	mux.HandleFunc("/admin/prepared/delete", wrap(a.adminAction(a.handleDeletePrepared)))
}

// adminFile is a library file as the admin form shows it: the title field is
// filled with the stored title, or else the suggestion.
type adminFile struct {
	FileInfo
	Title      string
	Suggestion string
}

type adminView struct {
	CSRF    string
	Now     time.Time
	Passes  []Pass
	Library []adminFile
	NewLink string
	Error   string

	CanPrepare bool
	Jobs       []JobView
	Prepared   []Prepared
}

func (a *Auth) renderAdmin(w http.ResponseWriter, s adminSession, newLink, errMsg string) {
	passes, err := a.ListPasses()
	if err != nil {
		http.Error(w, "Error reading passes", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	var library []adminFile
	if a.library != nil {
		for _, f := range a.library() {
			suggestion := SuggestTitle(f.Name)
			title := suggestion
			if t, ok := a.StoredTitle(f.Name); ok {
				title = t
			}
			library = append(library, adminFile{FileInfo: f, Title: title, Suggestion: suggestion})
		}
	}
	if errMsg != "" {
		w.WriteHeader(http.StatusBadRequest)
	}
	view := adminView{CSRF: s.csrf, Now: a.now(), Passes: passes, Library: library, NewLink: newLink, Error: errMsg}
	if a.transcoder != nil && a.resolve != nil {
		view.CanPrepare = true
		view.Jobs = a.transcoder.Jobs()
		view.Prepared = a.transcoder.ListPrepared()
	}
	adminTmpl.Execute(w, view)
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
	a.renderAdmin(w, s, "", "")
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
	// Keep only paths that are in the library right now, so a pass cannot
	// be scoped to something outside it.
	inLibrary := make(map[string]bool)
	if a.library != nil {
		for _, f := range a.library() {
			inLibrary[f.Name] = true
		}
	}
	var files []string
	for _, f := range r.Form["file"] {
		if inLibrary[f] {
			files = append(files, f)
			delete(inLibrary, f)
		}
	}
	if len(files) == 0 {
		a.renderAdmin(w, s, "", "Select at least one file for the pass.")
		return
	}

	token, pass, err := a.CreatePass(label, files)
	if err != nil {
		http.Error(w, "Error creating pass", http.StatusInternalServerError)
		return
	}
	// A file whose title field is absent keeps whatever is stored.
	for _, f := range files {
		if v, ok := r.Form["title:"+f]; ok && len(v) > 0 {
			if err := a.SetTitle(f, v[0]); err != nil {
				log.Printf("storing title for %q: %v", f, err)
			}
		}
	}
	base := "http://" + r.Host
	if requestIsHTTPS(r) {
		base = "https://" + r.Host
	}
	if a.publicURL != nil {
		base = a.publicURL.String()
	}
	// Thumbnails are made in the background; the response does not wait for them.
	if a.transcoder != nil && a.resolve != nil {
		var srcs []string
		for _, f := range files {
			if src, ok := a.resolve(f); ok {
				srcs = append(srcs, src)
			}
		}
		a.transcoder.PrepareThumbnails(srcs)
	}
	// A single-file pass opens straight in the player.
	link := base + "/" + token + "/"
	if len(files) == 1 {
		link += pass.Hashes[files[0]]
	}
	// Rendered directly rather than after a redirect: this response is the
	// only place the token ever appears.
	a.renderAdmin(w, s, link, "")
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

// handlePrepare queues the ticked files for a whole-file transcode.
func (a *Auth) handlePrepare(w http.ResponseWriter, r *http.Request, s adminSession) {
	if a.transcoder == nil || a.resolve == nil {
		http.Error(w, "Transcoding is not available", http.StatusNotFound)
		return
	}
	height, _ := strconv.Atoi(r.FormValue("height"))
	q, ok := qualityByHeight(height)
	if !ok {
		http.Error(w, "Invalid quality", http.StatusBadRequest)
		return
	}
	queued := 0
	for _, name := range r.Form["file"] {
		src, ok := a.resolve(name)
		if !ok {
			continue
		}
		info, err := a.transcoder.Probe(src)
		// A rendition taller than the source would only be an upscale.
		if err != nil || info.Duration <= 0 || q.Height > info.Height {
			continue
		}
		if a.transcoder.Prepare(libraryPath(name), src, info, q) == nil {
			queued++
		}
	}
	if queued == 0 {
		a.renderAdmin(w, s, "", "Select at least one file that is "+q.Label()+" or larger to prepare.")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (a *Auth) handleDeletePrepared(w http.ResponseWriter, r *http.Request, _ adminSession) {
	if a.transcoder == nil {
		http.Error(w, "Transcoding is not available", http.StatusNotFound)
		return
	}
	if err := a.transcoder.DeletePrepared(r.FormValue("key")); err != nil {
		http.Error(w, "Invalid prepared copy", http.StatusBadRequest)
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

const pageStyle = paletteStyle + `
        table { border-collapse: collapse; margin-top: 20px; background: var(--surface); }
        th, td { text-align: left; padding: 8px 16px 8px 8px; border-bottom: 1px solid var(--border); font-size: 14px; }
        th { color: var(--muted); font-weight: 500; }
        .active, .ready { color: var(--success); }
        .expired, .revoked { color: var(--muted); }
        .queued, .running { color: var(--warning); }
        .failed { color: var(--danger); }
        .files { max-height: 320px; overflow-y: auto; background: var(--surface); border: 1px solid var(--border); border-radius: 8px; padding: 8px 12px; margin: 10px 0; max-width: 900px; }
        button.danger { color: var(--danger); border-color: var(--danger); background: transparent; }
        button.danger:hover { background: var(--raised); }
        details { color: var(--text); }
        .files label { display: block; padding: 3px 0; font-size: 14px; }
        .files label[hidden], .files input.title[hidden] { display: none; }
        .files input.title { display: block; margin: 4px 0 6px 22px; width: calc(100% - 22px); box-sizing: border-box; }
        table[hidden], h1[hidden], p[hidden] { display: none; }
        details summary { cursor: pointer; } details ul { margin: 6px 0; padding-left: 18px; }
        form.inline { display: inline; }
        .prepare { margin-left: 16px; }
        @media (max-width: 600px) {
            body { margin: 12px; }
            input[type=text], input[type=password] { width: 100%; box-sizing: border-box; margin-bottom: 8px; }
            table { display: block; overflow-x: auto; }
            .prepare { margin-left: 0; display: block; margin-top: 8px; }
        }`

var gateTmpl = template.Must(template.New("gate").Parse(`<!DOCTYPE html>
<html>
<head>
    <title>kaiten</title>
    <meta name="color-scheme" content="dark">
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
    <meta name="color-scheme" content="dark">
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
    <meta name="color-scheme" content="dark">
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <style>` + pageStyle + `</style>
</head>
<body data-csrf="{{.CSRF}}">
    <h1>Passes</h1>
    {{if .NewLink}}
    <p>New pass link. It is shown only this once:</p>
    <p><span class="link" id="new-link">{{.NewLink}}</span></p>
    {{end}}
    {{if .Error}}<p class="error">{{.Error}}</p>{{end}}
    {{if .Library}}
    <form method="post" action="/admin/passes">
        <input type="hidden" name="csrf" value="{{.CSRF}}">
        <input type="text" id="filter" placeholder="Filter files" autocomplete="off">
        <button type="button" id="select-shown">Select shown</button>
        <button type="button" id="clear">Clear</button>
        <div class="files" id="files">
            {{range .Library}}<label><input type="checkbox" name="file" value="{{.Name}}"> {{.Name}} <span class="muted">({{printf "%.0f" .SizeMB}} MB)</span>
                <input type="text" class="title" name="title:{{.Name}}" value="{{.Title}}" data-suggestion="{{.Suggestion}}" placeholder="{{.Suggestion}}" maxlength="200" autocomplete="off" hidden></label>
            {{end}}
        </div>
        <input type="text" name="label" placeholder="Who is it for? (optional)" maxlength="80" autocomplete="off">
        <button type="submit">Create 24-hour pass</button>
        {{if .CanPrepare}}
        <span class="prepare">
            <button type="submit" formaction="/admin/prepare" name="height" value="1080">Prepare 1080p</button>
            <button type="submit" formaction="/admin/prepare" name="height" value="720">Prepare 720p</button>
        </span>
        {{end}}
    </form>
    <script>
        var rows = Array.prototype.slice.call(document.querySelectorAll('#files label'));
        function syncTitle(row) {
            var boxes = row.querySelectorAll('input');
            boxes[1].hidden = !boxes[0].checked;
        }
        rows.forEach(function (row) {
            syncTitle(row);
            row.querySelector('input').addEventListener('change', function () { syncTitle(row); });
        });
        document.getElementById('filter').addEventListener('input', function () {
            var q = this.value.toLowerCase();
            rows.forEach(function (row) { row.hidden = row.textContent.toLowerCase().indexOf(q) === -1; });
        });
        document.getElementById('select-shown').addEventListener('click', function () {
            rows.forEach(function (row) { if (!row.hidden) { row.querySelector('input').checked = true; syncTitle(row); } });
        });
        document.getElementById('clear').addEventListener('click', function () {
            rows.forEach(function (row) { row.querySelector('input').checked = false; syncTitle(row); });
        });
    </script>
    {{else}}
    <p class="muted">The library has no videos to make a pass for.</p>
    {{end}}
    <table id="passes"{{if not .Passes}} hidden{{end}}>
        <thead><tr><th>Label</th><th>Files</th><th>Status</th><th>Created</th><th>Expires</th><th>Last used</th><th></th></tr></thead>
        <tbody>
        {{range .Passes}}{{$status := .Status $.Now}}
        <tr data-pass-id="{{.ID}}">
            <td>{{if .Label}}{{.Label}}{{else}}<span class="muted">(no label)</span>{{end}}</td>
            <td>{{if eq (len .Files) 1}}{{index .Files 0}}{{else}}<details><summary>{{len .Files}} files</summary><ul>{{range .Files}}<li>{{.}}</li>{{end}}</ul></details>{{end}}</td>
            <td class="{{$status}}">{{$status}}</td>
            <td>{{stamp .CreatedAt}}</td>
            <td>{{stamp .ExpiresAt}}</td>
            <td class="last-used">{{stampPtr .LastUsedAt}}</td>
            <td>{{if eq $status "active"}}<form class="inline" method="post" action="/admin/revoke">
                <input type="hidden" name="csrf" value="{{$.CSRF}}">
                <input type="hidden" name="id" value="{{.ID}}">
                <button type="submit" class="danger">Revoke</button>
            </form>{{end}}</td>
        </tr>
        {{end}}
        </tbody>
    </table>
    <p class="muted" id="no-passes"{{if .Passes}} hidden{{end}}>No passes yet.</p>
    {{if .CanPrepare}}
    <h1 id="prepared-title" style="margin-top: 40px;"{{if not (or .Jobs .Prepared)}} hidden{{end}}>Prepared copies</h1>
    <table id="prepared"{{if not (or .Jobs .Prepared)}} hidden{{end}}>
        <thead><tr><th>File</th><th>Quality</th><th>Status</th><th>Size</th><th></th></tr></thead>
        <tbody>
        {{range .Jobs}}
        <tr class="job" data-state="{{.State}}" data-key="job:{{.Name}}|{{.Quality}}">
            <td>{{.Name}}</td>
            <td>{{.Quality}}</td>
            <td class="{{if eq .State "failed"}}error{{else if eq .State "queued"}}queued{{else if eq .State "running"}}running{{else}}muted{{end}}"><span class="state">{{.State}}</span>{{if eq .State "running"}} <span class="percent">{{.Percent}}%</span>{{end}}{{if .Error}}<span class="err">: {{.Error}}</span>{{end}}</td>
            <td></td>
            <td></td>
        </tr>
        {{end}}
        {{range .Prepared}}
        <tr data-key="prep:{{.Key}}">
            <td>{{.Name}}</td>
            <td>{{.Height}}p</td>
            <td class="ready">ready</td>
            <td>{{printf "%.0f" .SizeMB}} MB</td>
            <td><form class="inline" method="post" action="/admin/prepared/delete">
                <input type="hidden" name="csrf" value="{{$.CSRF}}">
                <input type="hidden" name="key" value="{{.Key}}">
                <button type="submit" class="danger">Delete</button>
            </form></td>
        </tr>
        {{end}}
        </tbody>
    </table>
    {{end}}
    <p style="margin-top: 30px;"><a href="/">Library</a></p>
    <form method="post" action="/admin/logout">
        <input type="hidden" name="csrf" value="{{.CSRF}}">
        <button type="submit" class="secondary">Sign out</button>
    </form>
    <script>` + refreshScript + `</script>
</body>
</html>`))
