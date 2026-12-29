package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf16"
)

// Chapter is a named point within a track.
type Chapter struct {
	Title string  `json:"title"`
	Start float64 `json:"start"` // seconds from the start of the file
}

const (
	maxChapters  = 10_000
	maxTableSize = 16 << 20
)

// readChapters returns the chapters of an MP4 file (.m4b, .m4a). There are two
// ways to store them, and files often have both: a QuickTime text track, and
// Nero's "chpl" box. The text track is preferred because chpl holds at most 255.
// Files with fewer than two chapters are treated as having none.
func readChapters(r io.ReaderAt, size int64) []Chapter {
	moov, ok := findBox(r, box{end: size}, "moov")
	if !ok {
		return nil
	}
	chapters := textTrackChapters(r, moov)
	if len(chapters) < 2 {
		chapters = neroChapters(r, moov)
	}
	if len(chapters) < 2 {
		return nil
	}
	slices.SortStableFunc(chapters, func(a, b Chapter) int {
		switch {
		case a.Start < b.Start:
			return -1
		case a.Start > b.Start:
			return 1
		}
		return 0
	})
	for i := range chapters {
		c := &chapters[i]
		c.Title = strings.TrimSpace(strings.Trim(strings.ToValidUTF8(c.Title, "\uFFFD"), "\x00"))
		if c.Title == "" {
			c.Title = fmt.Sprintf("Chapter %d", i+1)
		}
	}
	return chapters
}

// box is an MP4 box; start and end delimit its contents, without the header.
type box struct {
	kind       string
	start, end int64
}

// children lists the boxes inside parent, stopping at the first malformed one.
func children(r io.ReaderAt, parent box) []box {
	var out []box
	for pos := parent.start; pos+8 <= parent.end && len(out) < maxChapters; {
		var h [16]byte
		if _, err := r.ReadAt(h[:8], pos); err != nil {
			break
		}
		size, header := int64(binary.BigEndian.Uint32(h[:])), int64(8)
		switch size {
		case 0: // extends to the end of the parent
			size = parent.end - pos
		case 1: // 64-bit size follows
			if _, err := r.ReadAt(h[8:], pos+8); err != nil {
				return out
			}
			size, header = int64(binary.BigEndian.Uint64(h[8:])), 16
		}
		if size < header || size > parent.end-pos {
			break
		}
		out = append(out, box{string(h[4:8]), pos + header, pos + size})
		pos += size
	}
	return out
}

// findBox follows a path of box types down from parent.
func findBox(r io.ReaderAt, parent box, path ...string) (box, bool) {
	for _, kind := range path {
		kids := children(r, parent)
		i := slices.IndexFunc(kids, func(b box) bool { return b.kind == kind })
		if i < 0 {
			return box{}, false
		}
		parent = kids[i]
	}
	return parent, true
}

// table reads big-endian values from a box. Reading past the end sets failed
// and yields zeros, so callers can check once after a series of reads.
type table struct {
	data   []byte
	failed bool
}

func readTable(r io.ReaderAt, parent box, path ...string) *table {
	b, ok := findBox(r, parent, path...)
	if !ok || b.end-b.start > maxTableSize {
		return &table{failed: true}
	}
	data := make([]byte, b.end-b.start)
	if n, _ := r.ReadAt(data, b.start); n < len(data) {
		return &table{failed: true}
	}
	return &table{data: data}
}

func (t *table) bytes(n int) []byte {
	if t.failed || n > len(t.data) {
		t.failed = true
		return make([]byte, min(n, 8))
	}
	b := t.data[:n]
	t.data = t.data[n:]
	return b
}

func (t *table) u8() uint8   { return t.bytes(1)[0] }
func (t *table) u32() uint32 { return binary.BigEndian.Uint32(t.bytes(4)) }
func (t *table) u64() uint64 { return binary.BigEndian.Uint64(t.bytes(8)) }

// time reads a value that is 64 bits wide in version 1 boxes, else 32.
func (t *table) time(version uint8) uint64 {
	if version == 1 {
		return t.u64()
	}
	return uint64(t.u32())
}

func (t *table) version() uint8 { return t.bytes(4)[0] } // the rest is flags

func neroChapters(r io.ReaderAt, moov box) []Chapter {
	t := readTable(r, moov, "udta", "chpl")
	if t.version() > 0 {
		t.u32() // reserved
	}
	var out []Chapter
	for range t.u8() {
		start := t.u64() // in units of 100 ns
		title := t.bytes(int(t.u8()))
		if t.failed {
			break
		}
		out = append(out, Chapter{string(title), float64(start) / 1e7})
	}
	return out
}

