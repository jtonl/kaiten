package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/moistari/rls"
)

// Subtitles from OpenSubtitles.com.
//
// Off unless OPENSUBTITLES_COM_TOKEN holds an API key. The first time a viewer
// opens a file's player, the best English match is downloaded, converted to
// WebVTT and kept beside the thumbnails; every later visit is served from
// there. What is sent is the file's moviehash and the title, year, season and
// episode parsed from its name.

const (
	// subtitleDirName holds subtitles inside the cache directory. Like the
	// thumbnails, they are not removed by the sweep of transcoded segments.
	subtitleDirName = "subtitles"
	subtitleFile    = "en.vtt" // last part of the address, and of the cached file's name
	subtitleAPI     = "https://api.opensubtitles.com/api/v1"
	subtitleAgent   = "subtitle-client v0.1" // the API refuses requests without one

	subtitleRunLimit   = 45 * time.Second
	subtitleWaitLimit  = 50 * time.Second
	subtitleNoneTTL    = 24 * time.Hour   // before looking again for a file that had no match
	subtitleRetryAfter = 10 * time.Minute // before trying again after a failure
	subtitleSizeLimit  = 8 << 20

	moviehashChunk = 64 << 10
)

var errNoSubtitle = errors.New("no subtitle found")

// subtitleJob is one lookup in progress; waiters block on done.
type subtitleJob struct {
	done chan struct{}
	err  error // valid once done is closed
}

// Subtitles finds, converts and keeps one English subtitle per library file.
type Subtitles struct {
	key    string
	base   string
	dir    string
	client *http.Client
	fps    func(src string) float64 // 0 when unknown
	now    func() time.Time

	mu     sync.Mutex
	jobs   map[string]*subtitleJob
	failed map[string]time.Time

	lane   chan struct{} // one lookup at a time, well inside the API's rate limit
	ctx    context.Context
	cancel context.CancelFunc
}

// NewSubtitles keeps subtitles under cacheDir. fps tells a file's frame rate.
func NewSubtitles(key, cacheDir string, fps func(src string) float64) (*Subtitles, error) {
	dir, err := filepath.Abs(filepath.Join(cacheDir, subtitleDirName))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Subtitles{
		key: key, base: subtitleAPI, dir: dir, client: &http.Client{CheckRedirect: keepKeyHome}, fps: fps, now: time.Now,
		jobs: make(map[string]*subtitleJob), failed: make(map[string]time.Time),
		lane: make(chan struct{}, 1), ctx: ctx, cancel: cancel,
	}, nil
}

// Close abandons lookups in progress.
func (s *Subtitles) Close() { s.cancel() }

// Get returns the path of src's subtitle, fetching it first if it is not
// cached. name is src's library path. Requests for the same file share one lookup.
func (s *Subtitles) Get(ctx context.Context, src, name string) (string, error) {
	fi, err := os.Stat(src)
	if err != nil {
		return "", err
	}
	dst := filepath.Join(s.dir, sourceKey(src, fi)+"."+subtitleFile)
	none := dst + ".none"

	s.mu.Lock()
	// Checked under the lock, so a lookup that has just ended is never repeated.
	if fileExists(dst) {
		s.mu.Unlock()
		return dst, nil
	}
	if fi, err := os.Stat(none); err == nil && s.now().Sub(fi.ModTime()) < subtitleNoneTTL {
		s.mu.Unlock()
		return "", errNoSubtitle
	}
	job := s.jobs[dst]
	if job == nil {
		if at, ok := s.failed[dst]; ok && s.now().Sub(at) < subtitleRetryAfter {
			s.mu.Unlock()
			return "", errNoSubtitle
		}
		job = &subtitleJob{done: make(chan struct{})}
		s.jobs[dst] = job
		// In its own goroutine, so a viewer who leaves does not abandon it.
		go s.run(src, name, dst, none, job)
	}
	s.mu.Unlock()

	timer := time.NewTimer(subtitleWaitLimit)
	defer timer.Stop()
	select {
	case <-job.done:
		if job.err != nil {
			return "", job.err
		}
		return dst, nil
	case <-ctx.Done():
		return "", ctx.Err()
	case <-timer.C:
		return "", errSlow
	}
}

