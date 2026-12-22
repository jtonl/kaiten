package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type VideoServer struct {
	port       string
	videoDir   string
	startTime  time.Time
	auth       *Auth       // nil serves the library without access control
	transcoder *Transcoder // nil when ffmpeg is not installed
	publicURL  *url.URL    // where clients should reach kaiten; nil accepts any address
}

// Video.js (Apache-2.0, see assets/VIDEOJS-LICENSE), compiled in so the player
// needs nothing from another host.
//
//go:embed assets/video.min.js assets/video-js.min.css
var assets embed.FS

const assetsPrefix = "/_kaiten/"

func serveAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, assetsPrefix)
	data, err := assets.ReadFile("assets/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mime.TypeByExtension(filepath.Ext(name)))
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(data)
}

func NewVideoServer(port, videoDir string) *VideoServer {
	return &VideoServer{
		port:      port,
		videoDir:  videoDir,
		startTime: time.Now(),
	}
}

// Handler returns the server's routes: the library, and the admin page when
// access control is on.
func (s *VideoServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(assetsPrefix, serveAsset)
	if s.auth == nil {
		mux.HandleFunc("/", s.loggingMiddleware(s.handleRequest))
		return s.redirectToPublicURL(mux)
	}
	s.auth.library = s.videoFiles
	s.auth.transcoder = s.transcoder
	s.auth.resolve = s.resolve
	s.auth.publicURL = s.publicURL
	mux.HandleFunc("/", s.loggingMiddleware(s.auth.Require(s.handleRequest)))
	s.auth.Routes(mux, s.loggingMiddleware)
	return s.redirectToPublicURL(s.opaqueRoutes(mux))
}

// redirectToPublicURL sends requests that arrived at any other address, such
// as the raw port beside a reverse proxy, to the public URL. Requests from
// the machine itself and health checks are answered where they are.
func (s *VideoServer) redirectToPublicURL(next http.Handler) http.Handler {
	if s.publicURL == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Host, s.publicURL.Host) || r.URL.Path == "/health" || fromLoopback(r) {
			next.ServeHTTP(w, r)
			return
		}
		target := *s.publicURL
		target.Path = r.URL.Path
		target.RawPath = r.URL.RawPath
		target.RawQuery = r.URL.RawQuery
		// Temporary and method-preserving, so a wrong setting is not cached by browsers.
		http.Redirect(w, r, target.String(), http.StatusTemporaryRedirect)
	})
}

func fromLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *VideoServer) Start() {
	// Create HTTP server
	server := &http.Server{
		Addr:    ":" + s.port,
		Handler: s.Handler(),
	}

	// Set up graceful shutdown
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	// Start server in a goroutine
	go func() {
		fmt.Printf("Starting video streaming server on port %s\n", s.port)
		fmt.Printf("Serving files from: %s\n", s.videoDir)
		fmt.Printf("Access videos at: http://0.0.0.0:%s/filename.mkv\n", s.port)
		fmt.Printf("Health check available at: http://0.0.0.0:%s/health\n", s.port)

		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()

	// Wait for interrupt signal
	<-stop
	log.Println("\nShutting down server gracefully...")

	// Create shutdown context with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Attempt graceful shutdown
	if err := server.Shutdown(ctx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	} else {
		log.Println("Server stopped")
	}
}

// loggingMiddleware wraps the handler with structured logging
func (s *VideoServer) loggingMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// Create a response writer wrapper to capture status code and bytes written
		lrw := &loggingResponseWriter{
			ResponseWriter: w,
			statusCode:     http.StatusOK,
		}

		// Call the next handler
		next(lrw, r)

		// Log the request
		duration := time.Since(start)
		log.Printf("[%s] %s %s - %d - %d bytes - %v",
			start.Format(time.RFC3339),
			r.Method,
			maskPassPath(r.URL.Path),
			lrw.statusCode,
			lrw.bytesWritten,
			duration,
		)
	}
}

// loggingResponseWriter wraps http.ResponseWriter to capture status code and bytes written
type loggingResponseWriter struct {
	http.ResponseWriter
	statusCode   int
	bytesWritten int
}

func (lrw *loggingResponseWriter) WriteHeader(code int) {
	lrw.statusCode = code
	lrw.ResponseWriter.WriteHeader(code)
}

