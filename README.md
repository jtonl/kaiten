# kaiten

A lightweight, high-performance HTTP video streaming server written in Go. Stream your video files directly to any media player that supports HTTP range requests - no transcoding required!

## 🚀 Features

- **Zero Transcoding**: Serves original video files directly for maximum quality and minimal CPU usage
- **Full Seeking Support**: HTTP range requests enable instant seeking to any timestamp
- **Multi-Format Support**: Works with MKV, MP4, AVI, MOV, WMV, FLV, WebM
- **Web File Browser**: Built-in HTML interface to browse available videos
- **High Performance**: Concurrent streaming with efficient 1MB chunked delivery
- **Security**: Directory traversal protection
- **Single Binary**: Go standard library plus an embedded pure-Go SQLite for passes and [rls](https://github.com/moistari/rls) (MIT) for titles; nothing to install alongside it
- **Cross-Platform**: Linux, Windows, macOS support
- **Production Ready**: Comprehensive test suite with CI/CD validation

## 📥 Installation

### Download Binary (Recommended)
```bash
# Download for your platform from releases
wget https://github.com/jtonl/kaiten/releases/latest/kaiten
chmod +x kaiten
```

### Build from Source
```bash
git clone https://github.com/jtonl/kaiten.git
cd kaiten
go build

# Run tests to verify build
go test -v
```

## 🎬 Quick Start

```bash
# Start server with default settings (port 32767, current directory)
./kaiten

# Specify video directory
./kaiten /path/to/your/movies

# Custom directory and port
./kaiten /path/to/movies 8080
```

## 📺 Usage

### With VLC Media Player
1. Start the server: `./kaiten`
2. Open VLC → **Media** → **Open Network Stream**
3. Enter URL: `http://your-server-ip:32767/your-video.mkv`
4. Enjoy instant seeking and full playback control!

### Web Browser
Navigate to `http://your-server-ip:32767/` to browse available videos and get direct streaming links.

### Command Line Examples
```bash
# Stream a specific movie
curl -H "Range: bytes=0-1048576" http://localhost:32767/movie.mkv

# Get video info
ffprobe http://localhost:32767/movie.mkv

# Download specific portion
wget --header="Range: bytes=1000000-2000000" http://localhost:32767/movie.mkv
```

## 🏗️ Architecture

kaiten implements HTTP/1.1 range requests (RFC 7233) for efficient video streaming:

```
Client Request:  GET /video.mkv HTTP/1.1
                Range: bytes=1048576-2097151

Server Response: HTTP/1.1 206 Partial Content
                Content-Range: bytes 1048576-2097151/4294967296
                Content-Length: 1048576
                [1MB video chunk]
```

This enables:
- **Instant seeking**: Jump to any timestamp without buffering from start
- **Bandwidth efficiency**: Only download requested portions
- **Multiple connections**: Different clients can request different ranges simultaneously

## 🆚 vs FFmpeg/Transcoding

| Feature | kaiten | FFmpeg Streaming |
|---------|-------------------|------------------|
| CPU Usage | Minimal | High (encoding) |
| Seeking | Instant | Restart required |
| Quality | Original | Transcoded |
| Startup Time | Immediate | Encoding delay |
| Bandwidth | Efficient | Fixed bitrate |
| Multiple Clients | ✅ | Limited |

## 🔧 Configuration

### Environment Variables
```bash
export KAITEN_PORT=32767
export KAITEN_DIR=/path/to/videos
./kaiten
```

The earlier `VS_PORT` and `VS_DIR` names still work when the `KAITEN_` ones are unset.

### Behind a Reverse Proxy
kaiten listens on every interface, so the port stays reachable beside a proxy that fronts it. Set the address clients are meant to use and kaiten redirects everything else there:

```bash
export KAITEN_PUBLIC_URL=https://kaiten.example.com
```

Requests whose `Host` is not that address get a 307 to the same path on it. Requests from the machine itself and `/health` are answered directly. Pass links on the admin page are built from this address.

### Access Passes
The library is only served to requests that carry a pass. A pass opens the files chosen for it and works for 24 hours from the moment it is created.

```bash
export KAITEN_ADMIN_PASSWORD='choose-a-long-password'
export KAITEN_DB=/path/to/kaiten.db   # optional, defaults to ./kaiten.db
./kaiten /path/to/videos
```

1. Open `/admin`, sign in with the admin password, tick the files the pass should open and create it.
2. Send the resulting link. It is shown once; only a hash is stored. A pass for several files links to its list, `/<pass>/`; a pass for a single file links straight to its player page, `/<pass>/<video_hash>`.
3. The holder sees only those files. Each file has a random 12-character `video_hash`, stored with the pass, and no folder or file name appears in any address. Everything else under `/<pass>/` answers a bare 404.
4. Every file also has a direct link, `/<pass>/<video_hash>/file.<ext>` (`<ext>` is the source file's own extension), which can be pasted into VLC or mpv as it is. Transcodes are served at `/<pass>/<video_hash>/<height>/index.m3u8`.
5. Revoke a pass from the same page to cut it off early.

#### List with thumbnails

A new-style pass's list is a grid of cards, one per video: a thumbnail, the title, and the duration and size (`0:30 · 22.6 MB`). It is one column on a phone. A card opens the player; the direct link for VLC or mpv is on the player page.

A thumbnail is one 480-pixel-wide JPEG frame that ffmpeg takes about 10% into the file (HDR sources are tone-mapped like transcodes). Thumbnails are made in the background, a couple at a time, when a pass is created; one that is missing when the list is opened is made on request. They are kept in the `thumbs/` directory inside `KAITEN_CACHE_DIR`, keyed by the file's path, size and modification time, and are not removed by the 24-hour sweep of transcoded segments. Without ffmpeg, cards show a plain placeholder box and `/<pass>/<video_hash>/thumb.jpg` answers 404. Old-style passes and the admin library keep their plain lists.

#### Titles

Holders of a new-style pass see a title for each file, never its file name, extension, folder or release tags, on the list, the player heading and the browser tab. The suggestion comes from the built-in `rls` parser, using only the title, year, season, episode and episode title: `Tenet (2020)`, `The Bear · S02E07 · Forks`, `Sousou no Frieren · E12`. A leading `www.name.tld -` is dropped first, and a name the parser cannot read falls back to the file name without its extension.

On the admin page, ticking a file reveals a text field already filled with the suggestion. Type to replace it; clear it to restore the suggestion. Titles are kept per file, not per pass, and only when they differ from the suggestion (at most 200 characters), so a typed title applies to every pass that includes the file and survives restarts. The admin page and passes made before opaque addresses keep showing real file names.

#### Subtitles (optional)

Off unless `OPENSUBTITLES_COM_TOKEN` holds an [OpenSubtitles.com](https://www.opensubtitles.com/consumers) API key. When it is set, opening a file's player on a new-style pass fetches the best English subtitle for it, and the player shows it; the captions button in the control bar turns it off. Playback does not wait for it, and when there is none the button does not appear.

The subtitle is kept as WebVTT in the `subtitles/` directory inside `KAITEN_CACHE_DIR`, keyed by the file's path, size and modification time. Later visits, with the same pass or another one that includes the file, are served from there, also after a restart, and it is not removed by the 24-hour sweep. A file with no match is looked up again after a day, and a failed lookup after ten minutes. Each subtitle fetched uses one download of the key's daily quota.

A subtitle made for exactly this file (by OpenSubtitles' file hash) is preferred. Otherwise the title must match, with the year or the season and episode, and the choice goes by frame rate, then release group and source, then downloads; machine translations come last. What leaves the machine is the file's hash and the title, year, season and episode parsed from its name.

#### Title lookup through an agent CLI (optional)

Off unless `KAITEN_AGY` holds the path of an agent CLI such as Antigravity's `agy`. When it is set, the first time kaiten starts an ffmpeg transcode of a library file (a prepared copy, or a viewer picking a quality) it runs that program once, in the background, and uses the title it returns as the suggestion for that file. Nothing else runs it: not creating a pass, the list, the player, a thumbnail, a playlist, the original file, a segment already in the cache, or start-up. Files only ever streamed as they are are never sent.

What leaves the machine is one name per file, once: the file's base name, or its immediate folder's name when the parser finds a year or an episode number in the folder name and in neither the file name. Never a path and never any other file's name. The program is run as `$KAITEN_AGY -p <prompt> --output-format json --json-schema <schema> --print-timeout 60s --disable-slash-commands`, without a shell, with nothing on standard input, in an empty directory `agy-work` inside `KAITEN_CACHE_DIR`, with kaiten's environment minus `KAITEN_ADMIN_PASSWORD` and `OPENSUBTITLES_COM_TOKEN`, and is killed after 90 seconds. The prompt quotes the name once and asks for an answer from the name alone, without tools or lookups; the schema asks for `title`, `year`, `season`, `episode` and `episode_title`. Whatever the program then sends to its own service is outside kaiten's control.

Lookups run one at a time. A transcode never waits for one or fails because of one; if one fails, times out or answers badly, the parser's title stays. Each file has one row in the `agy_lookups` table (the name sent, when, the outcome and the title), written before the program starts. A success is never sent again, including after a restart; a failure is not retried while kaiten runs and gets one more try after a restart. kaiten logs one line per lookup with the name and the outcome. The title replaces the parser's suggestion everywhere it is used, and reaches an open admin page without a reload; a title an admin typed always wins and is never changed. A `KAITEN_AGY` that is not an executable program is logged once at start-up and the feature stays off, as it does without access control or without ffmpeg.

Passes made before opaque addresses existed keep working on their original `/<file>?watch=1&pass=...` addresses until they expire. A new pass is refused on those addresses. The request log writes `/<pass>/...` in place of the token. A top-level library entry named with exactly 32 lower-case hex characters is shadowed by the pass routes.

### Web Player and Transcoding
Each file plays at `/<file>?watch=1` in an embedded [Video.js](https://videojs.com/) player (Apache-2.0, compiled into the binary). When `ffmpeg` and `ffprobe` are on the `PATH`, its quality menu offers the original file plus 1080p, 720p and 480p, leaving out anything larger than the source.

- **Fills the window**: the page is black and the player covers the whole browser window, desktop or phone, with the picture letterboxed inside it. A bar at the top left of the player holds a back link to the list and the video's title; it fades in and out with the controls, and is also there in fullscreen. The direct link for VLC or mpv is behind the link button at the top right of that bar (Escape closes it), with a button to copy it. Fullscreen still needs a click, the F key or a double-tap.
- **Skipping**: the control bar has 10-second back and forward buttons. With the player focused, the left and right arrow keys (or J and L) do the same; K or space plays and pauses, F toggles fullscreen and M mutes.
- **On a phone**: double-tap the left or right third of the picture to skip back or forward 10 seconds. The control bar drops volume, speed and picture-in-picture so that quality and fullscreen fit.
- **Original** streams the file untouched. Browsers play MP4 (H.264/AAC) and WebM, some play MKV, and none play AVI, WMV, FLV, HEVC or AC3/DTS audio. The player starts on a transcode for files a browser is unlikely to play and switches to one if the original fails.
- **Transcoded qualities** are H.264/AAC HLS made by ffmpeg while you watch. Seeking restarts ffmpeg at the new position; ffmpeg stops a minute after the last request. HDR sources are tone-mapped when ffmpeg has the `zscale` filter.
- **Prepared copies**: on `/admin`, tick files and press "Prepare 1080p" or "Prepare 720p" to transcode them in full ahead of time. Prepared copies are kept until deleted there; segments made while watching are removed after 24 hours.
- **Live admin page**: the passes table and the prepared-copies table update in place, without a reload: every 2 seconds while a prepare job is queued or running (progress climbs to "ready"), every 15 seconds otherwise, and not at all while the tab is hidden. Last-used times change as passes are used. The page polls `GET /admin/status.json`, which answers only a signed-in admin. Creating a pass, preparing, revoking and deleting remain ordinary form submissions.

```bash
export KAITEN_CACHE_DIR=/path/to/kaiten-cache   # optional, defaults to ./kaiten-cache
export KAITEN_MAX_TRANSCODES=2                  # optional, viewers transcoding at once
```

Without ffmpeg, kaiten serves files as they are and the menu is not shown.

kaiten refuses to start without `KAITEN_ADMIN_PASSWORD`. Set `KAITEN_NO_AUTH=1` to serve openly on a trusted network. `/health` is always open.

### Systemd Service
```ini
[Unit]
Description=kaiten
After=network.target

[Service]
Type=simple
User=videoserver
ExecStart=/usr/local/bin/kaiten /opt/videos 32767
Restart=always

[Install]
WantedBy=multi-user.target
```

## 🛡️ Security

- **Directory traversal protection**: Prevents access outside specified video directory
- **No file uploads**: Read-only server, no write operations
- **Access passes**: 24-hour passes minted from a password-protected admin page (see Access Passes)

## 🧪 Testing & Quality

Comprehensive test suite covering:
- **HTTP Server**: Full file serving, error handling, status codes
- **Range Requests**: Valid/invalid ranges, partial content (RFC 7233)
- **Security**: Directory traversal prevention, access control
- **File Browser**: HTML generation, video filtering, subdirectories
- **Performance**: Benchmarks for serving, range requests, file listing
- **Concurrency**: Race condition detection and concurrent access safety

```bash
# Run full test suite
go test -v

# Run with race detection
go test -race -v

# Run benchmarks
go test -bench=. -v

# Run with coverage report
go test -cover -v
```

## 🚀 Performance

Benchmarked on modest hardware:
- **Concurrent streams**: 50+ simultaneous clients
- **Memory usage**: ~10MB base + minimal per connection
- **Throughput**: Limited only by network bandwidth
- **Latency**: Sub-millisecond response times

### Optimization Tips
```bash
# For high-traffic scenarios
ulimit -n 65536  # Increase file descriptor limit
echo 'net.core.somaxconn = 65536' >> /etc/sysctl.conf
```

## 📱 Compatible Players

- **VLC Media Player** (recommended)
- **MPV Player**
- **Web Browsers** (Chrome, Firefox, Safari)
- **Mobile Apps** (VLC Mobile, MX Player)
- **Smart TVs** (models supporting HTTP streaming)
- **Kodi/Plex** (as HTTP source)

### Why vs Plex/Jellyfin?
- **Lighter resource usage**: No database, no metadata scanning
- **Faster startup**: Immediate availability
- **Direct file access**: No library management needed
- **Simple deployment**: Single binary

## 📄 License

MIT License - see [LICENSE](LICENSE.md) file for details.

---

**kaiten** - When you need video streaming that just works! 🎥✨