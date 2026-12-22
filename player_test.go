package main

import (
	"net/http"
	"strings"
	"testing"
)

// checkPlayerChrome asserts the markup that makes the player fill the window:
// a top bar holding the back link, the title and the direct-link button, and a
// direct-link panel that starts hidden.
func checkPlayerChrome(t *testing.T, body, title string) {
	t.Helper()
	top := strings.Index(body, `<div class="player-top">`)
	back := strings.Index(body, `<a class="player-back"`)
	name := strings.Index(body, `<span class="player-title">`+title+`</span>`)
	toggle := strings.Index(body, `<button type="button" class="direct-toggle" aria-label="Direct link"`)
	if top < 0 || !(top < back && back < name && name < toggle) {
		t.Errorf("top bar should hold the back link, the title and the toggle in that order (%d %d %d %d)", top, back, name, toggle)
	}
	if !strings.Contains(body, `<div class="direct-panel" hidden>`) || !strings.Contains(body, `id="direct"`) {
		t.Error("the direct link should sit in a panel that is hidden by default")
	}
	if strings.Contains(body, "fluid:") {
		t.Error("the player should not use fluid sizing")
	}
	if !strings.Contains(body, "var(--player)") || !strings.Contains(body, "100dvh") {
		t.Error("the page should be black and the player should fill the window")
	}
}

func TestPlayerTitleIsEscapedInTopBar(t *testing.T) {
	server, _ := newAuthServer(t)
	token, pass, err := server.auth.CreatePass("guest", []string{"film.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	server.auth.SetTitle("film.mp4", `<b>"Q" & A</b>`)
	rec := do(server, http.MethodGet, "/"+token+"/"+pass.Hashes["film.mp4"], nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("player: got %d", rec.Code)
	}
	if strings.Contains(body, "<b>") {
		t.Errorf("the title must be HTML-escaped:\n%s", body)
	}
	checkPlayerChrome(t, body, `&lt;b&gt;&#34;Q&#34; &amp; A&lt;/b&gt;`)
	if !strings.Contains(body, `<a class="player-back" href="/`+token+`/"`) {
		t.Error("the back link should return to the pass's list")
	}
}

func TestOldStylePlayerHasTopBar(t *testing.T) {
	server, _ := newAuthServer(t)
	token := createLegacyPass(t, server.auth, "old", "film.mp4")
	body := do(server, http.MethodGet, "/film.mp4?watch=1&pass="+token, nil).Body.String()
	checkPlayerChrome(t, body, "film.mp4")
	if !strings.Contains(body, `<a class="player-back" href="/"`) {
		t.Error("the old-style back link should return to the list")
	}
}
