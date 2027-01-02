package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	segmentSeconds  = 6
	segmentWait     = 60 * time.Second
	segmentLookhead = 4 // segments a viewer may be ahead of ffmpeg before it is restarted there
	completeMarker  = "complete.json"
)

var (
	errNoSegment = errors.New("segment does not exist")
	errBusy      = errors.New("too many transcodes running")
	errSlow      = errors.New("timed out waiting for the transcoder")
)

// Quality is a rendition kaiten can transcode to.
type Quality struct {
	Height    int
	VideoKbps int
	AudioKbps int
}

func (q Quality) Label() string { return strconv.Itoa(q.Height) + "p" }

var qualities = []Quality{
	{Height: 1080, VideoKbps: 5000, AudioKbps: 160},
	{Height: 720, VideoKbps: 2800, AudioKbps: 128},
	{Height: 480, VideoKbps: 1400, AudioKbps: 96},
}

func qualityByHeight(h int) (Quality, bool) {
	for _, q := range qualities {
		if q.Height == h {
			return q, true
		}
	}
	return Quality{}, false
}

// MediaInfo is what kaiten needs to know about a source file.
type MediaInfo struct {
	Duration   float64
	Width      int
	Height     int
	VideoCodec string
	AudioCodec string // empty when there is no audio stream
	PixFmt     string
	FPS        float64 // 0 when unknown
	HDR        bool
}

// Qualities returns the renditions worth offering: nothing above the source.
func (m MediaInfo) Qualities() []Quality {
	var out []Quality
	if m.Duration <= 0 || m.Height <= 0 {
		return out
	}
	for _, q := range qualities {
		if q.Height <= m.Height {
			out = append(out, q)
		}
	}
	return out
}

// Segments is the number of HLS segments a rendition has.
func (m MediaInfo) Segments() int {
	return int(math.Ceil(m.Duration / segmentSeconds))
}

// BrowserPlayable reports whether browsers can usually play the file as it
// is. It is a guess from container and codecs; the player falls back to a
// transcode when the browser disagrees.
func (m MediaInfo) BrowserPlayable(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".m4v", ".mov", ".webm", ".mkv":
	default:
		return false
	}
	switch m.VideoCodec {
	case "h264", "vp8", "vp9", "av1":
	default:
		return false
	}
	switch m.AudioCodec {
	case "", "aac", "mp3", "opus", "vorbis", "flac":
	default:
		return false
	}
	return !m.HDR && !strings.Contains(m.PixFmt, "10") && !strings.Contains(m.PixFmt, "12")
}

type session struct {
	dir      string
	cmd      *exec.Cmd
	startSeg int
	high     int // highest segment known to be on disk
	prepare  bool
	lastReq  time.Time
	killed   bool
	stderr   bytes.Buffer

	done  chan struct{} // closed when ffmpeg has exited
	err   error         // valid once done is closed
	ended time.Time     // valid once done is closed
}

func (s *session) running() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

