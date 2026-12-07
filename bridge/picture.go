package main

// Pictures from WhatsApp that the shell decodes (thumbnails, photos,
// stickers, profile pictures) are bounded before it sees them: their bytes,
// and the size their header says (sizeOK). A download comes through a file,
// never whole in memory.

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
)

// A pictureRule bounds one kind of picture: its bytes, its pixels (from
// its header, before anything decodes it) and its formats. A sticker is
// also bounded in frames, as the shell's AnimatedImage plays them all.
type pictureRule struct {
	maxLen    int64
	maxPixels int64
	formats   string
	sticker   bool
}

var (
	thumbRule   = pictureRule{maxLen: 2 << 20, maxPixels: 1600 * 1600, formats: "jpeg"}
	photoRule   = pictureRule{maxLen: 32 << 20, maxPixels: previewMaxPixels, formats: "jpeg png gif webp"}
	stickerRule = pictureRule{maxLen: 4 << 20, maxPixels: 1024 * 1024, formats: "webp", sticker: true}
	avatarRule  = pictureRule{maxLen: maxPicture, maxPixels: previewMaxPixels, formats: "jpeg"}
)

// A sticker plays at most 500 frames, none shorter than 20 ms: Qt decodes
// each on the shell's GUI thread.
const (
	maxStickerFrames  = 500
	minStickerFrameMS = 20
)

func (r pictureRule) fits(cfg image.Config, format string) bool {
	return cfg.Width > 0 && cfg.Height > 0 && int64(cfg.Width)*int64(cfg.Height) <= r.maxPixels &&
		slices.Contains(strings.Fields(r.formats), format)
}

// ok checks a whole picture against the rule.
func (r pictureRule) ok(data []byte) (image.Config, string, bool) {
	if len(data) == 0 || int64(len(data)) > r.maxLen {
		return image.Config{}, "", false
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || !r.fits(cfg, format) || r.sticker && !stickerFramesOK(data) {
		return image.Config{}, "", false
	}
	return cfg, format, true
}

// cached gives a picture on disk's size when it keeps to the rule, and
// removes it when it doesn't.
func (r pictureRule) cached(path string) (image.Config, bool) {
	var cfg image.Config
	var format string
	f, err := os.Open(path)
	if err != nil {
		return cfg, false
	}
	defer f.Close()
	st, err := f.Stat()
	ok := err == nil && st.Mode().IsRegular() && st.Size() <= r.maxLen
	if ok && r.sticker {
		var data []byte
		if data, err = io.ReadAll(f); err == nil {
			cfg, format, ok = r.ok(data)
		}
		ok = ok && err == nil
	} else if ok {
		cfg, format, err = image.DecodeConfig(f)
		ok = err == nil && r.fits(cfg, format)
	}
	ok = ok && formatMatches(path, format)
	if !ok {
		os.Remove(path)
	}
	return cfg, ok
}

// saveThumb leaves a thumbnail at path for the shell, the one there or
// data; false when neither keeps to thumbRule.
func saveThumb(path string, data []byte) bool {
	if _, ok := thumbRule.cached(path); ok {
		return true
	}
	_, format, ok := thumbRule.ok(data)
	return ok && formatMatches(path, format) && writeFile(path, data) == nil
}

// fetchPicture brings a picture through a temp file next to path, which
// get may fill with at most the rule's bytes, and reads it only if its
// header keeps to the rule and matches path's suffix.
func fetchPicture(path string, r pictureRule, get func(whatsmeow.File) error) ([]byte, image.Config, error) {
	var cfg image.Config
	f, err := createTemp(path)
	if err != nil {
		return nil, cfg, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = get(&cappedFile{f: f, max: r.maxLen}); err != nil {
		return nil, cfg, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, cfg, err
	}
	cfg, format, err := image.DecodeConfig(f)
	if err != nil || !r.fits(cfg, format) || !formatMatches(path, format) {
		return nil, cfg, errRefused
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, cfg, err
	}
	data, err := io.ReadAll(io.LimitReader(f, r.maxLen))
	if err != nil {
		return nil, cfg, err
	}
	if _, _, ok := r.ok(data); !ok {
		return nil, cfg, errRefused
	}
	return data, cfg, nil
}

var errRefused = errors.New("media too large or not what it says it is")

// createTemp opens a new, private temp file next to path.
func createTemp(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.dl")
}

// checkCachedPictures runs cachedPicture, once, over what was cached
// before these bounds existed.
func checkCachedPictures(db *sql.DB, dataDir string) {
	mark := filepath.Join(dataDir, "pictures-checked-v3")
	if fileExists(mark) {
		return
	}
	os.Remove(filepath.Join(dataDir, "thumbs-checked-v1"))
	os.Remove(filepath.Join(dataDir, "pictures-checked-v1"))
	framesChecked := fileExists(filepath.Join(dataDir, "pictures-checked-v2"))
	os.Remove(filepath.Join(dataDir, "pictures-checked-v2"))
	entries, _ := os.ReadDir(mediaDir())
	for _, e := range entries {
		n, p := e.Name(), filepath.Join(mediaDir(), e.Name())
		switch {
		case strings.HasPrefix(n, "preview_") || strings.HasSuffix(n, ".thumb.jpg") || strings.HasSuffix(n, ".x.jpg") || strings.HasSuffix(n, ".link.jpg"):
			thumbRule.cached(p)
		case strings.HasPrefix(n, "photo_"):
			avatarRule.cached(p)
		}
	}
	for dir, r := range map[string]pictureRule{filepath.Join(cacheRoot, "stickers"): stickerRule, filepath.Join(dataDir, "avatars"): avatarRule} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".none") {
				continue
			}
			r.cached(filepath.Join(dir, e.Name()))
		}
	}
	if rows, err := db.Query(`SELECT chat, id, COALESCE(mime, ''), kind FROM media WHERE kind IN ('image', 'sticker')`); err == nil {
		var paths []string
		var rules []pictureRule
		for rows.Next() {
			var chat, id, mime, kind string
			if rows.Scan(&chat, &id, &mime, &kind) == nil {
				paths = append(paths, mediaFile(chat, id, mime))
				rules = append(rules, map[bool]pictureRule{true: stickerRule, false: photoRule}[kind == "sticker"])
			}
		}
		rows.Close()
		for i, p := range paths {
			if fileExists(p) {
				rules[i].cached(p)
			}
		}
	}
	// Videos cached before their frames were checked come down again;
	// those since, only when their container isn't one videoInput takes.
	if rows, err := db.Query(`SELECT chat, id, COALESCE(mime, '') FROM media WHERE kind IN ('video', 'ptv')`); err == nil {
		var paths []string
		for rows.Next() {
			var chat, id, mime string
			if rows.Scan(&chat, &id, &mime) == nil {
				paths = append(paths, mediaFile(chat, id, mime))
			}
		}
		rows.Close()
		for _, p := range paths {
			if _, ok := videoInput(p); !framesChecked || !ok {
				os.Remove(p)
			}
		}
	}
	writeRaw(mark, nil)
}