func (s *Subtitles) run(src, name, dst, none string, job *subtitleJob) {
	job.err = s.fetch(src, name, dst)
	s.mu.Lock()
	delete(s.jobs, dst)
	delete(s.failed, dst)
	switch {
	case job.err == nil:
		os.Remove(none)
	case errors.Is(job.err, errNoSubtitle):
		if err := os.WriteFile(none, nil, 0o644); err != nil {
			s.failed[dst] = s.now()
		}
	default:
		s.failed[dst] = s.now()
	}
	s.mu.Unlock()
	if job.err != nil {
		log.Printf("subtitle for %s: %v", path.Base(name), job.err)
	}
	close(job.done)
}

func (s *Subtitles) fetch(src, name, dst string) error {
	select {
	case s.lane <- struct{}{}:
		defer func() { <-s.lane }()
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
	ctx, cancel := context.WithTimeout(s.ctx, subtitleRunLimit)
	defer cancel()

	want := wantedSubtitle(name)
	if s.fps != nil {
		want.fps = s.fps(src)
	}
	best, err := s.search(ctx, src, want)
	if err != nil {
		return err
	}
	srt, err := s.download(ctx, best.fileID())
	if err != nil {
		return err
	}
	vtt, err := srtToVTT(srt)
	if err != nil {
		return err
	}
	// Renamed into place, so a half-written file is never served.
	tmp := dst + ".tmp"
	defer os.Remove(tmp)
	if err := os.WriteFile(tmp, vtt, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	log.Printf("subtitle for %s: %s (file %d)", path.Base(name), best.Release, best.fileID())
	return nil
}

// subtitleWant is what a library file's name says about the video.
type subtitleWant struct {
	title           string
	year            int
	season, episode int
	release         rls.Release
	fps             float64
}

func wantedSubtitle(libraryPath string) subtitleWant {
	name := agyName(libraryPath) // the folder's name when it says more
	if ext := path.Ext(name); videoExtensions[strings.ToLower(ext)] {
		name = strings.TrimSuffix(name, ext)
	}
	r := rls.ParseString(strings.TrimSpace(sitePrefix.ReplaceAllString(name, "")))
	return subtitleWant{title: strings.TrimSpace(r.Title), year: r.Year, season: r.Series, episode: r.Episode, release: r}
}

// foundSubtitle is the part of a search result kaiten reads.
type foundSubtitle struct {
	Release           string  `json:"release"`
	FPS               float64 `json:"fps"`
	HearingImpaired   bool    `json:"hearing_impaired"`
	AITranslated      bool    `json:"ai_translated"`
	MachineTranslated bool    `json:"machine_translated"`
	ForeignPartsOnly  bool    `json:"foreign_parts_only"`
	DownloadCount     int     `json:"download_count"`
	MoviehashMatch    bool    `json:"moviehash_match"`
	Feature           struct {
		ID          int    `json:"feature_id"`
		Title       string `json:"title"`
		Year        int    `json:"year"`
		ParentTitle string `json:"parent_title"`
		Season      int    `json:"season_number"`
		Episode     int    `json:"episode_number"`
	} `json:"feature_details"`
	Files []struct {
		ID int64 `json:"file_id"`
	} `json:"files"`
}

func (f foundSubtitle) fileID() int64 { return f.Files[0].ID }

// search asks for the exact file first and for the title when that is unknown.
func (s *Subtitles) search(ctx context.Context, src string, want subtitleWant) (foundSubtitle, error) {
	if hash, err := moviehash(src); err == nil {
		found, err := s.query(ctx, url.Values{"languages": {"en"}, "moviehash": {hash}})
		if err != nil {
			return foundSubtitle{}, err
		}
		var exact []foundSubtitle
		for _, f := range found {
			if f.MoviehashMatch {
				exact = append(exact, f)
			}
		}
		if best, ok := bestSubtitle(exact, want); ok {
			return best, nil
		}
	}

	if want.title == "" {
		return foundSubtitle{}, errNoSubtitle
	}
	q := url.Values{"languages": {"en"}, "query": {strings.ToLower(want.title)}}
	switch {
	case want.season > 0 && want.episode > 0:
		q.Set("type", "episode")
		q.Set("season_number", strconv.Itoa(want.season))
		q.Set("episode_number", strconv.Itoa(want.episode))
	case want.episode > 0:
		return foundSubtitle{}, errNoSubtitle // an episode of an unknown season could be any
	default:
		q.Set("type", "movie")
		if want.year > 0 {
			q.Set("year", strconv.Itoa(want.year))
		}
	}
	found, err := s.query(ctx, q)
	if err != nil {
		return foundSubtitle{}, err
	}
	if best, ok := bestSubtitle(sameVideo(found, want), want); ok {
		return best, nil
	}
	return foundSubtitle{}, errNoSubtitle
}

// sameVideo keeps the results that are for the wanted film or episode: the
// search also returns titles that only resemble it.
func sameVideo(found []foundSubtitle, want subtitleWant) []foundSubtitle {
	var out []foundSubtitle
	features := make(map[int]bool)
	for _, f := range found {
		if want.episode > 0 {
			if !sameTitle(f.Feature.ParentTitle, want.title) || f.Feature.Season != want.season || f.Feature.Episode != want.episode {
				continue
			}
		} else if !sameTitle(f.Feature.Title, want.title) || (want.year > 0 && f.Feature.Year != want.year) {
			continue
		}
		features[f.Feature.ID] = true
		out = append(out, f)
	}
	// Without a year, films or shows that share a title cannot be told apart.
	if len(features) > 1 && want.year == 0 {
		return nil
	}
	return out
}

func sameTitle(a, b string) bool {
	fold := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return unicode.ToLower(r)
			}
			return -1
		}, strings.ReplaceAll(s, "&", "and"))
	}
	return fold(a) != "" && fold(a) == fold(b)
}

