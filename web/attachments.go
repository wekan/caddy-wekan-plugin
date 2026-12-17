package web

// Attachments, as Node.js WeKan keeps them, so either reads the other's: the
// file is <files>/attachments/<id>, and the attachments collection has
// Meteor-Files' document - name, type, size, versions.original, meta with the
// board, swimlane, list and card. A deleted attachment is kept with deletedAt, as
// WeKan's soft delete does.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// MaxAttachmentBytes is the largest attachment accepted: 100 MiB.
const MaxAttachmentBytes = 100 << 20

// Attachment is a document of the attachments collection - the fields used here.
type Attachment struct {
	ID       string `bson:"_id" json:"_id"`
	Name     string `bson:"name" json:"name"`
	Type     string `bson:"type" json:"type"`
	Size     int64  `bson:"size" json:"size"`
	IsImage  bool   `bson:"isImage" json:"isImage"`
	UserID   string `bson:"userId" json:"userId"`
	Versions struct {
		Original struct {
			Path    string `bson:"path"`
			Storage string `bson:"storage"`
			Meta    struct {
				GridFsFileID string `bson:"gridFsFileId"`
				S3FileID     string `bson:"s3FileId"`
				AzureFileID  string `bson:"azureFileId"`
				GCSFileID    string `bson:"gcsFileId"`
				WebDAVFileID string `bson:"webdavFileId"`
			} `bson:"meta"`
		} `bson:"original"`
	} `bson:"versions" json:"-"`
	Meta struct {
		BoardID    string `bson:"boardId" json:"boardId"`
		SwimlaneID string `bson:"swimlaneId" json:"swimlaneId"`
		ListID     string `bson:"listId" json:"listId"`
		CardID     string `bson:"cardId" json:"cardId"`
	} `bson:"meta" json:"meta"`
	UploadedAt time.Time  `bson:"uploadedAt" json:"uploadedAt"`
	DeletedAt  *time.Time `bson:"deletedAt,omitempty" json:"-"`
}

func (s *Server) attachmentsDir() string { return filepath.Join(s.FilesDir, "attachments") }

// cleanFileName keeps a file name a name: its last path element, no control
// characters, at most 255 bytes.
func cleanFileName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || name == "/" {
		name = "file"
	}
	for len(name) > 255 { // whole characters only: never half of a UTF-8 sequence
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return name
}

// StoreAttachment writes an attachment of a card from r (at most
// MaxAttachmentBytes) and records it.
func (s *Server) StoreAttachment(r *http.Request, b *Board, c *Card, u *User, name, typ string, body io.Reader) (*Attachment, error) {
	return s.storeAttachment(r, b, c, u, name, typ, body, "")
}

