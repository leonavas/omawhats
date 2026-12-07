package main

// Media kept to be downloaded later: what each message carries is stored
// with it, and `download` fetches it into the cache on demand.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"mime"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// Media is what the app shows of a file before (and after) it's downloaded.
type Media struct {
	// audio, image, video, ptv, document, sticker.
	Kind    string `json:"kind"`
	Mime    string `json:"mime,omitempty"`
	Seconds uint32 `json:"secs,omitempty"`
	// A voice note, recorded in the app, rather than an audio file.
	PTT bool `json:"ptt,omitempty"`
	// A photo's or video's size, and a JPEG of it on disk to show until
	// (for a video, in place of) the file: the one its message carries, or
	// a frame of the video once that's here.
	Width  uint32 `json:"w,omitempty"`
	Height uint32 `json:"h,omitempty"`
	Thumb  string `json:"thumb,omitempty"`
	// A GIF: a video that loops, without sound.
	GIF bool `json:"gif,omitempty"`
	// The file, once it's in the cache.
	File string `json:"file,omitempty"`
	// A document's name, size and pages.
	Size  uint64 `json:"size,omitempty"`
	Name  string `json:"name,omitempty"`
	Pages uint32 `json:"pages,omitempty"`
	// A voice note's waveform: 64 levels, 0 to 100.
	Wave []int `json:"wave,omitempty"`
	// A sticker that moves.
	Animated bool `json:"animated,omitempty"`
}

const unavailable = "unavailable"

// mediaOf finds the downloadable part of a message: what it is, and a
// message with only that part, to keep for downloading it later.
func mediaOf(m *waE2E.Message) (*Media, *waE2E.Message) {
	// A business's card: the photo or video at its top.
	if c := cardOf(m); c != nil && c.header != nil {
		m = c.header
	}
	switch {
	case m.GetAudioMessage() != nil:
		x := m.GetAudioMessage()
		return &Media{Kind: "audio", Mime: x.GetMimetype(), Seconds: x.GetSeconds(), PTT: x.GetPTT()}, &waE2E.Message{AudioMessage: x}
	case m.GetImageMessage() != nil:
		x := m.GetImageMessage()
		return &Media{Kind: "image", Mime: x.GetMimetype()}, &waE2E.Message{ImageMessage: x}
	case m.GetVideoMessage() != nil:
		x := m.GetVideoMessage()
		return &Media{Kind: "video", Mime: x.GetMimetype(), Seconds: x.GetSeconds()}, &waE2E.Message{VideoMessage: x}
	case m.GetPtvMessage() != nil:
		x := m.GetPtvMessage()
		return &Media{Kind: "ptv", Mime: x.GetMimetype(), Seconds: x.GetSeconds()}, &waE2E.Message{PtvMessage: x}
	case m.GetDocumentMessage() != nil:
		x := m.GetDocumentMessage()
		return &Media{Kind: "document", Mime: x.GetMimetype()}, &waE2E.Message{DocumentMessage: x}
	case m.GetStickerMessage() != nil:
		x := m.GetStickerMessage()
		return &Media{Kind: "sticker", Mime: x.GetMimetype()}, &waE2E.Message{StickerMessage: x}
	}
	return nil, nil
}

func partOf(blob []byte) *waE2E.Message {
	part := &waE2E.Message{}
	if blob == nil || proto.Unmarshal(blob, part) != nil {
		return nil
	}
	return part
}

// thumbFile is where a message's small picture goes: its thumbnail
// ("thumb"), a video's frame ("frame") or its x object's ("x").
func thumbFile(chat, id, what string) string {
	name := strings.NewReplacer("@", "_", ".", "_", ":", "_", "/", "_").Replace(chat + "_" + id)
	return filepath.Join(mediaDir(), name+"."+what+".jpg")
}

