# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

This is a lightweight HTTP video streaming server written in Go that serves video files with HTTP range request support for seeking. The server provides direct file streaming without transcoding, making it efficient for bandwidth and CPU usage.

## Development Commands

### Build and Run
```bash
# Build the application
go build

# Run with default settings (port 32767, current directory)
./kaiten

# Run with custom video directory
./kaiten /path/to/your/movies

# Run with custom directory and port
./kaiten /path/to/movies 8080
```

### Testing
```bash
# Run all tests
go test -v

# Run tests with race detection
go test -race -v

# Run benchmarks
go test -bench=. -v

# Run tests with coverage
go test -cover -v

# Test specific functionality manually
curl -H "Range: bytes=0-1048576" http://localhost:32767/test-video.mkv
```

### Go Module Management
```bash
# Initialize/update go.mod
go mod init kaiten
go mod tidy
```

### CI/CD
```bash
# GitHub Actions workflow runs on push/PR to master
# Tests on Go 1.26 and the current stable release
# Cross-platform builds available as artifacts
```

### Code Quality
```bash
# Run linting and static analysis
go vet ./...

# Alternative linters for Go ≤1.21 (staticcheck requires >1.21)
# Option 1: revive (modern golint replacement)
go install github.com/mgechev/revive@latest
revive ./...

# Option 2: golint (deprecated but functional)
go install golang.org/x/lint/golint@latest
golint ./...

# Additional checks
gofmt -l .
go mod verify
```

## Architecture

### Core Components

**VideoServer struct (kaiten.go:17-20)**: Main server structure containing port and video directory configuration.

**HTTP Handler (kaiten.go:39-91)**: Single handler function that:
- Implements directory traversal protection
- Serves file listing at root path
- Handles both full file requests and HTTP range requests
- Supports seeking through range request parsing

**Range Request Handler (kaiten.go:93-166)**: Implements HTTP/1.1 Range Requests (RFC 7233) for video seeking:
- Parses `Range: bytes=start-end` headers
- Streams 1MB chunks to avoid memory issues
- Enables instant seeking in media players

**File Browser (kaiten.go:168-237)**: HTML template-based file listing with:
- Video file filtering (.mkv, .mp4, .avi, .mov, .wmv, .flv, .webm)
- File size display
- Direct streaming links

### Key Features
- Zero-dependency Go implementation using only standard library
- Concurrent streaming support
- Memory-efficient chunked streaming (1MB chunks)
- Security through directory traversal prevention
- MIME type detection for proper content headers

## Environment Variables

```bash
# Set custom port (alternative to command line)
export KAITEN_PORT=32767

# Set custom video directory (alternative to command line)
export KAITEN_DIR=/path/to/videos

# Required unless KAITEN_NO_AUTH=1: password for /admin, where 24-hour passes are created
export KAITEN_ADMIN_PASSWORD=...

# SQLite file holding pass hashes (default ./kaiten.db)
export KAITEN_DB=/path/to/kaiten.db

# Where transcoded HLS segments are written (default ./kaiten-cache)
export KAITEN_CACHE_DIR=/path/to/kaiten-cache

# On-the-fly transcodes allowed at once (default 2)
export KAITEN_MAX_TRANSCODES=2

# Address clients should use; requests to any other Host are redirected to it
export KAITEN_PUBLIC_URL=https://kaiten.example.com

# Optional, off when unset: an agent CLI such as Antigravity's agy that looks titles up
export KAITEN_AGY=/path/to/agy

# Optional, off when unset: OpenSubtitles.com API key; English subtitles in the player
export OPENSUBTITLES_COM_TOKEN=...
```

## Development Notes

- The server uses `filepath.Join()` and `filepath.Abs()` for secure path handling
- Range request parsing uses regex: `bytes=(\d+)-(\d*)`
- File streaming uses `io.CopyN()` for memory-efficient chunked transfer
- The web interface template is embedded directly in the code (kaiten.go:200-233)
- Supports both full file serving and partial content (HTTP 206) responses

## Security Considerations

