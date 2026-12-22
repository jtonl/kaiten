package main

import (
	"bytes"
	"context"
	"image/jpeg"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFormatDuration(t *testing.T) {
	for _, c := range []struct {
		seconds float64
		want    string
	}{
		{0, "0:00"}, {29.6, "0:30"}, {30, "0:30"}, {59.4, "0:59"}, {60, "1:00"},
		{125, "2:05"}, {3599.4, "59:59"}, {3600, "1:00:00"}, {5025, "1:23:45"}, {36000, "10:00:00"},
	} {
		if got := formatDuration(c.seconds); got != c.want {
			t.Errorf("formatDuration(%v): expected %q, got %q", c.seconds, c.want, got)
		}
	}
}

func newThumbServer(t *testing.T) (*VideoServer, string, string) {
	t.Helper()
	server := newTranscodeServer(t)
	auth, err := OpenAuth(filepath.Join(t.TempDir(), "kaiten.db"), testAdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auth.Close() })
	server.auth = auth
	token, pass, err := auth.CreatePass("", []string{"clip.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	return server, token, pass.Hashes["clip.mp4"]
}

func TestThumbnailRoute(t *testing.T) {
	server, token, hash := newThumbServer(t)
	addr := "/" + token + "/" + hash + "/thumb.jpg"

	start := time.Now()
	rec := do(server, http.MethodGet, addr, nil)
	t.Logf("first thumbnail took %v", time.Since(start))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("thumbnail: got %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	img, err := jpeg.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("not a complete JPEG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 480 || b.Dy() != 360 {
		t.Errorf("expected 480x360 from a 640x480 source, got %v", b)
	}

	cached, _ := filepath.Glob(filepath.Join(server.transcoder.cacheDir, thumbDirName, "*.jpg"))
	if len(cached) != 1 {
		t.Fatalf("expected one cached thumbnail, got %v", cached)
	}
	before, _ := os.Stat(cached[0])
	time.Sleep(20 * time.Millisecond)
	rec = do(server, http.MethodGet, addr, nil)
	after, _ := os.Stat(cached[0])
	if rec.Code != http.StatusOK || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("second request should reuse the cached file: %d, %v then %v", rec.Code, before.ModTime(), after.ModTime())
	}
	if tmp, _ := filepath.Glob(filepath.Join(server.transcoder.cacheDir, thumbDirName, "*.tmp")); len(tmp) != 0 {
		t.Errorf("temporary files left behind: %v", tmp)
	}

	for name, target := range map[string]string{
		"unknown hash":    "/" + token + "/AAAAAAAAAAAA/thumb.jpg",
		"unknown pass":    "/" + strings.Repeat("ab", 16) + "/" + hash + "/thumb.jpg",
		"extra segment":   addr + "/more",
		"other file name": "/" + token + "/" + hash + "/thumb.png",
	} {
		if rec := do(server, http.MethodGet, target, nil); rec.Code != http.StatusNotFound || rec.Body.Len() > 20 {
			t.Errorf("%s: expected a bare 404, got %d %q", name, rec.Code, rec.Body.String())
		}
	}
	// An old-style pass has no thumbnails.
	if rec := do(server, http.MethodGet, "/clip.mp4/thumb.jpg", nil); rec.Code == http.StatusOK {
		t.Error("old-style addresses must not serve thumbnails")
	}
}

func TestThumbnailReplacedFileGetsNewThumbnail(t *testing.T) {
	server, _, _ := newThumbServer(t)
	src := filepath.Join(server.videoDir, "clip.mp4")
	first, err := server.transcoder.thumbPath(src)
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(src, later, later); err != nil {
		t.Fatal(err)
	}
	second, _ := server.transcoder.thumbPath(src)
	if first == second {
		t.Error("a replaced source must be keyed to a new thumbnail")
	}
}

func TestThumbnailListedWithDurationAndSize(t *testing.T) {
	server, token, hash := newThumbServer(t)
	rec := do(server, http.MethodGet, "/"+token+"/", nil)
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("the meta line has a non-ASCII separator, so the charset must be declared: %q", ct)
	}
	page := rec.Body.String()
	for _, want := range []string{
		`<div class="cards">`,
		`<a class="card" href="/` + token + `/` + hash + `">`,
		`<img class="thumb" src="/` + token + `/` + hash + `/thumb.jpg" loading="lazy" alt="">`,
		`<div class="title">clip</div>`,
		`0:20 &#183; `,
	} {
		if !strings.Contains(page, want) && !strings.Contains(page, strings.ReplaceAll(want, "&#183;", "\u00b7")) {
			t.Errorf("list should contain %s:\n%s", want, page)
		}
	}
	if strings.Contains(page, "clip.mp4") {
		t.Error("list must not show the file name")
	}
}

func TestThumbnailSingleFlight(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script")
	}
	server, _, _ := newThumbServer(t)
	tr := server.transcoder
	log := filepath.Join(t.TempDir(), "calls")
	wrapper := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\necho run >> '" + log + "'\nsleep 0.5\nexec '" + tr.ffmpeg + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tr.ffmpeg = wrapper
	src := filepath.Join(server.videoDir, "clip.mp4")

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := tr.Thumbnail(context.Background(), src); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	data, _ := os.ReadFile(log)
	if n := strings.Count(string(data), "run"); n != 1 {
		t.Errorf("six requests for one thumbnail should run ffmpeg once, ran %d times", n)
	}
	if _, err := tr.Thumbnail(context.Background(), src); err != nil {
		t.Error(err)
	}
	data, _ = os.ReadFile(log)
	if n := strings.Count(string(data), "run"); n != 1 {
		t.Errorf("a cached thumbnail must not run ffmpeg again, ran %d times", n)
	}
}

