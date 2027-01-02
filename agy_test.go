package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The stand-in for the agent CLI is this test binary itself, started through a
// small script written to a temporary directory. TestMain turns the binary
// into the stand-in when AGY_STUB_MODE is set.

func TestMain(m *testing.M) {
	if mode := os.Getenv("AGY_STUB_MODE"); mode != "" {
		agyStubMain(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type stubCall struct {
	Event            string
	Argv             []string
	Cwd              string
	Entries          []string
	StdinBytes       int
	HasAdminPassword bool
	HasKaitenPort    bool
	Quoted           string
}

func agyStubMain(mode string) {
	argv := os.Args[1:]
	prompt := ""
	for i, a := range argv {
		if a == "-p" && i+1 < len(argv) {
			prompt = argv[i+1]
		}
	}
	quoted := ""
	if m := regexp.MustCompile(`"([^"]+)"`).FindStringSubmatch(prompt); m != nil {
		quoted = m[1]
	}
	cwd, _ := os.Getwd()
	entries, _ := os.ReadDir(".")
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	var stdin bytes.Buffer
	stdin.ReadFrom(os.Stdin)
	_, hasPw := os.LookupEnv("KAITEN_ADMIN_PASSWORD")
	_, hasPort := os.LookupEnv("KAITEN_PORT")
	record := func(c stubCall) {
		if path := os.Getenv("AGY_STUB_LOG"); path != "" {
			line, _ := json.Marshal(c)
			f, _ := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			f.Write(append(line, '\n'))
			f.Close()
		}
	}
	record(stubCall{Event: "call", Argv: argv, Cwd: cwd, Entries: names, StdinBytes: stdin.Len(), HasAdminPassword: hasPw, HasKaitenPort: hasPort, Quoted: quoted})
	var delay int
	fmt.Sscan(os.Getenv("AGY_STUB_DELAY_MS"), &delay)
	time.Sleep(time.Duration(delay) * time.Millisecond)
	switch mode {
	case "exit1":
		fmt.Fprintln(os.Stderr, "stub: simulated failure")
		os.Exit(1)
	case "sleep":
		time.Sleep(time.Minute)
	case "raw":
		fmt.Print(os.Getenv("AGY_STUB_RAW"))
	default:
		answer := os.Getenv("AGY_STUB_ANSWER")
		if answer == "" {
			b, _ := json.Marshal(map[string]string{"title": "Agy " + quoted})
			answer = string(b)
		}
		fmt.Printf(`{"conversation_id":"stub","status":"SUCCESS","structured_output":%s}`+"\n", answer)
	}
	record(stubCall{Event: "finished", Quoted: quoted})
}

// setupStub writes the stand-in program and points it at a call log.
func setupStub(t *testing.T, mode string) (program, logPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	program = filepath.Join(dir, "agy-stub")
	if err := os.WriteFile(program, []byte("#!/bin/sh\nexec '"+exe+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	logPath = filepath.Join(dir, "calls.log")
	t.Setenv("AGY_STUB_MODE", mode)
	t.Setenv("AGY_STUB_LOG", logPath)
	return program, logPath
}

func stubCalls(t *testing.T, logPath string) []stubCall {
	t.Helper()
	data, _ := os.ReadFile(logPath)
	var out []stubCall
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var c stubCall
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatalf("stub log: %v", err)
		}
		if c.Event == "call" {
			out = append(out, c)
		}
	}
	return out
}

func waitStubCalls(t *testing.T, logPath string, n int) []stubCall {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if c := stubCalls(t, logPath); len(c) >= n {
			return c
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("expected %d calls to the stand-in, got %d", n, len(stubCalls(t, logPath)))
	return nil
}

// settle gives a call that should not happen time to show itself.
func settle() { time.Sleep(700 * time.Millisecond) }

func waitTitle(t *testing.T, l *agyLookup, path string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if title, ok := l.Title(path); ok {
			return title
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no title for %s", path)
	return ""
}

func waitOutcome(t *testing.T, a *Auth, path, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var got string
	for time.Now().Before(deadline) {
		a.db.QueryRow(`SELECT outcome FROM agy_lookups WHERE path = ?`, path).Scan(&got)
		if got == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("outcome for %s: expected %q, got %q", path, want, got)
}

// newAgyServer is a transcoding server with an admin session and title lookup
// switched on over the stand-in.
func newAgyServer(t *testing.T, mode string) (*VideoServer, *http.Cookie, string, *agyLookup, string) {
	t.Helper()
	program, logPath := setupStub(t, mode)
	server, session, csrf := newStatusServer(t)
	l, err := server.enableAgyWith(program, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return server, session, csrf, l, logPath
}

func copyClip(t *testing.T, server *VideoServer, to string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(server.videoDir, "clip.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	full := filepath.Join(server.videoDir, filepath.FromSlash(to))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAgyOffWhenUnset(t *testing.T) {
	_, logPath := setupStub(t, "answer")
	server, session, _ := newStatusServer(t)
	if server.auth.agy != nil || server.transcoder.onTranscode != nil {
		t.Fatal("nothing should be wired without KAITEN_AGY")
	}
	if rec := do(server, http.MethodGet, "/clip.mp4?hls=480&seg=0", nil, session); rec.Code != http.StatusOK {
		t.Fatalf("segment: %d", rec.Code)
	}
	settle()
	if n := len(stubCalls(t, logPath)); n != 0 {
		t.Errorf("the program ran %d times with KAITEN_AGY unset", n)
	}
	if got := server.auth.TitleFor("clip.mp4"); got != "clip" {
		t.Errorf("parser title expected, got %q", got)
	}
}

func TestAgyStaysOffForUnusablePrograms(t *testing.T) {
	server, _, _ := newStatusServer(t)
	dir := t.TempDir()
	notExec := filepath.Join(dir, "plain")
	if err := os.WriteFile(notExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(dir, "missing"), notExec, dir} {
		if runtime.GOOS == "windows" && p == notExec {
			continue
		}
		if l, err := server.enableAgy(p); err == nil {
			l.Close()
			t.Errorf("%s should not enable title lookup", p)
		}
	}
	if server.auth.agy != nil || server.transcoder.onTranscode != nil {
		t.Error("a refused program must leave nothing wired")
	}
	bare := NewVideoServer("0", t.TempDir())
	if _, err := bare.enableAgy("/bin/sh"); err == nil {
		t.Error("without access control there is no database to record in")
	}
}

func TestAgyRunsOnTranscodeOnly(t *testing.T) {
	server, session, csrf, l, logPath := newAgyServer(t, "answer")

	// None of these is a transcode.
	link := submitPass(t, server, nil, "clip.mp4")
	for _, target := range []string{
		"/", "/clip.mp4?watch=1", "/clip.mp4", "/clip.mp4?hls=480", "/clip.mp4?hls=720",
		link, link + "/thumb.jpg", link + "/file.mp4", link + "/480/index.m3u8",
		"/admin", "/admin/status.json",
	} {
		do(server, http.MethodGet, target, nil, session)
	}
	do(server, http.MethodGet, strings.TrimSuffix(link, link[strings.LastIndex(link, "/"):])+"/", nil)
	settle()
	if n := len(stubCalls(t, logPath)); n != 0 {
		t.Fatalf("browsing sent %d names", n)
	}

	// A viewer's first segment is.
	if rec := do(server, http.MethodGet, link+"/480/0.ts", nil); rec.Code != http.StatusOK {
		t.Fatalf("segment: %d", rec.Code)
	}
	calls := waitStubCalls(t, logPath, 1)
	if calls[0].Quoted != "clip.mp4" {
		t.Errorf("name sent: %q", calls[0].Quoted)
	}
	if got := waitTitle(t, l, "clip.mp4"); got != "Agy clip.mp4" {
		t.Errorf("title: %q", got)
	}

	// Further segments, other qualities, a restart of ffmpeg and a prepare do not send it again.
	do(server, http.MethodGet, link+"/480/0.ts", nil)
	do(server, http.MethodGet, link+"/480/2.ts", nil)
	do(server, http.MethodGet, "/clip.mp4?hls=480&seg=1", nil, session)
	do(server, http.MethodPost, "/admin/prepare", url.Values{"csrf": {csrf}, "height": {"480"}, "file": {"clip.mp4"}}, session)
	settle()
	if n := len(stubCalls(t, logPath)); n != 1 {
		t.Errorf("one name per file expected, %d sent", n)
	}
}

func TestAgyRunsOnPrepare(t *testing.T) {
	server, session, csrf, l, logPath := newAgyServer(t, "answer")
	copyClip(t, server, "second.mp4")
	rec := do(server, http.MethodPost, "/admin/prepare", url.Values{"csrf": {csrf}, "height": {"480"}, "file": {"second.mp4"}}, session)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("prepare: %d", rec.Code)
	}
	calls := waitStubCalls(t, logPath, 1)
	if calls[0].Quoted != "second.mp4" {
		t.Errorf("name sent: %q", calls[0].Quoted)
	}
	waitTitle(t, l, "second.mp4")
	settle()
	if n := len(stubCalls(t, logPath)); n != 1 {
		t.Errorf("%d calls", n)
	}
}

func TestAgyName(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"clip.mp4", "clip.mp4"},
		{"Great.Movie.1999.1080p.BluRay.x264-GRP/gm.mkv", "Great.Movie.1999.1080p.BluRay.x264-GRP"},
		{"Great.Movie.1999.1080p.BluRay.x264-GRP/Great.Movie.1999.mkv", "Great.Movie.1999.mkv"},
		{"Show.Name.S01E05.720p.WEB-GRP/x.mkv", "Show.Name.S01E05.720p.WEB-GRP"},
		{"Movies/Great.Movie.1999.mkv", "Great.Movie.1999.mkv"},
		{"Movies/gm.mkv", "gm.mkv"},
		{"Season 1/ep.mkv", "ep.mkv"},
		{"Great.Movie.1999/CD1/x.mkv", "x.mkv"},
		{"a/b/Holiday.webm", "Holiday.webm"},
		{`He said "hi".mkv`, "He said 'hi'.mkv"},
		{"a\\b.mkv", "a_b.mkv"},
		{"tab\there.mkv", "tab here.mkv"},
	} {
		if got := agyName(c.in); got != c.want {
			t.Errorf("agyName(%q) = %q, want %q", c.in, got, c.want)
		}
		if strings.ContainsAny(agyName(c.in), `/\"`) {
			t.Errorf("agyName(%q) holds a separator or a quote", c.in)
		}
	}
}

func TestAgySendsFolderNameWhenItSaysMore(t *testing.T) {
	server, session, _, _, logPath := newAgyServer(t, "answer")
	copyClip(t, server, "Great.Movie.1999.1080p.BluRay.x264-GRP/gm.mp4")
	copyClip(t, server, "Plain Folder/plain.mp4")
	for _, f := range []string{"Great.Movie.1999.1080p.BluRay.x264-GRP/gm.mp4", "Plain Folder/plain.mp4"} {
		if rec := do(server, http.MethodGet, "/"+strings.ReplaceAll(url.PathEscape(f), "%2F", "/")+"?hls=480&seg=0", nil, session); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", f, rec.Code)
		}
	}
	calls := waitStubCalls(t, logPath, 2)
	settle()
	calls = stubCalls(t, logPath)
	got := map[string]bool{}
	for _, c := range calls {
		got[c.Quoted] = true
	}
	if len(calls) != 2 || !got["Great.Movie.1999.1080p.BluRay.x264-GRP"] || !got["plain.mp4"] {
		t.Errorf("names sent: %+v", got)
	}
}

func TestAgyCallShape(t *testing.T) {
	t.Setenv("KAITEN_ADMIN_PASSWORD", "must-not-leak")
	t.Setenv("KAITEN_PORT", "1234")
	server, session, _, l, logPath := newAgyServer(t, "answer")
	// Something left behind in the working directory is cleared before the run.
	if err := os.MkdirAll(l.workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.workDir, "leftover"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	do(server, http.MethodGet, "/clip.mp4?hls=480&seg=0", nil, session)
	c := waitStubCalls(t, logPath, 1)[0]

	if len(c.Argv) != 9 {
		t.Fatalf("argument vector: %q", c.Argv)
	}
	want := []string{"-p", "", "--output-format", "json", "--json-schema", agySchema, "--print-timeout", "60s", "--disable-slash-commands"}
	for i, w := range want {
		if i != 1 && c.Argv[i] != w {
			t.Errorf("argv[%d] = %q, want %q", i, c.Argv[i], w)
		}
	}
	prompt := c.Argv[1]
	if strings.Count(prompt, `"`) != 2 || c.Quoted != "clip.mp4" || strings.Count(prompt, "clip.mp4") != 1 {
		t.Errorf("the name must appear once, as the only quoted text: %q", prompt)
	}
	if !strings.Contains(prompt, "do not use any tools") || !strings.Contains(prompt, "do not look anything up") || !strings.Contains(prompt, "file name alone") {
		t.Errorf("the prompt must say to answer from the name alone: %q", prompt)
	}
	var schema struct {
		Type       string                     `json:"type"`
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal([]byte(c.Argv[5]), &schema); err != nil || schema.Type != "object" || len(schema.Properties) != 5 || len(schema.Required) != 1 || schema.Required[0] != "title" {
		t.Errorf("schema: %v %+v", err, schema)
	}
	for _, k := range []string{"title", "year", "season", "episode", "episode_title"} {
		if _, ok := schema.Properties[k]; !ok {
			t.Errorf("schema lacks %s", k)
		}
	}

	wantDir, _ := filepath.EvalSymlinks(l.workDir)
	gotDir, _ := filepath.EvalSymlinks(c.Cwd)
	if gotDir != wantDir || filepath.Base(gotDir) != agyDirName {
		t.Errorf("working directory %q, want %q", c.Cwd, l.workDir)
	}
	if strings.HasPrefix(c.Cwd, server.videoDir) || filepath.Base(filepath.Dir(c.Cwd)) == thumbDirName || len(c.Entries) != 0 {
		t.Errorf("the working directory must be empty and outside the library and thumbnails: %q %v", c.Cwd, c.Entries)
	}
	if c.StdinBytes != 0 {
		t.Errorf("standard input held %d bytes", c.StdinBytes)
	}
	if c.HasAdminPassword || !c.HasKaitenPort {
		t.Errorf("environment: admin password %v, own variables %v", c.HasAdminPassword, c.HasKaitenPort)
	}
}

func TestAgyEnvWithoutPassword(t *testing.T) {
	got := agyEnv([]string{"A=1", "KAITEN_ADMIN_PASSWORD=x", "KAITEN_ADMIN_PASSWORD_FILE=y", "OPENSUBTITLES_COM_TOKEN=z", "B=2"})
	if strings.Join(got, ",") != "A=1,KAITEN_ADMIN_PASSWORD_FILE=y,B=2" {
		t.Errorf("got %v", got)
	}
}

// newLookupOnly opens a database and a lookup over it, without a server.
func newLookupOnly(t *testing.T, dbPath, program string, killAfter time.Duration) (*Auth, *agyLookup) {
	t.Helper()
	a, err := OpenAuth(dbPath, testAdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	l, err := newAgyLookup(a.db, program, filepath.Join(t.TempDir(), agyDirName), killAfter)
	if err != nil {
		t.Fatal(err)
	}
	a.agy = l
	t.Cleanup(func() { l.Close(); a.Close() })
	return a, l
}

func TestAgyOncePerPathAcrossReopen(t *testing.T) {
	program, logPath := setupStub(t, "answer")
	dbPath := filepath.Join(t.TempDir(), "kaiten.db")
	a, l := newLookupOnly(t, dbPath, program, 5*time.Second)
	l.Trigger("one.mkv")
	l.Trigger("one.mkv")
	waitTitle(t, l, "one.mkv")
	l.Trigger("one.mkv")
	settle()
	if n := len(stubCalls(t, logPath)); n != 1 {
		t.Fatalf("%d calls", n)
	}
	var name string
	var at int64
	var outcome, title string
	if err := a.db.QueryRow(`SELECT name_sent, at, outcome, title FROM agy_lookups WHERE path = 'one.mkv'`).Scan(&name, &at, &outcome, &title); err != nil {
		t.Fatal(err)
	}
	if name != "one.mkv" || at == 0 || outcome != "success" || title != "Agy one.mkv" {
		t.Errorf("record: %q %d %q %q", name, at, outcome, title)
	}
	l.Close()
	a.Close()

	a2, l2 := newLookupOnly(t, dbPath, program, 5*time.Second)
	if got, ok := l2.Title("one.mkv"); !ok || got != "Agy one.mkv" {
		t.Errorf("title after reopening: %q %v", got, ok)
	}
	if got := a2.SuggestionFor("one.mkv"); got != "Agy one.mkv" {
		t.Errorf("suggestion after reopening: %q", got)
	}
	l2.Trigger("one.mkv")
	settle()
	if n := len(stubCalls(t, logPath)); n != 1 {
		t.Errorf("a recorded success was sent again: %d calls", n)
	}
}

func TestAgyFailureTriedOnceMoreAfterRestart(t *testing.T) {
	program, logPath := setupStub(t, "exit1")
	dbPath := filepath.Join(t.TempDir(), "kaiten.db")
	a, l := newLookupOnly(t, dbPath, program, 5*time.Second)
	l.Trigger("bad.mkv")
	waitOutcome(t, a, "bad.mkv", "failed")
	l.Trigger("bad.mkv")
	l.Trigger("bad.mkv")
	settle()
	if n := len(stubCalls(t, logPath)); n != 1 {
		t.Fatalf("a failure was retried while the process ran: %d calls", n)
	}
	if got := a.SuggestionFor("bad.mkv"); got != "bad" {
		t.Errorf("the parser's suggestion should stay: %q", got)
	}
	l.Close()
	a.Close()

	a2, l2 := newLookupOnly(t, dbPath, program, 5*time.Second)
	l2.Trigger("bad.mkv")
	waitStubCalls(t, logPath, 2)
	waitOutcome(t, a2, "bad.mkv", "failed")
	l2.Close()
	a2.Close()

	_, l3 := newLookupOnly(t, dbPath, program, 5*time.Second)
	l3.Trigger("bad.mkv")
	settle()
	if n := len(stubCalls(t, logPath)); n != 2 {
		t.Errorf("one more try after a restart, no more: %d calls", n)
	}
}

func TestAgyInProgressRowIsNotSentAgain(t *testing.T) {
	program, logPath := setupStub(t, "answer")
	dbPath := filepath.Join(t.TempDir(), "kaiten.db")
	a, l := newLookupOnly(t, dbPath, program, 5*time.Second)
	if _, err := a.db.Exec(`INSERT INTO agy_lookups (path, name_sent, at, outcome, attempts) VALUES ('half.mkv', 'half.mkv', 1, 'in progress', 1)`); err != nil {
		t.Fatal(err)
	}
	l.Close()
	a.Close()
	_, l2 := newLookupOnly(t, dbPath, program, 5*time.Second)
	l2.Trigger("half.mkv")
	settle()
	if n := len(stubCalls(t, logPath)); n != 0 {
		t.Errorf("a run that never finished may have sent the name; %d calls", n)
	}
}

func TestAgyRecordIsWrittenBeforeTheProgramRuns(t *testing.T) {
	program, logPath := setupStub(t, "answer")
	t.Setenv("AGY_STUB_DELAY_MS", "1500")
	a, l := newLookupOnly(t, filepath.Join(t.TempDir(), "kaiten.db"), program, 10*time.Second)
	l.Trigger("slow.mkv")
	waitStubCalls(t, logPath, 1)
	var outcome string
	if err := a.db.QueryRow(`SELECT outcome FROM agy_lookups WHERE path = 'slow.mkv'`).Scan(&outcome); err != nil || outcome != "in progress" {
		t.Errorf("while the program runs the record should say so: %q %v", outcome, err)
	}
	waitOutcome(t, a, "slow.mkv", "success")
}

func TestAgyFailureModes(t *testing.T) {
	good := `{"title":"X"}`
	for _, c := range []struct {
		name, mode, raw string
		killAfter       time.Duration
	}{
		{"non-zero exit", "exit1", "", 5 * time.Second},
		{"timeout", "sleep", "", 400 * time.Millisecond},
		{"not JSON", "raw", "I could not tell.\n", 5 * time.Second},
		{"empty output", "raw", "", 5 * time.Second},
		{"a JSON array", "raw", `[1,2]`, 5 * time.Second},
		{"status FAILED", "raw", `{"status":"FAILED","structured_output":` + good + `}`, 5 * time.Second},
		{"status missing", "raw", `{"structured_output":` + good + `}`, 5 * time.Second},
		{"no structured output", "raw", `{"status":"SUCCESS"}`, 5 * time.Second},
		{"title missing", "raw", `{"status":"SUCCESS","structured_output":{"year":1999}}`, 5 * time.Second},
		{"title empty", "raw", `{"status":"SUCCESS","structured_output":{"title":"  "}}`, 5 * time.Second},
		{"title only control characters", "raw", `{"status":"SUCCESS","structured_output":{"title":"\u0000\u0007"}}`, 5 * time.Second},
		{"title not a string", "raw", `{"status":"SUCCESS","structured_output":{"title":7}}`, 5 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			program, logPath := setupStub(t, c.mode)
			t.Setenv("AGY_STUB_RAW", c.raw)
			var logged bytes.Buffer
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			a, l := newLookupOnly(t, filepath.Join(t.TempDir(), "kaiten.db"), program, c.killAfter)
			start := time.Now()
			l.Trigger("Some.Film.2001.mkv")
			waitOutcome(t, a, "Some.Film.2001.mkv", "failed")
			if time.Since(start) > 10*time.Second {
				t.Error("took too long")
			}
			if len(stubCalls(t, logPath)) != 1 {
				t.Error("expected exactly one call")
			}
			if _, ok := l.Title("Some.Film.2001.mkv"); ok {
				t.Error("a failure must not leave a title")
			}
			if got := a.SuggestionFor("Some.Film.2001.mkv"); got != "Some Film (2001)" {
				t.Errorf("the parser's suggestion should stay, got %q", got)
			}
			line := logged.String()
			if !strings.Contains(line, `agy lookup of "Some.Film.2001.mkv": failed`) || strings.Contains(line, "do not use any tools") || strings.Contains(line, "could not tell") {
				t.Errorf("audit line: %q", line)
			}
		})
	}
}

func TestAgyAuditLineHasNameAndOutcomeOnly(t *testing.T) {
	program, _ := setupStub(t, "answer")
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	a, l := newLookupOnly(t, filepath.Join(t.TempDir(), "kaiten.db"), program, 5*time.Second)
	l.Trigger("Some.Film.2001.mkv")
	waitOutcome(t, a, "Some.Film.2001.mkv", "success")
	l.Close()
	line := strings.TrimSpace(logged.String())
	if !strings.HasSuffix(line, `agy lookup of "Some.Film.2001.mkv": success`) || strings.Count(line, "\n") != 0 {
		t.Errorf("audit line: %q", line)
	}
}

func TestParseAgyAnswer(t *testing.T) {
	wrap := func(so string) []byte {
		return []byte(`{"conversation_id":"c","status":"SUCCESS","response":"x","structured_output":` + so + `}` + "\n")
	}
	for _, c := range []struct{ in, want string }{
		{`{"title":"The Example Voyage","year":2019}`, "The Example Voyage (2019)"},
		{`{"title":"The Bear","season":2,"episode":7,"episode_title":"Forks"}`, "The Bear · S02E07 · Forks"},
		{`{"title":"The Bear","season":2,"episode":7}`, "The Bear · S02E07"},
		{`{"title":"Frieren","episode":12}`, "Frieren · E12"},
		{`{"title":"Holiday"}`, "Holiday"},
		{`{"title":"Tenet","year":"soon"}`, "Tenet"},
		{`{"title":"Tenet","year":2020.5,"season":-1}`, "Tenet"},
		{"{\"title\":\"A\\u0000B\\nC\\u202eD\",\"year\":1999}", "A B CD (1999)"},
		{`{"title":"<b>x</b> & \"q\""}`, `<b>x</b> & "q"`},
	} {
		got, err := parseAgyAnswer(wrap(c.in))
		if err != nil || got != c.want {
			t.Errorf("%s: got %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	long, err := parseAgyAnswer(wrap(`{"title":"` + strings.Repeat("é", 5000) + `","year":1999}`))
	if err != nil || len([]rune(long)) != maxTitleLen {
		t.Errorf("a long title is cut to %d characters: got %d, %v", maxTitleLen, len([]rune(long)), err)
	}
}

func TestAgyHostileAnswer(t *testing.T) {
	hostile := "<script>alert(1)</script><img src=x onerror=alert(2)>\u0000\u0007" + strings.Repeat("A", 5000)
	b, _ := json.Marshal(map[string]any{"title": hostile, "year": 1999})
	t.Setenv("AGY_STUB_ANSWER", string(b))
	server, session, _, l, _ := newAgyServer(t, "answer")
	link := submitPass(t, server, nil, "clip.mp4")
	if rec := do(server, http.MethodGet, link+"/480/0.ts", nil); rec.Code != http.StatusOK {
		t.Fatalf("segment: %d", rec.Code)
	}
	title := waitTitle(t, l, "clip.mp4")
	if len([]rune(title)) > maxTitleLen || strings.ContainsAny(title, "\x00\x07") {
		t.Errorf("title not cleaned: %d characters", len([]rune(title)))
	}
	list := do(server, http.MethodGet, link[:strings.LastIndex(link, "/")+1], nil).Body.String()
	player := do(server, http.MethodGet, link, nil).Body.String()
	admin := do(server, http.MethodGet, "/admin", nil, session).Body.String()
	status := do(server, http.MethodGet, "/admin/status.json", nil, session).Body.String()
	for name, page := range map[string]string{"list": list, "player": player, "admin": admin} {
		if strings.Contains(page, "<script>alert(1)") || strings.Contains(page, "<img src=x") {
			t.Errorf("%s page carries the answer unescaped", name)
		}
	}
	if !strings.Contains(list, "&lt;script&gt;alert(1)") {
		t.Error("the list should show the answer as text")
	}
	if strings.Contains(status, "<script>") {
		t.Error("status.json carries markup unescaped")
	}
}

func TestAgyTypedTitleSurvives(t *testing.T) {
	server, session, _, l, logPath := newAgyServer(t, "answer")
	if err := server.auth.SetTitle("clip.mp4", "Chosen Name"); err != nil {
		t.Fatal(err)
	}
	do(server, http.MethodGet, "/clip.mp4?hls=480&seg=0", nil, session)
	waitStubCalls(t, logPath, 1)
	waitTitle(t, l, "clip.mp4")
	a := server.auth
	if got := a.TitleFor("clip.mp4"); got != "Chosen Name" {
		t.Errorf("viewers should see the typed title, got %q", got)
	}
	title, suggestion := a.titleAndSuggestion("clip.mp4")
	if title != "Chosen Name" || suggestion != "Agy clip.mp4" {
		t.Errorf("admin field: %q / %q", title, suggestion)
	}
	field := regexp.MustCompile(`<input[^>]*name="title:clip.mp4"[^>]*>`).FindString(do(server, http.MethodGet, "/admin", nil, session).Body.String())
	for _, want := range []string{`value="Chosen Name"`, `data-suggestion="Agy clip.mp4"`, `placeholder="Agy clip.mp4"`} {
		if !strings.Contains(field, want) {
			t.Errorf("field %s lacks %s", field, want)
		}
	}
	// Equal to the effective suggestion stores nothing and restores it.
	if err := a.SetTitle("clip.mp4", "Agy clip.mp4"); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.StoredTitle("clip.mp4"); ok {
		t.Error("a title equal to the suggestion should not be stored")
	}
	if got := a.TitleFor("clip.mp4"); got != "Agy clip.mp4" {
		t.Errorf("viewers should now see the suggestion, got %q", got)
	}
	// A title typed earlier, equal to the old parser suggestion, is now typed text.
	if err := a.SetTitle("clip.mp4", "clip"); err != nil {
		t.Fatal(err)
	}
	if got, ok := a.StoredTitle("clip.mp4"); !ok || got != "clip" {
		t.Errorf("the parser's old suggestion differs from the effective one and is stored: %q %v", got, ok)
	}
}

func TestStatusTitles(t *testing.T) {
	server, session, _, l, logPath := newAgyServer(t, "answer")
	copyClip(t, server, "Typed.Title.2005.mp4")
	if err := server.auth.SetTitle("Typed.Title.2005.mp4", "Mine"); err != nil {
		t.Fatal(err)
	}
	find := func(st adminStatus, p string) statusTitle {
		for _, tt := range st.Titles {
			if tt.Path == p {
				return tt
			}
		}
		t.Fatalf("no title entry for %s in %+v", p, st.Titles)
		return statusTitle{}
	}
	st, _ := getStatus(t, server, session)
	if len(st.Titles) != 2 {
		t.Fatalf("titles: %+v", st.Titles)
	}
	if got := find(st, "clip.mp4"); got.Value != "clip" || got.Suggestion != "clip" {
		t.Errorf("before: %+v", got)
	}
	do(server, http.MethodGet, "/clip.mp4?hls=480&seg=0", nil, session)
	do(server, http.MethodGet, "/Typed.Title.2005.mp4?hls=480&seg=0", nil, session)
	waitStubCalls(t, logPath, 2)
	waitTitle(t, l, "clip.mp4")
	waitTitle(t, l, "Typed.Title.2005.mp4")
	st, raw := getStatus(t, server, session)
	if got := find(st, "clip.mp4"); got.Value != "Agy clip.mp4" || got.Suggestion != "Agy clip.mp4" {
		t.Errorf("after: %+v", got)
	}
	if got := find(st, "Typed.Title.2005.mp4"); got.Value != "Mine" || got.Suggestion != "Agy Typed.Title.2005.mp4" {
		t.Errorf("typed: %+v", got)
	}
	for _, key := range []string{`"path"`, `"value"`, `"suggestion"`} {
		if !strings.Contains(raw, key) {
			t.Errorf("status.json lacks %s", key)
		}
	}
	if rec := do(server, http.MethodGet, "/admin/status.json", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a session: %d", rec.Code)
	}
}

func TestAdminRefreshScriptFollowsSuggestions(t *testing.T) {
	server, session, _ := newStatusServer(t)
	page := do(server, http.MethodGet, "/admin", nil, session).Body.String()
	for _, want := range []string{"applyTitles", "document.activeElement", "data-suggestion", "'placeholder'"} {
		if !strings.Contains(page, want) {
			t.Errorf("the refresh script should contain %s", want)
		}
	}
}

func TestTranscodeNotDelayedBySlowLookup(t *testing.T) {
	t.Setenv("AGY_STUB_DELAY_MS", "8000")
	server, session, _, _, logPath := newAgyServer(t, "answer")
	start := time.Now()
	rec := do(server, http.MethodGet, "/clip.mp4?hls=480&seg=0", nil, session)
	took := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("segment: %d", rec.Code)
	}
	waitStubCalls(t, logPath, 1)
	if took > 6*time.Second {
		t.Errorf("the first segment waited for the lookup: %v", took)
	}
	data, _ := os.ReadFile(logPath)
	if strings.Contains(string(data), `"finished"`) {
		t.Error("the stand-in had already answered when the segment was served; the test proves nothing")
	}
}