- Directory traversal protection implemented via `filepath.Abs()` prefix checking
- Read-only server - no file upload or modification capabilities
- Access control lives in auth.go: every route except /health needs a pass or an admin session; passes are stored hashed in SQLite via modernc.org/sqlite (pure Go, no cgo); each pass is scoped to the library paths in `pass_files`. New passes are opaque (`passes.opaque = 1`): addressed as `/<pass>/` (list), `/<pass>/<video_hash>` (player), `/<pass>/<video_hash>/file.<ext>` and `/<pass>/<video_hash>/<height>/index.m3u8` / `<n>.ts`, handled in opaque.go ahead of the mux; the request log masks the token. Viewers of a new-style pass see titles instead of file names (titles.go): `SuggestTitle` parses the file name with rls (title, year, season, episode, episode title only; a leading `www.name.tld -` is stripped first; fallback is the file name without extension); the list of a new-style pass is a card grid (`cardsTmpl` in kaiten.go, `listOpaque` in opaque.go) with a thumbnail, title and duration/size per card; `/<pass>/<video_hash>/thumb.jpg` serves a 480-pixel JPEG frame about 10% into the file, made by thumb.go with ffmpeg into `<cache>/thumbs/<sourceKey>.jpg` (single-flight, two at a time, started in the background when a pass is created, never swept; `sweep` and `ListPrepared` skip the `thumbs` directory), and without a transcoder the cards hold a placeholder and the address is 404; the `titles` table, keyed by library path, holds only titles the admin typed, written from the `title:<library path>` fields on pass creation (empty, spaces or equal to the suggestion clears; at most 200 characters; an absent field leaves the row alone). Admin pages and old-style passes still show real paths. The admin page refreshes in place (status.go): `GET /admin/status.json` (admin session only, else 401; `no-store`) returns `passes`, `jobs` and `prepared` arrays with no token or hash; `refreshScript` polls it every 2 seconds while any prepare job is queued or running and every 15 seconds otherwise, pauses while the tab is hidden, stops on a 401, and updates rows of `#passes` (`tr[data-pass-id]`, `.last-used`) and `#prepared` (`tr.job[data-state]`, `.percent`, ready rows with their Delete form) by key with DOM methods only, never `innerHTML`, leaving the rest of the page (filter, ticked files, open `<details>`) alone. Forms stay plain posts. The player page (`playerTmpl` in kaiten.go, shared by new-style, old-style and open-mode addresses) is black with the `.video-js` element fixed to the window (`100dvh`, no `fluid`); its top bar (`.player-top`: back link, title, `.direct-toggle`), the `#direct` panel and the `#unplayable` notice are moved inside the player element by script so they survive true fullscreen, and the bar fades through Video.js's own state classes (`vjs-has-started vjs-user-inactive vjs-playing`), not a timer Title lookup (agy.go) is off unless `KAITEN_AGY` names an executable program, and needs access control and ffmpeg: `enableAgy` wires `Transcoder.onTranscode` (called from `startLocked`, the one place kaiten starts ffmpeg for a segment request or a prepare job) to `agyLookup.Trigger`, which queues the library path once per process and never waits; a single background worker takes the queue one path at a time, skips a path whose `agy_lookups` row says success, "in progress" or a second failed attempt, writes the row as "in progress", then runs `$KAITEN_AGY -p <prompt> --output-format json --json-schema <schema> --print-timeout 60s --disable-slash-commands` (argument vector, no shell, stdin the null device, working directory `<cache>/agy-work` emptied first, kaiten's environment minus `KAITEN_ADMIN_PASSWORD` and `OPENSUBTITLES_COM_TOKEN`, killed after 90 seconds). What is sent is one name per file, once: `agyName` gives the file's base name, or its parent folder's when the parser finds a year or an episode number there and in neither the file name; the prompt quotes it once, as its only quoted text. The answer is accepted only with `status` `SUCCESS` and a non-empty `structured_output.title`, formatted like the parser's suggestions (`formatTitle`), cleaned of control characters and cut to 200 characters; `Auth.SuggestionFor` then returns it in place of the parser's suggestion for admin fields, viewers and the "equal to the suggestion stores nothing" rule, while a typed title still wins. `/admin/status.json` carries `titles` (path, value, suggestion) and the refresh script updates each field's `data-suggestion` and `placeholder`, and its value only when it still holds the previous suggestion and is not focused. The tests use the test binary itself as the stand-in program (`TestMain` in agy_test.go); never run the real program in tests. Passes made before that are old-style (`?pass=` or cookie, `/<file>?watch=1` for the player) and are not accepted on new addresses, nor new passes on old ones

## Code Quality Assessment

**Overall Rating**: A- (Excellent) - Well-engineered production-ready application

### Key Strengths
- RFC 7233 compliant HTTP Range Request implementation for video seeking
- Memory-efficient 1MB chunked streaming prevents memory exhaustion
- Robust directory traversal protection using `filepath.Abs()` prefix checking
- Two direct dependencies: modernc.org/sqlite (pure Go), for the pass database, and github.com/moistari/rls (MIT), the release-name parser behind titles

### Priority Improvements (from CODE_REVIEW.md)
1. **Add graceful shutdown** - Handle SIGINT/SIGTERM for clean shutdown
2. **Enhanced request logging** - Add middleware for operational insights
3. **Basic rate limiting** - Prevent DoS attacks in production environments
4. **Health check endpoint** - Add `/health` for monitoring systems

### Production Considerations
- Pass-based access control is on by default; KAITEN_NO_AUTH=1 restores open serving for trusted networks
- Stateless design enables horizontal scaling and load balancing
- Single binary deployment with minimal configuration requirements

## Build and Deployment
```bash
# Build for current platform
go build

# Build for specific platforms (based on CI configuration)
GOOS=linux GOARCH=amd64 go build -o kaiten-linux-amd64 .
GOOS=windows GOARCH=amd64 go build -o kaiten-windows-amd64.exe .
GOOS=darwin GOARCH=amd64 go build -o kaiten-darwin-amd64 .
```

## Single File Architecture
The server lives in `kaiten.go`, access control in `auth.go`, ffmpeg transcoding in `transcode.go` and OpenSubtitles lookup in `subtitles.go` (`/<pass>/<video_hash>/en.vtt`, kept in `<cache>/subtitles/<sourceKey>.en.vtt`; tests use a local stand-in server, never the real API). `assets/` holds the vendored Video.js build, embedded with go:embed and served under `/_kaiten/`. Transcoding tests skip themselves when ffmpeg is not installed. Key implementation details:
- Main HTTP handler at kaiten.go:39-91 processes all requests
- Range request logic at kaiten.go:93-166 implements RFC 7233 for video seeking
- File browser template embedded at kaiten.go:200-233 for web interface
- Security via filepath.Abs() prefix checking at kaiten.go:44-50

## Test Coverage
The test suite (`kaiten_test.go`) provides comprehensive coverage:
- **HTTP Server Tests**: Full file serving, error handling, status codes
- **Range Request Tests**: Valid ranges, invalid ranges, open-ended ranges, partial content
- **Security Tests**: Directory traversal prevention, access control
- **File Listing Tests**: HTML generation, video file filtering, subdirectory support
- **MIME Type Tests**: Content-Type detection for various video formats
- **Performance Tests**: Benchmarks for file serving, range requests, and file listing
- **Race Condition Tests**: Concurrent access safety verification
