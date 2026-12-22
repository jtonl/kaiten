package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMediaInfoQualities(t *testing.T) {
	labels := func(m MediaInfo) string {
		var out []string
		for _, q := range m.Qualities() {
			out = append(out, q.Label())
		}
		return strings.Join(out, ",")
	}
	for _, c := range []struct {
		info MediaInfo
		want string
	}{
		{MediaInfo{Duration: 60, Height: 2160}, "1080p,720p,480p"},
		{MediaInfo{Duration: 60, Height: 1080}, "1080p,720p,480p"},
		{MediaInfo{Duration: 60, Height: 800}, "720p,480p"},
		{MediaInfo{Duration: 60, Height: 360}, ""},
		{MediaInfo{Duration: 0, Height: 2160}, ""},
	} {
		if got := labels(c.info); got != c.want {
			t.Errorf("%+v: expected %q, got %q", c.info, c.want, got)
		}
	}
}

func TestBrowserPlayable(t *testing.T) {
	h264 := MediaInfo{VideoCodec: "h264", AudioCodec: "aac", PixFmt: "yuv420p"}
	for _, c := range []struct {
		name string
		info MediaInfo
		want bool
	}{
		{"a.mp4", h264, true},
		{"a.mkv", h264, true},
		{"a.avi", h264, false},
		{"a.mp4", MediaInfo{VideoCodec: "hevc", AudioCodec: "aac", PixFmt: "yuv420p"}, false},
		{"a.mkv", MediaInfo{VideoCodec: "h264", AudioCodec: "ac3", PixFmt: "yuv420p"}, false},
		{"a.mkv", MediaInfo{VideoCodec: "h264", AudioCodec: "aac", PixFmt: "yuv420p10le"}, false},
		{"a.mp4", MediaInfo{VideoCodec: "h264", PixFmt: "yuv420p"}, true},
	} {
		if got := c.info.BrowserPlayable(c.name); got != c.want {
			t.Errorf("%s %+v: expected %v, got %v", c.name, c.info, c.want, got)
		}
	}
}

func TestPlaylist(t *testing.T) {
	got := Playlist(MediaInfo{Duration: 14.5}, func(i int) string { return fmt.Sprintf("s%d", i) })
	want := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n" +
		"#EXTINF:6.000,\ns0\n#EXTINF:6.000,\ns1\n#EXTINF:2.500,\ns2\n#EXT-X-ENDLIST\n"
	if got != want {
		t.Errorf("unexpected playlist:\n%s", got)
	}
}

