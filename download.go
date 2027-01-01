package main

import (
	"archive/zip"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"strings"
)

// download sends a whole book: the original file if there is just one, and
// otherwise a ZIP of them, written straight to the response.
func (s *Server) download(w http.ResponseWriter, r *http.Request, u User) {
	b, ok := s.book(w, r)
	if !ok {
		return
	}
	if r.Header.Get("Range") == "" { // else it is a download being continued
		s.event(u, "downloading a book", "book", b.Title)
	}
	if len(b.Tracks) == 1 {
		t := b.Tracks[0]
		setAttachment(w, path.Base(t.rel))
		s.serveTrack(w, r, t)
		return
	}

	// Once the ZIP has started there is no way to report an error, so look for
	// missing files first.
	for _, t := range b.Tracks {
		if _, err := os.Stat(s.library.abs(t.rel)); errors.Is(err, fs.ErrNotExist) {
			fail(w, ErrNotFound)
			return
		} else if err != nil {
			fail(w, err)
			return
		}
	}
	name := b.Title
	if b.Series != "" && b.Number == "" { // "Season 1" says little on its own
		name = b.Series + " - " + name
	}
	setAttachment(w, safeFileName(name)+".zip")
	w.Header().Set("Content-Type", "application/zip")
	if r.Method == http.MethodHead {
		return
	}
	if err := s.writeZip(w, b); err != nil {
		if r.Context().Err() == nil { // not just a cancelled download
			s.log.Error("download failed", "book", b.Title, "err", err)
		}
		// Cut the connection, so the browser reports a failed download instead
		// of keeping a damaged file.
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) writeZip(w io.Writer, b *Book) error {
	z := zip.NewWriter(w)
	base := commonDir(b.Tracks)
	for _, t := range b.Tracks {
		if err := s.addToZip(z, t, strings.TrimPrefix(t.rel, base)); err != nil {
			return err
		}
	}
	return z.Close()
}

func (s *Server) addToZip(z *zip.Writer, t Track, name string) error {
	f, err := os.Open(s.library.abs(t.rel))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	// Audio is already compressed, so it is stored as it is.
	entry, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: info.ModTime()})
	if err != nil {
		return err
	}
	_, err = io.Copy(entry, f)
	return err
}

// commonDir returns the deepest folder holding all the tracks, with a trailing
// slash. Folders below it, like "CD 1", are kept in the ZIP.
func commonDir(tracks []Track) string {
	dir := path.Dir(tracks[0].rel) + "/"
	for _, t := range tracks[1:] {
		for dir != "./" && !strings.HasPrefix(t.rel, dir) {
			dir = path.Dir(strings.TrimSuffix(dir, "/")) + "/"
		}
	}
	if dir == "./" {
		return ""
	}
	return dir
}

func setAttachment(w http.ResponseWriter, name string) {
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
}

// safeFileName replaces characters that some system doesn't allow in names.
func safeFileName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '_'
		}
		return r
	}, name)
	if name = strings.Trim(name, " ."); name == "" {
		return "audiobook"
	}
	return name
}