func segmentPath(dir string, i int) string {
	return filepath.Join(dir, fmt.Sprintf("seg-%05d.ts", i))
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// highest advances over segments that have appeared since the last call.
func (s *session) highest() int {
	for fileExists(segmentPath(s.dir, s.high+1)) {
		s.high++
	}
	return s.high
}

// PrepareJob is a request to transcode a whole file ahead of viewing.
type PrepareJob struct {
	Name    string
	Quality Quality
	State   string // queued, running, failed
	Error   string

	src  string
	info MediaInfo
	dir  string
}

// Prepared is a rendition that has been transcoded in full and is kept.
type Prepared struct {
	Key     string `json:"-"`
	Name    string `json:"name"`
	Height  int    `json:"height"`
	SizeMB  float64
	Created time.Time `json:"created"`
}

// Transcoder turns library files into HLS renditions with ffmpeg, on demand
// while someone watches or ahead of time from the prepare queue.
type Transcoder struct {
	ffmpeg      string
	ffprobe     string
	cacheDir    string
	maxSessions int
	idleTimeout time.Duration
	cacheTTL    time.Duration
	tonemap     bool
	onTranscode func(src string) // called when ffmpeg is started for a source file; must not block

	mu        sync.Mutex
	sessions  map[string]*session
	probes    map[string]MediaInfo
	jobs      []*PrepareJob
	thumbJobs map[string]*thumbJob
	thumbSem  chan struct{}
	wake      chan struct{}
	stop      chan struct{}
}

// NewTranscoder returns an error when ffmpeg or ffprobe is not installed.
func NewTranscoder(cacheDir string, maxSessions int) (*Transcoder, error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, err
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		return nil, err
	}
	cacheDir, err = filepath.Abs(cacheDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, err
	}
	t := &Transcoder{
		ffmpeg:      ffmpeg,
		ffprobe:     ffprobe,
		cacheDir:    cacheDir,
		maxSessions: maxSessions,
		idleTimeout: time.Minute,
		cacheTTL:    24 * time.Hour,
		sessions:    make(map[string]*session),
		probes:      make(map[string]MediaInfo),
		thumbJobs:   make(map[string]*thumbJob),
		thumbSem:    make(chan struct{}, thumbParallel),
		wake:        make(chan struct{}, 1),
		stop:        make(chan struct{}),
	}
	// HDR sources need tone mapping, which needs ffmpeg built with zimg.
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-filters").Output(); err == nil {
		t.tonemap = bytes.Contains(out, []byte(" zscale ")) && bytes.Contains(out, []byte(" tonemap "))
	}
	go t.housekeeping()
	go t.prepareWorker()
	return t, nil
}

// Close stops every running ffmpeg.
func (t *Transcoder) Close() {
	close(t.stop)
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range t.sessions {
		t.stopLocked(s)
	}
}

type probeOutput struct {
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
	Streams []struct {
		CodecType     string `json:"codec_type"`
		CodecName     string `json:"codec_name"`
		Width         int    `json:"width"`
		Height        int    `json:"height"`
		PixFmt        string `json:"pix_fmt"`
		ColorTransfer string `json:"color_transfer"`
		FrameRate     string `json:"avg_frame_rate"`
	} `json:"streams"`
}

// sourceKey identifies one version of a source file.
func sourceKey(src string, fi os.FileInfo) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d", src, fi.Size(), fi.ModTime().UnixNano())))
	return hex.EncodeToString(sum[:8])
}

// Probe reads a file's duration, size and codecs, remembering the answer.
func (t *Transcoder) Probe(src string) (MediaInfo, error) {
	fi, err := os.Stat(src)
	if err != nil {
		return MediaInfo{}, err
	}
	key := sourceKey(src, fi)
	t.mu.Lock()
	info, ok := t.probes[key]
	t.mu.Unlock()
	if ok {
		return info, nil
	}

	out, err := exec.Command(t.ffprobe, "-v", "error", "-print_format", "json",
		"-show_entries", "format=duration:stream=codec_type,codec_name,width,height,pix_fmt,color_transfer,avg_frame_rate", src).Output()
	if err != nil {
		return MediaInfo{}, fmt.Errorf("ffprobe: %w", err)
	}
	var p probeOutput
	if err := json.Unmarshal(out, &p); err != nil {
		return MediaInfo{}, fmt.Errorf("ffprobe output: %w", err)
	}
	info.Duration, _ = strconv.ParseFloat(p.Format.Duration, 64)
	for _, st := range p.Streams {
		switch {
		case st.CodecType == "video" && info.VideoCodec == "":
			info.VideoCodec, info.Width, info.Height, info.PixFmt = st.CodecName, st.Width, st.Height, st.PixFmt
			info.FPS = frameRate(st.FrameRate)
			info.HDR = st.ColorTransfer == "smpte2084" || st.ColorTransfer == "arib-std-b67"
		case st.CodecType == "audio" && info.AudioCodec == "":
			info.AudioCodec = st.CodecName
		}
	}

	t.mu.Lock()
	t.probes[key] = info
	t.mu.Unlock()
	return info, nil
}

// frameRate reads ffprobe's "24000/1001".
func frameRate(s string) float64 {
	num, den, _ := strings.Cut(s, "/")
	n, err1 := strconv.ParseFloat(num, 64)
	d, err2 := strconv.ParseFloat(den, 64)
	if err1 != nil || err2 != nil || d == 0 {
		return 0
	}
	return n / d
}

