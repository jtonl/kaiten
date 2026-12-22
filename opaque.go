package main

import (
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
		s.renderPlayer(w, fullPath, name, s.auth.TitleFor(name), "/"+token+"/", base+"/file"+fileExt(name), func(height int) string {
			return base + "/" + strconv.Itoa(height) + "/index.m3u8"
		})
	case len(parts) == 2 && parts[1] == "file"+fileExt(name):
		fi, err := os.Stat(fullPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		s.serveFile(w, r, fullPath, fi)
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

// listOpaque renders the list of a new-style pass: titles only, and
// addresses made of the pass and each file's hash.
func (s *VideoServer) listOpaque(w http.ResponseWriter, g Grant, base string) {
	type item struct{ hash, name string }
	var items []item
	for hash, name := range g.Hashes {
		items = append(items, item{hash, name})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].name < items[j].name })

	entries := make([]listEntry, 0, len(items))
	for _, it := range items {
		full, ok := s.resolve(it.name)
		if !ok {
			continue
		}
		var size float64
		if fi, err := os.Stat(full); err == nil {
			size = float64(fi.Size()) / 1024.0 / 1024.0
		}
		entries = append(entries, listEntry{
			Title:  s.auth.TitleFor(it.name),
			Watch:  base + "/" + it.hash,
			Direct: base + "/" + it.hash + "/file" + fileExt(it.name),
			SizeMB: size,
		})
	}
	w.Header().Set("Content-Type", "text/html")
	listTmpl.Execute(w, struct{ Files []listEntry }{entries})
}