func (s *Server) storeAttachment(r *http.Request, b *Board, c *Card, u *User, name, typ string, body io.Reader, syncURL string) (*Attachment, error) {
	if s.FilesDir == "" {
		return nil, errors.New("attachments are not kept here")
	}
	dir := s.attachmentsDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	name = cleanFileName(name)
	if mt, _, err := mime.ParseMediaType(typ); err == nil {
		typ = mt
	} else {
		typ = "application/octet-stream"
	}
	id := randomID()
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(body, MaxAttachmentBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if n > MaxAttachmentBytes {
		return nil, fmt.Errorf("an attachment is at most %d MiB", MaxAttachmentBytes>>20)
	}
	path := filepath.Join(dir, id)
	if err := os.Rename(tmp.Name(), path); err != nil {
		return nil, err
	}
	ext := strings.TrimPrefix(filepath.Ext(name), ".")
	now := time.Now().UTC()
	isImage := strings.HasPrefix(typ, "image/")
	doc := bson.M{
		"_id": id, "name": name, "extension": ext, "ext": ext, "extensionWithDot": "." + ext,
		"type": typ, "mime": typ, "mime-type": typ, "size": n, "userId": u.ID,
		"isImage": isImage, "isVideo": strings.HasPrefix(typ, "video/"), "isAudio": strings.HasPrefix(typ, "audio/"),
		"isText": strings.HasPrefix(typ, "text/"), "isJSON": typ == "application/json", "isPDF": typ == "application/pdf",
		"path": path, "_storagePath": dir, "_collectionName": "attachments", "_downloadRoute": "/cdn/storage", "public": false,
		"versions":   bson.M{"original": bson.M{"path": path, "size": n, "type": typ, "extension": ext, "storage": "fs"}},
		"meta":       bson.M{"boardId": b.ID, "fileId": id, "source": "weddy"},
		"uploadedAt": now, "uploadedAtOstrio": now,
	}
	if syncURL != "" {
		doc["meta"].(bson.M)["source"] = "import"
		doc["meta"].(bson.M)["syncUrl"] = syncURL
	}
	if c != nil { // a card's attachment; without one, a board's own image
		doc["meta"].(bson.M)["swimlaneId"], doc["meta"].(bson.M)["listId"], doc["meta"].(bson.M)["cardId"] = c.SwimlaneID, c.ListID, c.ID
	}
	if _, err := s.db.Collection("attachments").InsertOne(r.Context(), doc); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	s.moveToDefaultStorage(r.Context(), doc, path)
	// The upload's history row (History.md §12.2) - never an import's, as
	// WeKan's hook skips meta.source "import".
	if m, _ := plain(doc).(map[string]any)["meta"].(map[string]any); m["source"] != "import" {
		s.recordLifecycle(r.Context(), u.ID, "attachment", plain(doc).(map[string]any), "added")
	}
	if c != nil {
		s.activity(r.Context(), u.ID, "addAttachment", bson.M{"attachmentId": id, "attachmentName": name, "boardId": b.ID,
			"cardId": c.ID, "listId": c.ListID, "swimlaneId": c.SwimlaneID})
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	return s.attachment(r, id)
}

func (s *Server) attachment(r *http.Request, id string) (*Attachment, error) {
	var a Attachment
	if !validID(id) {
		return nil, errors.New("no such attachment")
	}
	if err := s.db.Collection("attachments").FindOne(r.Context(), bson.M{"_id": eq(id)}).Decode(&a); err != nil {
		return nil, err
	}
	if a.DeletedAt != nil {
		return nil, errors.New("deleted")
	}
	return &a, nil
}

// attachmentFile is where the attachment's bytes are: in the attachments
// directory, whatever path the document names (a path from the database is
// never followed out of it - AvatarBleed's lesson).
func (s *Server) attachmentFile(a *Attachment) (string, error) {
	dir := s.attachmentsDir()
	for _, name := range []string{a.ID, filepath.Base(a.Versions.Original.Path)} {
		if name == "" || name == "." || name == "/" || name == ".." {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p, nil
		}
	}
	return "", os.ErrNotExist
}

// cardAttachments are a card's attachments, oldest first.
func (s *Server) cardAttachments(r *http.Request, b *Board, cardID string) []Attachment {
	cur, err := s.db.Collection("attachments").Find(r.Context(), bson.M{"meta.boardId": b.ID, "meta.cardId": cardID, "deletedAt": nil},
		options.Find().SetSort(bson.D{{Key: "uploadedAt", Value: 1}}))
	if err != nil {
		return nil
	}
	var out []Attachment
	_ = cur.All(r.Context(), &out)
	return out
}

// inline types are shown in the browser; everything else - HTML, SVG, scripts -
// is downloaded, so a file can never run as a page of this site.
var inline = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true,
	"image/avif": true, "image/bmp": true, "application/pdf": true, "text/plain": true, "video/mp4": true,
	"video/webm": true, "audio/mpeg": true, "audio/ogg": true, "audio/wav": true}

// serveAttachment answers /cdn/storage/attachments/<id>[/original/<name>] to a
// reader of the attachment's board.
func (s *Server) serveAttachment(w http.ResponseWriter, r *http.Request) {
	a := s.downloadableAttachment(w, r)
	if a == nil {
		return
	}
	f, err := s.openAttachment(r.Context(), a)
	if err != nil {
		http.Error(w, "Attachment not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	// An SVG is an image again (svgResponse.js): shown sanitized, under a
	// policy that lets nothing in it run or load; one that cannot be read
	// as XML is downloaded, as any other file of a type not shown.
	if isSVG(a.Type, a.Name) && s.serveSVG(w, r, a, f) {
		return
	}
	disposition := "attachment"
	typ := a.Type
	if inline[typ] {
		disposition = "inline"
	} else {
		typ = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", typ)
	h.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": a.Name}))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cache-Control", "private, no-cache")
	http.ServeContent(w, r, "", f.modTime, f)
}

// boardCard is the board and the card of a request's ids, writable by u.
func (s *Server) boardCard(r *http.Request, u *User, boardID, cardID string) (*Board, *Card, int) {
	b, err := s.boardFor(r.Context(), boardID, u)
	if err != nil {
		return nil, nil, http.StatusNotFound
	}
	var c Card
	if !validID(cardID) || s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(cardID), "boardId": b.ID}).Decode(&c) != nil {
		return nil, nil, http.StatusNotFound
	}
	if !b.WritableIn(r.Context(), s, u, "write", &c) {
		return nil, nil, http.StatusForbidden
	}
	return b, &c, 0
}

// uploadAttachment is the card details' upload form.
func (s *Server) uploadAttachment(w http.ResponseWriter, r *http.Request, u *User) {
	b, c, code := s.boardCard(r, u, r.PathValue("board"), r.PathValue("card"))
	if code != 0 {
		if code == http.StatusForbidden {
			s.noteAssignedAttachmentWrite(r, u, r.PathValue("board"), r.PathValue("card"), "attachment-method:upload")
		}
		http.Error(w, http.StatusText(code), code)
		return
	}
	if s.attachmentUploadBlocked(r) { // Admin Panel's attachmentsUploadBlocked, as WeKan's onBeforeUpload
		http.Error(w, "Uploads are turned off.", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxAttachmentBytes+1<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil || len(r.MultipartForm.File["file"]) == 0 {
		http.Error(w, "a file is needed", http.StatusBadRequest)
		return
	}
	for _, header := range r.MultipartForm.File["file"] {
		file, err := header.Open()
		if err != nil {
			http.Error(w, "cannot read attachment", http.StatusBadRequest)
			return
		}
		a, err := s.StoreAttachment(r, b, c, u, header.Filename, header.Header.Get("Content-Type"), file)
		file.Close()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// As with successive uploads, the last image becomes the cover.
		if a.PreviewKind() == "image" {
			_, _ = s.db.Collection("cards").UpdateOne(r.Context(), bson.M{"_id": eq(c.ID), "boardId": eq(b.ID)}, bson.M{"$set": bson.M{"coverId": a.ID}})
		}
	}
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

func (a Attachment) NameStem() string {
	return strings.TrimSuffix(a.Name, filepath.Ext(a.Name))
}

func validAttachmentName(name string) bool {
	return name != "" && name != "." && name != ".." && utf8.ValidString(name) &&
		len(name) <= 255 && !strings.ContainsAny(name, "/\\") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func attachmentNameFilter(id, boardID, cardID string) bson.M {
	return bson.M{"_id": eq(id), "meta.boardId": eq(boardID), "meta.cardId": eq(cardID), "deletedAt": nil}
}

func (s *Server) renameAttachmentPage(w http.ResponseWriter, r *http.Request, u *User) {
	boardID, cardID, id := r.PathValue("board"), r.PathValue("card"), r.PathValue("id")
	b, c, code := s.boardCard(r, u, boardID, cardID)
	if code != 0 {
		http.Error(w, http.StatusText(code), code)
		return
	}
	ctx := r.Context()
	if b.Archived || c.Archived || s.db.Collection("cards").FindOne(ctx,
		bson.M{"_id": eq(cardID), "boardId": eq(boardID), "deletedAt": nil}).Err() != nil {
		http.NotFound(w, r)
		return
	}
	files := s.db.Collection("attachments")
	filter := attachmentNameFilter(id, boardID, cardID)
	var a Attachment
	if !validID(id) || files.FindOne(ctx, filter).Decode(&a) != nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if r.ParseForm() != nil {
		http.Error(w, "Invalid attachment name", http.StatusBadRequest)
		return
	}
	stem := strings.TrimSpace(r.PostForm.Get("name"))
	name := stem + filepath.Ext(a.Name)
	if !validAttachmentName(stem) || !validAttachmentName(name) {
		http.Error(w, "Invalid attachment name", http.StatusBadRequest)
		return
	}
	if name != a.Name {
		filter["name"] = eq(a.Name)
		saved, err := files.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"name": name}})
		if err != nil {
			http.Error(w, "Could not rename attachment", http.StatusInternalServerError)
			return
		}
		if saved.MatchedCount != 1 {
			http.Error(w, "Attachment changed", http.StatusConflict)
			return
		}
		s.recordHistory(ctx, historyChange{BoardID: b.ID, CardID: c.ID, ListID: c.ListID, SwimlaneID: c.SwimlaneID,
			EntityType: "attachment", EntityID: id, Group: "attachments", ChangeType: "edited", UserID: u.ID,
			PreviousContent: historyContent("name", a.Name, true), NewContent: historyContent("name", name, true)})
		s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	}
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

func (s *Server) deleteAttachmentPage(w http.ResponseWriter, r *http.Request, u *User) {
	a, err := s.attachment(r, r.PathValue("id"))
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	b, c, code := s.boardCard(r, u, a.Meta.BoardID, a.Meta.CardID)
	if code != 0 {
		if code == http.StatusForbidden {
			s.noteAssignedAttachmentWrite(r, u, a.Meta.BoardID, a.Meta.CardID, "attachment-method:delete")
		}
		http.Error(w, http.StatusText(code), code)
		return
	}
	if err := s.softDeleteAttachment(r, a, u); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

// softDeleteAttachment is WeKan's attachments.softDelete: the attachment is
// kept, marked deleted with who and a batch id, the card's cover unset when it
// was the cover, and a deleteAttachment activity recorded. The answer is the
// batch id.
func (s *Server) softDeleteAttachment(r *http.Request, a *Attachment, u *User) error {
	_, err := s.softDeleteAttachmentBatch(r, a, u)
	return err
}

func (s *Server) softDeleteAttachmentBatch(r *http.Request, a *Attachment, u *User) (string, error) {
	return s.softDeleteAttachmentAs(r, a, u, true)
}

// attachmentHistoryRow is WeKan's: the attachment's lifecycle, its name in
// the content so the History says which file.
func (a *Attachment) historyRow(userID, changeType string, previous, next any, batch any) historyChange {
	return historyChange{BoardID: a.Meta.BoardID, SwimlaneID: orNilString(a.Meta.SwimlaneID), ListID: orNilString(a.Meta.ListID), CardID: a.Meta.CardID,
		EntityType: "attachment", EntityID: a.ID, Group: "lifecycle", ChangeType: changeType, PreviousContent: previous, NewContent: next,
		UserID: userID, BatchID: batch}
}

func orNilString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// softDeleteAttachmentAs is the soft delete; record false when History
// applies it, which writes its own row.
func (s *Server) softDeleteAttachmentAs(r *http.Request, a *Attachment, u *User, record bool) (string, error) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	batch := "attachment-" + a.ID + "-" + strconv.FormatInt(now.UnixMilli(), 10)
	return s.markAttachmentDeleted(r.Context(), a, u, record, now, batch)
}

func (s *Server) markAttachmentDeleted(ctx context.Context, a *Attachment, u *User, record bool, now time.Time, batch string) (string, error) {
	filter := bson.M{"_id": a.ID, "deletedAt": nil}
	if a.Meta.CardID != "" {
		filter["meta.cardId"] = eq(a.Meta.CardID)
		filter["meta.boardId"] = eq(a.Meta.BoardID)
	}
	result, err := s.db.Collection("attachments").UpdateOne(ctx, filter,
		bson.M{"$set": bson.M{"deletedAt": now, "deletedBy": u.ID, "deleteBatchId": batch}})
	if err != nil {
		return "", err
	}
	if result.MatchedCount == 0 {
		var existing struct {
			Batch string `bson:"deleteBatchId"`
		}
		err := s.db.Collection("attachments").FindOne(ctx, bson.M{"_id": a.ID}).Decode(&existing)
		return existing.Batch, err
	}
	if a.Meta.CardID != "" {
		_, _ = s.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": eq(a.Meta.CardID), "coverId": a.ID}, bson.M{"$unset": bson.M{"coverId": ""}})
		s.activity(ctx, u.ID, "deleteAttachment", bson.M{"type": "card", "attachmentId": a.ID, "attachmentName": a.Name,
			"boardId": a.Meta.BoardID, "cardId": a.Meta.CardID, "listId": a.Meta.ListID, "swimlaneId": a.Meta.SwimlaneID})
	}
	// A removal with no new content: Restore on it brings the file back.
	if record {
		s.recordHistory(ctx, a.historyRow(u.ID, "removed", map[string]any{"deleted": false, "name": a.Name}, nil, batch))
	}
	return batch, nil
}

// restoreAttachment is WeKan's attachments.restore: the deletion marks go.
func (s *Server) restoreAttachment(r *http.Request, a *Attachment, u *User) error {
	return s.restoreAttachmentAs(r, a, u, true)
}

func (s *Server) restoreAttachmentAs(r *http.Request, a *Attachment, u *User, record bool) error {
	ctx := r.Context()
	var was struct {
		DeletedAt any    `bson:"deletedAt"`
		Batch     string `bson:"deleteBatchId"`
	}
	_ = s.db.Collection("attachments").FindOne(ctx, bson.M{"_id": eq(a.ID)}).Decode(&was)
	if _, err := s.db.Collection("attachments").UpdateOne(ctx, bson.M{"_id": a.ID},
		bson.M{"$unset": bson.M{"deletedAt": "", "deletedBy": "", "deleteBatchId": ""}}); err != nil {
		return err
	}
	if a.Meta.CardID != "" {
		s.activity(ctx, u.ID, "addAttachment", bson.M{"type": "card", "attachmentId": a.ID, "attachmentName": a.Name,
			"boardId": a.Meta.BoardID, "cardId": a.Meta.CardID, "listId": a.Meta.ListID, "swimlaneId": a.Meta.SwimlaneID})
	}
	if record && was.DeletedAt != nil {
		var batch any
		if was.Batch != "" {
			batch = was.Batch
		}
		s.recordHistory(ctx, a.historyRow(u.ID, "added", map[string]any{"deleted": true, "deletedAt": plain(was.DeletedAt)},
			map[string]any{"deleted": false, "name": a.Name}, batch))
	}
	return nil
}

func (s *Server) attachmentRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /cdn/storage/attachments/{id}", s.serveAttachment)
	m.HandleFunc("GET /cdn/storage/attachments/{id}/original/{name}", s.serveAttachment)
	// WeKan's older address of the same file.
	m.HandleFunc("GET /cfs/files/attachments/{id}", s.serveAttachment)
	m.HandleFunc("GET /cfs/files/attachments/{id}/original/{name}", s.serveAttachment)
	m.HandleFunc("GET /cdn/storage/attachments/{id}/thumbnail", s.serveAttachmentThumbnail)
	m.HandleFunc("GET /cdn/storage/attachments/{id}/zip-entries", s.serveZipEntries)
	m.HandleFunc("POST /b/{board}/cards/{card}/attachments", s.page(s.uploadAttachment))
	m.HandleFunc("POST /b/{board}/cards/{card}/attachments/{id}/rename", s.page(s.renameAttachmentPage))
	m.HandleFunc("POST /attachments/{id}/delete", s.page(s.deleteAttachmentPage))
	m.HandleFunc("POST /attachments/{id}/cover", s.page(s.attachmentCoverPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/attachments/{id}/cover", s.page(s.attachmentCoverPage))
	m.HandleFunc("POST /attachments/{id}/background", s.page(s.attachmentBackgroundPage))
	m.HandleFunc("POST /b/{board}/cards/{card}/attachments/{id}/background", s.page(s.attachmentBackgroundPage))
	m.HandleFunc("POST /api/attachment/upload", s.api(s.apiUploadAttachment))
	m.HandleFunc("GET /api/attachment/download/{id}", s.api(s.apiDownloadAttachment))
	m.HandleFunc("GET /api/attachment/info/{id}", s.api(s.apiAttachmentInfo))
	m.HandleFunc("DELETE /api/attachment/delete/{id}", s.api(s.apiDeleteAttachment))
	m.HandleFunc("GET /api/attachment/list/{board}", s.api(s.apiListAttachments))
	m.HandleFunc("GET /api/attachment/list/{board}/{swimlane}", s.api(s.apiListAttachments))
	m.HandleFunc("GET /api/attachment/list/{board}/{swimlane}/{list}", s.api(s.apiListAttachments))
	m.HandleFunc("GET /api/attachment/list/{board}/{swimlane}/{list}/{card}", s.api(s.apiListAttachments))
}

// apiUploadAttachment takes WeKan's JSON body with the file in base64, or - with
// fileName and the ids in the query - the file itself as the body.
func (s *Server) apiUploadAttachment(w http.ResponseWriter, r *http.Request, u *User) {
	if s.attachmentLimit(r, "apiUploadBlocked") == true { // WeKan's getApiTransferLimits
		apiError(w, http.StatusForbidden, "API uploads are disabled by administrator")
		return
	}
	q := r.URL.Query()
	var boardID, cardID, name, typ string
	var body io.Reader
	if q.Get("fileName") != "" {
		boardID, cardID, name, typ = q.Get("boardId"), q.Get("cardId"), q.Get("fileName"), q.Get("fileType")
		if typ == "" {
			typ = r.Header.Get("Content-Type")
		}
		body = http.MaxBytesReader(w, r.Body, MaxAttachmentBytes+1)
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, MaxAttachmentBytes*4/3+1<<20)
		var req struct {
			BoardID  string `json:"boardId"`
			CardID   string `json:"cardId"`
			FileData string `json:"fileData"`
			FileName string `json:"fileName"`
			FileType string `json:"fileType"`
		}
		if err := decodeJSON(r, &req); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		data, err := base64.StdEncoding.DecodeString(req.FileData)
		if err != nil || req.FileName == "" {
			apiError(w, http.StatusBadRequest, "fileName and fileData in base64 are needed")
			return
		}
		boardID, cardID, name, typ = req.BoardID, req.CardID, req.FileName, req.FileType
		body = strings.NewReader(string(data))
	}
	b, c, code := s.boardCard(r, u, boardID, cardID)
	if code != 0 {
		if code == http.StatusForbidden {
			s.noteAssignedAttachmentWrite(r, u, boardID, cardID, "attachment-api:upload")
		}
		apiError(w, code, http.StatusText(code))
		return
	}
	a, err := s.StoreAttachment(r, b, c, u, name, typ, body)
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "attachmentId": a.ID, "fileName": a.Name,
		"fileSize": a.Size, "storageBackend": a.storageBackend(), "message": "Attachment uploaded successfully"})
}

// readableAttachment is the path's attachment, if u may read its board.
func (s *Server) readableAttachment(w http.ResponseWriter, r *http.Request, u *User) (*Attachment, *Board) {
	a, err := s.attachment(r, r.PathValue("id"))
	if err != nil {
		apiError(w, http.StatusNotFound, "Attachment not found")
		return nil, nil
	}
	b, err := s.boardFor(r.Context(), a.Meta.BoardID, u)
	if err != nil {
		apiError(w, http.StatusForbidden, "Forbidden")
		return nil, nil
	}
	return a, b
}

// assignedMayRead is WeKan's mayReadBoardAttachment: an assigned-only member
// reads only the files of cards assigned to them - another card's is refused
// and recorded (AssignedBleed, from source). Everyone else who reads the
// board reads its files.
func (s *Server) assignedMayRead(r *http.Request, u *User, b *Board, a *Attachment, source string) bool {
	if u.IsAdmin || !assignedOnlyOn(b, u) {
		return true
	}
	var c Card
	if validID(a.Meta.CardID) && s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(a.Meta.CardID), "boardId": eq(b.ID)}).Decode(&c) == nil &&
		slices.Contains(c.Assignees, u.ID) {
		return true
	}
	s.recordSecurity(r, securityEvent{Key: "authz.assigned", Action: "blocked", Source: source, UserID: u.ID,
		Detail: "Assigned-only member asked for an attachment of a card not assigned to them."})
	return false
}

