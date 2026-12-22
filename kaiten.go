package main

import (
	"context"
	"fmt"
	"html/template"
	"io"
	"log"
	"mime"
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
	port      string
	videoDir  string
	startTime time.Time
	auth      *Auth // nil serves the library without access control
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
	if s.auth == nil {
		mux.HandleFunc("/", s.loggingMiddleware(s.handleRequest))
		return mux
	}
	s.auth.library = s.videoFiles
	mux.HandleFunc("/", s.loggingMiddleware(s.auth.Require(s.handleRequest)))
	s.auth.Routes(mux, s.loggingMiddleware)
	return mux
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
			r.URL.Path,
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
		s.servePlayer(w, r)
		return
	}

	// Get file info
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

const libraryStyle = `
        body { font-family: Arial, sans-serif; margin: 40px; }
        h1 { color: #333; }
        .file-list { list-style: none; padding: 0; }
        .file-list li { margin: 10px 0; }
        a { text-decoration: none; color: #007bff; }
        a:hover { text-decoration: underline; }
        .video-file { font-weight: bold; font-size: 16px; }
        .file-size, .note { color: #666; font-size: 14px; }
        .direct { font-size: 14px; margin-left: 8px; }
        video { width: 100%; max-width: 1100px; max-height: 75vh; background: #000; display: block; }
        .link { font-family: monospace; font-size: 14px; background: #f3f3f3; padding: 8px; display: inline-block; word-break: break-all; }
        .error { color: #b00020; }`

var listTmpl = template.Must(template.New("files").Parse(`<!DOCTYPE html>
<html>
<head>
    <title>kaiten</title>
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <style>` + libraryStyle + `</style>
</head>
<body>
    <h1>Available Videos</h1>
    <ul class="file-list">
        {{range .Files}}
        <li>
            <a href="{{.URL}}?watch=1" class="video-file">{{.Name}}</a>
            <span class="file-size"> ({{printf "%.2f" .SizeMB}} MB)</span>
            <a href="{{.URL}}{{if $.Pass}}?pass={{$.Pass}}{{end}}" class="direct">Direct link</a>
        </li>
        {{end}}
    </ul>
    <p class="note" style="margin-top: 30px;">
        To use VLC instead, copy a direct link and paste it into Media > Open Network Stream
    </p>
</body>
</html>`))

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

	listTmpl.Execute(w, struct {
		Files []FileInfo
		Pass  string
	}{files, passTokenFrom(r.Context())})
}

var playerTmpl = template.Must(template.New("player").Parse(`<!DOCTYPE html>
<html>
<head>
    <title>{{.Title}} - kaiten</title>
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <style>` + libraryStyle + `</style>
</head>
<body>
    <p><a href="/">All videos</a></p>
    <h1>{{.Title}}</h1>
    <video id="player" src="{{.Src}}" controls autoplay playsinline preload="metadata"></video>
    <p id="unplayable" class="error" hidden>This browser cannot play this file. Open the direct link in VLC or mpv instead.</p>
    <p class="note">Direct link</p>
    <p><span class="link" id="direct"></span></p>
    <script>
        var player = document.getElementById('player');
        document.getElementById('direct').textContent = player.src;
        player.addEventListener('error', function () {
            document.getElementById('unplayable').hidden = false;
        });
    </script>
</body>
</html>`))

// servePlayer renders a page that plays the requested file in the browser.
func (s *VideoServer) servePlayer(w http.ResponseWriter, r *http.Request) {
	name := libraryPath(r.URL.Path)
	src := libraryURL(name)
	if token := passTokenFrom(r.Context()); token != "" {
		// Carried in the URL as well as the cookie so the direct link shown
		// on the page works when pasted into an external player.
		src += "?" + passParam + "=" + token
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	playerTmpl.Execute(w, struct {
		Title string
		Src   string
	}{path.Base(name), src})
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

	server.Start()
}