func (t *Transcoder) dirFor(src string, q Quality) (string, error) {
	fi, err := os.Stat(src)
	if err != nil {
		return "", err
	}
	return filepath.Join(t.cacheDir, sourceKey(src, fi), q.Label()), nil
}

// tonemapFilter turns an HDR picture into SDR; it is appended to a scale filter.
const tonemapFilter = ",zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv"

// ffmpegArgs builds the command that writes segments from startSeg onward.
func (t *Transcoder) ffmpegArgs(src, dir string, info MediaInfo, q Quality, startSeg int) []string {
	offset := strconv.Itoa(startSeg * segmentSeconds)
	filter := fmt.Sprintf("scale=-2:%d", q.Height)
	if info.HDR && t.tonemap {
		filter += tonemapFilter
	}
	filter += ",format=yuv420p"

	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error",
		"-ss", offset, "-i", src,
		"-map", "0:v:0", "-map", "0:a:0?", "-sn", "-dn",
		"-vf", filter,
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "23",
		"-maxrate", fmt.Sprintf("%dk", q.VideoKbps), "-bufsize", fmt.Sprintf("%dk", 2*q.VideoKbps),
		// A keyframe exactly every segmentSeconds, so that segment i always
		// covers the same stretch of the film wherever ffmpeg was started.
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", segmentSeconds), "-sc_threshold", "0",
		"-c:a", "aac", "-ac", "2", "-ar", "48000", "-b:a", fmt.Sprintf("%dk", q.AudioKbps),
		// Timestamps carry on from the seek point rather than restarting at zero.
		"-output_ts_offset", offset,
		"-f", "hls", "-hls_time", strconv.Itoa(segmentSeconds), "-hls_list_size", "0",
		"-hls_segment_type", "mpegts", "-hls_flags", "temp_file+independent_segments",
		"-start_number", strconv.Itoa(startSeg),
		"-hls_segment_filename", filepath.Join(dir, "seg-%05d.ts"),
		filepath.Join(dir, "ffmpeg.m3u8"),
	}
	return args
}

// startLocked launches ffmpeg for dir at startSeg. t.mu must be held.
func (t *Transcoder) startLocked(src, dir string, info MediaInfo, q Quality, startSeg int, prepare bool) (*session, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &session{
		dir:      dir,
		startSeg: startSeg,
		high:     startSeg - 1,
		prepare:  prepare,
		lastReq:  time.Now(),
		done:     make(chan struct{}),
	}
	s.cmd = exec.Command(t.ffmpeg, t.ffmpegArgs(src, dir, info, q, startSeg)...)
	s.cmd.Stderr = &s.stderr
	if err := s.cmd.Start(); err != nil {
		return nil, err
	}
	t.sessions[dir] = s
	if t.onTranscode != nil {
		t.onTranscode(src)
	}
	go func() {
		err := s.cmd.Wait()
		if err != nil {
			err = fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(s.stderr.String()))
		}
		s.err, s.ended = err, time.Now()
		close(s.done)
	}()
	return s, nil
}

// stopLocked kills a session's ffmpeg and waits for it. t.mu must be held.
func (t *Transcoder) stopLocked(s *session) {
	if !s.running() {
		return
	}
	s.killed = true
	s.cmd.Process.Kill()
	<-s.done
}

func (t *Transcoder) runningLocked() int {
	n := 0
	for _, s := range t.sessions {
		if s.running() && !s.prepare {
			n++
		}
	}
	return n
}