func attachmentJSON(a *Attachment) map[string]any {
	return map[string]any{"attachmentId": a.ID, "fileName": a.Name, "fileSize": a.Size, "fileType": a.Type,
		"storageBackend": a.storageBackend(), "boardId": a.Meta.BoardID, "swimlaneId": a.Meta.SwimlaneID, "listId": a.Meta.ListID,
		"cardId": a.Meta.CardID, "createdAt": a.UploadedAt, "isImage": a.IsImage}
}

func (s *Server) apiDownloadAttachment(w http.ResponseWriter, r *http.Request, u *User) {
	id := r.PathValue("id")
	a := new(Attachment)
	if !validID(id) || s.db.Collection("attachments").FindOne(r.Context(), bson.M{"_id": eq(id)}).Decode(a) != nil {
		apiError(w, http.StatusNotFound, "Attachment not found")
		return
	}
	b, err := s.boardFor(r.Context(), a.Meta.BoardID, u)
	if err != nil {
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if !s.assignedMayRead(r, u, b, a, "attachment-api:read") {
		apiError(w, http.StatusForbidden, "You do not have permission to access this attachment")
		return
	}
	data, err := s.readAttachmentBytes(r.Context(), a)
	if err != nil {
		apiError(w, http.StatusNotFound, "Attachment file not found")
		return
	}
	if r.URL.Query().Get("raw") == "1" {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": a.Name}))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "private, no-store")
		_, _ = w.Write(data)
		return
	}
	out := attachmentJSON(a)
	out["success"], out["base64Data"] = true, base64.StdEncoding.EncodeToString(data)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiAttachmentInfo(w http.ResponseWriter, r *http.Request, u *User) {
	if a, b := s.readableAttachment(w, r, u); a != nil {
		if !s.assignedMayRead(r, u, b, a, "attachment-api:read") {
			apiError(w, http.StatusForbidden, "You do not have permission to access this attachment")
			return
		}
		out := attachmentJSON(a)
		out["success"] = true
		writeJSON(w, http.StatusOK, out)
	}
}

func (s *Server) apiDeleteAttachment(w http.ResponseWriter, r *http.Request, u *User) {
	a, b := s.readableAttachment(w, r, u)
	if a == nil {
		return
	}
	var c Card
	_ = s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": a.Meta.CardID, "boardId": b.ID}).Decode(&c)
	if !b.WritableIn(r.Context(), s, u, "write", &c) {
		s.noteAssignedAttachmentWrite(r, u, b.ID, a.Meta.CardID, "attachment-api:delete")
		apiError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if err := s.softDeleteAttachment(r, a, u); err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "attachmentId": a.ID, "message": "Attachment deleted successfully"})
}

// apiListAttachments is WeKan's handleAttachmentList: whoever is on the board
// (board.hasMember) - an assigned-only member too, who gets only the files of
// the cards assigned to them.
func (s *Server) apiListAttachments(w http.ResponseWriter, r *http.Request, u *User) {
	b, err := s.boardFor(r.Context(), r.PathValue("board"), u)
	if err != nil && u.IsAdmin && validID(r.PathValue("board")) {
		var any Board // a site admin lists any board's, as before
		if s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(r.PathValue("board"))}).Decode(&any) == nil {
			b, err = &any, nil
		}
	}
	if err != nil {
		apiError(w, http.StatusForbidden, "You do not have permission to access this board")
		return
	}
	ctx := r.Context()
	filter := bson.M{"meta.boardId": b.ID, "deletedAt": nil}
	location := bson.M{"boardId": eq(b.ID)}
	withoutCard := bson.M{"meta.cardId": nil}
	for _, field := range []string{"swimlane", "list"} {
		if v := r.PathValue(field); v != "" && v != "null" {
			if !validID(v) {
				writeJSON(w, http.StatusOK, map[string]any{"success": true, "attachments": []any{}, "count": 0})
				return
			}
			location[field+"Id"] = eq(v)
			withoutCard["meta."+field+"Id"] = eq(v)
		}
	}
	clauses := bson.A{}
	if cardID := r.PathValue("card"); cardID != "" && cardID != "null" {
		var card Card
		if !validID(cardID) || s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(cardID), "boardId": eq(b.ID)}).Decode(&card) != nil {
			apiError(w, http.StatusNotFound, "Card not found")
			return
		}
		location["_id"] = eq(cardID)
	}
	if len(location) > 1 {
		ids := []string{}
		for _, card := range s.findDocs(ctx, "cards", location) {
			if id, ok := card["_id"].(string); ok {
				ids = append(ids, id)
			}
		}
		match := bson.M{"meta.cardId": bson.M{"$in": ids}}
		if _, scoped := location["_id"]; scoped {
			clauses = append(clauses, match)
		} else {
			clauses = append(clauses, bson.M{"$or": bson.A{match, withoutCard}})
		}
	}
	if !u.IsAdmin && assignedOnlyOn(b, u) {
		ids := []string{}
		for _, c := range s.findDocs(ctx, "cards", bson.M{"boardId": eq(b.ID), "assignees": eq(u.ID)}) {
			if id, ok := c["_id"].(string); ok {
				ids = append(ids, id)
			}
		}
		clauses = append(clauses, bson.M{"meta.cardId": bson.M{"$in": ids}})
	}
	if len(clauses) > 0 {
		filter["$and"] = clauses
	}
	cur, err := s.db.Collection("attachments").Find(r.Context(), filter, options.Find().SetSort(bson.D{{Key: "uploadedAt", Value: 1}}))
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var list []Attachment
	_ = cur.All(r.Context(), &list)
	out := make([]map[string]any, 0, len(list))
	for i := range list {
		out = append(out, attachmentJSON(&list[i]))
	}
	// CollectionFS stored location on the card rather than on the file.
	if cardID, ok := location["_id"]; ok {
		if !u.IsAdmin && assignedOnlyOn(b, u) {
			location["assignees"] = eq(u.ID)
		}
		var card Card
		if s.db.Collection("cards").FindOne(ctx, location).Decode(&card) == nil {
			seen := make(map[string]bool, len(list))
			for _, attachment := range list {
				seen[attachment.ID] = true
			}
			for _, record := range s.findDocs(ctx, "cfs.attachments.filerecord", bson.M{
				"boardId": eq(b.ID), "cardId": cardID, "deletedAt": nil,
			}) {
				id, ok := record["_id"].(string)
				if !ok || seen[id] {
					continue
				}
				rawOriginal, _ := record["original"].(bson.D)
				original := docMap(rawOriginal)
				out = append(out, map[string]any{
					"attachmentId": id, "fileName": original["name"], "fileSize": original["size"],
					"fileType": original["type"], "storageBackend": "gridfs",
					"boardId": b.ID, "cardId": card.ID, "listId": card.ListID, "swimlaneId": card.SwimlaneID,
				})
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "attachments": out, "count": len(out)})
}