// bestSubtitle picks the result most likely to be good and in time.
func bestSubtitle(found []foundSubtitle, want subtitleWant) (foundSubtitle, bool) {
	type ranked struct {
		foundSubtitle
		rank [5]int // compared in order, higher first
	}
	no := func(b bool) int {
		if b {
			return 0
		}
		return 1
	}
	var all []ranked
	for _, f := range found {
		// A subtitle split over several files does not fit one video.
		if len(f.Files) != 1 || f.ForeignPartsOnly {
			continue
		}
		drifts := f.FPS > 0 && want.fps > 0 && math.Abs(f.FPS-want.fps) > 0.01
		all = append(all, ranked{f, [5]int{
			no(f.AITranslated || f.MachineTranslated),
			no(drifts),
			releaseScore(want.release, rls.ParseString(f.Release)),
			no(f.HearingImpaired),
			f.DownloadCount,
		}})
	}
	if len(all) == 0 {
		return foundSubtitle{}, false
	}
	sort.SliceStable(all, func(i, j int) bool {
		for k := range all[i].rank {
			if all[i].rank[k] != all[j].rank[k] {
				return all[i].rank[k] > all[j].rank[k]
			}
		}
		return false
	})
	return all[0].foundSubtitle, true
}

// releaseScore tells how much two releases have in common that affects timing.
func releaseScore(a, b rls.Release) int {
	same := func(x, y string) bool { return x != "" && strings.EqualFold(x, y) }
	score := 0
	if same(a.Group, b.Group) {
		score += 4
	}
	if same(a.Collection, b.Collection) {
		score += 3
	}
	if same(sourceFamily(a.Source), sourceFamily(b.Source)) {
		score += 2
	}
	return score
}

