package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dhowden/tag"
)

var audioTypes = map[string]string{
	".mp3":  "audio/mpeg",
	".m4a":  "audio/mp4",
	".m4b":  "audio/mp4",
	".aac":  "audio/aac",
	".ogg":  "audio/ogg",
	".oga":  "audio/ogg",
	".opus": "audio/ogg",
	".flac": "audio/flac",
	".wav":  "audio/wav",
}

// discDir matches folders that hold one part of a book, like "CD 1" or "Disc 02".
var discDir = regexp.MustCompile(`(?i)^(cd|dis[ck]|part)[ _-]*\d+$`)

type Track struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// For shows: which episode this is part of, like "S01E02", and its name.
	Episode      string `json:"episode,omitempty"`
	EpisodeTitle string `json:"episodeTitle,omitempty"`

	rel       string // slash-separated path below the library root
	coverFile string // image file in the episode's folder, if any
}

type Book struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	Author   string  `json:"author"`
	HasCover bool    `json:"hasCover"`
	Series   string  `json:"series,omitempty"`
	SeriesID string  `json:"seriesId,omitempty"` // two authors may use the same name
	Number   string  `json:"number,omitempty"`   // place in the series, like "2" or "1.5"
	Tracks   []Track `json:"tracks"`

	coverFile  string  // image file next to the audio, if there is no embedded cover
	coverTrack string  // audio file with the cover embedded, if it is not in an image file
	rank       float64 // order within the series
}

func (b *Book) Track(id string) (Track, bool) {
	i := slices.IndexFunc(b.Tracks, func(t Track) bool { return t.ID == id })
	if i < 0 {
		return Track{}, false
	}
	return b.Tracks[i], true
}

type Library struct {
	root   string
	scanMu sync.Mutex // one scan at a time

	mu    sync.RWMutex
	books []*Book // sorted by title; replaced wholesale by Scan
	byID  map[string]*Book
	// Which book each file belongs to, by track ID.
	byTrack map[string]*Book
}

func NewLibrary(root string) (*Library, error) {
	// WalkDir does not follow a root that is itself a symlink.
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("cannot open library folder (set it with -library): %w", err)
	}
	if info, err := os.Stat(resolved); err != nil {
		return nil, err
	} else if !info.IsDir() {
		return nil, fmt.Errorf("library %s is not a folder", root)
	}
	return &Library{root: resolved}, nil
}

func (l *Library) Books() []*Book {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.books
}

// Scanned reports whether a scan has completed since startup.
func (l *Library) Scanned() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.byID != nil
}

func (l *Library) Book(id string) (*Book, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	b, ok := l.byID[id]
	return b, ok
}

// BookOf returns the book that a track is part of.
func (l *Library) BookOf(trackID string) (*Book, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	b, ok := l.byTrack[trackID]
	return b, ok
}

func (l *Library) abs(rel string) string {
	return filepath.Join(l.root, filepath.FromSlash(rel))
}