// copyCardAttachments is WeKan's Cards.copy for attachments: the source
// card's live attachments copied onto the copy as new files, each recording
// where it came from (meta.copyFrom), and the copy's cover pointed at the copy
// of the source's cover (#5364) - or none, when that one could not be copied,
// so a copy never names another card's attachment as its cover.
func (s *Server) copyCardAttachments(r *http.Request, u *User, from *Board, src *Card, to *Board, dst *Card) {
	ctx := r.Context()
	newOf := map[string]string{}
	for _, a := range s.cardAttachments(r, from, src.ID) {
		f, err := s.openAttachment(ctx, &a)
		if err != nil {
			continue // its bytes are gone: nothing to copy
		}
		copied, err := s.StoreAttachment(r, to, dst, u, a.Name, a.Type, f)
		f.Close()
		if err != nil || copied == nil {
			continue
		}
		newOf[a.ID] = copied.ID
		_, _ = s.db.Collection("attachments").UpdateOne(ctx, bson.M{"_id": eq(copied.ID)}, bson.M{"$set": bson.M{"meta.copyFrom": a.ID}})
	}
	var raw struct {
		CoverID string `bson:"coverId"`
	}
	_ = s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(src.ID)}).Decode(&raw)
	if id, ok := newOf[raw.CoverID]; ok && raw.CoverID != "" {
		_, _ = s.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": eq(dst.ID)}, bson.M{"$set": bson.M{"coverId": id}})
	} else {
		_, _ = s.db.Collection("cards").UpdateOne(ctx, bson.M{"_id": eq(dst.ID)}, bson.M{"$unset": bson.M{"coverId": ""}})
	}
}

