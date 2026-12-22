package main

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/moistari/rls"
)

// maxTitleLen is the longest title an admin can store for a file.
const maxTitleLen = 200

// titleSeparator joins the parts of an episode title: U+00B7 with a space each side.
const titleSeparator = " · "

// sitePrefix matches a leading "www.name.tld" and the separator after it.
var sitePrefix = regexp.MustCompile(`(?i)^www\.[^\s./\[\]]+\.[a-z]{2,}\s*[-\x{2013}\x{2014}_.]*\s*`)

// SuggestTitle turns a library path into a title for viewers, using only the
// title, year, season, episode and episode title the release parser finds.
// When it finds no title, the file's base name without its extension is used.
func SuggestTitle(libraryPath string) string {
	if libraryPath == "" {
		return ""
	}
	base := path.Base(libraryPath)
	stem := base
	if ext := path.Ext(base); videoExtensions[strings.ToLower(ext)] {
		stem = strings.TrimSuffix(base, ext)
	}
	name := strings.TrimSpace(sitePrefix.ReplaceAllString(stem, ""))
	r := rls.ParseString(name)
	title := strings.TrimSpace(r.Title)
	if name == "" || title == "" {
		return stem
	}
	return formatTitle(title, r.Year, r.Series, r.Episode, r.Subtitle)
}

// formatTitle writes a title the way viewers see it: "Title (Year)",
// "Title · S02E07 · Episode Title", "Title · E12", or the title alone.
func formatTitle(title string, year, series, episode int, subtitle string) string {
	switch {
	case series > 0 && episode > 0:
		out := fmt.Sprintf("%s%sS%02dE%02d", title, titleSeparator, series, episode)
		if sub := strings.TrimSpace(subtitle); sub != "" {
			out += titleSeparator + sub
		}
		return out
	case episode > 0:
		return fmt.Sprintf("%s%sE%02d", title, titleSeparator, episode)
	case year > 0:
		return fmt.Sprintf("%s (%d)", title, year)
	}
	return title
}

// Titles are stored per library file, not per pass, and only when the admin
// typed one that differs from the suggestion.

// StoredTitle returns the title the admin typed for a library path, if any.
func (a *Auth) StoredTitle(libraryPath string) (string, bool) {
	var title string
	err := a.db.QueryRow(`SELECT title FROM titles WHERE path = ?`, libraryPath).Scan(&title)
	if err != nil {
		return "", false
	}
	return title, true
}

// SetTitle applies a title the admin submitted for a library path: empty,
// only spaces or equal to the suggestion removes any stored title; anything
// else is stored, trimmed and cut to maxTitleLen characters.
func (a *Auth) SetTitle(libraryPath, submitted string) error {
	title := strings.TrimSpace(submitted)
	if r := []rune(title); len(r) > maxTitleLen {
		title = strings.TrimSpace(string(r[:maxTitleLen]))
	}
	if title == "" || title == a.SuggestionFor(libraryPath) {
		_, err := a.db.Exec(`DELETE FROM titles WHERE path = ?`, libraryPath)
		return err
	}
	_, err := a.db.Exec(`INSERT INTO titles (path, title) VALUES (?, ?)
		ON CONFLICT(path) DO UPDATE SET title = excluded.title`, libraryPath, title)
	return err
}

// SuggestionFor is the suggestion for a library path: the title agy found
// when title lookup is on and has one, else the parser's.
func (a *Auth) SuggestionFor(libraryPath string) string {
	if a != nil {
		if t, ok := a.agy.Title(libraryPath); ok {
			return t
		}
	}
	return SuggestTitle(libraryPath)
}

// TitleFor is what viewers see for a library path: the stored title, else the suggestion.
func (a *Auth) TitleFor(libraryPath string) string {
	if a != nil {
		if t, ok := a.StoredTitle(libraryPath); ok {
			return t
		}
	}
	return a.SuggestionFor(libraryPath)
}

// titleAndSuggestion is what the admin form shows for a library path: the
// stored title, else the suggestion, and the suggestion itself.
func (a *Auth) titleAndSuggestion(libraryPath string) (title, suggestion string) {
	suggestion = a.SuggestionFor(libraryPath)
	title = suggestion
	if t, ok := a.StoredTitle(libraryPath); ok {
		title = t
	}
	return title, suggestion
}
