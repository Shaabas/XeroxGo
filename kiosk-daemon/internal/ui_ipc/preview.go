package ui_ipc

import (
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
)

// FilePreviewSink atomically writes a 1920x1080 RGBA image to pngPath via a temporary file.
func FilePreviewSink(pngPath string) Sink {
	return func(img *image.RGBA) error {
		if strings.TrimSpace(pngPath) == "" {
			return fmt.Errorf("pngPath cannot be empty")
		}
		if img == nil {
			return fmt.Errorf("image cannot be nil")
		}

		dir := filepath.Dir(pngPath)
		dirStat, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("destination directory does not exist: %w", err)
		}
		if !dirStat.IsDir() {
			return fmt.Errorf("destination parent path is not a directory")
		}

		tmpFile, err := os.CreateTemp(dir, "preview_*.png.tmp")
		if err != nil {
			return fmt.Errorf("failed to create temporary preview file: %w", err)
		}
		tmpName := tmpFile.Name()

		cleanup := true
		defer func() {
			if cleanup {
				_ = tmpFile.Close()
				_ = os.Remove(tmpName)
			}
		}()

		if err := png.Encode(tmpFile, img); err != nil {
			return fmt.Errorf("failed to encode PNG: %w", err)
		}

		if err := tmpFile.Sync(); err != nil {
			return fmt.Errorf("failed to sync temp file: %w", err)
		}
		if err := tmpFile.Close(); err != nil {
			return fmt.Errorf("failed to close temp file: %w", err)
		}

		if err := os.Rename(tmpName, pngPath); err != nil {
			return fmt.Errorf("failed to atomically rename preview file: %w", err)
		}

		cleanup = false
		return nil
	}
}