func TestThumbnailMadeWhenPassIsCreated(t *testing.T) {
	server := newTranscodeServer(t)
	auth, err := OpenAuth(filepath.Join(t.TempDir(), "kaiten.db"), testAdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auth.Close() })
	auth.failDelay = 0
	server.auth = auth
	session, csrf := adminLogin(t, server)

	rec := do(server, http.MethodPost, "/admin/passes", url.Values{"csrf": {csrf}, "file": {"clip.mp4"}}, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: got %d", rec.Code)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if cached, _ := filepath.Glob(filepath.Join(server.transcoder.cacheDir, thumbDirName, "*.jpg")); len(cached) == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no thumbnail was made after the pass was created")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestNoThumbnailsWithoutFFmpeg(t *testing.T) {
	server, _ := newAuthServer(t)
	if server.transcoder != nil {
		t.Fatal("this test needs a server without a transcoder")
	}
	token, hashes := newOpaquePass(t, server, "film.mp4")
	page := do(server, http.MethodGet, "/"+token+"/", nil).Body.String()
	if strings.Contains(page, "thumb.jpg") || strings.Contains(page, "<img") {
		t.Errorf("without ffmpeg the list must request no thumbnail:\n%s", page)
	}
	if !strings.Contains(page, `<div class="thumb"></div>`) {
		t.Errorf("without ffmpeg each card needs a placeholder box:\n%s", page)
	}
	if strings.Contains(page, "0:") || !strings.Contains(page, "MB") {
		t.Errorf("without ffprobe the meta line has a size and no duration:\n%s", page)
	}
	if rec := do(server, http.MethodGet, "/"+token+"/"+hashes["film.mp4"]+"/thumb.jpg", nil); rec.Code != http.StatusNotFound {
		t.Errorf("thumb.jpg without ffmpeg: expected 404, got %d", rec.Code)
	}
}

func TestRenditionHousekeepingIgnoresThumbnails(t *testing.T) {
	server, token, hash := newThumbServer(t)
	tr := server.transcoder
	if rec := do(server, http.MethodGet, "/"+token+"/"+hash+"/thumb.jpg", nil); rec.Code != http.StatusOK {
		t.Fatalf("thumbnail: got %d", rec.Code)
	}
	dir := filepath.Join(tr.cacheDir, thumbDirName)
	// Shapes a rendition-aware sweep would act on: an old directory and a completed marker.
	trap := filepath.Join(dir, "0123456789abcdef")
	if err := os.MkdirAll(trap, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(trap, completeMarker), []byte(`{"name":"x.mp4","height":480}`), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	cached, _ := filepath.Glob(filepath.Join(dir, "*.jpg"))
	for _, p := range append(cached, trap) {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(trap, completeMarker)); err != nil {
		t.Fatal(err)
	}
	tr.sweep()
	if _, err := os.Stat(trap); err != nil {
		t.Error("sweep must not treat the thumbnail directory's contents as renditions")
	}
	if after, _ := filepath.Glob(filepath.Join(dir, "*.jpg")); len(after) != 1 {
		t.Errorf("sweep removed a thumbnail: %v", after)
	}
	if err := os.WriteFile(filepath.Join(trap, completeMarker), []byte(`{"name":"x.mp4","height":480}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := tr.ListPrepared(); len(got) != 0 {
		t.Errorf("ListPrepared must ignore the thumbnail directory, got %+v", got)
	}
}