// fill completes what a media's bubble shows from the part its message
// carries: sizes, a document's name and pages, a voice note's waveform,
// and the thumbnail, written to disk once.
func (md *Media) fill(b *Bridge, chat, id string, part *waE2E.Message) {
	b.mediaMu.Lock()
	defer b.mediaMu.Unlock()
	if !b.messageLive(chat, id) {
		return
	}
	path := mediaFile(chat, id, md.Mime)
	thumbPath, framePath := thumbFile(chat, id, "thumb"), thumbFile(chat, id, "frame")
	touch(path, thumbPath, framePath)
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		md.File = path
	}
	var thumb []byte
	switch {
	case part.GetImageMessage() != nil:
		x := part.GetImageMessage()
		md.Width, md.Height, thumb, md.Size = x.GetWidth(), x.GetHeight(), x.GetJPEGThumbnail(), x.GetFileLength()
	case part.GetVideoMessage() != nil || part.GetPtvMessage() != nil:
		x := part.GetVideoMessage()
		if x == nil {
			x = part.GetPtvMessage()
		}
		md.Width, md.Height, thumb, md.GIF, md.Size = x.GetWidth(), x.GetHeight(), x.GetJPEGThumbnail(), x.GetGifPlayback(), x.GetFileLength()
		if _, err := os.Stat(framePath); err == nil {
			md.Thumb = framePath
			return
		}
		// Here without a download (one you sent): its frame all the same.
		if md.File != "" {
			go b.poster(chat, id, md.File)
		}
	case part.GetAudioMessage() != nil:
		x := part.GetAudioMessage()
		md.Size = x.GetFileLength()
		if w := x.GetWaveform(); len(w) > 0 {
			md.Wave = make([]int, len(w))
			for i, v := range w {
				md.Wave[i] = int(v)
			}
		}
		return
	case part.GetDocumentMessage() != nil:
		x := part.GetDocumentMessage()
		md.Name, md.Size, md.Pages, thumb = x.GetFileName(), x.GetFileLength(), x.GetPageCount(), x.GetJPEGThumbnail()
		md.Width, md.Height = x.GetThumbnailWidth(), x.GetThumbnailHeight()
		if md.Name == "" {
			md.Name = x.GetTitle()
		}
		md.Name = safeFileName(md.Name)
	case part.GetStickerMessage() != nil:
		// Its file is small: fetched as it shows, no thumbnail needed.
		x := part.GetStickerMessage()
		md.Width, md.Height, md.Animated, md.Size = x.GetWidth(), x.GetHeight(), x.GetIsAnimated(), x.GetFileLength()
		return
	default:
		return
	}
	if saveThumb(thumbPath, thumb) {
		md.Thumb = thumbPath
	}
}

// poster puts a sharper picture of a downloaded video in its bubble than
// the small one its message carries: a frame, through ffmpeg when it's there.
// Once at a time for each.
// A video's poster: one ffmpeg at a time, and not again for one it failed on.
var (
	posting      sync.Map
	posterFailed sync.Map
	posterSem    = make(chan struct{}, 1)
)

func (b *Bridge) poster(chat, id, path string) {
	if !b.messageLive(chat, id) {
		return
	}
	out := thumbFile(chat, id, "frame")
	if _, err := os.Stat(out); err == nil {
		return
	}
	if _, failed := posterFailed.Load(out); failed {
		return
	}
	if _, busy := posting.LoadOrStore(out, true); busy {
		return
	}
	defer posting.Delete(out)
	select {
	case posterSem <- struct{}{}:
	case <-b.ctx.Done():
		return
	}
	defer func() { <-posterSem }()
	tmp := out + ".tmp"
	ctx, cancel := context.WithTimeout(b.ctx, 30*time.Second)
	defer cancel()
	err := errRefused
	if in, ok := videoInput(path); ok {
		args := append([]string{"-v", "error", "-nostdin", "-y", "-max_pixels", strconv.Itoa(previewMaxPixels)}, in...)
		err = exec.CommandContext(ctx, "ffmpeg", append(args, "-vf", "scale='min(720,iw)':-2,thumbnail=30",
			"-frames:v", "1", "-f", "mjpeg", tmp)...).Run()
	}
	b.mediaMu.Lock()
	defer b.mediaMu.Unlock()
	if err != nil && ctx.Err() == nil {
		posterFailed.Store(out, true)
	}
	if !b.messageLive(chat, id) || err != nil || os.Rename(tmp, out) != nil {
		os.Remove(tmp)
		return
	}
	emit(map[string]any{"t": "thumb", "chat": chat, "id": id, "path": out})
}

