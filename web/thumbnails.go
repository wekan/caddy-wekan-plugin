package web

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	webpencode "github.com/gen2brain/webp"
	xdraw "golang.org/x/image/draw"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	webpdecode "golang.org/x/image/webp"
)

// An image attachment's thumbnail, as Node.js WeKan's #3275
// (models/lib/attachmentThumbnail.js, server/lib/imageThumbnail.js):
// /cdn/storage/attachments/<id>/thumbnail, behind every check of the
// original, at most 512 pixels on its longest side, never enlarged, kept in
// memory - 500 at most, 64 MiB together, the least recently used dropped
// first. Browser thumbnails use WebP, with JPEG and PNG as fallbacks.
// Excel previews use JPEG or PNG. SVG, HEIC and AVIF return 404.

const (
	thumbnailEdge      = 512
	thumbnailMaxBytes  = 32 << 20 // IMAGE_MAX_BYTES
	thumbnailMaxPixels = 40_000_000
	thumbnailEntries   = 500
	thumbnailCacheMax  = 64 << 20
)

var thumbnailTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/pjpeg": true, "image/gif": true,
	"image/webp": true, "image/bmp": true, "image/vnd.wap.wbmp": true, "image/tiff": true, "image/x-icon": true, "image/x-win-bitmap": true, "image/vnd.microsoft.icon": true, "image/qoi": true, "image/x-qoi": true, "image/sgi": true, "image/x-sgi": true, "image/rgb": true, "image/farbfeld": true, "image/x-farbfeld": true, "image/x-sun-raster": true, "image/x-sun-rasterfile": true, "image/x-ora-rasf": true, "image/x-xbitmap": true, "image/x-xbm": true,
	"image/x-portable-floatmap": true, "image/x-portable-anymap": true, "image/x-portable-arbitrarymap": true, "image/x-portable-bitmap": true, "image/x-portable-graymap": true, "image/x-portable-pixmap": true, "image/x-tga": true, "image/x-targa": true, "image/x-pcx": true, "image/pcx": true, "image/vnd.zbrush.pcx": true}

var thumbnailExtensions = map[string]bool{"png": true, "jpg": true, "jpeg": true, "jpe": true, "jfif": true, "gif": true,
	"webp": true, "bmp": true, "wbmp": true, "tif": true, "tiff": true, "ico": true, "cur": true, "qoi": true, "sgi": true, "rgb": true, "rgba": true, "bw": true, "ff": true, "farbfeld": true, "ras": true, "sun": true, "sunras": true, "im1": true, "im8": true, "im24": true, "xbm": true, "pfm": true, "pnm": true, "pam": true, "pbm": true, "pgm": true, "ppm": true, "tga": true, "pcx": true}

// canThumbnail is WeKan's: a raster type, or a raster extension when there is
// no type - here only the formats Weddy reads.
func thumbnailMIME(a *Attachment) string {
	typ := strings.ToLower(strings.TrimSpace(strings.SplitN(a.Type, ";", 2)[0]))
	switch typ {
	case "image/jpg", "image/x-jpeg":
		return "image/jpeg"
	case "image/x-png":
		return "image/png"
	case "image/x-ms-bmp", "image/x-bmp":
		return "image/bmp"
	case "image/x-tiff":
		return "image/tiff"
	}
	if typ == "application/octet-stream" {
		switch strings.ToLower(filepath.Ext(a.Name)) {
		case ".png":
			return "image/png"
		case ".jpg", ".jpeg", ".jpe", ".jfif":
			return "image/jpeg"
		case ".bmp":
			return "image/bmp"
		case ".ico":
			return "image/x-icon"
		case ".webp":
			return "image/webp"
		case ".gif":
			return "image/gif"
		case ".tif", ".tiff":
			return "image/tiff"
		case ".cur":
			return "image/x-win-bitmap"
		case ".tga":
			return "image/x-tga"
		case ".pcx":
			return "image/x-pcx"
		case ".wbmp":
			return "image/vnd.wap.wbmp"
		case ".qoi":
			return "image/qoi"
		case ".pfm":
			return "image/x-portable-floatmap"
		case ".pam":
			return "image/x-portable-arbitrarymap"
		case ".pbm", ".pgm", ".ppm", ".pnm":
			return "image/x-portable-anymap"
		case ".sgi", ".rgb", ".rgba", ".bw":
			return "image/sgi"
		case ".ff", ".farbfeld":
			return "image/farbfeld"
		case ".xbm":
			return "image/x-xbitmap"
		case ".ras", ".sun", ".sunras", ".im1", ".im8", ".im24":
			return "image/x-sun-raster"
		}
	}
	return typ
}

