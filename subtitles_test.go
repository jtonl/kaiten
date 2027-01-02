package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const sampleSRT = "\uFEFF1\r\n00:00:01,000 --> 00:00:03,500\r\nHello <i>there</i>\r\n\r\n2\r\n00:00:04,000 --> 00:00:06,000\r\nDÍAS & nights\r\n- two lines\r\n"

// subtitleStub stands in for OpenSubtitles.com.
type subtitleStub struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
	byHash   string // JSON array answered to a moviehash search
	byTitle  string // JSON array answered to a title search
	srt      string
	status   int // of /download, 200 when 0
	delay    time.Duration
	leaked   bool // the key was sent to the download link
}

func (s *subtitleStub) count(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func newSubtitleStub(t *testing.T) *subtitleStub {
	t.Helper()
	stub := &subtitleStub{byHash: "[]", byTitle: "[]", srt: sampleSRT}
	stub.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		stub.requests = append(stub.requests, r.Method+" "+r.URL.RequestURI())
		if r.URL.Path == "/link.srt" {
			stub.leaked = stub.leaked || r.Header.Get("Api-Key") != ""
			fmt.Fprint(w, stub.srt)
			return
		}
		if r.Header.Get("Api-Key") != "test-key" || r.Header.Get("User-Agent") != subtitleAgent {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /subtitles":
			time.Sleep(stub.delay)
			if r.URL.Query().Has("moviehash") {
				fmt.Fprintf(w, `{"data":%s}`, stub.byHash)
				return
			}
			fmt.Fprintf(w, `{"data":%s}`, stub.byTitle)
		case "POST /download":
			if stub.status != 0 {
				w.WriteHeader(stub.status)
				fmt.Fprint(w, `{"message":"missing token"}`)
				return
			}
			fmt.Fprintf(w, `{"link":%q,"remaining":9}`, stub.URL+"/link.srt")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(stub.Close)
	return stub
}

// result is one search result in the API's shape.
func result(id int, title string, year int, release string, fps float64, extra string) string {
	if extra != "" {
		extra = "," + extra
	}
	return fmt.Sprintf(`{"attributes":{"release":%q,"fps":%v,"files":[{"file_id":%d}],"feature_details":{"feature_id":%d,"title":%q,"year":%d}%s}}`,
		release, fps, id, year*1000+len(title), title, year, extra)
}

const quietHarbor = "Quiet.Harbor.2023.1080p.AMZN.WEBRip.DDP5.1.x265.10bit-ALPHA.mkv"

// quietHarborResults has the shape of a real search: other films, other cuts and a machine translation.
var quietHarborResults = "[" + strings.Join([]string{
	result(101, "Quiet Addiction", 2023, "Quiet.Addiction.2023.WEBRip.x264-AMZN", 23.98, `"download_count":64080`),
	result(102, "Quiet Harbor", 2023, "Quiet.Harbor.2023.2160p.4K.WEB.x265.10bit.AAC5.1-GAMMA", 24, `"download_count":104582`),
	result(103, "Quiet Harbor", 2023, "Quiet.Harbor.2023.1080p.AMZN.WEB-DL.DDP5.1.H.264-BETA", 23.976, `"download_count":23614,"hearing_impaired":true`),
	result(104, "Quiet Harbor", 2023, "Quiet.Harbor.2023.1080p.AMZN.WEB-DL.DDP5.1.H.264-BETA", 23.976, `"download_count":25801`),
	result(105, "Quiet Harbor", 2023, "quiet.harbor.2023.hdr.2160p.web.h265", 23.976, `"download_count":26650`),
	result(106, "Quiet Harbor", 2023, "Quiet.Harbor.2023.1080p.AMZN.WEBRip-ALPHA", 0, `"ai_translated":true`),
}, ",") + "]"

func decodeResults(t *testing.T, data string) []foundSubtitle {
	t.Helper()
	var rows []struct {
		Attributes foundSubtitle `json:"attributes"`
	}
	if err := json.Unmarshal([]byte(data), &rows); err != nil {
		t.Fatal(err)
	}
	var out []foundSubtitle
	for _, r := range rows {
		out = append(out, r.Attributes)
	}
	return out
}

func TestBestSubtitle(t *testing.T) {
	want := wantedSubtitle("files/" + quietHarbor)
	if want.title != "Quiet Harbor" || want.year != 2023 || want.episode != 0 {
		t.Fatalf("parsed %q %d", want.title, want.year)
	}
	want.fps = 24000.0 / 1001
	found := sameVideo(decodeResults(t, quietHarborResults), want)
	if len(found) != 5 {
		t.Errorf("only results for the film itself should stay, got %d", len(found))
	}
	best, ok := bestSubtitle(found, want)
	if !ok || best.fileID() != 104 {
		t.Errorf("expected the AMZN subtitle at the file's frame rate, got %+v", best)
	}

	split := `[{"attributes":{"files":[{"file_id":1},{"file_id":2}]}},{"attributes":{"files":[]}},{"attributes":{"files":[{"file_id":3}],"foreign_parts_only":true}}]`
	if best, ok := bestSubtitle(decodeResults(t, split), want); ok {
		t.Errorf("unusable results should be skipped, got %+v", best)
	}
}

func TestSameVideo(t *testing.T) {
	episode := func(show string, season, number int) string {
		return fmt.Sprintf(`{"attributes":{"files":[{"file_id":1}],"feature_details":{"feature_id":5,"title":"Forks","parent_title":%q,"season_number":%d,"episode_number":%d}}}`, show, season, number)
	}
	want := wantedSubtitle("The.Bear.S02E07.Forks.1080p.WEB.h264-X.mkv")
	found := decodeResults(t, "["+episode("The Bear", 2, 7)+","+episode("The Bear", 2, 8)+","+episode("The Bears", 2, 7)+"]")
	if got := sameVideo(found, want); len(got) != 1 || got[0].Feature.Episode != 7 || got[0].Feature.ParentTitle != "The Bear" {
		t.Errorf("expected only the episode itself, got %+v", got)
	}

	remakes := decodeResults(t, "["+result(1, "Dune", 1984, "a", 0, "")+","+result(2, "Dune", 2021, "b", 0, "")+"]")
	if got := sameVideo(remakes, subtitleWant{title: "dune"}); got != nil {
		t.Errorf("films sharing a title cannot be told apart without a year, got %+v", got)
	}
	if got := sameVideo(remakes, subtitleWant{title: "dune", year: 2021}); len(got) != 1 || got[0].fileID() != 2 {
		t.Errorf("the year should decide, got %+v", got)
	}
}

func TestSRTToVTT(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"bom, crlf, accents, italics": {sampleSRT,
			"WEBVTT\n\n00:00:01.000 --> 00:00:03.500\nHello <i>there</i>\n\n00:00:04.000 --> 00:00:06.000\nDÍAS &amp; nights\n- two lines\n"},
		"a cue ending in a number": {"1\n00:00:01,000 --> 00:00:02,000\nRoom\n12\n\n2\n00:00:03,000 --> 00:00:04,000\nx\n",
			"WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nRoom\n12\n\n00:00:03.000 --> 00:00:04.000\nx\n"},
		"blank line inside a cue": {"1\n00:00:01,000 --> 00:00:02,000\none\n\ntwo\n\n2\n00:00:03,000 --> 00:00:04,000\nx\n",
			"WEBVTT\n\n00:00:01.000 --> 00:00:02.000\none\ntwo\n\n00:00:03.000 --> 00:00:04.000\nx\n"},
		"markup": {"1\n00:00:01,5 --> 01:00:02,000\n{\\an8}<font color=\"red\">I <3 you</font> --> &amp; <b>x</b>\n",
			"WEBVTT\n\n00:00:01.500 --> 01:00:02.000 line:0\nI &lt;3 you --&gt; &amp; <b>x</b>\n"},
		"empty and backwards cues": {"1\n00:00:01,000 --> 00:00:02,000\n\n2\n00:00:05,000 --> 00:00:04,000\nno\n\n3\n00:00:06,000 --> 00:00:07,000\nyes\n",
			"WEBVTT\n\n00:00:06.000 --> 00:00:07.000\nyes\n"},
	} {
		got, err := srtToVTT([]byte(c.in))
		if err != nil || string(got) != c.want {
			t.Errorf("%s: got %q (%v), want %q", name, got, err, c.want)
		}
	}
	if _, err := srtToVTT([]byte("<html>busy</html>")); err == nil {
		t.Error("text without cues is not a subtitle")
	}
}

func TestMoviehash(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v")
	data := make([]byte, 200_000)
	data[0], data[len(data)-1] = 5, 1 // the last byte is the top of a little-endian word
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := moviehash(p); err != nil || got != "0100000000030d45" {
		t.Errorf("got %q (%v)", got, err)
	}
	if err := os.WriteFile(p, data[:1000], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := moviehash(p); err == nil {
		t.Error("a file this small has no fingerprint")
	}
}

// newSubtitleServer is a library holding Quiet Harbor, with the stub behind it.
func newSubtitleServer(t *testing.T) (*VideoServer, *subtitleStub) {
	t.Helper()
	server, _ := newAuthServer(t)
	if err := os.WriteFile(filepath.Join(server.videoDir, quietHarbor), make([]byte, 200_000), 0o644); err != nil {
		t.Fatal(err)
	}
	stub := newSubtitleStub(t)
	stub.byTitle = quietHarborResults
	server.subtitles = newStubSubtitles(t, stub, t.TempDir())
	return server, stub
}

func newStubSubtitles(t *testing.T, stub *subtitleStub, cacheDir string) *Subtitles {
	t.Helper()
	s, err := NewSubtitles("test-key", cacheDir, func(string) float64 { return 24000.0 / 1001 })
	if err != nil {
		t.Fatal(err)
	}
	s.base = stub.URL
	t.Cleanup(s.Close)
	return s
}

func TestSubtitleIsFetchedOnceAndKept(t *testing.T) {
	server, stub := newSubtitleServer(t)
	token, hashes := newOpaquePass(t, server, quietHarbor)
	player := "/" + token + "/" + hashes[quietHarbor]

	page := do(server, http.MethodGet, player, nil).Body.String()
	if !strings.Contains(page, `"src":"`+player+`/en.vtt","srclang":"en"`) {
		t.Errorf("the player should ask for the subtitle:\n%s", page)
	}
	rec := do(server, http.MethodGet, player+"/en.vtt", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/vtt; charset=utf-8" ||
		!strings.HasPrefix(rec.Body.String(), "WEBVTT\n") || !strings.Contains(rec.Body.String(), "DÍAS") {
		t.Fatalf("subtitle: got %d %s %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if stub.count("GET /subtitles?languages=en&moviehash=") != 1 ||
		stub.count("GET /subtitles?languages=en&query=quiet+harbor&type=movie&year=2023") != 1 || stub.leaked {
		t.Errorf("unexpected requests: %v (key leaked: %v)", stub.requests, stub.leaked)
	}

	// Back later with the same pass, and after a restart of kaiten.
	total := len(stub.requests)
	do(server, http.MethodGet, player+"/en.vtt", nil)
	server.subtitles = newStubSubtitles(t, stub, filepath.Dir(server.subtitles.dir))
	again := do(server, http.MethodGet, player+"/en.vtt", nil)
	if again.Code != http.StatusOK || again.Body.String() != rec.Body.String() {
		t.Errorf("the kept subtitle should be served: %d", again.Code)
	}
	// Another pass for the same film shares it.
	other, otherHashes := newOpaquePass(t, server, quietHarbor)
	if rec := do(server, http.MethodGet, "/"+other+"/"+otherHashes[quietHarbor]+"/en.vtt", nil); rec.Code != http.StatusOK {
		t.Errorf("another pass: got %d", rec.Code)
	}
	if len(stub.requests) != total {
		t.Errorf("a kept subtitle needs no request, got %v", stub.requests[total:])
	}

	// A revoked pass opens nothing, kept or not.
	passes, _ := server.auth.ListPasses()
	for _, p := range passes {
		server.auth.RevokePass(p.ID)
	}
	if rec := do(server, http.MethodGet, player+"/en.vtt", nil); rec.Code != http.StatusNotFound {
		t.Errorf("revoked pass: got %d", rec.Code)
	}
}

func TestSubtitlePrefersTheExactFile(t *testing.T) {
	server, stub := newSubtitleServer(t)
	stub.byHash = "[" + result(1, "Whatever", 1999, "x", 0, "") + "," + result(77, "Whatever", 1999, "y", 0, `"moviehash_match":true`) + "]"
	stub.byTitle = "[]"
	if _, err := server.subtitles.Get(t.Context(), filepath.Join(server.videoDir, quietHarbor), quietHarbor); err != nil {
		t.Fatal(err)
	}
	if stub.count("GET /subtitles?") != 1 {
		t.Errorf("a hash match should end the search: %v", stub.requests)
	}
}

func TestSubtitleMissesAndFailuresAreNotHammered(t *testing.T) {
	server, stub := newSubtitleServer(t)
	s := server.subtitles
	now := time.Now()
	s.now = func() time.Time { return now }
	src := filepath.Join(server.videoDir, quietHarbor)
	get := func(wantErr bool, wantRequests bool, when string) {
		t.Helper()
		before := len(stub.requests)
		_, err := s.Get(t.Context(), src, quietHarbor)
		if (err != nil) != wantErr || (len(stub.requests) > before) != wantRequests {
			t.Errorf("%s: err=%v, requests=%v", when, err, stub.requests[before:])
		}
	}

	stub.status = http.StatusUnauthorized
	get(true, true, "refused download")
	get(true, false, "right after a failure")
	now = now.Add(subtitleRetryAfter + time.Second)
	stub.status, stub.byTitle = 0, "[]"
	get(true, true, "ten minutes later, no match")
	now = now.Add(time.Hour)
	get(true, false, "an hour after no match")
	now = now.Add(subtitleNoneTTL)
	stub.byTitle = quietHarborResults
	get(false, true, "a day later")
	get(false, false, "kept")
	if left, _ := filepath.Glob(filepath.Join(s.dir, "*")); len(left) != 1 {
		t.Errorf("only the subtitle should be left, got %v", left)
	}
}

func TestSubtitleSingleFlight(t *testing.T) {
	server, stub := newSubtitleServer(t)
	stub.delay = 100 * time.Millisecond
	src := filepath.Join(server.videoDir, quietHarbor)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := server.subtitles.Get(t.Context(), src, quietHarbor); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := stub.count("POST /download"); n != 1 {
		t.Errorf("viewers arriving together should share one download, got %d", n)
	}
}

func TestSubtitlesOff(t *testing.T) {
	server, _ := newAuthServer(t)
	token, hashes := newOpaquePass(t, server, "film.mp4")
	player := "/" + token + "/" + hashes["film.mp4"]
	if page := do(server, http.MethodGet, player, nil).Body.String(); !regexp.MustCompile(`var subtitle = \s*null\s*;`).MatchString(page) {
		t.Error("without a key the player should not ask for a subtitle")
	}
	if rec := do(server, http.MethodGet, player+"/en.vtt", nil); rec.Code != http.StatusNotFound {
		t.Errorf("without a key: expected 404, got %d", rec.Code)
	}
}

func TestFrameRate(t *testing.T) {
	for in, want := range map[string]float64{"24000/1001": 24000.0 / 1001, "25/1": 25, "0/0": 0, "": 0} {
		if got := frameRate(in); got != want {
			t.Errorf("frameRate(%q) = %v, want %v", in, got, want)
		}
	}
}