func downloadable(m *waE2E.Message) whatsmeow.DownloadableMessage {
	switch {
	case m.GetAudioMessage() != nil:
		return m.GetAudioMessage()
	case m.GetImageMessage() != nil:
		return m.GetImageMessage()
	case m.GetVideoMessage() != nil:
		return m.GetVideoMessage()
	case m.GetPtvMessage() != nil:
		return m.GetPtvMessage()
	case m.GetDocumentMessage() != nil:
		return m.GetDocumentMessage()
	case m.GetStickerMessage() != nil:
		return m.GetStickerMessage()
	}
	return nil
}

func setDirectPath(m *waE2E.Message, p string) {
	switch {
	case m.GetAudioMessage() != nil:
		m.AudioMessage.DirectPath = &p
	case m.GetImageMessage() != nil:
		m.ImageMessage.DirectPath = &p
	case m.GetVideoMessage() != nil:
		m.VideoMessage.DirectPath = &p
	case m.GetPtvMessage() != nil:
		m.PtvMessage.DirectPath = &p
	case m.GetDocumentMessage() != nil:
		m.DocumentMessage.DirectPath = &p
	case m.GetStickerMessage() != nil:
		m.StickerMessage.DirectPath = &p
	}
}

// storeMedia keeps what a message's media is; a nil part keeps the keys
// stored before (a pending message rewritten).
func (b *Bridge) storeMedia(chat, id string, md *Media, part *waE2E.Message, waChat, waSender string) {
	b.mediaMu.Lock()
	defer b.mediaMu.Unlock()
	if md == nil {
		return
	}
	var blob []byte
	if part != nil {
		b.stripExpiredQuote(chat, contextOf(part))
		blob, _ = proto.Marshal(part)
	}
	defer func() {
		if part != nil && takeRecovery(chat, id) {
			logf("recover %s %s: media arrived", chat, id)
			go func() {
				// Its bubble learns what it is, then it shows.
				b.emitMsg(chat, id)
				b.download(chat, id, false)
			}()
		}
	}()
	_, err := b.db.Exec(`INSERT INTO media (chat, id, kind, mime, seconds, ptt, proto, wa_chat, wa_sender) SELECT ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM messages WHERE chat = ? AND id = ? AND `+liveMessage+`)
		ON CONFLICT (chat, id) DO UPDATE SET kind = excluded.kind, mime = excluded.mime,
			seconds = max(seconds, excluded.seconds), ptt = excluded.ptt, proto = COALESCE(excluded.proto, proto),
			wa_chat = excluded.wa_chat, wa_sender = excluded.wa_sender`,
		chat, id, md.Kind, md.Mime, md.Seconds, md.PTT, blob, waChat, waSender, chat, id)
	if err != nil {
		logf("store media %s: %v", id, err)
	}
}

var exts = map[string]string{
	"audio/ogg": "ogg", "audio/mpeg": "mp3", "audio/mp4": "m4a", "audio/x-m4a": "m4a", "audio/aac": "aac", "audio/amr": "amr",
	"image/jpeg": "jpg", "image/jpg": "jpg", "image/pjpeg": "jpg", "image/png": "png", "image/webp": "webp", "video/mp4": "mp4", "video/3gpp": "3gp", "application/pdf": "pdf",
	// Documents, as the app knows them (only these open straight in their app).
	"text/plain": "txt", "text/csv": "csv", "text/markdown": "md", "application/rtf": "rtf", "application/epub+zip": "epub",
	"application/msword": "doc", "application/vnd.ms-excel": "xls", "application/vnd.ms-powerpoint": "ppt",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   "docx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         "xlsx",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": "pptx",
	"application/vnd.oasis.opendocument.text":                                   "odt", "application/vnd.oasis.opendocument.spreadsheet": "ods",
	"application/vnd.oasis.opendocument.presentation": "odp",
	"application/zip": "zip", "application/x-zip-compressed": "zip", "application/vnd.rar": "rar", "application/x-rar-compressed": "rar",
	"application/x-7z-compressed": "7z", "image/gif": "gif", "image/heic": "heic", "video/quicktime": "mov", "video/webm": "webm",
}

