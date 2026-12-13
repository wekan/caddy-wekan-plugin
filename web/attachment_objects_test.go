package web

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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