// attachmentFileHandle is an attachment's bytes, open: seekable, with a time.
type attachmentFileHandle struct {
	*os.File
	modTime time.Time
	cleanup func()
}

func (h *attachmentFileHandle) Close() error {
	err := h.File.Close()
	if h.cleanup != nil {
		h.cleanup()
	}
	return err
}

// openAttachment opens an attachment's bytes wherever Node.js WeKan keeps
// them (models/lib/fileStoreStrategy.js getFileStrategy): GridFS - the
// "attachments" bucket - when the version says gridfs or names a GridFS file,
// or an imported file; otherwise the attachments directory. A GridFS file is
// copied to a temporary file, at most MaxAttachmentBytes, removed on Close.
func (s *Server) openAttachment(ctx context.Context, a *Attachment) (*attachmentFileHandle, error) {
	o := a.Versions.Original
	if isObjectStorage(o.Storage) {
		return s.openObjectAttachment(ctx, a)
	}
	if a.storageBackend() == "gridfs" {
		return s.openGridFS(ctx, "attachments", o.Meta.GridFsFileID)
	}
	p, err := s.attachmentFile(a)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &attachmentFileHandle{File: f, modTime: st.ModTime()}, nil
}

// openGridFS opens a file of one of WeKan's GridFS buckets ("attachments",
// "avatars") by its hex ObjectId.
func (s *Server) openGridFS(ctx context.Context, bucketName, hexID string) (*attachmentFileHandle, error) {
	oid, err := bson.ObjectIDFromHex(hexID)
	if err != nil {
		return nil, os.ErrNotExist
	}
	bucket := s.db.GridFSBucket(options.GridFSBucket().SetName(bucketName))
	stream, err := bucket.OpenDownloadStream(ctx, oid)
	if err != nil {
		return nil, os.ErrNotExist
	}
	defer stream.Close()
	if stream.GetFile().Length > MaxAttachmentBytes {
		return nil, errors.New("the attachment is larger than an attachment may be")
	}
	tmp, err := os.CreateTemp("", "weddy-gridfs-*")
	if err != nil {
		return nil, err
	}
	remove := func() { _ = os.Remove(tmp.Name()) }
	if _, err := io.Copy(tmp, io.LimitReader(stream, MaxAttachmentBytes+1)); err != nil {
		tmp.Close()
		remove()
		return nil, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		tmp.Close()
		remove()
		return nil, err
	}
	return &attachmentFileHandle{File: tmp, modTime: stream.GetFile().UploadDate, cleanup: remove}, nil
}

