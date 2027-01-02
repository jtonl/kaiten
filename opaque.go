package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Passes created from now on are addressed as /{pass}/{video_hash}: the path
// carries the pass token and a random per-file hash, and no library path.
//
//	/{pass}/                          the pass's list
//	/{pass}/{hash}                    the player
//	/{pass}/{hash}/file.<ext>         the original file
//	/{pass}/{hash}/en.vtt             its subtitle
//	/{pass}/{hash}/{height}/index.m3u8  a rendition's playlist
//	/{pass}/{hash}/{height}/{n}.ts    one segment of it
//
// Every refusal under a pass is the same bare 404.

var (
	passTokenPattern   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	videoHashPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{12}$`)
	heightPattern      = regexp.MustCompile(`^[0-9]{1,5}$`)
	segmentFilePattern = regexp.MustCompile(`^([0-9]{1,9})\.ts$`)
)

// splitOpaquePath recognises a path whose first segment is a pass token and
// returns the token and the rest of the path ("" or beginning with "/").
//
// A top-level library folder or file named with exactly 32 lower-case hex
// characters would collide with these routes. The 32-hex first segment is
// always a pass route; such a library entry is not reachable by its old-style
// address.
func splitOpaquePath(p string) (token, rest string, ok bool) {
	if !strings.HasPrefix(p, "/") {
		return "", "", false
	}
	first, rest, _ := strings.Cut(p[1:], "/")
	if rest != "" || strings.HasSuffix(p, "/") {
		rest = "/" + rest
	}
	if !passTokenPattern.MatchString(first) {
		return "", "", false
	}
	return first, rest, true
}

// maskPassPath hides the pass token of a new-style path, for the request log.
func maskPassPath(p string) string {
	if _, rest, ok := splitOpaquePath(p); ok {
		return "/<pass>" + rest
	}
	return p
}

// opaqueRoutes sends new-style paths to serveOpaque ahead of the mux, which
// would otherwise rewrite a path with dot segments into a redirect.
func (s *VideoServer) opaqueRoutes(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, rest, ok := splitOpaquePath(r.URL.Path)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		s.loggingMiddleware(func(w http.ResponseWriter, r *http.Request) {
			s.serveOpaque(w, r, token, rest)
		})(w, r)
	})
}

func (s *VideoServer) serveOpaque(w http.ResponseWriter, r *http.Request, token, rest string) {
	// The token is in the address; it must not leak to other sites through Referer.
	w.Header().Set("Referrer-Policy", "no-referrer")

	g, ok := s.auth.checkPass(token, true)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if rest == "" {
		http.Redirect(w, r, "/"+token+"/", http.StatusTemporaryRedirect)
		return
	}
	base := "/" + token
	if rest == "/" {
		s.listOpaque(w, g, base)
		return
	}

	parts := strings.Split(rest[1:], "/")
	name, ok := g.Hashes[parts[0]]
	if !ok || !videoHashPattern.MatchString(parts[0]) {
		http.NotFound(w, r)
		return
	}
	fullPath, ok := s.resolve(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	base += "/" + parts[0]

	switch {
	case len(parts) == 1:
		var subtitle *playerSubtitle
		if s.subtitles != nil {
			subtitle = &playerSubtitle{Src: base + "/" + subtitleFile, Language: "en", Label: "English"}
		}
		s.renderPlayer(w, fullPath, name, s.auth.TitleFor(name), "/"+token+"/", base+"/file"+fileExt(name), subtitle, func(height int) string {
			return base + "/" + strconv.Itoa(height) + "/index.m3u8"
		})
	case len(parts) == 2 && parts[1] == "file"+fileExt(name):
		fi, err := os.Stat(fullPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		s.serveFile(w, r, fullPath, fi)
	case len(parts) == 2 && parts[1] == "thumb.jpg":
		s.serveThumbnail(w, r, fullPath)
	case len(parts) == 2 && parts[1] == subtitleFile:
		s.serveSubtitle(w, r, fullPath, name)
	case len(parts) == 3 && heightPattern.MatchString(parts[1]):
		height, _ := strconv.Atoi(parts[1])
		if parts[2] == "index.m3u8" {
			// Relative, so the playlist names its segments without repeating the address.
			s.serveRendition(w, r, fullPath, height, "", false, func(i int) string {
				return strconv.Itoa(i) + ".ts"
			})
			return
		}
		if m := segmentFilePattern.FindStringSubmatch(parts[2]); m != nil {
			s.serveRendition(w, r, fullPath, height, m[1], true, nil)
			return
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

// fileExt is the extension of a library path, as it appears in .../file.<ext>.
func fileExt(name string) string { return filepath.Ext(name) }

// serveThumbnail answers /{pass}/{hash}/thumb.jpg, making the thumbnail first
// if it is not there yet.
func (s *VideoServer) serveThumbnail(w http.ResponseWriter, r *http.Request, fullPath string) {
	if s.transcoder == nil {
		http.NotFound(w, r)
		return
	}
	path, err := s.transcoder.Thumbnail(r.Context(), fullPath)
	if err != nil {
		if errors.Is(err, errSlow) {
			http.Error(w, "Thumbnail is not ready", http.StatusServiceUnavailable)
			return
		}
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, "thumb.jpg", fi.ModTime(), f)
}

// listOpaque renders the list of a new-style pass as cards: a thumbnail, the
// title, and the duration and size. Addresses are made of the pass and each
// file's hash.
func (s *VideoServer) listOpaque(w http.ResponseWriter, g Grant, base string) {
	type item struct{ hash, name string }
	var items []item
	for hash, name := range g.Hashes {
		items = append(items, item{hash, name})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].name < items[j].name })

	entries := make([]cardEntry, 0, len(items))
	for _, it := range items {
		full, ok := s.resolve(it.name)
		if !ok {
			continue
		}
		var meta []string
		if s.transcoder != nil {
			if info, err := s.transcoder.Probe(full); err == nil && info.Duration > 0 {
				meta = append(meta, formatDuration(info.Duration))
			}
		}
		if fi, err := os.Stat(full); err == nil {
			meta = append(meta, fmt.Sprintf("%.1f MB", float64(fi.Size())/1024.0/1024.0))
		}
		card := cardEntry{
			Title: s.auth.TitleFor(it.name),
			Watch: base + "/" + it.hash,
			Meta:  strings.Join(meta, " \u00b7 "),
		}
		if s.transcoder != nil {
			card.Thumb = base + "/" + it.hash + "/thumb.jpg"
		}
		entries = append(entries, card)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	cardsTmpl.Execute(w, struct{ Cards []cardEntry }{entries})
}
