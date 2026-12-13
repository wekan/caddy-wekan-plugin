package web

import (
	"context"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestAttachmentObjectSource(t *testing.T) {
	var a Attachment
	a.Versions.Original.Storage = "s3"
	a.Versions.Original.Meta.S3FileID = "legacy/file.txt"
	const config = `{"s3":"archive:bucket/project/"}`
	if got := objectAttachmentSource(&a, config); got != "archive:bucket/project/legacy/file.txt" {
		t.Fatalf("legacy key: %q", got)
	}
	for _, key := range []string{"../file.txt", "/file.txt", "a//b", "a/./b", "b:remote", "a\\b", "a\nb"} {
		a.Versions.Original.Path = key
		if got := objectAttachmentSource(&a, config); got != "" {
			t.Errorf("accepted key %q as %q", key, got)
		}
	}
	a.Versions.Original.Path = "current/file.txt"
	if got := objectAttachmentSource(&a, config); got != "archive:bucket/project/current/file.txt" {
		t.Fatalf("current key: %q", got)
	}
}

func TestReadObjectAttachment(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone is required")
	}
	root := t.TempDir()
	path := filepath.Join(root, "nested", "file.txt")
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("remote bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEDDY_ATTACHMENT_OBJECT_REMOTES", `{"s3":"weddytest:"}`)
	t.Setenv("RCLONE_CONFIG_WEDDYTEST_TYPE", "alias")
	t.Setenv("RCLONE_CONFIG_WEDDYTEST_REMOTE", root)
	var a Attachment
	a.Versions.Original.Storage = "s3"
	a.Versions.Original.Path = "nested/file.txt"
	handle, err := (&Server{}).openAttachment(context.Background(), &a)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	a.Type = "image/png"
	image, extension := (&Server{}).excelAttachmentImage(context.Background(), &a)
	if extension != "png" || string(image) != "remote bytes" {
		t.Fatalf("Excel image from remote: %q, %q", image, extension)
	}
	staged := handle.Name()
	got, err := io.ReadAll(handle)
	if err != nil || string(got) != "remote bytes" {
		t.Fatalf("download: %q, %v", got, err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("temporary file after closing: %v", err)
	}
	a.Versions.Original.Path = "missing.txt"
	if handle, err := (&Server{}).openAttachment(context.Background(), &a); err == nil {
		handle.Close()
		t.Fatal("downloaded missing object")
	}
}

func TestAttachmentObjectSiteRemotes(t *testing.T) {
	t.Setenv("WEDDY_ATTACHMENT_OBJECT_REMOTES", `{"s3":"shared:bucket"}`)
	var a Attachment
	a.Versions.Original.Storage = "s3"
	a.Versions.Original.Path = "file.txt"
	first := &Server{FilesDir: t.TempDir(), Tenant: true}
	second := &Server{FilesDir: t.TempDir(), Tenant: true}
	for site, remote := range map[*Server]string{first: "east:bucket/team", second: "west:bucket/team"} {
		path := filepath.Join(site.FilesDir, "attachment-object-remotes.json")
		if err := os.WriteFile(path, []byte(`{"s3":"`+remote+`"}`), 0600); err != nil {
			t.Fatal(err)
		}
		if got := objectAttachmentSource(&a, site.attachmentObjectRemotes()); got != remote+"/file.txt" {
			t.Errorf("site source: got %q, want %q", got, remote+"/file.txt")
		}
	}
	if err := os.Remove(filepath.Join(second.FilesDir, "attachment-object-remotes.json")); err != nil {
		t.Fatal(err)
	}
	if got := objectAttachmentSource(&a, second.attachmentObjectRemotes()); got != "" {
		t.Errorf("unconfigured tenant source: %q", got)
	}
	if got := objectAttachmentSource(&a, (&Server{}).attachmentObjectRemotes()); got != "shared:bucket/file.txt" {
		t.Errorf("standalone source: %q", got)
	}
}

func TestUploadToObjectStorage(t *testing.T) {
	for _, provider := range []string{"s3", "azure", "gcs", "webdav"} {
		t.Run(provider, func(t *testing.T) { testUploadToObjectStorage(t, provider) })
	}
}

func testUploadToObjectStorage(t *testing.T, provider string) {
	env := "WEDDY_TEST_" + strings.ToUpper(provider) + "_REMOTE"
	remote := os.Getenv(env)
	if remote == "" {
		t.Skipf("%s must name a writable test remote", env)
	}
	w := newTestWeKan(t)
	w.s.FilesDir = t.TempDir()
	t.Setenv("WEDDY_ATTACHMENT_OBJECT_REMOTES", `{"`+provider+`":"`+remote+`"}`)
	ctx := context.Background()
	_, err := w.db.Collection("attachmentStorageSettings").InsertOne(ctx, bson.M{
		"defaultStorage": provider,
		"storageConfig":  bson.M{provider: bson.M{"enabled": true, "write": true, "read": true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	user := w.seedUser(t, "object-uploader", "pw")
	b := &Board{ID: randomID()}
	req := httptest.NewRequest("POST", "/", nil)
	const content = "cloud attachment"
	uploaded, err := w.s.StoreAttachment(req, b, nil, user, "notes.txt", "text/plain", strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if uploaded.storageBackend() != provider || uploaded.Versions.Original.Path != uploaded.ID+"-original" {
		t.Fatalf("upload stayed on filesystem: %+v", uploaded.Versions.Original)
	}
	if _, err := os.Stat(filepath.Join(w.s.attachmentsDir(), uploaded.ID)); !os.IsNotExist(err) {
		t.Fatalf("local copy after upload: %v", err)
	}
	data, err := w.s.readAttachmentBytes(ctx, uploaded)
	if err != nil || string(data) != content {
		t.Fatalf("downloaded %q: %v", data, err)
	}

	t.Setenv("WEDDY_ATTACHMENT_OBJECT_REMOTES", `{"`+provider+`":"missing-test-remote:bucket"}`)
	fallback, err := w.s.StoreAttachment(req, b, nil, user, "fallback.txt", "text/plain", strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if fallback.storageBackend() != "fs" {
		t.Fatalf("failed transfer backend: %q", fallback.storageBackend())
	}
	data, err = w.s.readAttachmentBytes(ctx, fallback)
	if err != nil || string(data) != content {
		t.Fatalf("filesystem fallback returned %q: %v", data, err)
	}
}