// readAttachmentBytes is the whole of an attachment, wherever it is kept.
func (s *Server) readAttachmentBytes(ctx context.Context, a *Attachment) ([]byte, error) {
	f, err := s.openAttachment(ctx, a)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// downloadableAttachment is every check of the attachment route - signed in,
// a reader of its board - shared by the original and its thumbnail, so a
// thumbnail is readable exactly when the original is; nil once answered.
func (s *Server) downloadableAttachment(w http.ResponseWriter, r *http.Request) *Attachment {
	// CacheBleed (GHSA-w3qg-pf27-g68r): whatever the answer, it depends on who
	// asks, and no shared cache may give it to somebody else.
	w.Header().Set("Vary", "Cookie, Authorization, X-Auth-Token")
	a, err := s.attachment(r, r.PathValue("id"))
	if err != nil {
		http.Error(w, "Attachment not found", http.StatusNotFound)
		return nil
	}
	u := s.currentUser(r)
	if u == nil {
		// As WeKan's universal file server: a public board's attachment is
		// read by anybody; any other refuses a caller who is not signed in.
		var b Board
		if s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(a.Meta.BoardID)}).Decode(&b) == nil && b.Permission == "public" {
			return a
		}
		http.Error(w, "Forbidden", http.StatusForbidden)
		return nil
	}
	b, err := s.boardFor(r.Context(), a.Meta.BoardID, u)
	if err != nil {
		http.Error(w, "Attachment not found", http.StatusNotFound)
		return nil
	}
	// AssignedBleed (GHSA-3cgr-47wm-9cc9): an assigned-only member gets only
	// their own cards' files - the file, its thumbnail and its zip entries.
	if !s.assignedMayRead(r, u, b, a, "file-server:cdn") {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return nil
	}
	return a
}

// noteAssignedAttachmentWrite is assignedOnlyAttachments.js
// mayWriteCardAttachment's record: when an assigned-only member was refused
// a change to an attachment of a card that is not assigned to them, the
// attempt goes to Admin Panel -> Problems as UnassignedAttachBleed (medium:
// it never disables the account). Any other refusal is not this one.
func (s *Server) noteAssignedAttachmentWrite(r *http.Request, u *User, boardID, cardID, source string) {
	defer func() { _ = recover() }() // logging must never break the guard
	var b Board
	if u == nil || !validID(boardID) || s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(boardID)}).Decode(&b) != nil {
		return
	}
	m := b.member(u.ID)
	if m == nil || !m.AssignedOnly() || u.IsAdmin {
		return
	}
	var c Card
	if validID(cardID) && s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(cardID), "boardId": eq(b.ID)}).Decode(&c) == nil &&
		slices.Contains(c.Assignees, u.ID) {
		return
	}
	s.recordSecurity(r, securityEvent{Key: "authz.assigned-attachment-write", Action: "blocked", Source: source, UserID: u.ID,
		Detail: "Assigned-only member tried to change an attachment of a card not assigned to them."})
}

// methodAttachmentDelete is WeKan's api.attachment.delete, the DDP twin of
// DELETE /api/attachment/delete/{id}: a soft delete by whoever may change
// the attachment's card - an assigned-only member only on a card assigned
// to them, the refusal recorded as UnassignedAttachBleed.
func (s *Server) methodAttachmentDelete(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	id, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	a, err := s.attachment(r, id)
	if err != nil || a == nil {
		return nil, &methodError{"attachment-not-found", "Attachment not found"}
	}
	var b Board
	if !validID(a.Meta.BoardID) || s.db.Collection("boards").FindOne(r.Context(), bson.M{"_id": eq(a.Meta.BoardID)}).Decode(&b) != nil {
		return nil, &methodError{"not-authorized", "You do not have permission to delete this attachment"}
	}
	var c Card
	_ = s.db.Collection("cards").FindOne(r.Context(), bson.M{"_id": eq(a.Meta.CardID), "boardId": eq(b.ID)}).Decode(&c)
	if !b.WritableIn(r.Context(), s, u, "write", &c) {
		s.noteAssignedAttachmentWrite(r, u, b.ID, a.Meta.CardID, "attachment-method:delete")
		return nil, &methodError{"not-authorized", "You do not have permission to delete this attachment"}
	}
	if err := s.softDeleteAttachment(r, a, u); err != nil {
		return nil, &methodError{"delete-error", err.Error()}
	}
	s.hub.publish(b.ID, "board-changed")
	return map[string]any{"success": true, "attachmentId": a.ID, "fileName": a.Name, "message": "Attachment deleted successfully"}, nil
}

// serveSVG answers an SVG attachment sanitized, or false when it is not one
// that can be shown (then it is downloaded as before).
func (s *Server) serveSVG(w http.ResponseWriter, r *http.Request, a *Attachment, f *attachmentFileHandle) bool {
	raw, err := io.ReadAll(io.LimitReader(f, maxSVGBytes+1))
	if err != nil {
		return false
	}
	clean, changed, removed, err := sanitizeSVG(raw)
	if err != nil {
		if _, serr := f.Seek(0, io.SeekStart); serr != nil {
			http.Error(w, "Attachment not found", http.StatusNotFound)
			return true
		}
		return false
	}
	if changed {
		// What was taken out is in Admin Panel -> Problems, as WeKan's
		// logContentSanitized records it: by who uploaded the file.
		func() {
			defer func() { _ = recover() }() // logging must never break serving
			s.recordSecurity(r, securityEvent{Key: "file.content", Action: "sanitized", Source: "fileView", UserID: a.UserID,
				Detail: "removed active content from file content \"" + a.Name + "\": " + removed})
		}()
	}
	h := w.Header()
	h.Set("Content-Type", "image/svg+xml")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; sandbox")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "private, no-cache")
	if r.URL.Query().Get("download") == "true" {
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": a.Name}))
	} else {
		h.Set("Content-Disposition", "inline")
	}
	http.ServeContent(w, r, "", f.modTime, bytes.NewReader(clean))
	return true
}

