package main

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

// Books in a series are named "1 - Name", inside a folder named after the
// series. "Book 1 - Name", "01. Name" and "1.5 - Name" work too.
var bookName = regexp.MustCompile(`(?i)^(?:(?:book|bk|vol|volume)\.?\s*|#)?0*(\d{1,3}(?:\.\d+)?)(?:\s*[-–—_:]\s*|\.\s+)(\S.*)$`)

// Chapter files are named "1 - Name" or "Chapter 1 - Name".
var chapterName = regexp.MustCompile(`(?i)^(?:(?:chapter|chap|ch|track|part)\.?\s*|#)?\d{1,4}(?:\s*[-–—_:]\s*|\.\s+)(\S.*)$`)

// parseBookName splits "02 - Name" into "2" and "Name".
func parseBookName(s string) (number, title string, ok bool) {
	m := bookName.FindStringSubmatch(s)
	if m == nil {
		return "", "", false
	}
	return m[1], strings.TrimSpace(m[2]), true
}

func isNumbered(s string) bool { return bookName.MatchString(s) }

// group is the set of files that make up one book.
type group struct {
	key    string // identifies the book; its ID is derived from this
	files  []string
	series string // folder of the series, if any
	number string // place in the series
	title  string // name without the number, for books in a series
}

// inDisc reports whether a file is in a "CD 1"-style folder inside a book.
func inDisc(rel string) bool {
	dir := path.Dir(rel)
	return path.Dir(dir) != "." && discDir.MatchString(path.Base(dir))
}

// isBookFolder reports whether a folder is a numbered book in a series.
func isBookFolder(dir string) bool {
	return path.Dir(dir) != "." && isNumbered(path.Base(dir))
}

// groupFiles sorts audio files into books:
//   - a file directly in the library root is a book of its own
//   - Series/1 - Name/ is a book in a series, and all files in it are chapters
//   - Series/1 - Name.m4b is a book in a series; for other types see
//     holdsNumberedBooks
//   - any other folder of audio files is one book
//   - other .m4b files normally hold a whole book, so they are grouped by album
//     tag, which lets an author folder contain several of them
//
// "CD 1"-style folders are merged into their parent. album reads a file's tag.
func groupFiles(files []string, album func(rel string) string) []*group {
	var order []string
	folders := map[string][]string{}
	hasBookFolders := map[string]bool{}
	for _, f := range files {
		dir := path.Dir(f)
		if inDisc(f) {
			dir = path.Dir(dir)
		}
		if folders[dir] == nil {
			order = append(order, dir)
		}
		folders[dir] = append(folders[dir], f)
		if isBookFolder(dir) {
			hasBookFolders[path.Dir(dir)] = true
		}
	}

	var out []*group
	byKey := map[string]*group{}
	add := func(key, file string) *group {
		g := byKey[key]
		if g == nil {
			g = &group{key: key}
			byKey[key] = g
			out = append(out, g)
		}
		g.files = append(g.files, file)
		return g
	}
	for _, dir := range order {
		if dir != "." && isBookFolder(dir) {
			for _, f := range folders[dir] {
				g := add(dir, f)
				g.series = path.Dir(dir)
				g.number, g.title, _ = parseBookName(path.Base(dir))
			}
			continue
		}
		separate := dir != "." && holdsNumberedBooks(dir, folders[dir], hasBookFolders[dir], album)
		for _, f := range folders[dir] {
			number, title, numbered := parseBookName(baseName(f))
			m4b := isM4B(f)
			switch {
			case dir == ".":
				add(f, f)
			case inDisc(f):
				add(dir, f)
			case numbered && (m4b || separate):
				// NUL cannot occur in a path, so this never collides with a folder.
				g := add(dir+"\x00"+path.Base(f), f)
				g.series, g.number, g.title = dir, number, title
			case m4b:
				name := album(f)
				if name == "" {
					name = path.Base(f)
				}
				add(dir+"\x00"+name, f)
			default:
				add(dir, f)
			}
		}
	}
	return out
}

func isM4B(rel string) bool { return strings.EqualFold(path.Ext(rel), ".m4b") }

// holdsNumberedBooks decides whether numbered files such as "1 - Name.mp3" are
// books in a series, rather than the chapters of one book. The names alone
// don't say, so it looks at what is around them.
func holdsNumberedBooks(dir string, files []string, hasBookFolders bool, album func(string) string) bool {
	var numbered []string
	total := 0
	for _, f := range files {
		if inDisc(f) {
			continue
		}
		if isM4B(f) {
			hasBookFolders = hasBookFolders || isNumbered(baseName(f))
			continue
		}
		total++
		if isNumbered(baseName(f)) {
			numbered = append(numbered, f)
		}
	}
	if len(numbered) == 0 {
		return false
	}
	if hasBookFolders {
		return true // next to other numbered books
	}
	if len(numbered) != total {
		return false // next to files that can only be chapters
	}
	if total == 1 {
		// The first book of a series, unless the folder is named after the book.
		_, title, _ := parseBookName(baseName(numbered[0]))
		folder := path.Base(dir)
		return !strings.EqualFold(title, folder) && !strings.EqualFold(album(numbered[0]), folder)
	}
	// Chapters share an album tag; books each have their own. This stops at the
	// first repeat, so it is quick for books with hundreds of chapters.
	var seen []string
	for _, f := range numbered {
		a := album(f)
		if a == "" || slices.Contains(seen, a) {
			return false
		}
		seen = append(seen, a)
	}
	return true
}

// chapterTitles returns the files' names, without numbers if all have both a
// number and a name.
func chapterTitles(files []string) []string {
	names, short := make([]string, len(files)), make([]string, len(files))
	all := len(files) > 1
	for i, f := range files {
		names[i] = baseName(f)
		if m := chapterName.FindStringSubmatch(names[i]); m != nil {
			short[i] = strings.TrimSpace(m[1])
		} else {
			all = false
		}
	}
	if all {
		return short
	}
	return names
}