func (lrw *loggingResponseWriter) Write(b []byte) (int, error) {
	n, err := lrw.ResponseWriter.Write(b)
	lrw.bytesWritten += n
	return n, err
}

func (s *VideoServer) handleRequest(w http.ResponseWriter, r *http.Request) {
	// Handle health check endpoint
	if r.URL.Path == "/health" {
		uptime := time.Since(s.startTime)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"status":"ok","uptime":"%s"}`, uptime.String())
		return
	}

	// Get file path from URL
	filePath := strings.TrimPrefix(r.URL.Path, "/")
	fullPath := filepath.Join(s.videoDir, filePath)

	// Security check - prevent directory traversal
	absVideoDir, _ := filepath.Abs(s.videoDir)
	absFullPath, _ := filepath.Abs(fullPath)
	if !strings.HasPrefix(absFullPath, absVideoDir) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}

	// Check if file exists
	fileInfo, err := os.Stat(fullPath)
	if os.IsNotExist(err) || fileInfo.IsDir() {
		if r.URL.Path == "/" {
			s.listFiles(w, r)
			return
		}
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}

	if r.URL.Query().Has("watch") {
		s.servePlayer(w, r, fullPath)
		return
	}
	if r.URL.Query().Has("hls") {
		s.serveHLS(w, r, fullPath)
		return
	}

	s.serveFile(w, r, fullPath, fileInfo)
}

// serveFile streams the file at fullPath, honouring a Range header.
func (s *VideoServer) serveFile(w http.ResponseWriter, r *http.Request, fullPath string, fileInfo os.FileInfo) {
	fileSize := fileInfo.Size()
	mimeType := mime.TypeByExtension(filepath.Ext(fullPath))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	// Set basic headers
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Accept-Ranges", "bytes")

	// Handle range requests for seeking support
	rangeHeader := r.Header.Get("Range")
	if rangeHeader != "" {
		s.handleRangeRequest(w, r, fullPath, fileSize, rangeHeader)
	} else {
		// Serve entire file
		w.Header().Set("Content-Length", strconv.FormatInt(fileSize, 10))

		file, err := os.Open(fullPath)
		if err != nil {
			http.Error(w, "Error opening file", http.StatusInternalServerError)
			return
		}
		defer file.Close()

		io.Copy(w, file)
	}
}

func (s *VideoServer) handleRangeRequest(w http.ResponseWriter, r *http.Request, filePath string, fileSize int64, rangeHeader string) {
	// Parse range header (e.g., "bytes=0-1023")
	re := regexp.MustCompile(`bytes=(\d+)-(\d*)`)
	matches := re.FindStringSubmatch(rangeHeader)

	if len(matches) < 3 {
		http.Error(w, "Invalid range header", http.StatusBadRequest)
		return
	}

	startByte, err := strconv.ParseInt(matches[1], 10, 64)
	if err != nil {
		http.Error(w, "Invalid range start", http.StatusBadRequest)
		return
	}

	var endByte int64
	if matches[2] == "" {
		endByte = fileSize - 1
	} else {
		endByte, err = strconv.ParseInt(matches[2], 10, 64)
		if err != nil {
			http.Error(w, "Invalid range end", http.StatusBadRequest)
			return
		}
	}

	// Validate range
	if startByte >= fileSize || endByte >= fileSize || startByte > endByte {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", fileSize))
		http.Error(w, "Range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	contentLength := endByte - startByte + 1

	// Set partial content headers
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", startByte, endByte, fileSize))
	w.Header().Set("Content-Length", strconv.FormatInt(contentLength, 10))
	w.WriteHeader(http.StatusPartialContent)

	// Stream the requested range
	file, err := os.Open(filePath)
	if err != nil {
		http.Error(w, "Error opening file", http.StatusInternalServerError)
		return
	}
	defer file.Close()

	// Seek to start position
	file.Seek(startByte, 0)

	// Stream in chunks to avoid loading large amounts into memory
	chunkSize := int64(1024 * 1024) // 1MB chunks
	remaining := contentLength

	for remaining > 0 {
		toRead := chunkSize
		if remaining < chunkSize {
			toRead = remaining
		}

		written, err := io.CopyN(w, file, toRead)
		if err != nil && err != io.EOF {
			log.Printf("Error streaming file: %v", err)
			return
		}

		remaining -= written
		if written == 0 {
			break
		}
	}
}

// libraryPath returns the slash-separated path of a request URL relative to
// the library root, the form passes are scoped by.
func libraryPath(urlPath string) string {
	return strings.TrimPrefix(path.Clean("/"+urlPath), "/")
}

// libraryURL returns the escaped URL path that serves a library file.
func libraryURL(name string) string {
	return (&url.URL{Path: "/" + name}).EscapedPath()
}

var videoExtensions = map[string]bool{
	".mkv":  true,
	".mp4":  true,
	".avi":  true,
	".mov":  true,
	".wmv":  true,
	".flv":  true,
	".webm": true,
}

// videoFiles returns every video in the library, sorted by path.
func (s *VideoServer) videoFiles() []FileInfo {
	var files []FileInfo
	filepath.Walk(s.videoDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}

		ext := strings.ToLower(filepath.Ext(path))
		if videoExtensions[ext] {
			relPath, _ := filepath.Rel(s.videoDir, path)
			name := filepath.ToSlash(relPath)
			files = append(files, FileInfo{
				Name:     name,
				URL:      libraryURL(name),
				SizeMB:   float64(info.Size()) / 1024.0 / 1024.0,
				FullPath: path,
			})
		}
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files
}

const paletteStyle = `
        :root {
            color-scheme: dark;
            --bg: #0B0E14;
            --surface: #121722;
            --raised: #1A2130;
            --border: #273247;
            --text: #E6EDF7;
            --muted: #8C99AD;
            --accent: #5AA2FF;
            --accent-hover: #7DB6FF;
            --on-accent: #FFFFFF;
            --fill: #2563EB;
            --success: #4CC38A;
            --warning: #E5B454;
            --danger: #F4736B;
            --player: #000000;
        }
        * { box-sizing: border-box; }
        body { font-family: system-ui, -apple-system, "Segoe UI", Roboto, Arial, sans-serif; margin: 40px; background: var(--bg); color: var(--text); line-height: 1.45; }
        h1 { color: var(--text); }
        a { text-decoration: none; color: var(--accent); }
        a:hover { text-decoration: underline; color: var(--accent-hover); }
        :focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
        input[type=text], input[type=password] { background: var(--bg); color: var(--text); border: 1px solid var(--border); border-radius: 8px; padding: 8px 10px; font: inherit; font-size: 15px; width: 280px; }
        input::placeholder { color: var(--muted); opacity: 1; }
        input[type=text]:focus, input[type=password]:focus { border-color: var(--accent); outline: 2px solid var(--accent); outline-offset: 0; }
        input[type=checkbox] { accent-color: var(--fill); }
        button { background: var(--raised); color: var(--text); border: 1px solid var(--border); border-radius: 8px; padding: 8px 14px; font: inherit; font-size: 15px; font-weight: 600; cursor: pointer; }
        button:hover { background: var(--border); }
        button[type=submit]:not([formaction]):not(.danger):not(.secondary) { background: var(--fill); border-color: var(--fill); color: var(--on-accent); }
        button[type=submit]:not([formaction]):not(.danger):not(.secondary):hover { background: var(--fill); border-color: var(--accent); filter: brightness(1.12); }
        .error { color: var(--danger); }
        .muted, .file-size, .note { color: var(--muted); }
        .link { font-family: monospace; font-size: 14px; background: var(--surface); border: 1px solid var(--border); border-radius: 8px; color: var(--text); padding: 8px; display: inline-block; word-break: break-all; }
        ::selection { background: var(--fill); color: var(--on-accent); }`

const libraryStyle = paletteStyle + `
        .file-list { list-style: none; padding: 0; }
        .file-list li { margin: 10px 0; }
        .video-file { font-weight: bold; font-size: 16px; }
        .file-size, .note { font-size: 14px; }
        .direct { font-size: 14px; margin-left: 8px; }
        @media (max-width: 600px) {
            body { margin: 12px; }
            h1 { font-size: 20px; overflow-wrap: anywhere; }
            .file-list a { overflow-wrap: anywhere; }
            .link { max-width: 100%; box-sizing: border-box; }
        }`

var listTmpl = template.Must(template.New("files").Parse(`<!DOCTYPE html>
<html>
<head>
    <title>kaiten</title>
    <meta name="color-scheme" content="dark">
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <style>` + libraryStyle + `</style>
</head>
<body>
    <h1>Available Videos</h1>
    <ul class="file-list">
        {{range .Files}}
        <li>
            <a href="{{.Watch}}" class="video-file">{{.Title}}</a>
            <span class="file-size"> ({{printf "%.2f" .SizeMB}} MB)</span>
            <a href="{{.Direct}}" class="direct">Direct link</a>
        </li>
        {{end}}
    </ul>
    <p class="note" style="margin-top: 30px;">
        To use VLC instead, copy a direct link and paste it into Media > Open Network Stream
    </p>
</body>
</html>`))

const cardsStyle = paletteStyle + `
        .cards { display: grid; grid-template-columns: repeat(auto-fill, minmax(260px, 1fr)); gap: 20px; margin: 24px 0; }
        .card { display: block; min-width: 0; background: var(--surface); border: 1px solid var(--border); border-radius: 12px; overflow: hidden; color: var(--accent); }
        .card:hover { border-color: var(--accent); text-decoration: none; color: var(--accent-hover); }
        .thumb { display: block; width: 100%; aspect-ratio: 16 / 9; object-fit: cover; background: var(--raised); }
        .card-body { padding: 10px 12px 12px; }
        .title { color: var(--text); font-weight: 600; font-size: 16px; overflow-wrap: anywhere; }
        .meta { color: var(--muted); font-size: 14px; margin-top: 2px; }
        @media (max-width: 600px) {
            body { margin: 12px; }
            h1 { font-size: 20px; overflow-wrap: anywhere; }
            .cards { grid-template-columns: 1fr; gap: 14px; }
        }`

var cardsTmpl = template.Must(template.New("cards").Parse(`<!DOCTYPE html>
<html>
<head>
    <meta charset="utf-8">
    <title>kaiten</title>
    <meta name="color-scheme" content="dark">
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <style>` + cardsStyle + `</style>
</head>
<body>
    <h1>Available Videos</h1>
    <div class="cards">
        {{range .Cards}}
        <a class="card" href="{{.Watch}}">
            {{if .Thumb}}<img class="thumb" src="{{.Thumb}}" loading="lazy" alt="">{{else}}<div class="thumb"></div>{{end}}
            <div class="card-body">
                <div class="title">{{.Title}}</div>
                <div class="meta">{{.Meta}}</div>
            </div>
        </a>
        {{end}}
    </div>
</body>
</html>`))

// cardEntry is one card of a new-style pass's list.
type cardEntry struct {
	Title string
	Watch string // the player page
	Thumb string // the thumbnail's address; empty when there is no ffmpeg
	Meta  string // duration and size
}

// listEntry is one row of a list page: what to show and where its links go.
type listEntry struct {
	Title  string
	Watch  string // the player page
	Direct string // the file itself, for an external player
	SizeMB float64
}

func (s *VideoServer) listFiles(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")

	files := s.videoFiles()
	if g, ok := grantFrom(r.Context()); ok {
		allowed := files[:0:0]
		for _, f := range files {
			if g.Files[f.Name] {
				allowed = append(allowed, f)
			}
		}
		files = allowed
	}

	entries := make([]listEntry, 0, len(files))
	for _, f := range files {
		entries = append(entries, listEntry{
			Title:  f.Name,
			Watch:  f.URL + "?watch=1",
			Direct: withPass(r, f.URL),
			SizeMB: f.SizeMB,
		})
	}
	listTmpl.Execute(w, struct{ Files []listEntry }{entries})
}

// resolve maps a library path to the file on disk, if it is a video there.
func (s *VideoServer) resolve(name string) (string, bool) {
	name = libraryPath(name)
	full := filepath.Join(s.videoDir, filepath.FromSlash(name))
	fi, err := os.Stat(full)
	if err != nil || fi.IsDir() || !videoExtensions[strings.ToLower(filepath.Ext(full))] {
		return "", false
	}
	return full, true
}

// withPass appends the request's pass, if it came with one, to a URL that
// already has a query string or needs one started.
func withPass(r *http.Request, u string) string {
	token := passTokenFrom(r.Context())
	if token == "" {
		return u
	}
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	return u + sep + passParam + "=" + token
}

// serveHLS answers ?hls=<height> with a rendition's playlist and
// ?hls=<height>&seg=<n> with one of its segments.
func (s *VideoServer) serveHLS(w http.ResponseWriter, r *http.Request, fullPath string) {
	height, _ := strconv.Atoi(r.URL.Query().Get("hls"))
	base := libraryURL(libraryPath(r.URL.Path)) + "?hls=" + strconv.Itoa(height)
	s.serveRendition(w, r, fullPath, height, r.URL.Query().Get("seg"), r.URL.Query().Has("seg"), func(i int) string {
		return withPass(r, base+"&seg="+strconv.Itoa(i))
	})
}

// serveRendition answers with the playlist of the rendition at height, or with
// segment seg of it when wantSeg is set. segURL names a segment in the playlist.
func (s *VideoServer) serveRendition(w http.ResponseWriter, r *http.Request, fullPath string, height int, seg string, wantSeg bool, segURL func(i int) string) {
	if s.transcoder == nil {
		http.Error(w, "Transcoding is not available", http.StatusNotFound)
		return
	}
	q, ok := qualityByHeight(height)
	info, err := s.transcoder.Probe(fullPath)
	if err != nil {
		http.Error(w, "Error reading file", http.StatusInternalServerError)
		return
	}
	if !ok || q.Height > info.Height || info.Duration <= 0 {
		http.Error(w, "Quality not available", http.StatusNotFound)
		return
	}

	if !wantSeg {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, Playlist(info, segURL))
		return
	}

	i, err := strconv.Atoi(seg)
	if err != nil {
		http.Error(w, "Invalid segment", http.StatusBadRequest)
		return
	}
	segFile, err := s.transcoder.Segment(r.Context(), fullPath, info, q, i)
	switch {
	case err == nil:
	case errors.Is(err, errNoSegment):
		http.Error(w, "Segment not found", http.StatusNotFound)
		return
	case errors.Is(err, errBusy), errors.Is(err, errSlow):
		w.Header().Set("Retry-After", "5")
		http.Error(w, "Transcoder is busy", http.StatusServiceUnavailable)
		return
	case errors.Is(err, context.Canceled):
		return
	default:
		log.Printf("Error transcoding %s: %v", fullPath, err)
		http.Error(w, "Error transcoding", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "video/mp2t")
	http.ServeFile(w, r, segFile)
}

// playerSource is one entry of the player's quality menu.
type playerSource struct {
	Label string `json:"label"`
	Src   string `json:"src"`
	Type  string `json:"type"`
}

// originalType is the MIME type the player is told the untouched file has.
// Browsers refuse Matroska by name yet often play it, so it is offered as WebM.
func originalType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".m4v", ".mov":
		return "video/mp4"
	case ".webm", ".mkv":
		return "video/webm"
	}
	if t := mime.TypeByExtension(filepath.Ext(name)); t != "" {
		return t
	}
	return "application/octet-stream"
}

var playerTmpl = template.Must(template.New("player").Parse(`<!DOCTYPE html>
<html>
<head>
    <title>{{.Title}} - kaiten</title>
    <meta name="color-scheme" content="dark">
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <link rel="stylesheet" href="` + assetsPrefix + `video-js.min.css">
    <style>` + libraryStyle + `
        .player-box { max-width: 1100px; }
        .video-js { background-color: var(--player); color: var(--on-accent); font-family: inherit; }
        .video-js .vjs-control-bar { background: linear-gradient(to top, rgba(0, 0, 0, 0.85), rgba(0, 0, 0, 0)); }
        .video-js .vjs-play-progress, .video-js .vjs-volume-level { background-color: var(--accent); }
        .video-js .vjs-play-progress:before { color: var(--accent); }
        .video-js .vjs-load-progress, .video-js .vjs-load-progress div { background: rgba(255, 255, 255, 0.25); }
        .video-js .vjs-progress-holder, .video-js .vjs-volume-bar { background-color: rgba(255, 255, 255, 0.22); }
        .video-js .vjs-slider { background-color: rgba(255, 255, 255, 0.22); }
        .video-js .vjs-control:hover, .video-js .vjs-control:focus { color: var(--accent-hover); text-shadow: none; }
        .video-js .vjs-menu-button-popup .vjs-menu .vjs-menu-content { background-color: var(--surface); border: 1px solid var(--border); border-radius: 8px; color: var(--text); }
        .video-js .vjs-menu li { color: var(--text); }
        .video-js .vjs-menu li:focus, .video-js .vjs-menu li:hover { background-color: var(--raised); color: var(--text); }
        .video-js .vjs-menu li.vjs-selected, .video-js .vjs-menu li.vjs-selected:focus, .video-js .vjs-menu li.vjs-selected:hover { background-color: var(--accent); color: var(--bg); }
        .video-js .vjs-big-play-button { background-color: var(--fill); border: 2px solid var(--accent); color: var(--on-accent); border-radius: 0.3em; }
        .video-js:hover .vjs-big-play-button, .video-js .vjs-big-play-button:focus { background-color: var(--accent); border-color: var(--accent-hover); color: var(--bg); }
        .video-js .vjs-modal-dialog, .video-js .vjs-text-track-display { background: rgba(0, 0, 0, 0.8); }
        .vjs-quality-button .vjs-icon-placeholder { font-size: 1.1em; line-height: 2.7; font-weight: bold; }
        .vjs-quality-button .vjs-menu { width: 9em; left: -3em; }
        /* Stops a double tap from zooming the page, so it can mean "skip". */
        .video-js { touch-action: manipulation; }
        .skip-flash {
            position: absolute; top: 50%; transform: translateY(-50%); z-index: 2;
            padding: 10px 16px; border-radius: 24px; background: rgba(0, 0, 0, 0.6);
            color: var(--on-accent); font-size: 18px; font-weight: bold; pointer-events: none;
            opacity: 0; transition: opacity 0.25s;
        }
        .skip-flash.back { left: 8%; }
        .skip-flash.forward { right: 8%; }
        .skip-flash.shown { opacity: 1; transition: none; }
        @media (max-width: 600px) {
            /* A phone has its own volume keys; these three are what would
               otherwise push quality and fullscreen off the bar. */
            .video-js .vjs-volume-panel,
            .video-js .vjs-picture-in-picture-control,
            .video-js .vjs-playback-rate { display: none; }
        }
    </style>
</head>
<body>
    <p><a href="{{.Back}}">All videos</a></p>
    <h1>{{.Title}}</h1>
    <div class="player-box">
        <video id="player" class="video-js vjs-big-play-centered" controls playsinline preload="metadata"></video>
    </div>
    <p id="unplayable" class="error" hidden>This browser cannot play this file. Open the direct link in VLC or mpv instead.</p>
    <p class="note">Direct link</p>
    <p><span class="link" id="direct"></span></p>
    <script src="` + assetsPrefix + `video.min.js"></script>
    <script>
        var sources = {{.Sources}};
        var current = {{.Default}};
        document.getElementById('direct').textContent = new URL(sources[0].src, location.href).href;

        var skipSeconds = 10;

        function skip(seconds) {
            var duration = player.duration();
            var target = player.currentTime() + seconds;
            if (isFinite(duration)) target = Math.min(target, duration);
            player.currentTime(Math.max(0, target));
        }

        // Supplying a handler replaces Video.js's default keys, so the usual
        // ones are kept here alongside the two skips.
        function hotkeys(event) {
            if (event.ctrlKey || event.metaKey || event.altKey) return;
            switch (event.key) {
            case 'ArrowLeft': case 'j': case 'J': skip(-skipSeconds); break;
            case 'ArrowRight': case 'l': case 'L': skip(skipSeconds); break;
            case ' ': case 'k': case 'K': player.paused() ? player.play() : player.pause(); break;
            case 'f': case 'F': player.isFullscreen() ? player.exitFullscreen() : player.requestFullscreen(); break;
            case 'm': case 'M': player.muted(!player.muted()); break;
            default: return;
            }
            event.preventDefault();
        }

        var player = videojs('player', {
            fluid: true,
            autoplay: true,
            playbackRates: [0.5, 1, 1.25, 1.5, 2],
            controlBar: { skipButtons: { backward: skipSeconds, forward: skipSeconds } },
            userActions: { hotkeys: hotkeys },
            html5: { vhs: { overrideNative: !videojs.browser.IS_SAFARI } }
        });

        // Double tap the left or right third of the picture to skip, as on a phone's video apps.
        var flashes = {};
        [['back', -1], ['forward', 1]].forEach(function (side) {
            var el = document.createElement('div');
            el.className = 'skip-flash ' + side[0];
            el.textContent = (side[1] < 0 ? '\u2212' : '+') + skipSeconds + 's';
            player.el().appendChild(el);
            flashes[side[1]] = el;
        });
        var flashTimer;
        function flash(side) {
            Object.keys(flashes).forEach(function (key) { flashes[key].classList.remove('shown'); });
            flashes[side].classList.add('shown');
            clearTimeout(flashTimer);
            flashTimer = setTimeout(function () { flashes[side].classList.remove('shown'); }, 450);
        }

        var lastTap = { time: 0, side: 0 };
        player.el().addEventListener('touchend', function (event) {
            if (event.target.closest('.vjs-control-bar, .vjs-menu, .vjs-big-play-button')) return;
            var box = player.el().getBoundingClientRect();
            var x = (event.changedTouches[0].clientX - box.left) / box.width;
            var side = x < 0.35 ? -1 : x > 0.65 ? 1 : 0;
            var now = Date.now();
            if (side !== 0 && side === lastTap.side && now - lastTap.time < 350) {
                skip(side * skipSeconds);
                flash(side);
                lastTap = { time: 0, side: 0 };
                event.preventDefault();
            } else {
                lastTap = { time: now, side: side };
            }
        });

        function select(index, resumeAt) {
            current = index;
            var paused = player.paused() && player.hasStarted();
            player.src({ src: sources[index].src, type: sources[index].type });
            player.one('loadedmetadata', function () {
                if (resumeAt > 0) player.currentTime(resumeAt);
                if (!paused) {
                    // Browsers may refuse to autoplay with sound; the big play button remains.
                    var started = player.play();
                    if (started && started.catch) started.catch(function () {});
                }
            });
            var button = player.getChild('ControlBar').getChild('QualityButton');
            if (button) button.refresh();
        }

        var MenuButton = videojs.getComponent('MenuButton');
        var MenuItem = videojs.getComponent('MenuItem');

        class QualityItem extends MenuItem {
            constructor(player, options) {
                super(player, { label: sources[options.index].label, selectable: true, selected: options.index === current });
                this.index = options.index;
            }
            handleClick() {
                if (this.index !== current) select(this.index, player.currentTime());
            }
        }

        class QualityButton extends MenuButton {
            constructor(player, options) {
                super(player, options);
                this.controlText('Quality');
                this.refresh();
            }
            buildWrapperCSSClass() {
                return 'vjs-quality-button ' + super.buildWrapperCSSClass();
            }
            createItems() {
                return sources.map(function (source, index) {
                    return new QualityItem(player, { index: index });
                });
            }
            refresh() {
                this.el().querySelector('.vjs-icon-placeholder').textContent = sources[current].label;
                (this.items || []).forEach(function (item) { item.selected(item.index === current); });
            }
        }

        videojs.registerComponent('QualityButton', QualityButton);
        if (sources.length > 1) {
            var bar = player.getChild('ControlBar');
            bar.addChild('QualityButton', {}, bar.children().length - 1);
        }

        // The original is offered as it is on disk. When the browser cannot
        // decode it, move to the best transcode rather than stop.
        player.on('error', function () {
            if (current === 0 && sources.length > 1) {
                player.error(null);
                select(1, player.currentTime());
            } else {
                document.getElementById('unplayable').hidden = false;
            }
        });

        select(current, 0);
    </script>
</body>
</html>`))

// servePlayer renders a page that plays the requested file in the browser.
func (s *VideoServer) servePlayer(w http.ResponseWriter, r *http.Request, fullPath string) {
	name := libraryPath(r.URL.Path)
	file := libraryURL(name)

	// The pass rides in the URLs as well as the cookie so the direct link
	// shown on the page works when pasted into an external player.
	s.renderPlayer(w, fullPath, name, path.Base(name), "/", withPass(r, file), func(height int) string {
		return withPass(r, file+"?hls="+strconv.Itoa(height))
	})
}

// renderPlayer writes the player page for the file at fullPath, headed by
// title. original is the
// address of the untouched file and rendition the address of a playlist.
func (s *VideoServer) renderPlayer(w http.ResponseWriter, fullPath, name, title, back, original string, rendition func(height int) string) {
	sources := []playerSource{{Label: "Original", Src: original, Type: originalType(name)}}
	def := 0
	if s.transcoder != nil {
		if info, err := s.transcoder.Probe(fullPath); err == nil {
			for _, q := range info.Qualities() {
				sources = append(sources, playerSource{
					Label: q.Label(),
					Src:   rendition(q.Height),
					Type:  "application/x-mpegURL",
				})
			}
			if len(sources) > 1 && !info.BrowserPlayable(name) {
				def = 1
			}
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	playerTmpl.Execute(w, struct {
		Title   string
		Back    string
		Sources []playerSource
		Default int
	}{title, back, sources, def})
}

type FileInfo struct {
	Name     string // path relative to the library root, slash-separated
	URL      string // escaped URL path that serves the file
	SizeMB   float64
	FullPath string
}

// firstEnv returns the value of the first set, non-empty variable in keys.
// The VS_ names predate the rename to kaiten and are still honoured.
func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

func main() {
	// Default values
	videoDir := "."
	port := "32767"

	// Check environment variables first
	if envPort := firstEnv("KAITEN_PORT", "VS_PORT"); envPort != "" {
		port = envPort
	}
	if envDir := firstEnv("KAITEN_DIR", "VS_DIR"); envDir != "" {
		videoDir = envDir
	}

	// Command line arguments override environment variables
	if len(os.Args) > 1 {
		videoDir = os.Args[1]
	}
	if len(os.Args) > 2 {
		port = os.Args[2]
	}

	// Expand relative paths
	absVideoDir, err := filepath.Abs(videoDir)
	if err != nil {
		log.Fatalf("Error resolving video directory: %v", err)
	}

	// Check if video directory exists
	if _, err := os.Stat(absVideoDir); os.IsNotExist(err) {
		log.Fatalf("Video directory does not exist: %s", absVideoDir)
	}

	server := NewVideoServer(port, absVideoDir)

	if os.Getenv("KAITEN_NO_AUTH") == "1" {
		log.Println("KAITEN_NO_AUTH=1: serving without access control")
	} else {
		adminPassword := os.Getenv("KAITEN_ADMIN_PASSWORD")
		if adminPassword == "" {
			log.Fatal("Set KAITEN_ADMIN_PASSWORD to protect the library with passes, or KAITEN_NO_AUTH=1 to serve it openly")
		}
		dbPath := firstEnv("KAITEN_DB")
		if dbPath == "" {
			dbPath = "kaiten.db"
		}
		auth, err := OpenAuth(dbPath, adminPassword)
		if err != nil {
			log.Fatalf("Error opening pass database %s: %v", dbPath, err)
		}
		defer auth.Close()
		server.auth = auth
		fmt.Printf("Pass database: %s\n", dbPath)
		fmt.Printf("Create passes at: http://0.0.0.0:%s/admin\n", port)
	}

	if raw := firstEnv("KAITEN_PUBLIC_URL"); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			log.Fatalf("KAITEN_PUBLIC_URL must look like https://kaiten.example.com, got %q", raw)
		}
		server.publicURL = &url.URL{Scheme: u.Scheme, Host: u.Host}
		fmt.Printf("Public URL: %s (requests to other addresses are redirected there)\n", server.publicURL)
	}

	cacheDir := firstEnv("KAITEN_CACHE_DIR")
	if cacheDir == "" {
		cacheDir = "kaiten-cache"
	}
	maxTranscodes, err := strconv.Atoi(firstEnv("KAITEN_MAX_TRANSCODES"))
	if err != nil || maxTranscodes < 1 {
		maxTranscodes = 2
	}
	if transcoder, err := NewTranscoder(cacheDir, maxTranscodes); err != nil {
		log.Printf("Transcoding is off, files are served as they are: %v", err)
	} else {
		defer transcoder.Close()
		server.transcoder = transcoder
		fmt.Printf("Transcode cache: %s\n", transcoder.cacheDir)
	}

	server.Start()
}