func canThumbnail(a *Attachment) bool {
	typ := thumbnailMIME(a)
	if typ != "" {
		return thumbnailTypes[typ]
	}
	i := strings.LastIndex(a.Name, ".")
	return i >= 0 && thumbnailExtensions[strings.ToLower(a.Name[i+1:])]
}

// These formats need an attachment hint to distinguish their legacy headers.
func thumbnailFormatHint(a *Attachment) string {
	if strings.EqualFold(filepath.Ext(a.Name), ".cur") {
		return "cur"
	}
	switch thumbnailMIME(a) {
	case "image/x-xbitmap", "image/x-xbm":
		return "xbm"
	case "image/vnd.wap.wbmp":
		return "wbmp"
	case "image/x-tga", "image/x-targa":
		return "tga"
	case "image/x-pcx", "image/pcx", "image/vnd.zbrush.pcx":
		return "pcx"
	case "":
		switch ext := strings.ToLower(filepath.Ext(a.Name)); ext {
		case ".tga", ".pcx", ".wbmp", ".xbm":
			return ext[1:]
		}
	}
	return ""
}

type thumbnailEntry struct {
	key, typ string
	data     []byte
}

var thumbnailCache = struct {
	sync.Mutex
	order *list.List
	byKey map[string]*list.Element
	bytes int
}{order: list.New(), byKey: map[string]*list.Element{}}

func cachedThumbnail(key string) (thumbnailEntry, bool) {
	thumbnailCache.Lock()
	defer thumbnailCache.Unlock()
	if e, ok := thumbnailCache.byKey[key]; ok {
		thumbnailCache.order.MoveToBack(e)
		return e.Value.(thumbnailEntry), true
	}
	return thumbnailEntry{}, false
}

func rememberThumbnail(t thumbnailEntry) {
	if len(t.data) > thumbnailCacheMax {
		return
	}
	thumbnailCache.Lock()
	defer thumbnailCache.Unlock()
	if old, ok := thumbnailCache.byKey[t.key]; ok {
		thumbnailCache.bytes -= len(old.Value.(thumbnailEntry).data)
		thumbnailCache.order.Remove(old)
	}
	thumbnailCache.byKey[t.key] = thumbnailCache.order.PushBack(t)
	thumbnailCache.bytes += len(t.data)
	for thumbnailCache.order.Len() > thumbnailEntries || thumbnailCache.bytes > thumbnailCacheMax {
		oldest := thumbnailCache.order.Front()
		e := oldest.Value.(thumbnailEntry)
		thumbnailCache.order.Remove(oldest)
		delete(thumbnailCache.byKey, e.key)
		thumbnailCache.bytes -= len(e.data)
	}
}

// jpegOrientation reads the orientation in the first TIFF directory of an
// EXIF APP1 segment. JPEG decoding can continue when the metadata is absent
// or incomplete.
func jpegOrientation(data []byte) int {
	if len(data) < 2 || data[0] != 0xff || data[1] != 0xd8 {
		return 1
	}
	for rest := data[2:]; len(rest) > 1 && rest[0] == 0xff; {
		for len(rest) > 0 && rest[0] == 0xff {
			rest = rest[1:]
		}
		if len(rest) == 0 || rest[0] == 0xda || rest[0] == 0xd9 {
			break
		}
		marker := rest[0]
		rest = rest[1:]
		if marker == 1 || (marker >= 0xd0 && marker <= 0xd7) {
			continue
		}
		if len(rest) < 2 {
			break
		}
		size := int(binary.BigEndian.Uint16(rest))
		if size < 2 || size > len(rest) {
			break
		}
		segment := rest[2:size]
		rest = rest[size:]
		if marker != 0xe1 || len(segment) < 14 || !bytes.HasPrefix(segment, []byte("Exif\x00\x00")) {
			continue
		}
		tiff := segment[6:]
		var order binary.ByteOrder
		switch string(tiff[:2]) {
		case "II":
			order = binary.LittleEndian
		case "MM":
			order = binary.BigEndian
		default:
			continue
		}
		offset := order.Uint32(tiff[4:8])
		if order.Uint16(tiff[2:4]) != 42 || offset < 8 || offset > uint32(len(tiff)-2) {
			continue
		}
		count := int(order.Uint16(tiff[offset:]))
		entries := tiff[offset+2:]
		if count > len(entries)/12 {
			continue
		}
		for i := 0; i < count; i++ {
			entry := entries[i*12 : (i+1)*12]
			if order.Uint16(entry) == 0x0112 && order.Uint16(entry[2:]) == 3 && order.Uint32(entry[4:]) == 1 {
				if value := int(order.Uint16(entry[8:])); value >= 1 && value <= 8 {
					return value
				}
			}
		}
	}
	return 1
}