// sourceFamily groups sources that are cut alike: WEB-DL with WEBRip, a disc with its rip.
func sourceFamily(source string) string {
	s := strings.ToLower(source)
	switch {
	case strings.HasPrefix(s, "web"):
		return "web"
	case strings.Contains(s, "blu"), strings.HasPrefix(s, "bd"), strings.HasPrefix(s, "br"):
		return "disc"
	}
	return s
}

func (s *Subtitles) query(ctx context.Context, q url.Values) ([]foundSubtitle, error) {
	var res struct {
		Data []struct {
			Attributes foundSubtitle `json:"attributes"`
		} `json:"data"`
	}
	// Encode sorts the parameters, which spares the API a redirect.
	if err := s.call(ctx, http.MethodGet, "/subtitles?"+q.Encode(), nil, &res); err != nil {
		return nil, err
	}
	out := make([]foundSubtitle, 0, len(res.Data))
	for _, d := range res.Data {
		out = append(out, d.Attributes)
	}
	return out, nil
}

func (s *Subtitles) download(ctx context.Context, fileID int64) ([]byte, error) {
	body, _ := json.Marshal(map[string]int64{"file_id": fileID})
	var res struct {
		Link string `json:"link"`
	}
	if err := s.call(ctx, http.MethodPost, "/download", body, &res); err != nil {
		return nil, err
	}
	// The link carries its own authorisation and is on another host: no key.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, res.Link, nil)
	if err != nil {
		return nil, errors.New("OpenSubtitles gave no usable link")
	}
	req.Header.Set("User-Agent", subtitleAgent)
	return s.do(req)
}