// extOf is the extension a media's file gets from the type its sender
// declared: letters and digits only, so it never makes a path of its own.
func extOf(mimeType string) string {
	t, _, _ := mime.ParseMediaType(mimeType)
	if e, ok := exts[t]; ok {
		return e
	}
	if es, _ := mime.ExtensionsByType(t); len(es) > 0 {
		if e := strings.TrimPrefix(es[0], "."); e != "" && len(e) <= 8 && strings.IndexFunc(e, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
		}) < 0 {
			return e
		}
	}
	return "bin"
}

// safeFileName is a document's name as its sender gave it, made a plain
// file name: the last part of any path, no control characters, and no
// leading dot or dash, so saving it can't reach another folder or hide it.
func safeFileName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(name), ".-"))
	if r := []rune(name); len(r) > 200 {
		name = strings.TrimLeft(string(r[len(r)-200:]), ".-")
	}
	return name
}

// mediaDir is where the media goes: <cache>/media.
func mediaDir() string { return filepath.Join(cacheRoot, "media") }

// mediaFile is where a message's media goes: <mediaDir>/<chat>_<id>.<ext>.
func mediaFile(chat, id, mimeType string) string {
	name := strings.NewReplacer("@", "_", ".", "_", ":", "_", "/", "_").Replace(chat + "_" + id)
	return filepath.Join(mediaDir(), name+"."+extOf(mimeType))
}

// Media and profile pictures not seen in this long leave the disk: the keys
// stay in the database, so they're fetched again when they're wanted.
const keepUnseen = 7 * 24 * time.Hour

// touch marks files as just seen: their mtime is when they last showed.
// Missing ones are left alone.
func touch(paths ...string) {
	now := time.Now()
	for _, p := range paths {
		os.Chtimes(p, now, now)
	}
}

// The cache folder, Go's caches included, kept under this. Media seen in
// the last keepSeen stays even over it: it may be on screen or playing.
const (
	cacheBudget = 900 << 20
	keepSeen    = time.Hour
)

// sweep removes, at start and once an hour, the media not seen and the
// profile pictures not asked for (fetched at most daily) in keepUnseen,
// then trims the cache to cacheBudget.
func (b *Bridge) sweep() {
	for {
		for _, dir := range []string{mediaDir(), filepath.Join(b.dir, "avatars"), filepath.Join(cacheRoot, "stickers")} {
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if info, err := e.Info(); err == nil && !e.IsDir() && time.Since(info.ModTime()) > keepUnseen {
					os.Remove(filepath.Join(dir, e.Name()))
				}
			}
		}
		trimCache()
		time.Sleep(time.Hour)
	}
}

// trimCache brings the cache under cacheBudget: first Go's build cache
// (the bridge is built already; the next update builds it again), then the
// media least recently seen. Go's module cache stays, so an update builds
// offline.
func trimCache() {
	total := dirSize(cacheRoot)
	if total <= cacheBudget {
		return
	}
	build := filepath.Join(cacheRoot, "go", "build")
	if size := dirSize(build); size > 0 && os.RemoveAll(build) == nil {
		logf("cache %d MB: Go build cache removed (%d MB)", total>>20, size>>20)
		total -= size
	}
	type file struct {
		path string
		size int64
		seen time.Time
	}
	var files []file
	entries, _ := os.ReadDir(mediaDir())
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() && !strings.HasSuffix(e.Name(), ".tmp") {
			files = append(files, file{filepath.Join(mediaDir(), e.Name()), info.Size(), info.ModTime()})
		}
	}
	slices.SortFunc(files, func(a, b file) int { return a.seen.Compare(b.seen) })
	var freed int64
	for _, f := range files {
		if total <= cacheBudget || time.Since(f.seen) < keepSeen {
			break
		}
		if os.Remove(f.path) == nil {
			total -= f.size
			freed += f.size
		}
	}
	if freed > 0 {
		logf("cache over budget: %d MB of media removed, %d MB left", freed>>20, total>>20)
	}
}

