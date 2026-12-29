package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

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
	rel   string // slash-separated path below the library root
}

type Book struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	Author   string  `json:"author"`
	HasCover bool    `json:"hasCover"`
	Tracks   []Track `json:"tracks"`

	coverFile string // image file next to the audio, if there is no embedded cover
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

func (l *Library) abs(rel string) string {
	return filepath.Join(l.root, filepath.FromSlash(rel))
}

// Scan rebuilds the list of books. Files are grouped like this:
//   - a file directly in the library root is a book of its own
//   - a folder of audio files is one book, and "CD 1"-style subfolders are
//     merged into their parent
//   - .m4b files normally hold a whole book, so they are grouped by album tag
//     instead, which lets an author folder contain several of them
func (l *Library) Scan() error {
	l.scanMu.Lock()
	defer l.scanMu.Unlock()

	groups := map[string][]string{}
	images := map[string]string{}
	err := filepath.WalkDir(l.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == l.root {
				return err
			}
			log.Printf("scan: skipping %s: %v", p, err)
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
			name := strings.ToLower(strings.TrimSuffix(d.Name(), path.Ext(d.Name())))
			if images[dir] == "" || name == "cover" || name == "folder" {
				images[dir] = rel
			}
			return nil
		}
		if audioTypes[ext] == "" {
			return nil
		}

		key := dir
		switch {
		case dir == ".":
			key = rel
		case ext == ".m4b":
			album := ""
			if m := l.readTags(rel); m != nil {
				album = strings.TrimSpace(m.Album())
			}
			// NUL cannot occur in a path, so this never collides with a folder.
			key = dir + "\x00" + cmp.Or(album, d.Name())
		case path.Dir(dir) != "." && discDir.MatchString(path.Base(dir)):
			key = path.Dir(dir)
		}
		groups[key] = append(groups[key], rel)
		return nil
	})
	if err != nil {
		return err
	}

	books := make([]*Book, 0, len(groups))
	byID := make(map[string]*Book, len(groups))
	for key, files := range groups {
		b := l.newBook(key, files, images)
		books = append(books, b)
		byID[b.ID] = b
	}
	slices.SortFunc(books, func(a, b *Book) int {
		return cmp.Or(naturalCompare(a.Title, b.Title), cmp.Compare(a.ID, b.ID))
	})

	l.mu.Lock()
	l.books, l.byID = books, byID
	l.mu.Unlock()
	return nil
}

func (l *Library) newBook(key string, files []string, images map[string]string) *Book {
	slices.SortFunc(files, naturalCompare)
	b := &Book{ID: pathID(key)}
	for _, f := range files {
		b.Tracks = append(b.Tracks, Track{ID: pathID(f), Title: baseName(f), rel: f})
	}

	first := files[0]
	if m := l.readTags(first); m != nil {
		b.Title = strings.TrimSpace(m.Album())
		if b.Title == "" && len(files) == 1 {
			b.Title = strings.TrimSpace(m.Title())
		}
		b.Author = cmp.Or(strings.TrimSpace(m.AlbumArtist()), strings.TrimSpace(m.Artist()))
		b.HasCover = pictureOf(m) != nil
	}
	if b.Title == "" {
		if dir, _, isM4B := strings.Cut(key, "\x00"); len(files) > 1 && !isM4B {
			b.Title = path.Base(dir)
		} else {
			b.Title = baseName(first)
		}
	}
	if dir := path.Dir(first); !b.HasCover && dir != "." {
		b.coverFile = images[dir]
		if b.coverFile == "" && discDir.MatchString(path.Base(dir)) {
			b.coverFile = images[path.Dir(dir)]
		}
		b.HasCover = b.coverFile != ""
	}
	return b
}

// Cover returns the book's cover image and its content type.
func (l *Library) Cover(b *Book) ([]byte, string, error) {
	var data []byte
	if b.coverFile != "" {
		var err error
		if data, err = os.ReadFile(l.abs(b.coverFile)); err != nil {
			return nil, "", err
		}
	} else if m := l.readTags(b.Tracks[0].rel); m != nil {
		data = pictureOf(m)
	}
	// Trust the bytes, not the type claimed by the file's tags.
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
		log.Printf("chapters: %v", err)
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		log.Printf("chapters: %v", err)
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
			log.Printf("scan: bad tags in %s: %v", rel, r)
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