// Scan rebuilds the list of books. See groupFiles for what makes a book.
func (l *Library) Scan() error {
	l.scanMu.Lock()
	defer l.scanMu.Unlock()

	start := time.Now()
	slog.Info("scanning the library", "path", l.root)
	var files []string
	images := map[string]string{} // by folder, and by path without extension
	err := filepath.WalkDir(l.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			// Skipping what an outage hides would drop those books from the list.
			if p == l.root || isStale(err) {
				return err
			}
			slog.Warn("scan: skipping what can't be read", "path", p, "err", err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if p != l.root && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(l.root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		dir, ext := path.Dir(rel), strings.ToLower(path.Ext(rel))

		if ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" {
			images[strings.TrimSuffix(rel, path.Ext(rel))] = rel
			name := strings.ToLower(baseName(rel))
			if images[dir] == "" || name == "cover" || name == "folder" {
				images[dir] = rel
			}
			return nil
		}
		if audioTypes[ext] != "" {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return err
	}

	groups := groupFiles(files, func(rel string) string {
		if m := l.readTags(rel); m != nil {
			return strings.TrimSpace(m.Album())
		}
		return ""
	})
	books := make([]*Book, 0, len(groups))
	byID := make(map[string]*Book, len(groups))
	byTrack := make(map[string]*Book, len(files))
	for _, g := range groups {
		b := l.newBook(g, images)
		books = append(books, b)
		byID[b.ID] = b
		for _, t := range b.Tracks {
			byTrack[t.ID] = b
		}
	}
	slices.SortFunc(books, compareBooks)
	shareShowCovers(books)

	// If the library went away while tags were being read, titles and grouping
	// are wrong. Keep the previous list.
	if err := l.Check(); err != nil {
		return err
	}

	l.mu.Lock()
	l.books, l.byID, l.byTrack = books, byID, byTrack
	l.mu.Unlock()
	slog.Info("library scanned", "books", len(books), "ms", time.Since(start).Milliseconds())
	return nil
}

// compareBooks puts series first, each in reading order, then other books by
// title.
func compareBooks(a, b *Book) int {
	if (a.Series == "") != (b.Series == "") {
		if a.Series != "" {
			return -1
		}
		return 1
	}
	return cmp.Or(
		naturalCompare(a.Series, b.Series), cmp.Compare(a.SeriesID, b.SeriesID), cmp.Compare(a.rank, b.rank),
		naturalCompare(a.Title, b.Title), cmp.Compare(a.ID, b.ID))
}

func (l *Library) newBook(g *group, images map[string]string) *Book {
	key, files := g.key, g.files
	slices.SortFunc(files, naturalCompare)
	b := &Book{ID: pathID(key)}
	titles := chapterTitles(files)
	for i, f := range files {
		t := Track{ID: pathID(f), Title: titles[i], rel: f}
		if episode, name, title, ok := parseEpisode(f); ok {
			t.Episode, t.EpisodeTitle, t.Title = episode, name, title
			if dir := path.Dir(f); dir != key { // not the season's own image
				t.coverFile = images[dir]
			}
		}
		b.Tracks = append(b.Tracks, t)
	}

	first := files[0]
	if m := l.readTags(first); m != nil {
		b.Title = strings.TrimSpace(m.Album())
		if b.Title == "" && len(files) == 1 {
			b.Title = strings.TrimSpace(m.Title())
		}
		b.Author = cmp.Or(strings.TrimSpace(m.AlbumArtist()), strings.TrimSpace(m.Artist()))
		if _, _, err := checkImage(pictureOf(m)); err == nil {
			b.HasCover, b.coverTrack = true, first
		}
	}
	if g.series != "" {
		// The name says more than the tags, which often hold the series instead.
		b.Series, b.SeriesID = path.Base(g.series), pathID(g.series)
		b.Number, b.rank = g.number, g.rank
	}
	if g.title != "" {
		b.Title = g.title
	}
	if b.Title == "" {
		if dir, _, isM4B := strings.Cut(key, "\x00"); len(files) > 1 && !isM4B {
			b.Title = path.Base(dir)
		} else {
			b.Title = baseName(first)
		}
	}
	if dir := path.Dir(first); !b.HasCover {
		if len(files) == 1 {
			b.coverFile = images[strings.TrimSuffix(first, path.Ext(first))] // "1 - Name.jpg"
		}
		if b.coverFile == "" && isEpisodeFolder(dir) {
			b.coverFile = images[key] // the season's own image before the episode's
		}
		if b.coverFile == "" && dir != "." {
			b.coverFile = images[dir]
			// Where a folder holds several books, a picture with some other name
			// probably belongs to one of the others.
			if name := strings.ToLower(baseName(b.coverFile)); strings.Contains(key, "\x00") && name != "cover" && name != "folder" {
				b.coverFile = ""
			}
		}
		if b.coverFile == "" && inDisc(first) {
			b.coverFile = images[path.Dir(dir)]
		}
		if b.coverFile == "" && (b.inShow() || b.Tracks[0].Episode != "") {
			l.findShowCover(b)
			if b.coverFile == "" && b.coverTrack == "" && b.inShow() {
				b.coverFile = images[g.series]
			}
		}
		b.HasCover = b.coverFile != "" || b.coverTrack != ""
	}
	return b
}

// inShow reports whether the book is a season of a show, or its extras.
func (b *Book) inShow() bool { return b.Series != "" && b.Number == "" }

// findShowCover looks for a cover beyond the first file, as the files of a show
// don't all have one.
func (l *Library) findShowCover(b *Book) {
	for _, t := range b.Tracks {
		if t.coverFile != "" {
			b.coverFile = t.coverFile
			return
		}
		if _, _, err := l.embeddedImage(t.rel); err == nil {
			b.coverTrack = t.rel
			return
		}
	}
}

// shareShowCovers gives seasons and extras without any art the cover of the
// first book of the show that has one. The books must be sorted.
func shareShowCovers(books []*Book) {
	covers := map[string]*Book{}
	for _, b := range books {
		if b.inShow() && b.HasCover && covers[b.SeriesID] == nil {
			covers[b.SeriesID] = b
		}
	}
	for _, b := range books {
		if from := covers[b.SeriesID]; from != nil && b.inShow() && !b.HasCover {
			b.HasCover, b.coverFile, b.coverTrack = true, from.coverFile, from.coverTrack
		}
	}
}

// Cover returns the book's cover image and its content type.
func (l *Library) Cover(b *Book) ([]byte, string, error) {
	if b.coverFile == "" {
		return l.embeddedImage(b.coverTrack)
	}
	data, err := os.ReadFile(l.abs(b.coverFile))
	if err != nil {
		return nil, "", err
	}
	return checkImage(data)
}

// embeddedImage returns the image inside an audio file.
func (l *Library) embeddedImage(rel string) ([]byte, string, error) {
	if rel != "" {
		if m := l.readTags(rel); m != nil {
			return checkImage(pictureOf(m))
		}
	}
	return nil, "", errors.New("no readable tags")
}

// TrackCover returns the image embedded in a track, or else the one in its
// episode's folder, or in another file of the episode, or else the book's cover.
func (l *Library) TrackCover(b *Book, t Track) ([]byte, string, error) {
	if data, ctype, err := l.embeddedImage(t.rel); err == nil {
		return data, ctype, nil
	}
	if t.coverFile != "" {
		if data, err := os.ReadFile(l.abs(t.coverFile)); err == nil {
			if data, ctype, err := checkImage(data); err == nil {
				return data, ctype, nil
			}
		}
	}
	for _, other := range b.Tracks {
		if t.Episode != "" && other.Episode == t.Episode && other.ID != t.ID {
			if data, ctype, err := l.embeddedImage(other.rel); err == nil {
				return data, ctype, nil
			}
		}
	}
	return l.Cover(b)
}

// checkImage returns an image with its content type. It trusts the bytes, not
// the type claimed by the file's tags.
func checkImage(data []byte) ([]byte, string, error) {
	ctype := http.DetectContentType(data)
	if !strings.HasPrefix(ctype, "image/") {
		return nil, "", errors.New("no usable cover image")
	}
	return data, ctype, nil
}

// Chapters reads the chapters inside an MP4 audio file. Other files, and files
// that can't be read, have none.
func (l *Library) Chapters(t Track) []Chapter {
	if audioTypes[strings.ToLower(path.Ext(t.rel))] != "audio/mp4" {
		return nil
	}
	f, err := os.Open(l.abs(t.rel))
	if err != nil {
		slog.Warn("can't read chapters", "path", t.rel, "err", err)
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		slog.Warn("can't read chapters", "path", t.rel, "err", err)
		return nil
	}
	return readChapters(f, info.Size())
}

func pictureOf(m tag.Metadata) []byte {
	if p := m.Picture(); p != nil && len(p.Data) > 0 {
		return p.Data
	}
	return nil
}

// readTags returns nil if the file has no readable tags.
func (l *Library) readTags(rel string) (m tag.Metadata) {
	f, err := os.Open(l.abs(rel))
	if err != nil {
		return nil
	}
	defer f.Close()
	// A malformed file must not take the server down.
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("scan: damaged tags", "path", rel, "err", r)
			m = nil
		}
	}()
	m, err = tag.ReadFrom(f)
	if err != nil {
		return nil
	}
	return m
}

func pathID(p string) string {
	sum := sha256.Sum256([]byte(p))
	return hex.EncodeToString(sum[:10])
}

func baseName(rel string) string {
	return strings.TrimSuffix(path.Base(rel), path.Ext(rel))
}

// naturalCompare orders strings case-insensitively with digit runs compared by
// value, so that "Chapter 2" comes before "Chapter 10".
func naturalCompare(a, b string) int {
	origA, origB := a, b
	a, b = strings.ToLower(a), strings.ToLower(b)
	for a != "" && b != "" {
		na, nb := digitPrefix(a), digitPrefix(b)
		if na > 0 && nb > 0 {
			da, db := strings.TrimLeft(a[:na], "0"), strings.TrimLeft(b[:nb], "0")
			if c := cmp.Or(cmp.Compare(len(da), len(db)), cmp.Compare(da, db)); c != 0 {
				return c
			}
			a, b = a[na:], b[nb:]
			continue
		}
		if a[0] != b[0] {
			return cmp.Compare(a[0], b[0])
		}
		a, b = a[1:], b[1:]
	}
	return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(origA, origB))
}

func digitPrefix(s string) int {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}