type orientedJPEG struct {
	image.Image
	orientation int
}

func (src orientedJPEG) Bounds() image.Rectangle {
	bounds := src.Image.Bounds()
	if src.orientation >= 5 {
		return image.Rect(0, 0, bounds.Dy(), bounds.Dx())
	}
	return image.Rect(0, 0, bounds.Dx(), bounds.Dy())
}

func (src orientedJPEG) At(x, y int) color.Color {
	if src.orientation >= 5 {
		x, y = y, x
	}
	bounds := src.Image.Bounds()
	switch src.orientation {
	case 2, 3, 7, 8:
		x = bounds.Dx() - 1 - x
	}
	switch src.orientation {
	case 3, 4, 6, 7:
		y = bounds.Dy() - 1 - y
	}
	return src.Image.At(bounds.Min.X+x, bounds.Min.Y+y)
}

// makeThumbnail is WeKan's convertImageBufferToThumbnail: at most 512 on the
// longest side, never enlarged, within WeKan's input limits.
func makeThumbnail(r io.Reader, formatHint string) ([]byte, string, error) {
	return renderThumbnail(r, formatHint, false)
}

func renderThumbnail(r io.Reader, formatHint string, preferWebP bool) ([]byte, string, error) {
	data, err := io.ReadAll(io.LimitReader(r, thumbnailMaxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) == 0 || len(data) > thumbnailMaxBytes {
		return nil, "", errors.New("invalid image input")
	}
	var src image.Image
	if formatHint == "cur" {
		if len(data) < 4 || binary.LittleEndian.Uint32(data) != 0x00020000 {
			return nil, "", errors.New("invalid cursor directory")
		}
		src, err = decodeThumbnailIcon(data)
	} else if formatHint == "xbm" {
		src, err = decodeThumbnailXBM(data)
	} else if formatHint == "tga" {
		src, err = decodeThumbnailTarga(data)
	} else if formatHint == "wbmp" {
		src, err = decodeThumbnailWBMP(data)
	} else if formatHint == "pcx" {
		src, err = decodeThumbnailPCX(data)
	} else if len(data) >= 4 && (binary.LittleEndian.Uint32(data) == 0x00010000 || binary.LittleEndian.Uint32(data) == 0x00020000) {
		src, err = decodeThumbnailIcon(data)
	} else if bytes.HasPrefix(data, []byte("qoif")) {
		src, err = decodeThumbnailQOI(data)
	} else if len(data) >= 2 && binary.BigEndian.Uint16(data) == 474 {
		src, err = decodeThumbnailSGI(data)
	} else if bytes.HasPrefix(data, []byte("farbfeld")) {
		src, err = decodeThumbnailFarbfeld(data)
	} else if len(data) >= 4 && binary.BigEndian.Uint32(data) == 0x59a66a95 {
		src, err = decodeThumbnailSunRaster(data)
	} else if isThumbnailPFM(data) {
		src, err = decodeThumbnailPFM(data)
	} else if isThumbnailNetpbm(data) {
		src, err = decodeThumbnailNetpbm(data)
	} else {
		decodeConfig, decode := image.DecodeConfig, image.Decode
		isWebP := len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
		if isWebP {
			decodeConfig = func(r io.Reader) (image.Config, string, error) {
				cfg, err := webpdecode.DecodeConfig(r)
				return cfg, "webp", err
			}
			decode = func(r io.Reader) (image.Image, string, error) {
				img, err := webpdecode.Decode(r)
				return img, "webp", err
			}
		}
		cfg, _, configErr := decodeConfig(bytes.NewReader(data))
		if configErr != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > thumbnailMaxPixels {
			return nil, "", errors.New("invalid image input")
		}
		var format string
		src, format, err = decode(bytes.NewReader(data))
		if err == nil && format == "jpeg" {
			if orientation := jpegOrientation(data); orientation != 1 {
				src = orientedJPEG{src, orientation}
			}
		}
	}
	if err != nil {
		return nil, "", err
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w > thumbnailEdge || h > thumbnailEdge {
		if w >= h {
			w, h = thumbnailEdge, max(1, h*thumbnailEdge/b.Dx())
		} else {
			w, h = max(1, w*thumbnailEdge/b.Dy()), thumbnailEdge
		}
	}
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, draw.Src, nil)
	var out bytes.Buffer
	if preferWebP {
		if err := webpencode.Encode(&out, dst, webpencode.Options{Quality: 80, Method: 3, Lossless: !dst.Opaque()}); err == nil {
			return out.Bytes(), "image/webp", nil
		}
		out.Reset()
	}
	if dst.Opaque() {
		err = jpeg.Encode(&out, dst, &jpeg.Options{Quality: 80})
		return out.Bytes(), "image/jpeg", err
	}
	err = png.Encode(&out, dst)
	return out.Bytes(), "image/png", err
}

// serveAttachmentThumbnail answers /cdn/storage/attachments/<id>/thumbnail.
func (s *Server) serveAttachmentThumbnail(w http.ResponseWriter, r *http.Request) {
	a := s.downloadableAttachment(w, r)
	if a == nil {
		return
	}
	pdf, dxf, word, excel := isPDFAttachment(a), a.DXFThumbnail(), a.WordThumbnail(), a.ExcelThumbnail()
	powerPoint := a.PowerPointThumbnail()
	if !pdf && !dxf && !word && !excel && !powerPoint && !canThumbnail(a) {
		http.Error(w, "No thumbnail for this attachment", http.StatusNotFound)
		return
	}
	// Include the renderer version so clients revalidate older previews.
	key := "webp-v1|" + a.ID + "|" + a.Versions.Original.Path + "|" + a.Versions.Original.Meta.GridFsFileID + "|" + strconv.FormatInt(a.Size, 10) + "|" + a.UploadedAt.String()
	t, ok := cachedThumbnail(key)
	if !ok {
		f, err := s.openAttachment(r.Context(), a)
		if err != nil {
			http.Error(w, "Attachment not found", http.StatusNotFound)
			return
		}
		var data []byte
		var typ string
		if pdf {
			data, typ, err = renderPDFThumbnail(r.Context(), f)
		} else if dxf {
			data, typ, err = renderDXFThumbnail(f)
		} else if word {
			data, typ, err = renderWordThumbnail(f)
		} else if excel {
			data, typ, err = renderExcelThumbnail(f)
		} else if powerPoint {
			data, typ, err = renderPowerPointThumbnail(f)
		} else {
			data, typ, err = renderThumbnail(f, thumbnailFormatHint(a), true)
		}
		f.Close()
		if err != nil {
			if pdf || dxf || word || excel || powerPoint {
				http.NotFound(w, r)
				return
			}
			// A damaged image falls back to its original, as WeKan's.
			http.Redirect(w, r, "/cdn/storage/attachments/"+a.ID, http.StatusFound)
			return
		}
		t = thumbnailEntry{key: key, typ: typ, data: data}
		rememberThumbnail(t)
	}
	h := w.Header()
	etag := `"thumb-` + sha256Hex(t.key)[:32] + `"`
	h.Set("ETag", etag)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cache-Control", "private, no-cache")
	h.Set("Content-Type", t.typ)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(t.data))
}