// dirSize is what the regular files under dir take, in bytes.
func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// writeFile writes a picture the shell will show: a PNG without its text
// and color-profile chunks (see pngSafe).
func writeFile(path string, data []byte) error {
	return writeRaw(path, pngSafe(data))
}

// pngSafe drops a PNG's tEXt, zTXt, iTXt and iCCP chunks: compressed, a few
// kilobytes of them can grow to gigabytes in the shell's decoder, and the
// pictures come from anyone. What isn't a PNG is left as it is.
func pngSafe(data []byte) []byte {
	sig := []byte("\x89PNG\r\n\x1a\n")
	if !bytes.HasPrefix(data, sig) {
		return data
	}
	out := append(make([]byte, 0, len(data)), sig...)
	for p := len(sig); p+12 <= len(data); {
		end := p + 12 + int(binary.BigEndian.Uint32(data[p:]))
		if end > len(data) {
			break
		}
		kind := string(data[p+4 : p+8])
		switch kind {
		case "tEXt", "zTXt", "iTXt", "iCCP":
		default:
			out = append(out, data[p:end]...)
		}
		if kind == "IEND" {
			break
		}
		p = end
	}
	return out
}

func writeRaw(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// linkOrCopy: a hard link when it's the same disk, a copy when not.
func linkOrCopy(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	os.Remove(to)
	if os.Link(from, to) == nil {
		return nil
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := to + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	out.Close()
	return os.Rename(tmp, to)
}

// A media the phone was asked to upload again, waiting for its answer.
type reupload struct {
	chat, id, path string
	part           *waE2E.Message
}

var (
	inFlight  sync.Map
	reMu      sync.Mutex
	reuploads = map[types.MessageID]reupload{}
	// Messages whose media's keys were asked of the phone, by chat and id.
	recovering = map[string]bool{}
)

func mediaDone(chat, id, path string) {
	emit(map[string]any{"t": "media", "chat": chat, "id": id, "path": path})
}

func mediaFailed(chat, id, why string) {
	emit(map[string]any{"t": "media", "chat": chat, "id": id, "error": why})
}

// mediaSkipped is an `auto` download given up: the app shows the picture's
// download button again, whose click may ask the phone.
func mediaSkipped(chat, id string) {
	emit(map[string]any{"t": "media", "chat": chat, "id": id, "skipped": true})
}

// download fetches a message's media into the cache, once; the answer is a
// `media` event with the file, or with why not. An `auto` one (a photo
// on screen) gives up where the phone would have to be asked, and says so
// with mediaSkipped.
func (b *Bridge) download(chat, id string, auto bool) {
	key := chat + "\x00" + id
	if _, busy := inFlight.LoadOrStore(key, true); busy {
		return
	}
	defer inFlight.Delete(key)
	var mimeType, kind, waChat, waSender, sender string
	var blob []byte
	var fromMe bool
	var ts int64
	err := b.db.QueryRow(`SELECT COALESCE(mime, ''), COALESCE(media.kind, ''), proto, COALESCE(media.wa_chat, ''), COALESCE(media.wa_sender, ''), sender, from_me, ts
		FROM messages LEFT JOIN media USING (chat, id) WHERE chat = ? AND id = ? AND `+liveMessage, chat, id).
		Scan(&mimeType, &kind, &blob, &waChat, &waSender, &sender, &fromMe, &ts)
	if err != nil {
		if !auto {
			logf("download %s %s: not stored: %v", chat, id, err)
			mediaFailed(chat, id, unavailable)
			return
		}
		if !errors.Is(err, sql.ErrNoRows) {
			logf("download %s %s (auto): %v", chat, id, err)
		}
		mediaSkipped(chat, id)
		return
	}
	path := mediaFile(chat, id, mimeType)
	done := func() {
		if !b.messageLive(chat, id) {
			return
		}
		mediaDone(chat, id, path)
		if kind == "video" || kind == "ptv" {
			b.poster(chat, id, path)
		}
	}
	if st, err := os.Stat(path); mimeType != "" && err == nil && st.Size() > 0 {
		touch(path, thumbFile(chat, id, "frame"))
		done()
		return
	}
	part := &waE2E.Message{}
	if blob == nil || proto.Unmarshal(blob, part) != nil || downloadable(part) == nil {
		// Stored before the keys were kept: the phone has them.
		if !auto {
			b.recoverMedia(chat, id, sender, ts)
		} else {
			mediaSkipped(chat, id)
		}
		return
	}
	err = b.fetch(chat, id, part, path)
	switch {
	case err == nil:
		done()
	case auto:
		logf("download %s (auto): %v", id, err)
		mediaSkipped(chat, id)
	case errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410):
		// Expired on the server: the phone, if it still has it, uploads it again.
		logf("download %s %s: expired (%v), asking the phone", chat, id, err)
		if b.askReupload(chat, id, path, part, waChat, waSender, fromMe) != nil {
			mediaFailed(chat, id, unavailable)
		}
	default:
		logf("download %s: %v", id, err)
		mediaFailed(chat, id, unavailable)
	}
}

func (b *Bridge) fetch(chat, id string, part *waE2E.Message, path string) error {
	if !b.messageLive(chat, id) {
		return errors.New("message unavailable")
	}
	key := chat + "\x00" + id
	if _, bad := rejected.Load(key); bad {
		return errRefused
	}
	dl := downloadable(part)
	if dl == nil {
		return errors.New("missing media")
	}
	select {
	case fetchSem <- struct{}{}:
	case <-b.ctx.Done():
		return b.ctx.Err()
	}
	defer func() { <-fetchSem }()
	ctx, cancel := context.WithTimeout(b.ctx, 2*time.Minute)
	defer cancel()
	get := func(f whatsmeow.File) error { return b.cli.DownloadToFile(ctx, dl, f) }
	// WhatsApp's own announcements (the official account) carry no path,
	// only a public static URL, still encrypted with the message's key.
	if st, ok := dl.(interface{ GetStaticURL() string }); ok && dl.GetDirectPath() == "" && st.GetStaticURL() != "" {
		var sender string
		var fromMe bool
		u, parseErr := url.Parse(st.GetStaticURL())
		if parseErr != nil || !officialMediaURL(u) || chat != types.PSAJID.String() ||
			b.db.QueryRow(`SELECT sender,from_me FROM messages WHERE chat=? AND id=? AND `+liveMessage, chat, id).Scan(&sender, &fromMe) != nil ||
			fromMe || !b.sameSender(sender, types.PSAJID) {
			return errors.New("untrusted static media source")
		}
		ctx = context.WithValue(ctx, officialMediaRequest{}, true)
		get = func(f whatsmeow.File) error {
			data, err := b.cli.DangerousInternals().DownloadAndDecrypt(ctx, st.GetStaticURL(), dl.GetMediaKey(), whatsmeow.GetMediaType(dl), dl.GetFileEncSHA256(), dl.GetFileSHA256())
			if err == nil {
				_, err = f.Write(data)
			}
			return err
		}
	}
	if r, ok := pictureRuleOf(part); ok {
		data, _, err := fetchPicture(path, r, get)
		if errors.Is(err, errRefused) {
			rejected.Store(key, true)
		}
		if err != nil {
			return err
		}
		b.mediaMu.Lock()
		defer b.mediaMu.Unlock()
		if !b.messageLive(chat, id) {
			return errors.New("message expired during download")
		}
		return writeFile(path, data)
	}
	// Videos, audio and documents are kept as sent, up to the size their
	// message says.
	f, err := createTemp(path)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = get(&cappedFile{f: f, max: mediaCap(part, dl)}); err != nil {
		if errors.Is(err, errRefused) {
			rejected.Store(key, true)
		}
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if part.GetVideoMessage() != nil || part.GetPtvMessage() != nil {
		if err = videoOK(b.ctx, f.Name()); err != nil {
			if errors.Is(err, errRefused) {
				rejected.Store(key, true)
			}
			return err
		}
	}
	b.mediaMu.Lock()
	defer b.mediaMu.Unlock()
	if !b.messageLive(chat, id) {
		return errors.New("message expired during download")
	}
	return os.Rename(f.Name(), path)
}

// Media downloads, three at a time: photos on screen ask for theirs as
// they scroll by. Media refused once (too large, not what it says it is)
// isn't fetched again until the bridge restarts.
var (
	fetchSem = make(chan struct{}, 3)
	rejected sync.Map
)

// mediaCap is the most bytes a download may bring: the size its message
// says, plus encryption's padding and MAC; WhatsApp's 2 GB when it says
// none, and less for audio, whose bubble shows a length, not a size.
func mediaCap(part *waE2E.Message, dl whatsmeow.DownloadableMessage) int64 {
	const most = 2 << 30
	n := int64(0)
	if l, ok := dl.(interface{ GetFileLength() uint64 }); ok && l.GetFileLength() > 0 && l.GetFileLength() < most {
		n = int64(l.GetFileLength()) + 64<<10
	}
	if a := part.GetAudioMessage(); a != nil {
		limit := int64(256 << 20)
		if a.GetPTT() {
			limit = 64 << 20
		}
		if n == 0 || n > limit {
			n = limit
		}
	}
	if n == 0 {
		n = most
	}
	return n
}

// videoOK decodes a video once, with ffmpeg's pixel cap: the shell's
// player decodes every frame in full, and a stream can grow past what its
// header says. errRefused when a frame is too large or it won't decode.
func videoOK(ctx context.Context, path string) error {
	in, ok := videoInput(path)
	if !ok {
		return errRefused
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	args := append([]string{"-v", "error", "-nostdin", "-max_pixels", strconv.Itoa(previewMaxPixels)}, in...)
	cmd := exec.CommandContext(ctx, "ffmpeg", append(args, "-map", "0:v", "-f", "null", "-")...)
	cmd.Stderr = &cappedBuffer{max: 64 << 10}
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if out := cmd.Stderr.(*cappedBuffer).String(); err != nil || strings.Contains(out, "max pixel count") || strings.Contains(out, "get_buffer() failed") {
		return errRefused
	}
	return nil
}

// videoInput is ffmpeg's input for a video kept to one self-contained
// file: MP4/QuickTime (ftyp) or Matroska/WebM (EBML) from its first bytes,
// which the shell's player probes too, read only by those demuxers and
// only through the file protocol. Playlists, concat lists and the like
// would open other files or URLs. False for any other container.
func videoInput(path string) ([]string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	head := make([]byte, 8)
	if _, err := io.ReadFull(f, head); err != nil {
		return nil, false
	}
	if string(head[4:8]) != "ftyp" && !bytes.Equal(head[:4], []byte{0x1a, 0x45, 0xdf, 0xa3}) {
		return nil, false
	}
	return []string{"-protocol_whitelist", "file", "-format_whitelist", "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm", "-i", "file:" + path}, true
}

func (b *Bridge) askReupload(chat, id, path string, part *waE2E.Message, waChat, waSender string, fromMe bool) error {
	if !b.messageLive(chat, id) {
		return errors.New("message unavailable")
	}
	c, err := types.ParseJID(waChat)
	if err != nil {
		return err
	}
	s, _ := types.ParseJID(waSender)
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: c, Sender: s, IsFromMe: fromMe, IsGroup: c.Server == types.GroupServer},
		ID:            id,
	}
	if err := b.cli.SendMediaRetryReceipt(b.ctx, info, downloadable(part).GetMediaKey()); err != nil {
		logf("media retry %s: %v", id, err)
		return err
	}
	reMu.Lock()
	reuploads[id] = reupload{chat, id, path, part}
	reMu.Unlock()
	// The phone may be off, or no longer have it.
	time.AfterFunc(30*time.Second, func() {
		if _, ok := takeReupload(id); ok {
			logf("media retry %s: no answer from the phone", id)
			mediaFailed(chat, id, unavailable)
		}
	})
	return nil
}

func takeReupload(id types.MessageID) (reupload, bool) {
	reMu.Lock()
	defer reMu.Unlock()
	r, ok := reuploads[id]
	delete(reuploads, id)
	return r, ok
}

// mediaRetry is the phone's answer: the media's new path, or that it's gone.
func (b *Bridge) mediaRetry(e *events.MediaRetry) {
	r, ok := takeReupload(e.MessageID)
	if !ok || !b.messageLive(r.chat, r.id) {
		return
	}
	n, err := whatsmeow.DecryptMediaRetryNotification(e, downloadable(r.part).GetMediaKey())
	if err != nil || n.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || n.GetDirectPath() == "" {
		logf("media retry %s: %v, result %v", r.id, err, n.GetResult())
		mediaFailed(r.chat, r.id, unavailable)
		return
	}
	setDirectPath(r.part, n.GetDirectPath())
	if blob, err := proto.Marshal(r.part); err == nil {
		b.db.Exec(`UPDATE media SET proto = ? WHERE chat = ? AND id = ?`, blob, r.chat, r.id)
	}
	if err := b.fetch(r.chat, r.id, r.part, r.path); err != nil {
		logf("download %s after retry: %v", r.id, err)
		mediaFailed(r.chat, r.id, unavailable)
		return
	}
	mediaDone(r.chat, r.id, r.path)
	if r.part.GetVideoMessage() != nil || r.part.GetPtvMessage() != nil {
		b.poster(r.chat, r.id, r.path)
	}
}

func takeRecovery(chat, id string) bool {
	reMu.Lock()
	defer reMu.Unlock()
	ok := recovering[chat+"\x00"+id]
	delete(recovering, chat+"\x00"+id)
	return ok
}

// recoverMedia asks the phone again for a message stored without its
// media's keys, two ways: the message itself by its key (the request
// WhatsApp uses for messages a device couldn't decrypt), and an on-demand
// history sync around it. Whichever answers first stores the keys, and
// storeMedia carries on into the download.
func (b *Bridge) recoverMedia(chat, id, sender string, ts int64) {
	key := chat + "\x00" + id
	reMu.Lock()
	busy := recovering[key]
	recovering[key] = true
	reMu.Unlock()
	if busy {
		return
	}
	time.AfterFunc(20*time.Second, func() {
		if takeRecovery(chat, id) {
			logf("recover %s %s: no answer from the phone", chat, id)
			mediaFailed(chat, id, unavailable)
		}
	})
	jid, err := types.ParseJID(chat)
	if err != nil {
		return
	}
	// The phone may know a 1:1 chat by its LID: ask under both.
	chats := []types.JID{jid}
	if jid.Server == types.DefaultUserServer && b.stored() {
		if lid, err := b.cli.Store.LIDs.GetLIDForPN(b.ctx, jid); err == nil && !lid.IsEmpty() {
			chats = append(chats, lid)
		}
	}
	from, _ := types.ParseJID(sender)

	// A history request returns the messages before its anchor: the next
	// one we have, or, for the newest, one that doesn't exist, from now.
	anchor := types.MessageInfo{ID: b.cli.GenerateMessageID(), Timestamp: time.Now()}
	anchor.IsFromMe = true
	var aID string
	var aFromMe bool
	var aTS int64
	if b.db.QueryRow(`SELECT id, from_me, ts FROM messages WHERE chat = ? AND (ts > ? OR (ts = ? AND id > ?)) ORDER BY ts, id LIMIT 1`,
		chat, ts, ts, id).Scan(&aID, &aFromMe, &aTS) == nil {
		anchor = types.MessageInfo{ID: aID, Timestamp: time.Unix(aTS, 0)}
		anchor.IsFromMe = aFromMe
	}
	for _, c := range chats {
		_, err := b.cli.SendPeerMessage(b.ctx, b.cli.BuildUnavailableMessageRequest(c, from, id))
		logf("recover %s: asked the phone for message %s (sender %s): err=%v", c, id, from, err)
		a := anchor
		a.Chat = c
		_, err = b.cli.SendPeerMessage(b.ctx, b.cli.BuildHistorySyncRequest(&a, 10))
		logf("recover %s: asked for 10 messages before %s (ts %d, from me %v, real %v): err=%v", c, a.ID, a.Timestamp.Unix(), a.IsFromMe, aID != "", err)
	}
}

func (b *Bridge) cacheCopy(chat, id, from, to string) error {
	b.mediaMu.Lock()
	defer b.mediaMu.Unlock()
	if !b.messageLive(chat, id) {
		return errors.New("message unavailable")
	}
	return linkOrCopy(from, to)
}