func textTrackChapters(r io.ReaderAt, moov box) []Chapter {
	var traks []box
	ids := map[uint32]bool{} // tracks that another track names as its chapters
	for _, b := range children(r, moov) {
		if b.kind != "trak" {
			continue
		}
		traks = append(traks, b)
		if t := readTable(r, b, "tref", "chap"); !t.failed {
			for len(t.data) >= 4 {
				ids[t.u32()] = true
			}
		}
	}
	for _, trak := range traks {
		t := readTable(r, trak, "tkhd")
		v := t.version()
		t.time(v) // created
		t.time(v) // modified
		if id := t.u32(); t.failed || !ids[id] {
			continue
		}
		// The chapter list can also name a video track holding pictures.
		t = readTable(r, trak, "mdia", "hdlr")
		t.bytes(8)
		if kind := string(t.bytes(4)); t.failed || (kind != "text" && kind != "sbtl") {
			continue
		}
		if chapters := readTextTrack(r, moov, trak); len(chapters) > 0 {
			return chapters
		}
	}
	return nil
}

// readTextTrack returns one chapter for each sample in a text track.
func readTextTrack(r io.ReaderAt, moov, trak box) []Chapter {
	t := readTable(r, trak, "mdia", "mdhd")
	v := t.version()
	t.time(v)
	t.time(v)
	scale := float64(t.u32())
	stbl, ok := findBox(r, trak, "mdia", "minf", "stbl")
	if t.failed || scale == 0 || !ok {
		return nil
	}

	sizes := readTable(r, stbl, "stsz")
	sizes.version()
	fixed, count := sizes.u32(), sizes.u32()
	if sizes.failed || count > maxChapters {
		return nil
	}

	// Chunk offsets, and how many samples each chunk holds.
	var offsets []int64
	chunks, wide := readTable(r, stbl, "stco"), false
	if chunks.failed {
		chunks, wide = readTable(r, stbl, "co64"), true
	}
	chunks.version()
	for range min(chunks.u32(), maxChapters) {
		if wide {
			offsets = append(offsets, int64(chunks.u64()))
		} else {
			offsets = append(offsets, int64(chunks.u32()))
		}
	}
	type run struct{ firstChunk, samples uint32 }
	var runs []run
	stsc := readTable(r, stbl, "stsc")
	stsc.version()
	for range min(stsc.u32(), maxChapters) {
		runs = append(runs, run{stsc.u32(), stsc.u32()})
		stsc.u32() // sample description
	}

	stts := readTable(r, stbl, "stts")
	stts.version()
	stts.u32() // number of entries; the data simply runs out
	if chunks.failed || stsc.failed || stts.failed {
		return nil
	}

	var out []Chapter
	at := startDelay(r, moov, trak)
	var ticks uint64
	var repeat, delta uint32
	for chunk, offset := range offsets {
		for len(runs) > 1 && uint32(chunk+1) >= runs[1].firstChunk {
			runs = runs[1:]
		}
		if len(runs) == 0 {
			break
		}
		for range runs[0].samples {
			if uint32(len(out)) >= count {
				return out
			}
			size := fixed
			if fixed == 0 {
				size = sizes.u32()
			}
			for repeat == 0 && len(stts.data) >= 8 {
				repeat, delta = stts.u32(), stts.u32()
			}
			if sizes.failed || repeat == 0 {
				return out
			}
			out = append(out, Chapter{sampleText(r, offset, size), at + float64(ticks)/scale})
			ticks += uint64(delta)
			repeat--
			offset += int64(size)
		}
	}
	return out
}

// startDelay returns the seconds of nothing that an edit list puts before the
// track, which is how a first chapter that doesn't start at zero is stored.
func startDelay(r io.ReaderAt, moov, trak box) float64 {
	t := readTable(r, moov, "mvhd")
	v := t.version()
	t.time(v)
	t.time(v)
	scale := t.u32()
	if t.failed || scale == 0 {
		return 0
	}
	t = readTable(r, trak, "edts", "elst")
	v = t.version()
	t.u32() // number of entries
	duration, mediaTime := t.time(v), t.time(v)
	empty := mediaTime == 1<<64-1 || (v == 0 && mediaTime == 1<<32-1) // -1
	if t.failed || !empty {
		return 0
	}
	return float64(duration) / float64(scale)
}

// sampleText reads a length-prefixed string, UTF-8 or UTF-16 with a BOM.
func sampleText(r io.ReaderAt, offset int64, size uint32) string {
	if size < 2 || offset < 0 {
		return ""
	}
	data := make([]byte, min(size, 4096))
	if n, _ := r.ReadAt(data, offset); n < len(data) {
		return ""
	}
	length := int(binary.BigEndian.Uint16(data))
	data = data[2:]
	data = data[:min(length, len(data))]
	if len(data) >= 2 {
		var order binary.ByteOrder
		switch {
		case data[0] == 0xFE && data[1] == 0xFF:
			order = binary.BigEndian
		case data[0] == 0xFF && data[1] == 0xFE:
			order = binary.LittleEndian
		}
		if order != nil {
			var units []uint16
			for i := 2; i+1 < len(data); i += 2 {
				units = append(units, order.Uint16(data[i:]))
			}
			return string(utf16.Decode(units))
		}
	}
	return string(data)
}