// Segment returns the path of segment i of a rendition, transcoding it first
// if needed. It blocks until the segment is on disk.
func (t *Transcoder) Segment(ctx context.Context, src string, info MediaInfo, q Quality, i int) (string, error) {
	if i < 0 || i >= info.Segments() {
		return "", errNoSegment
	}
	dir, err := t.dirFor(src, q)
	if err != nil {
		return "", err
	}
	seg := segmentPath(dir, i)
	deadline := time.Now().Add(segmentWait)

	for {
		t.mu.Lock()
		s := t.sessions[dir]
		if s != nil {
			s.lastReq = time.Now()
		}
		// Segments are renamed into place when finished, so one that exists is whole.
		if fileExists(seg) {
			t.mu.Unlock()
			return seg, nil
		}
		if fileExists(filepath.Join(dir, completeMarker)) {
			t.mu.Unlock()
			return "", errNoSegment
		}

		switch {
		case s == nil:
		case s.running():
			if i < s.startSeg || i > s.highest()+segmentLookhead {
				if !s.prepare {
					// The viewer jumped somewhere ffmpeg is not; move it there.
					t.stopLocked(s)
					s = nil
				}
			}
		case s.killed:
			s = nil
		case s.err != nil:
			err := s.err
			if time.Since(s.ended) < 10*time.Second {
				t.mu.Unlock()
				return "", err
			}
			s = nil
		case i >= s.startSeg:
			// ffmpeg ran to the end of the file from before this segment
			// and did not produce it: the file is shorter than its header says.
			t.mu.Unlock()
			return "", errNoSegment
		default:
			s = nil
		}

		if s == nil {
			if t.runningLocked() >= t.maxSessions {
				t.mu.Unlock()
				return "", errBusy
			}
			if s, err = t.startLocked(src, dir, info, q, i, false); err != nil {
				t.mu.Unlock()
				return "", err
			}
		}
		done := s.done
		t.mu.Unlock()

		select {
		case <-done:
		case <-time.After(150 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		if time.Now().After(deadline) {
			return "", errSlow
		}
	}
}

// Prepare queues a whole-file transcode whose result is kept until deleted.
func (t *Transcoder) Prepare(name, src string, info MediaInfo, q Quality) error {
	dir, err := t.dirFor(src, q)
	if err != nil {
		return err
	}
	if fileExists(filepath.Join(dir, completeMarker)) {
		return nil
	}
	t.mu.Lock()
	for _, j := range t.jobs {
		if j.dir == dir && j.State != "failed" {
			t.mu.Unlock()
			return nil
		}
	}
	t.jobs = append(t.jobs, &PrepareJob{Name: name, Quality: q, State: "queued", src: src, info: info, dir: dir})
	t.mu.Unlock()

	select {
	case t.wake <- struct{}{}:
	default:
	}
	return nil
}

func (t *Transcoder) prepareWorker() {
	for {
		t.mu.Lock()
		var job *PrepareJob
		for _, j := range t.jobs {
			if j.State == "queued" {
				job = j
				break
			}
		}
		if job == nil {
			t.mu.Unlock()
			select {
			case <-t.wake:
				continue
			case <-t.stop:
				return
			}
		}

		// Whatever a viewer has transcoded so far is redone from the start,
		// so the kept copy is one continuous encode.
		if s := t.sessions[job.dir]; s != nil {
			t.stopLocked(s)
		}
		s, err := t.startLocked(job.src, job.dir, job.info, job.Quality, 0, true)
		if err != nil {
			job.State, job.Error = "failed", err.Error()
			t.mu.Unlock()
			continue
		}
		job.State = "running"
		t.mu.Unlock()

		<-s.done

		t.mu.Lock()
		switch {
		case s.killed:
			job.State, job.Error = "failed", "stopped"
		case s.err != nil:
			job.State, job.Error = "failed", s.err.Error()
			log.Printf("prepare %s %s: %v", job.Name, job.Quality.Label(), s.err)
		default:
			marker, _ := json.Marshal(Prepared{Name: job.Name, Height: job.Quality.Height, Created: time.Now()})
			if err := os.WriteFile(filepath.Join(job.dir, completeMarker), marker, 0o644); err != nil {
				job.State, job.Error = "failed", err.Error()
				break
			}
			t.removeJobLocked(job)
		}
		t.mu.Unlock()
	}
}

func (t *Transcoder) removeJobLocked(job *PrepareJob) {
	for i, j := range t.jobs {
		if j == job {
			t.jobs = append(t.jobs[:i], t.jobs[i+1:]...)
			return
		}
	}
}

// JobView is a prepare job as the admin page shows it.
type JobView struct {
	Name    string
	Quality string
	State   string
	Error   string
	Percent int
}

// Jobs lists prepare jobs that are waiting, running or failed.
func (t *Transcoder) Jobs() []JobView {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []JobView
	for _, j := range t.jobs {
		v := JobView{Name: j.Name, Quality: j.Quality.Label(), State: j.State, Error: j.Error}
		if s := t.sessions[j.dir]; j.State == "running" && s != nil && j.info.Segments() > 0 {
			v.Percent = 100 * (s.highest() + 1) / j.info.Segments()
		}
		out = append(out, v)
	}
	return out
}

func dirSize(dir string) int64 {
	var n int64
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if fi, err := e.Info(); err == nil {
			n += fi.Size()
		}
	}
	return n
}

// ListPrepared returns the renditions that have been prepared in full.
func (t *Transcoder) ListPrepared() []Prepared {
	var out []Prepared
	markers, _ := filepath.Glob(filepath.Join(t.cacheDir, "*", "*", completeMarker))
	for _, m := range markers {
		if filepath.Base(filepath.Dir(filepath.Dir(m))) == thumbDirName || filepath.Base(filepath.Dir(filepath.Dir(m))) == agyDirName {
			continue
		}
		data, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var p Prepared
		if json.Unmarshal(data, &p) != nil {
			continue
		}
		dir := filepath.Dir(m)
		p.Key = filepath.Base(filepath.Dir(dir)) + "/" + filepath.Base(dir)
		p.SizeMB = float64(dirSize(dir)) / 1024 / 1024
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Height > out[j].Height
	})
	return out
}