// Thumbnail tells the card's attachment list to show a's thumbnail.
func (a Attachment) Thumbnail() bool { return canThumbnail(&a) }

// DocumentThumbnailFallback identifies document tiles that show their extension.
func (a Attachment) DocumentThumbnailFallback() bool {
	switch a.Ext() {
	case "pdf", "dxf", "doc", "xls", "ppt":
		return true
	}
	return false
}

// Ext is attachmentGallery's extension: the name's, lower-case, without its dot.
func (a Attachment) Ext() string {
	e := strings.ToLower(filepath.Ext(a.Name))
	return strings.TrimPrefix(e, ".")
}

// SizeText is WeKan's fileSize: the size in B, KB, MB or GB.
func (a Attachment) SizeText() string {
	n := float64(a.Size)
	for _, unit := range []string{"B", "KB", "MB", "GB"} {
		if n < 1024 || unit == "GB" {
			if unit == "B" {
				return strconv.FormatInt(a.Size, 10) + " B"
			}
			return strconv.FormatFloat(n, 'f', 1, 64) + " " + unit
		}
		n /= 1024
	}
	return ""
}

// PreviewKind is what the attachment viewer shows it as: image, pdf, video,
// audio, text - or none, opened in its own tab instead.
func (a Attachment) PreviewKind() string {
	t := strings.ToLower(a.Type)
	switch {
	case a.Thumbnail() || a.Ext() == "svg":
		return "image"
	case t == "application/pdf" || a.Ext() == "pdf":
		return "pdf"
	case strings.HasPrefix(t, "video/"):
		return "video"
	case strings.HasPrefix(t, "audio/"):
		return "audio"
	case t == "text/plain" || a.Ext() == "txt":
		return "text"
	case t == "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return "docx"
	case t == "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return "xlsx"
	case t == "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return "pptx"
	case isZipAttachment(a.Type, a.Name):
		return "zip"
	}
	return "none"
}
