package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var attachmentRemoteName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_-]*$`)

func isObjectStorage(provider string) bool {
	switch provider {
	case "s3", "azure", "gcs", "webdav":
		return true
	}
	return false
}

func (a *Attachment) storageBackend() string {
	original := a.Versions.Original
	if isObjectStorage(original.Storage) {
		return original.Storage
	}
	if original.Storage == "gridfs" || original.Meta.GridFsFileID != "" {
		return "gridfs"
	}
	return "fs"
}

func objectAttachmentSource(a *Attachment, config string) string {
	original := a.Versions.Original
	if !isObjectStorage(original.Storage) {
		return ""
	}
	key := original.Path
	if key == "" {
		switch original.Storage {
		case "s3":
			key = original.Meta.S3FileID
		case "azure":
			key = original.Meta.AzureFileID
		case "gcs":
			key = original.Meta.GCSFileID
		case "webdav":
			key = original.Meta.WebDAVFileID
		}
	}
	if len(key) > 1024 || strings.ContainsAny(key, "\\:") || strings.ContainsFunc(key, unicode.IsControl) {
		return ""
	}
	for _, segment := range strings.Split(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return ""
		}
	}
	var remotes map[string]string
	if json.Unmarshal([]byte(config), &remotes) != nil {
		return ""
	}
	remote := remotes[original.Storage]
	name, prefix, ok := strings.Cut(remote, ":")
	if !ok || !attachmentRemoteName.MatchString(name) {
		return ""
	}
	if prefix != "" {
		key = strings.TrimSuffix(prefix, "/") + "/" + key
	}
	return name + ":" + key
}

// A site's remotes are selected from its server's data directory, independent
// of the request host and of which entry point opened the attachment.
func (s *Server) attachmentObjectRemotes() string {
	if s.FilesDir != "" {
		path := filepath.Join(s.FilesDir, "attachment-object-remotes.json")
		config, err := os.ReadFile(path)
		if err == nil {
			return string(config)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return ""
		}
	}
	if s.Tenant {
		return ""
	}
	return os.Getenv("WEDDY_ATTACHMENT_OBJECT_REMOTES")
}

func (s *Server) openObjectAttachment(ctx context.Context, a *Attachment) (*attachmentFileHandle, error) {
	source := objectAttachmentSource(a, s.attachmentObjectRemotes())
	if source == "" {
		return nil, os.ErrNotExist
	}
	tmp, err := os.CreateTemp("", "weddy-object-*")
	if err != nil {
		return nil, err
	}
	handle := &attachmentFileHandle{File: tmp, modTime: a.UploadedAt, cleanup: func() { _ = os.Remove(tmp.Name()) }}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "rclone", "cat", "--retries", "1", "--count", "104857601", "--", source)
	stream, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		handle.Close()
		return nil, err
	}
	size, err := io.Copy(tmp, io.LimitReader(stream, MaxAttachmentBytes+1))
	if err != nil || size > MaxAttachmentBytes {
		cancel()
	}
	waitErr := cmd.Wait()
	if size > MaxAttachmentBytes {
		err = errors.New("the attachment is larger than an attachment may be")
	}
	if err == nil {
		err = waitErr
	}
	if err == nil {
		_, err = tmp.Seek(0, io.SeekStart)
	}
	if err != nil {
		handle.Close()
		return nil, err
	}
	return handle, nil
}

func (s *Server) moveToObjectStorage(ctx context.Context, doc bson.M, path, provider string) {
	id := docString(doc, "_id")
	var a Attachment
	a.Versions.Original.Storage = provider
	a.Versions.Original.Path = id + "-original"
	destination := objectAttachmentSource(&a, s.attachmentObjectRemotes())
	if destination == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	if err := exec.CommandContext(ctx, "rclone", "copyto", "--no-traverse", "--retries", "1",
		"--", path, destination).Run(); err != nil {
		return
	}
	key := a.Versions.Original.Path
	result, err := s.db.Collection("attachments").UpdateOne(ctx,
		bson.M{"_id": eq(id), "versions.original.storage": "fs", "versions.original.path": path},
		bson.M{"$set": bson.M{
			"versions.original.storage":                     provider,
			"versions.original.path":                        key,
			"versions.original.meta." + provider + "FileId": key,
		}})
	if err == nil && result.MatchedCount == 1 {
		_ = os.Remove(path)
	}
}