// pictureRuleOf is the rule for a message's media when the shell draws it
// as a picture; false for what it doesn't (videos, audio, documents).
func pictureRuleOf(part *waE2E.Message) (pictureRule, bool) {
	switch {
	case part.GetStickerMessage() != nil:
		return stickerRule, true
	case part.GetImageMessage() != nil:
		return photoRule, true
	}
	return pictureRule{}, false
}

// formatMatches: a picture's file name must not lead Qt, which picks its
// decoder by the suffix first, to another decoder than the format checked.
func formatMatches(path, format string) bool {
	return suffixFormats[strings.ToLower(filepath.Ext(path))] == format && format != ""
}

var suffixFormats = map[string]string{".jpg": "jpeg", ".jpeg": "jpeg", ".png": "png", ".gif": "gif", ".webp": "webp"}

// stickerFramesOK walks an animated WebP's frames (ANMF chunks): their
// count, and each one's duration (bytes 12 to 14 of its payload).
func stickerFramesOK(data []byte) bool {
	n := 0
	for p := 12; p+8 <= len(data); {
		size := int(binary.LittleEndian.Uint32(data[p+4:]))
		if size < 0 || size > len(data) {
			break
		}
		if string(data[p:p+4]) == "ANMF" {
			n++
			if size < 16 || p+8+15 > len(data) || n > maxStickerFrames {
				return false
			}
			d := data[p+8+12:]
			if int(d[0])|int(d[1])<<8|int(d[2])<<16 < minStickerFrameMS {
				return false
			}
		}
		p += 8 + size + size&1
	}
	return true
}

// cappedFile is a whatsmeow.File that refuses to grow past max bytes. It
// wraps rather than embeds *os.File, whose ReadFrom would let io.Copy
// write around the cap.
type cappedFile struct {
	f   *os.File
	max int64
}

func (c *cappedFile) Read(p []byte) (int, error)              { return c.f.Read(p) }
func (c *cappedFile) ReadAt(p []byte, off int64) (int, error) { return c.f.ReadAt(p, off) }
func (c *cappedFile) Seek(off int64, whence int) (int64, error) {
	return c.f.Seek(off, whence)
}
func (c *cappedFile) Stat() (os.FileInfo, error) { return c.f.Stat() }
func (c *cappedFile) Truncate(size int64) error {
	if size > c.max {
		return errRefused
	}
	return c.f.Truncate(size)
}
func (c *cappedFile) Write(p []byte) (int, error) {
	off, err := c.f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	if off+int64(len(p)) > c.max {
		return 0, errRefused
	}
	return c.f.Write(p)
}
func (c *cappedFile) WriteAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > c.max {
		return 0, errRefused
	}
	return c.f.WriteAt(p, off)
}

// WebP's size, from its header, for image.DecodeConfig; it isn't decoded
// here (decodeWebP fails, and the link preview falls back to ffmpeg).
func init() {
	image.RegisterFormat("webp", "RIFF????WEBP", decodeWebP, webpConfig)
}

var errWebP = errors.New("webp: not decoded here")

func decodeWebP(io.Reader) (image.Image, error) { return nil, errWebP }

func webpConfig(r io.Reader) (image.Config, error) {
	var h [30]byte
	n, err := io.ReadFull(r, h[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return image.Config{}, err
	}
	cfg := image.Config{ColorModel: color.NRGBAModel}
	switch string(h[12:16]) {
	case "VP8X":
		if n >= 30 {
			cfg.Width = 1 + (int(h[24]) | int(h[25])<<8 | int(h[26])<<16)
			cfg.Height = 1 + (int(h[27]) | int(h[28])<<8 | int(h[29])<<16)
			return cfg, nil
		}
	case "VP8 ":
		if n >= 30 && h[23] == 0x9d && h[24] == 0x01 && h[25] == 0x2a {
			cfg.Width = int(binary.LittleEndian.Uint16(h[26:]) & 0x3fff)
			cfg.Height = int(binary.LittleEndian.Uint16(h[28:]) & 0x3fff)
			return cfg, nil
		}
	case "VP8L":
		if n >= 25 && h[20] == 0x2f {
			bits := binary.LittleEndian.Uint32(h[21:])
			cfg.Width = 1 + int(bits&0x3fff)
			cfg.Height = 1 + int(bits>>14&0x3fff)
			return cfg, nil
		}
	}
	return image.Config{}, errors.New("webp: bad header")
}