// attachmentURL is getAttachmentUrl: the attachment's own address here.
func attachmentURL(id string) string { return "/cdn/storage/attachments/" + id }

func (s *Server) openedCardCoverURL(ctx context.Context, board *Board, viewer *User, card *Card, linkedID string) string {
	if card.Type == "cardType-linkedCard" {
		if !validID(linkedID) {
			return ""
		}
		var source Card
		if s.db.Collection("cards").FindOne(ctx, bson.M{"_id": eq(linkedID), "deletedAt": nil, "archived": bson.M{"$ne": true}}).Decode(&source) != nil {
			return ""
		}
		sourceBoard, err := s.boardFor(ctx, source.BoardID, viewer)
		if err != nil || sourceBoard.Archived {
			return ""
		}
		board, card = sourceBoard, &source
	}
	if (card.Type != "" && card.Type != "cardType-card") || !validID(card.CoverID) {
		return ""
	}
	if viewer != nil && !viewer.IsAdmin && assignedOnlyOn(board, viewer) && !slices.Contains(card.Assignees, viewer.ID) {
		return ""
	}
	var attachment Attachment
	selector := bson.M{"_id": eq(card.CoverID), "meta.boardId": eq(board.ID), "meta.cardId": eq(card.ID), "deletedAt": nil}
	if s.db.Collection("attachments").FindOne(ctx, selector).Decode(&attachment) != nil {
		return ""
	}
	return openedCoverImageURL(attachment)
}

func openedCoverImageURL(attachment Attachment) string {
	if attachment.PreviewKind() != "image" || !validID(attachment.ID) {
		return ""
	}
	if attachment.Thumbnail() {
		return attachmentURL(attachment.ID) + "/thumbnail"
	}
	return attachmentURL(attachment.ID)
}

// attachmentCoverPage is attachmentActionsPopup's js-add-cover and
// js-remove-cover: an image of the card as its cover, or none, by whoever
// may change the card.
func (s *Server) attachmentCoverPage(w http.ResponseWriter, r *http.Request, u *User) {
	a, err := s.attachment(r, r.PathValue("id"))
	if err != nil || a.DeletedAt != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if boardID := r.PathValue("board"); boardID != "" && (boardID != a.Meta.BoardID || r.PathValue("card") != a.Meta.CardID) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	b, c, code := s.boardCard(r, u, a.Meta.BoardID, a.Meta.CardID)
	if code != 0 {
		http.Error(w, http.StatusText(code), code)
		return
	}
	if a.PreviewKind() != "image" {
		http.Error(w, "only an image is a cover", http.StatusBadRequest)
		return
	}
	next := a.ID
	if c.CoverID == a.ID {
		next = ""
	}
	filter := bson.M{"_id": eq(c.ID), "boardId": eq(b.ID), "deletedAt": nil}
	if c.CoverID == "" {
		filter["coverId"] = bson.M{"$in": bson.A{nil, ""}}
	} else {
		filter["coverId"] = eq(c.CoverID)
	}
	update := bson.M{"$set": bson.M{"coverId": next}}
	if next == "" {
		update = bson.M{"$unset": bson.M{"coverId": ""}}
	}
	result, err := s.db.Collection("cards").UpdateOne(r.Context(), filter, update)
	if err != nil || result.MatchedCount != 1 {
		http.Error(w, "could not set the cover", http.StatusConflict)
		return
	}
	row := historyChange{BoardID: b.ID, CardID: c.ID, ListID: c.ListID, SwimlaneID: c.SwimlaneID}
	row.EntityType, row.EntityID, row.Group, row.ChangeType, row.UserID = "card", c.ID, "attachments", "edited", u.ID
	row.PreviousContent = historyContent("coverId", c.CoverID, true)
	row.NewContent = historyContent("coverId", next, true)
	s.recordHistory(r.Context(), row)
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	http.Redirect(w, r, "/b/"+b.ID+"/"+b.Slug+"/"+c.ID, http.StatusSeeOther)
}