// newTranscodeServer returns an open server over a library holding one
// 20-second 640x480 H.264/AAC file. The test is skipped without ffmpeg.
func newTranscodeServer(t *testing.T) *VideoServer {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	out, err := exec.Command(ffmpeg, "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x480:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440",
		"-t", "20", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac",
		filepath.Join(dir, "clip.mp4")).CombinedOutput()
	if err != nil {
		t.Fatalf("generating sample: %v\n%s", err, out)
	}

	transcoder, err := NewTranscoder(filepath.Join(t.TempDir(), "cache"), 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(transcoder.Close)

	server := NewVideoServer("0", dir)
	server.transcoder = transcoder
	return server
}

type segmentProbe struct {
	Height int
	Start  float64
	Codecs string
}

// probeSegment reads a segment back with ffprobe.
func probeSegment(t *testing.T, data []byte) segmentProbe {
	t.Helper()
	f := filepath.Join(t.TempDir(), "seg.ts")
	if err := os.WriteFile(f, data, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-print_format", "json",
		"-show_entries", "stream=codec_name,height,start_time", f).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var p struct {
		Streams []struct {
			CodecName string `json:"codec_name"`
			Height    int    `json:"height"`
			StartTime string `json:"start_time"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatal(err)
	}
	var sp segmentProbe
	for _, st := range p.Streams {
		sp.Codecs += st.CodecName + " "
		if st.Height > 0 {
			sp.Height = st.Height
			sp.Start, _ = strconv.ParseFloat(st.StartTime, 64)
		}
	}
	return sp
}

func TestHLSOnTheFly(t *testing.T) {
	server := newTranscodeServer(t)

	rec := do(server, http.MethodGet, "/clip.mp4?hls=480", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("playlist: expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	segments := regexp.MustCompile(`(?m)^/clip\.mp4\?hls=480&seg=\d+$`).FindAllString(rec.Body.String(), -1)
	if len(segments) != 4 {
		t.Fatalf("expected 4 segments for 20 seconds, got %d:\n%s", len(segments), rec.Body.String())
	}

	// Segment 2 first, as after a seek: ffmpeg has to start in the middle,
	// and the segment must still sit at its own place on the timeline.
	first := probeSegment(t, do(server, http.MethodGet, segments[0], nil).Body.Bytes())
	seeked := do(server, http.MethodGet, segments[2], nil)
	if seeked.Code != http.StatusOK || seeked.Header().Get("Content-Type") != "video/mp2t" {
		t.Fatalf("segment 2: got %d %s", seeked.Code, seeked.Header().Get("Content-Type"))
	}
	third := probeSegment(t, seeked.Body.Bytes())

	if third.Height != 480 || !strings.Contains(third.Codecs, "h264") || !strings.Contains(third.Codecs, "aac") {
		t.Errorf("segment should be 480p H.264/AAC, got %+v", third)
	}
	if gap := third.Start - first.Start; gap < 11.9 || gap > 12.1 {
		t.Errorf("segment 2 should start 12s after segment 0, got %.3fs", gap)
	}

	for target, want := range map[string]int{
		"/clip.mp4?hls=480&seg=4":  http.StatusNotFound, // past the end
		"/clip.mp4?hls=480&seg=-1": http.StatusNotFound,
		"/clip.mp4?hls=480&seg=x":  http.StatusBadRequest,
		"/clip.mp4?hls=1080":       http.StatusNotFound, // above the source
		"/clip.mp4?hls=333":        http.StatusNotFound,
	} {
		if rec := do(server, http.MethodGet, target, nil); rec.Code != want {
			t.Errorf("%s: expected %d, got %d", target, want, rec.Code)
		}
	}
}

func TestHLSRespectsPassScope(t *testing.T) {
	server := newTranscodeServer(t)
	if err := os.WriteFile(filepath.Join(server.videoDir, "other.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	auth, err := OpenAuth(filepath.Join(t.TempDir(), "kaiten.db"), testAdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auth.Close() })
	server.auth = auth
	token, _, _ := auth.CreatePass("", []string{"clip.mp4"})

	if rec := do(server, http.MethodGet, "/clip.mp4?hls=480", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("playlist without a pass: expected 401, got %d", rec.Code)
	}
	if rec := do(server, http.MethodGet, "/other.mp4?hls=480&pass="+token, nil); rec.Code != http.StatusNotFound {
		t.Errorf("playlist outside the pass: expected 404, got %d", rec.Code)
	}
	rec := do(server, http.MethodGet, "/clip.mp4?hls=480&pass="+token, nil)
	if !strings.Contains(rec.Body.String(), "/clip.mp4?hls=480&seg=0&pass="+token) {
		t.Errorf("segment URLs should carry the pass:\n%s", rec.Body.String())
	}

	page := do(server, http.MethodGet, "/clip.mp4?watch=1&pass="+token, nil).Body.String()
	for _, want := range []string{`"label":"Original"`, `"label":"480p","src":"/clip.mp4?hls=480\u0026pass=` + token} {
		if !strings.Contains(page, want) {
			t.Errorf("player page should offer %s", want)
		}
	}
	if strings.Contains(page, `"label":"720p"`) {
		t.Error("player should not offer a quality above the source")
	}
}

func TestPrepare(t *testing.T) {
	server := newTranscodeServer(t)
	tr := server.transcoder
	src := filepath.Join(server.videoDir, "clip.mp4")
	info, err := tr.Probe(src)
	if err != nil {
		t.Fatal(err)
	}
	q, _ := qualityByHeight(480)
	if err := tr.Prepare("clip.mp4", src, info, q); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(60 * time.Second)
	for len(tr.ListPrepared()) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("prepare did not finish: %+v", tr.Jobs())
		}
		time.Sleep(100 * time.Millisecond)
	}
	prepared := tr.ListPrepared()
	if prepared[0].Name != "clip.mp4" || prepared[0].Height != 480 || prepared[0].SizeMB <= 0 {
		t.Errorf("unexpected prepared copy: %+v", prepared[0])
	}
	if len(tr.Jobs()) != 0 {
		t.Errorf("finished job should leave the queue, got %+v", tr.Jobs())
	}
	for i := 0; i < info.Segments(); i++ {
		if rec := do(server, http.MethodGet, "/clip.mp4?hls=480&seg="+strconv.Itoa(i), nil); rec.Code != http.StatusOK {
			t.Errorf("prepared segment %d: expected 200, got %d", i, rec.Code)
		}
	}

	for _, bad := range []string{"", "../x", "a/b/c", "a/.."} {
		if err := tr.DeletePrepared(bad); err == nil {
			t.Errorf("DeletePrepared(%q) should be refused", bad)
		}
	}
	if err := tr.DeletePrepared(prepared[0].Key); err != nil {
		t.Fatal(err)
	}
	if len(tr.ListPrepared()) != 0 {
		t.Error("prepared copy should be gone after delete")
	}
}

func TestAdminPrepare(t *testing.T) {
	server := newTranscodeServer(t)
	auth, err := OpenAuth(filepath.Join(t.TempDir(), "kaiten.db"), testAdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auth.Close() })
	auth.failDelay = 0
	server.auth = auth
	session, csrf := adminLogin(t, server)

	// 1080p of a 480p source would be an upscale.
	rec := do(server, http.MethodPost, "/admin/prepare", url.Values{"csrf": {csrf}, "height": {"1080"}, "file": {"clip.mp4"}}, session)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("prepare above the source: expected 400, got %d", rec.Code)
	}
	rec = do(server, http.MethodPost, "/admin/prepare", url.Values{"csrf": {csrf}, "height": {"480"}, "file": {"../etc/passwd"}}, session)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("prepare outside the library: expected 400, got %d", rec.Code)
	}
	if rec := do(server, http.MethodPost, "/admin/prepare", url.Values{"height": {"480"}, "file": {"clip.mp4"}}, session); rec.Code != http.StatusForbidden {
		t.Errorf("prepare without CSRF token: expected 403, got %d", rec.Code)
	}
	if n := len(server.transcoder.Jobs()) + len(server.transcoder.ListPrepared()); n != 0 {
		t.Fatalf("nothing should be queued yet, got %d", n)
	}

	rec = do(server, http.MethodPost, "/admin/prepare", url.Values{"csrf": {csrf}, "height": {"480"}, "file": {"clip.mp4"}}, session)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("prepare: expected 303, got %d", rec.Code)
	}
	deadline := time.Now().Add(60 * time.Second)
	for len(server.transcoder.ListPrepared()) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("prepare did not finish: %+v", server.transcoder.Jobs())
		}
		time.Sleep(100 * time.Millisecond)
	}
	page := do(server, http.MethodGet, "/admin", nil, session).Body.String()
	if !strings.Contains(page, "Prepared copies") || !strings.Contains(page, ">ready<") {
		t.Error("admin page should list the prepared copy")
	}
}
