package main

import (
	"math"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Books in a series are named "1 - Name", inside a folder named after the
// series. "Book 1 - Name", "01. Name" and "1.5 - Name" work too.
var bookName = regexp.MustCompile(`(?i)^(?:(?:book|bk|vol|volume)\.?\s*|#)?0*(\d{1,3}(?:\.\d+)?)(?:\s*[-–—_:]\s*|\.\s+)(\S.*)$`)

// Chapter files are named "1 - Name" or "Chapter 1 - Name".
var chapterName = regexp.MustCompile(`(?i)^(?:(?:chapter|chap|ch|track|part)\.?\s*|#)?\d{1,4}(?:\s*[-–—_:]\s*|\.\s+)(\S.*)$`)

// Folders like "Season 01" hold the episodes of one season of a show.
var seasonName = regexp.MustCompile(`(?i)^season[ _-]*0*(\d{1,4})$`)

// Episodes are named "S01E02" or "S01E02 - Name", as a folder or a file.
var episodeName = regexp.MustCompile(`(?i)^(S\d{1,4}E\d{1,4})(?:[\s._:–—-]+(\S.*))?$`)

// What follows "S01E02 - " in a file that repeats the episode's name, as in
// "Name - 03 - Scene 2".
var episodeTrack = regexp.MustCompile(`^(\S.*?)\s+[-–—]\s+\d{1,4}\s+[-–—]\s+(\S.*)$`)

// isSeasonFolder reports whether a folder is a season inside a show's folder.
func isSeasonFolder(dir string) bool {
	return path.Dir(dir) != "." && seasonName.MatchString(path.Base(dir))
}

// isEpisodeFolder reports whether a folder is an episode inside another folder.
func isEpisodeFolder(dir string) bool {
	return path.Dir(dir) != "." && episodeName.MatchString(path.Base(dir))
}

// bookDir returns the folder that a file is grouped by: its own, or the one
// above if it is in a "CD 1" or "S01E02 - Name" folder.
func bookDir(rel string) string {
	dir := path.Dir(rel)
	if inDisc(rel) {
		dir = path.Dir(dir)
	}
	if isEpisodeFolder(dir) {
		dir = path.Dir(dir)
	}
	return dir
}

// parseEpisode finds which episode a file belongs to, like "S01E02", from its
// name or its folder's. It also returns the episode's name, if it has one, and
// the file's own title without either.
func parseEpisode(rel string) (episode, name, title string, ok bool) {
	dir := path.Dir(rel)
	if inDisc(rel) {
		dir = path.Dir(dir)
	}
	title = baseName(rel)
	if m := episodeName.FindStringSubmatch(path.Base(dir)); m != nil {
		episode, name = m[1], strings.TrimSpace(m[2])
	}
	if m := episodeName.FindStringSubmatch(title); m != nil {
		episode = m[1]
		if m[2] != "" {
			title = m[2]
		}
	}
	if episode == "" {
		return "", "", "", false
	}
	if rest, found := strings.CutPrefix(title, name); found && name != "" {
		if rest = strings.TrimLeft(rest, " -–—_:"); rest != "" {
			title = rest
		}
	}
	if m := chapterName.FindStringSubmatch(title); m != nil {
		title = m[1]
	} else if m := episodeTrack.FindStringSubmatch(title); m != nil {
		if name == "" {
			name = m[1]
		}
		title = m[2]
	}
	return strings.ToUpper(episode), name, strings.TrimSpace(title), true
}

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
	series string  // folder of the series, if any
	number string  // place in the series
	title  string  // name without the number, if known from a folder or file name
	rank   float64 // order within the series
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
//   - Show/Season 1/ is a book in a series, and so is any other folder next to
//     it, like Show/Bonus/
//   - Series/1 - Name.m4b is a book in a series; for other types see
//     holdsNumberedBooks
//   - any other folder of audio files is one book
//   - other .m4b files normally hold a whole book, so they are grouped by album
//     tag, which lets an author folder contain several of them
//
// "CD 1"- and "S01E02 - Name"-style folders are merged into their parent. album reads a file's tag.
func groupFiles(files []string, album func(rel string) string) []*group {
	var order []string
	folders := map[string][]string{}
	hasBookFolders := map[string]bool{}
	hasSeasons, hasEpisodes := map[string]bool{}, map[string]bool{}
	for _, f := range files {
		dir := bookDir(f)
		if folders[dir] == nil {
			order = append(order, dir)
		}
		folders[dir] = append(folders[dir], f)
		if isBookFolder(dir) {
			hasBookFolders[path.Dir(dir)] = true
		}
		if isSeasonFolder(dir) {
			hasSeasons[path.Dir(dir)] = true
		}
		if d := path.Dir(f); d != dir && !(inDisc(f) && path.Dir(d) == dir) {
			hasEpisodes[dir] = true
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
				g.rank = numberRank(g.number)
			}
			continue
		}
		if dir != "." && (hasSeasons[path.Dir(dir)] || hasEpisodes[dir]) {
			for _, f := range folders[dir] {
				g := add(dir, f)
				g.title = path.Base(dir)
				if !hasSeasons[path.Dir(dir)] {
					continue
				}
				g.series, g.rank = path.Dir(dir), math.Inf(1) // extras come last
				if m := seasonName.FindStringSubmatch(g.title); m != nil {
					g.title, g.rank = "Season "+m[1], numberRank(m[1])
				}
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
				g.series, g.number, g.title, g.rank = dir, number, title, numberRank(number)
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

func numberRank(number string) float64 {
	n, _ := strconv.ParseFloat(number, 64)
	return n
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