func (s *Subtitles) call(ctx context.Context, method, pathAndQuery string, body []byte, into any) error {
	req, err := http.NewRequestWithContext(ctx, method, s.base+pathAndQuery, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Api-Key", s.key)
	req.Header.Set("User-Agent", subtitleAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	data, err := s.do(req)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, into); err != nil {
		return fmt.Errorf("OpenSubtitles answer: %w", err)
	}
	return nil
}

// keepKeyHome follows redirects, which the API uses to normalise searches,
// without handing the key to another host.
func keepKeyHome(next *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	if next.URL.Host != via[0].URL.Host || next.URL.Scheme != via[0].URL.Scheme {
		next.Header.Del("Api-Key")
	}
	return nil
}

func (s *Subtitles) do(req *http.Request) ([]byte, error) {
	res, err := s.client.Do(req)
	if err != nil {
		// url.Error repeats the address, which for a download is a credential.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("OpenSubtitles: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, subtitleSizeLimit+1))
	if err != nil {
		return nil, fmt.Errorf("OpenSubtitles: %w", err)
	}
	if len(data) > subtitleSizeLimit {
		return nil, errors.New("OpenSubtitles: answer too long")
	}
	if res.StatusCode != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		return nil, fmt.Errorf("OpenSubtitles: HTTP %d %.200q", res.StatusCode, e.Message)
	}
	return data, nil
}

// moviehash is OpenSubtitles' fingerprint of a file: its size plus the
// little-endian 64-bit words of its first and last 64 KiB.
func moviehash(src string) (string, error) {
	f, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if fi.Size() < 2*moviehashChunk {
		return "", errors.New("file too small to fingerprint")
	}
	sum := uint64(fi.Size())
	buf := make([]byte, moviehashChunk)
	for _, at := range []int64{0, fi.Size() - moviehashChunk} {
		if _, err := f.ReadAt(buf, at); err != nil {
			return "", err
		}
		for i := 0; i < len(buf); i += 8 {
			sum += binary.LittleEndian.Uint64(buf[i:])
		}
	}
	return fmt.Sprintf("%016x", sum), nil
}

var (
	srtTiming    = regexp.MustCompile(`^\s*(\d+):(\d{1,2}):(\d{1,2})[,.](\d{1,3})\s*-->\s*(\d+):(\d{1,2}):(\d{1,2})[,.](\d{1,3})`)
	srtNumber    = regexp.MustCompile(`^\s*\d+\s*$`)
	assOverride  = regexp.MustCompile(`\{\\[^}]*\}`)
	assTop       = regexp.MustCompile(`\{[^}]*\\an[789]`)
	srtKeptTag   = regexp.MustCompile(`(?i)^</?[ibu]>`)
	srtOtherTag  = regexp.MustCompile(`(?i)^</?font[^>]*>`)
	vttCharacter = regexp.MustCompile(`^&(?:amp|lt|gt|nbsp|lrm|rlm|#\d+|#x[0-9a-fA-F]+);`)
)

// srtToVTT converts a SubRip file to WebVTT.
func srtToVTT(srt []byte) ([]byte, error) {
	text := strings.ToValidUTF8(strings.TrimPrefix(string(srt), "\uFEFF"), "")
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\x00", "").Replace(text)

	var out strings.Builder
	out.WriteString("WEBVTT\n")
	cues, start, end, open := 0, 0, 0, false
	var lines []string
	flush := func() {
		if !open || end <= start {
			return
		}
		var kept []string
		for _, l := range lines {
			// A blank line inside a cue would end it.
			if clean := strings.TrimSpace(vttText(l)); clean != "" {
				kept = append(kept, clean)
			}
		}
		if len(kept) == 0 {
			return
		}
		cues++
		settings := ""
		if assTop.MatchString(strings.Join(lines, "")) {
			settings = " line:0"
		}
		fmt.Fprintf(&out, "\n%s --> %s%s\n%s\n", vttTime(start), vttTime(end), settings, strings.Join(kept, "\n"))
	}
	for _, line := range strings.Split(text, "\n") {
		m := srtTiming.FindStringSubmatch(line)
		if m == nil {
			lines = append(lines, line)
			continue
		}
		// The line above a timing is the next cue's number. A cue may itself
		// end in a number, so it is only dropped after a blank line.
		if n := len(lines); n > 1 && srtNumber.MatchString(lines[n-1]) && strings.TrimSpace(lines[n-2]) == "" {
			lines = lines[:n-1]
		}
		flush()
		start, end = srtMillis(m[1:5]), srtMillis(m[5:9])
		lines, open = nil, true
	}
	flush()
	if cues == 0 {
		return nil, errors.New("the subtitle holds no text")
	}
	return []byte(out.String()), nil
}

func srtMillis(p []string) int {
	h, _ := strconv.Atoi(p[0])
	m, _ := strconv.Atoi(p[1])
	s, _ := strconv.Atoi(p[2])
	ms, _ := strconv.Atoi((p[3] + "00")[:3]) // ",5" is half a second
	return ((h*60+m)*60+s)*1000 + ms
}

func vttTime(ms int) string {
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

// vttText keeps italics, bold and underline and makes everything else plain text.
func vttText(line string) string {
	line = assOverride.ReplaceAllString(line, "")
	var b strings.Builder
	for i := 0; i < len(line); {
		rest := line[i:]
		switch line[i] {
		case '<':
			if tag := srtKeptTag.FindString(rest); tag != "" {
				b.WriteString(strings.ToLower(tag))
				i += len(tag)
				continue
			}
			if tag := srtOtherTag.FindString(rest); tag != "" {
				i += len(tag)
				continue
			}
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '&':
			if ref := vttCharacter.FindString(rest); ref != "" {
				b.WriteString(ref)
				i += len(ref)
				continue
			}
			b.WriteString("&amp;")
		default:
			b.WriteByte(line[i])
		}
		i++
	}
	return b.String()
}

// playerSubtitle is the subtitle the player page asks for.
type playerSubtitle struct {
	Src      string `json:"src"`
	Language string `json:"srclang"`
	Label    string `json:"label"`
}

// serveSubtitle answers with the subtitle of the library file name at
// fullPath, or 404 when there is none to be had.
func (s *VideoServer) serveSubtitle(w http.ResponseWriter, r *http.Request, fullPath, name string) {
	if s.subtitles == nil {
		http.NotFound(w, r)
		return
	}
	p, err := s.subtitles.Get(r.Context(), fullPath, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-cache")
	http.ServeFile(w, r, p)
}
