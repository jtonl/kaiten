package main

import (
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSuggestTitle(t *testing.T) {
	cases := []struct{ name, want string }{
		// SPEC samples
		{"Tenet.2020.2160p.4K.BluRay.x265.10bit.AAC5.1-[YTS.MX].mkv", "Tenet (2020)"},
		{"Tenet (2020) [2160p] [4K] [BluRay] [5.1] [YTS.MX]/Tenet.2020.2160p.4K.BluRay.x265.10bit.AAC5.1-[YTS.MX].mkv", "Tenet (2020)"},
		{"The.Bear.S02E07.Forks.1080p.DSNP.WEB-DL.DDP5.1.H.264-NTb.mkv", "The Bear · S02E07 · Forks"},
		{"[SubsPlease] Sousou no Frieren - 12 (1080p) [ABCD1234].mkv", "Sousou no Frieren · E12"},
		{"www.SomeSite.org - Dune Part Two 2024 1080p WEBRip x264 AAC5.1 [YTS.MX].mp4", "Dune Part Two (2024)"},
		{"Holiday.webm", "Holiday"},
		// Others
		{"Movies/Blade.Runner.2049.2017.1080p.BluRay.x264-GRP.mkv", "Blade Runner 2049 (2017)"},
		{"2001.A.Space.Odyssey.1968.1080p.BluRay.x264-GRP.mkv", "2001 A Space Odyssey (1968)"},
		{"Show.Name.S01E02E03.720p.HDTV.x264-GRP.mkv", "Show Name · S01E02"},
		{"Show.Name.S10E12.The.Finale.720p.HDTV.x264-GRP.mkv", "Show Name · S10E12 · The Finale"},
		{"Show.Name.S03E04.720p.HDTV.x264-GRP.mkv", "Show Name · S03E04"},
		{"Amélie (2001) 1080p.mkv", "Amélie (2001)"},
		{"千と千尋の神隠し 2001 1080p BluRay.mkv", "千と千尋の神隠し (2001)"},
		{"My Holiday Video.mp4", "My Holiday Video"},
		{"clip.mov", "clip"},
		{"a/b/IMG_0042.mp4", "IMG 0042"},
		{"", ""},
		{"www.example.com.mkv", "www.example.com"},
	}
	for _, c := range cases {
		got := SuggestTitle(c.name)
		t.Logf("%q -> %q", c.name, got)
		if got != c.want {
			t.Errorf("SuggestTitle(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}

func submitPass(t *testing.T, server *VideoServer, titles url.Values, files ...string) string {
	t.Helper()
	session, csrf := adminLogin(t, server)
	form := url.Values{"csrf": {csrf}, "file": files}
	for k, v := range titles {
		form[k] = v
	}
	rec := do(server, http.MethodPost, "/admin/passes", form, session)
	m := regexp.MustCompile(`id="new-link">([^<]+)<`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("no pass link: %d %s", rec.Code, rec.Body.String())
	}
	u, err := url.Parse(strings.ReplaceAll(m[1], "&amp;", "&"))
	if err != nil {
		t.Fatal(err)
	}
	return u.Path
}

func TestTitleStorage(t *testing.T) {
	server, _ := newAuthServer(t)
	a := server.auth

	if got := a.TitleFor("film.mp4"); got != "film" {
		t.Fatalf("suggestion = %q", got)
	}
	if err := a.SetTitle("film.mp4", "  The Film  "); err != nil {
		t.Fatal(err)
	}
	if got, ok := a.StoredTitle("film.mp4"); !ok || got != "The Film" {
		t.Fatalf("stored = %q, %v", got, ok)
	}
	if got := a.TitleFor("film.mp4"); got != "The Film" {
		t.Fatalf("TitleFor = %q", got)
	}
	// Equal to the suggestion: nothing stored, and the old override goes.
	if err := a.SetTitle("film.mp4", "film"); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.StoredTitle("film.mp4"); ok {
		t.Fatal("a title equal to the suggestion was stored")
	}
	// Empty and spaces clear.
	a.SetTitle("film.mp4", "Typed")
	a.SetTitle("film.mp4", "   ")
	if _, ok := a.StoredTitle("film.mp4"); ok {
		t.Fatal("spaces did not clear the stored title")
	}
	a.SetTitle("film.mp4", "Typed")
	a.SetTitle("film.mp4", "")
	if _, ok := a.StoredTitle("film.mp4"); ok {
		t.Fatal("an empty title did not clear the stored title")
	}
	// Limit of 200 characters, counted in characters, not bytes.
	a.SetTitle("film.mp4", strings.Repeat("é", 300))
	if got, _ := a.StoredTitle("film.mp4"); len([]rune(got)) != 200 {
		t.Fatalf("stored %d characters", len([]rune(got)))
	}
}

func TestTitlesPersistAcrossReopen(t *testing.T) {
	db := filepath.Join(t.TempDir(), "kaiten.db")
	a, err := OpenAuth(db, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetTitle("film.mp4", "Kept"); err != nil {
		t.Fatal(err)
	}
	a.Close()
	a, err = OpenAuth(db, "pw")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if got := a.TitleFor("film.mp4"); got != "Kept" {
		t.Fatalf("after reopening: %q", got)
	}
}

func TestTitlesMigrateExistingDatabase(t *testing.T) {
	db := filepath.Join(t.TempDir(), "kaiten.db")
	a, err := OpenAuth(db, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`DROP TABLE titles`); err != nil {
		t.Fatal(err)
	}
	a.Close()
	a, err = OpenAuth(db, "pw")
	if err != nil {
		t.Fatalf("a database without the titles table: %v", err)
	}
	defer a.Close()
	if err := a.SetTitle("film.mp4", "Ok"); err != nil {
		t.Fatal(err)
	}
}

func TestAdminTitleFields(t *testing.T) {
	server, _ := newAuthServer(t)
	session, _ := adminLogin(t, server)
	page := do(server, http.MethodGet, "/admin", nil, session).Body.String()
	if !strings.Contains(page, `name="title:film.mp4" value="film" data-suggestion="film" placeholder="film"`) {
		t.Fatalf("no title field for film.mp4:\n%s", page)
	}
	server.auth.SetTitle("film.mp4", `A "quoted" <b>`)
	page = do(server, http.MethodGet, "/admin", nil, session).Body.String()
	if strings.Contains(page, "<b>") || !strings.Contains(page, `data-suggestion="film"`) {
		t.Fatalf("typed title not escaped or suggestion lost:\n%s", page)
	}
}

func TestCreatePassStoresAndClearsTitles(t *testing.T) {
	server, _ := newAuthServer(t)
	a := server.auth

	submitPass(t, server, url.Values{"title:film.mp4": {" Typed <1> "}}, "film.mp4", "other.mp4")
	if got, ok := a.StoredTitle("film.mp4"); !ok || got != "Typed <1>" {
		t.Fatalf("film.mp4 = %q, %v", got, ok)
	}
	// A file whose field is absent keeps what is stored; the suggestion is not stored.
	submitPass(t, server, url.Values{"title:other.mp4": {"other"}}, "film.mp4", "other.mp4")
	if got, _ := a.StoredTitle("film.mp4"); got != "Typed <1>" {
		t.Fatalf("absent field changed the stored title: %q", got)
	}
	if _, ok := a.StoredTitle("other.mp4"); ok {
		t.Fatal("a submitted suggestion was stored")
	}
	// A title for a file not selected is ignored.
	submitPass(t, server, url.Values{"title:other.mp4": {"Nope"}}, "film.mp4")
	if _, ok := a.StoredTitle("other.mp4"); ok {
		t.Fatal("stored a title for a file outside the pass")
	}
	submitPass(t, server, url.Values{"title:film.mp4": {"  "}}, "film.mp4")
	if _, ok := a.StoredTitle("film.mp4"); ok {
		t.Fatal("spaces did not clear the stored title")
	}
}

func TestViewersSeeTitlesEscaped(t *testing.T) {
	server, _ := newAuthServer(t)
	listPath := submitPass(t, server, url.Values{"title:film.mp4": {"Fam <script>x</script> & co"}}, "film.mp4", "shows/ep 1.mkv")

	list := do(server, http.MethodGet, listPath, nil).Body.String()
	if !strings.Contains(list, "Fam &lt;script&gt;x&lt;/script&gt; &amp; co") || strings.Contains(list, "<script>x") {
		t.Fatalf("list does not show the escaped title:\n%s", list)
	}
	if !strings.Contains(list, ">ep 1<") || strings.Contains(list, "ep 1.mkv<") || strings.Contains(list, "film.mp4<") {
		t.Fatalf("list shows a file name:\n%s", list)
	}
	for _, m := range regexp.MustCompile(`href="(/[0-9a-f]{32}/[A-Za-z0-9_-]{12})"`).FindAllStringSubmatch(list, -1) {
		page := do(server, http.MethodGet, m[1], nil).Body.String()
		title := regexp.MustCompile(`<title>([^<]*)</title>`).FindStringSubmatch(page)[1]
		if strings.Contains(title, ".mkv") || strings.Contains(title, ".mp4") || strings.Contains(page, "<script>x") {
			t.Fatalf("player %s: title %q", m[1], title)
		}
	}
}

func TestOldStylePassesStillShowFileNames(t *testing.T) {
	server, _ := newAuthServer(t)
	token := createLegacyPass(t, server.auth, "old", "film.mp4")
	server.auth.SetTitle("film.mp4", "Typed")
	list := do(server, http.MethodGet, "/?pass="+token, nil).Body.String()
	if !strings.Contains(list, ">film.mp4<") || strings.Contains(list, "Typed") {
		t.Fatalf("old-style list:\n%s", list)
	}
	player := do(server, http.MethodGet, "/film.mp4?watch=1&pass="+token, nil).Body.String()
	if !strings.Contains(player, `<span class="player-title">film.mp4</span>`) {
		t.Fatalf("old-style player:\n%s", player)
	}
	checkPlayerChrome(t, player, "film.mp4")
}