// DeletePrepared removes a prepared rendition by the key ListPrepared gave it.
func (t *Transcoder) DeletePrepared(key string) error {
	parts := strings.Split(key, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(key, `\.`) {
		return errors.New("invalid key")
	}
	dir := filepath.Join(t.cacheDir, parts[0], parts[1])
	t.mu.Lock()
	if s := t.sessions[dir]; s != nil {
		t.stopLocked(s)
		delete(t.sessions, dir)
	}
	t.mu.Unlock()
	return os.RemoveAll(dir)
}

// housekeeping stops ffmpeg when nobody is watching and clears out renditions
// that were transcoded for a viewing and not asked to be kept.
func (t *Transcoder) housekeeping() {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	lastSweep := time.Time{}
	for {
		select {
		case <-t.stop:
			return
		case <-tick.C:
		}
		t.mu.Lock()
		for dir, s := range t.sessions {
			switch {
			case s.running() && !s.prepare && time.Since(s.lastReq) > t.idleTimeout:
				t.stopLocked(s)
			case !s.running() && time.Since(s.ended) > time.Hour:
				delete(t.sessions, dir)
			}
		}
		t.mu.Unlock()

		if time.Since(lastSweep) > 10*time.Minute {
			lastSweep = time.Now()
			t.sweep()
		}
	}
}

func (t *Transcoder) sweep() {
	dirs, _ := filepath.Glob(filepath.Join(t.cacheDir, "*", "*"))
	for _, dir := range dirs {
		if filepath.Base(filepath.Dir(dir)) == thumbDirName || filepath.Base(filepath.Dir(dir)) == agyDirName {
			continue
		}
		fi, err := os.Stat(dir)
		if err != nil || !fi.IsDir() || fileExists(filepath.Join(dir, completeMarker)) {
			continue
		}
		t.mu.Lock()
		s := t.sessions[dir]
		busy := s != nil && s.running()
		t.mu.Unlock()
		// A directory's mtime moves every time a segment is added to it.
		if !busy && time.Since(fi.ModTime()) > t.cacheTTL {
			os.RemoveAll(dir)
			os.Remove(filepath.Dir(dir)) // succeeds only once the source has no renditions left
		}
	}
}

// Playlist renders the HLS playlist of a rendition. segmentURL gives the URL
// of segment i.
func Playlist(info MediaInfo, segmentURL func(i int) string) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", segmentSeconds)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	n := info.Segments()
	for i := 0; i < n; i++ {
		d := float64(segmentSeconds)
		if i == n-1 {
			d = info.Duration - float64(i*segmentSeconds)
		}
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n%s\n", d, segmentURL(i))
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}
