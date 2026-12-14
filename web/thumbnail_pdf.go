package web

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const pdfThumbnailMaxBytes = 16 << 20

func isPDFAttachment(a *Attachment) bool {
	typ := thumbnailMIME(a)
	return typ == "application/pdf" ||
		((typ == "" || typ == "application/octet-stream") && strings.EqualFold(filepath.Ext(a.Name), ".pdf"))
}

func (a Attachment) PDFThumbnail() bool { return isPDFAttachment(&a) }

var pdfThumbnailSlots = make(chan struct{}, 2)

func renderPDFThumbnail(ctx context.Context, input io.Reader) ([]byte, string, error) {
	select {
	case pdfThumbnailSlots <- struct{}{}:
		defer func() { <-pdfThumbnailSlots }()
	default:
		return nil, "", errors.New("PDF preview capacity reached")
	}
	dir, err := os.MkdirTemp("", "weddy-pdf-preview-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)
	source, output := filepath.Join(dir, "source.pdf"), filepath.Join(dir, "preview.png")
	f, err := os.Create(source)
	if err != nil {
		return nil, "", err
	}
	n, writeErr := io.Copy(f, io.LimitReader(input, pdfThumbnailMaxBytes+1))
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return nil, "", err
	}
	if n == 0 || n > pdfThumbnailMaxBytes {
		return nil, "", errors.New("invalid PDF preview input length")
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var command *exec.Cmd
	if executable, err := exec.LookPath("pdftoppm"); err == nil {
		command = exec.CommandContext(ctx, executable, "-q", "-f", "1", "-l", "1", "-singlefile", "-scale-to", "512", "-png",
			source, strings.TrimSuffix(output, ".png"))
	} else if runtime.GOOS == "darwin" {
		command = exec.CommandContext(ctx, "/usr/bin/sips", "-s", "format", "png", "-Z", "512", source, "--out", output)
	} else {
		return nil, "", err
	}
	if err := command.Run(); err != nil {
		return nil, "", err
	}
	image, err := os.Open(output)
	if err != nil {
		return nil, "", err
	}
	defer image.Close()
	return renderThumbnail(image, "", true)
}
