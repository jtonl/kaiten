package main

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

var paletteProps = []string{
	"--bg: #0B0E14;",
	"--surface: #121722;",
	"--raised: #1A2130;",
	"--border: #273247;",
	"--text: #E6EDF7;",
	"--muted: #8C99AD;",
	"--accent: #5AA2FF;",
	"--accent-hover: #7DB6FF;",
	"--on-accent: #FFFFFF;",
	"--fill: #2563EB;",
	"--success: #4CC38A;",
	"--warning: #E5B454;",
	"--danger: #F4736B;",
	"--player: #000000;",
}

var legacyColours = regexp.MustCompile(`(?i)#(f3f3f3|ddd|b00020|666|333|fff|888|222|1a7f37|007bff)\b`)

func TestThemePalette(t *testing.T) {
	server, _ := newAuthServer(t)
	token := createLegacyPass(t, server.auth, "guest", "film.mp4")
	newToken, newPass, err := server.auth.CreatePass("guest", []string{"film.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	session, _ := adminLogin(t, server)
	pages := map[string]string{
		"gate":               do(server, http.MethodGet, "/", nil).Body.String(),
		"login":              do(server, http.MethodGet, "/admin", nil).Body.String(),
		"admin":              do(server, http.MethodGet, "/admin", nil, session).Body.String(),
		"list":               do(server, http.MethodGet, "/?pass="+token, nil).Body.String(),
		"player":             do(server, http.MethodGet, "/film.mp4?watch=1&pass="+token, nil).Body.String(),
		"list (new-style)":   do(server, http.MethodGet, "/"+newToken+"/", nil).Body.String(),
		"player (new-style)": do(server, http.MethodGet, "/"+newToken+"/"+newPass.Hashes["film.mp4"], nil).Body.String(),
	}
	for name, body := range pages {
		if !strings.Contains(body, "<html") {
			t.Errorf("%s: not an HTML page: %.80q", name, body)
			continue
		}
		for _, p := range paletteProps {
			if !strings.Contains(body, p) {
				t.Errorf("%s page lacks %q", name, p)
			}
		}
		if !strings.Contains(body, `<meta name="color-scheme" content="dark">`) {
			t.Errorf("%s page lacks the color-scheme meta tag", name)
		}
		if m := legacyColours.FindString(body); m != "" {
			t.Errorf("%s page still contains legacy colour %s", name, m)
		}
	}
}