// attachmentBackgroundPage is js-add-background-image and
// js-remove-background-image: an image of the board as its background, or
// none, by a board admin. Only an attachment's own address is ever stored,
// so the board's style can name nothing else.
func (s *Server) attachmentBackgroundPage(w http.ResponseWriter, r *http.Request, u *User) {
	a, err := s.attachment(r, r.PathValue("id"))
	if err != nil || a.DeletedAt != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if boardID := r.PathValue("board"); boardID != "" && (boardID != a.Meta.BoardID || r.PathValue("card") != a.Meta.CardID) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	b, err2 := s.boardFor(r.Context(), a.Meta.BoardID, u)
	if err2 != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !b.AdminOf(u.ID) {
		http.Error(w, "only a board admin sets the background", http.StatusForbidden)
		return
	}
	if a.PreviewKind() != "image" {
		http.Error(w, "only an image is a background", http.StatusBadRequest)
		return
	}
	next := attachmentURL(a.ID)
	nextID := a.ID
	if b.BackgroundImageURL == next {
		next, nextID = "", ""
	}
	filter := bson.M{"_id": eq(b.ID)}
	if b.BackgroundImageURL == "" {
		filter["backgroundImageURL"] = bson.M{"$in": bson.A{nil, ""}}
	} else {
		filter["backgroundImageURL"] = eq(b.BackgroundImageURL)
	}
	result, err := s.db.Collection("boards").UpdateOne(r.Context(), filter,
		bson.M{"$set": bson.M{"backgroundImageURL": next, "backgroundImageId": nextID}})
	if err != nil || result.MatchedCount != 1 {
		http.Error(w, "could not set the background", http.StatusConflict)
		return
	}
	s.recordHistory(r.Context(), historyChange{BoardID: b.ID, EntityType: "board", EntityID: b.ID,
		Group: "attachments", ChangeType: "edited", UserID: u.ID,
		PreviousContent: historyContent("backgroundImageURL", b.BackgroundImageURL, true),
		NewContent:      historyContent("backgroundImageURL", next, true)})
	s.hub.publishFrom(b.ID, "board-changed", r.Header.Get("X-Weddy-Page"))
	to := "/b/" + b.ID + "/" + b.Slug
	if validID(a.Meta.CardID) {
		to += "/" + a.Meta.CardID
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// BackgroundStyle is the board's background image as a style, only ever one
// of its own attachments' addresses.
func (b Board) BackgroundStyle() string {
	if !strings.HasPrefix(b.BackgroundImageURL, "/cdn/storage/attachments/") || !validID(strings.TrimPrefix(b.BackgroundImageURL, "/cdn/storage/attachments/")) {
		return ""
	}
	return "background-image: url(" + b.BackgroundImageURL + "); background-size: cover;"
}

// moveToDefaultStorage moves an upload to its configured backend. The local
// copy remains readable until both the destination and its metadata are saved.
func (s *Server) moveToDefaultStorage(ctx context.Context, doc bson.M, path string) {
	var settings bson.M
	if s.db.Collection("attachmentStorageSettings").FindOne(ctx, bson.M{}).Decode(&settings) != nil {
		return
	}
	provider := docString(settings, "defaultStorage")
	if isObjectStorage(provider) {
		if nestedField(settings, "storageConfig", provider, "enabled") == true &&
			nestedField(settings, "storageConfig", provider, "write") == true &&
			nestedField(settings, "storageConfig", provider, "read") == true {
			s.moveToObjectStorage(ctx, doc, path, provider)
		}
		return
	}
	if provider != "gridfs" || nestedField(settings, "storageConfig", "gridfs", "enabled") == false ||
		nestedField(settings, "storageConfig", "gridfs", "write") == false {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	meta := bson.M{}
	if m := asM(doc["meta"]); len(m) > 0 { // stored: decoded as bson.D
		for k, v := range m {
			meta[k] = v
		}
	}
	meta["versionName"], meta["fileId"] = "original", doc["_id"]
	name, _ := doc["name"].(string)
	bucket := s.db.GridFSBucket(options.GridFSBucket().SetName("attachments"))
	up, err := bucket.OpenUploadStream(ctx, name, options.GridFSUpload().SetMetadata(meta))
	if err != nil {
		return
	}
	if _, err := io.Copy(up, f); err != nil {
		_ = up.Abort()
		return
	}
	if err := up.Close(); err != nil {
		return
	}
	id, ok := up.FileID.(bson.ObjectID)
	if !ok {
		return
	}
	if _, err := s.db.Collection("attachments").UpdateOne(ctx, bson.M{"_id": eq(docString(doc, "_id"))}, bson.M{"$set": bson.M{
		"versions.original.storage": "gridfs", "versions.original.meta.gridFsFileId": id.Hex()}}); err != nil {
		_ = bucket.Delete(ctx, id)
		return
	}
	_ = f.Close()
	_ = os.Remove(path)
}

// methodSearchDocumentText is WeKan's searchAttachmentDocumentText(boardId,
// query) (server/routes/universalFileServer.js): the board's documents whose
// extracted text (documentPreviews) has the words - white space as one, at
// least two and at most 200 characters - with a snippet around them, at most
// 50; of an assigned-only member's own cards only (AssignedBleed,
// GHSA-3cgr-47wm-9cc9), and nobody's but a reader's of the board. Ordinary
// use, so nothing is recorded.
func (s *Server) methodSearchDocumentText(r *http.Request, u *User, args []json.RawMessage) (any, error) {
	boardID, err := stringArg(args, 0)
	if err != nil {
		return nil, err
	}
	query, err := stringArg(args, 1)
	if err != nil {
		return nil, err
	}
	needle := strings.Join(strings.Fields(query), " ")
	if runes := []rune(needle); len(runes) > 200 {
		needle = string(runes[:200])
	}
	out := []map[string]any{}
	if utf8.RuneCountInString(needle) < 2 {
		return out, nil
	}
	b, err := s.boardFor(r.Context(), boardID, u)
	if err != nil {
		return nil, &methodError{"not-authorized", "not-authorized"}
	}
	filter := bson.M{"boardId": eq(b.ID), "searchText": bson.M{"$regex": queryText(regexp.QuoteMeta(needle)), "$options": "i"}}
	if !u.IsAdmin && assignedOnlyOn(b, u) {
		ids := []string{}
		for _, c := range s.findDocs(r.Context(), "cards", bson.M{"boardId": eq(b.ID), "assignees": eq(u.ID)}) {
			if id, ok := c["_id"].(string); ok {
				ids = append(ids, id)
			}
		}
		filter["cardId"] = bson.M{"$in": ids}
	}
	for _, row := range s.findDocs(r.Context(), "documentPreviews", filter, options.Find().SetLimit(50)) {
		text, _ := row["searchText"].(string)
		at := strings.Index(strings.ToLower(text), strings.ToLower(needle))
		from := max(0, at-80)
		end := min(len(text), from+240)
		out = append(out, map[string]any{"attachmentId": row["attachmentId"], "cardId": row["cardId"], "snippet": text[from:end]})
	}
	return out, nil
}

func attachmentNameHistoryRow(row map[string]any) bool {
	return row["entityType"] == "attachment" && row["group"] == "attachments" && historyViewContent(row)["field"] == "name"
}

func (s *Server) replayAttachmentName(ctx context.Context, u *User, row map[string]any, direction string) (bool, error) {
	boardID, cardID, id := docString(row, "boardId"), docString(row, "cardId"), docString(row, "entityId")
	var c Card
	if !validID(id) || !validID(cardID) || s.db.Collection("cards").FindOne(ctx, bson.M{
		"_id": eq(cardID), "boardId": eq(boardID), "deletedAt": nil, "archived": bson.M{"$ne": true},
	}).Decode(&c) != nil {
		return false, nil
	}
	board, err := s.boardFor(ctx, boardID, u)
	if err != nil || board.Archived || !board.WritableIn(ctx, s, u, "write", &c) {
		return false, &methodError{"not-authorized", "You cannot rename this attachment."}
	}
	target, _ := row["newContent"].(map[string]any)
	expected, _ := row["previousContent"].(map[string]any)
	if direction == "undo" {
		target, expected = expected, target
	} else if direction == "restore" && target == nil {
		target = expected
	}
	name, ok := target["value"].(string)
	if target["field"] != "name" || !ok || !validAttachmentName(name) {
		return false, nil
	}
	filter := attachmentNameFilter(id, boardID, cardID)
	files := s.db.Collection("attachments")
	var a Attachment
	if files.FindOne(ctx, filter).Decode(&a) != nil {
		return false, nil
	}
	if direction != "restore" && (expected["field"] != "name" || expected["value"] != a.Name) {
		return false, &methodError{"history-conflict", "Attachment name changed after this history entry."}
	}
	filter["name"] = eq(a.Name)
	result, err := files.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"name": name}})
	if err != nil {
		return false, err
	}
	if result.MatchedCount != 1 {
		return false, &methodError{"history-conflict", "Attachment name changed during replay."}
	}
	s.hub.publish(boardID, "board-changed")
	return true, nil
}
