package objectstore

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// LocalStore provides explicit local-filesystem object storage for development mode only.
type LocalStore struct {
	rootDir string
}

// NewLocalStore creates a local development object store rooted at rootDir.
func NewLocalStore(rootDir string) (*LocalStore, error) {
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0700); err != nil {
		return nil, err
	}
	return &LocalStore{rootDir: abs}, nil
}

func (l *LocalStore) pathForKey(key string) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	target := filepath.Join(l.rootDir, filepath.FromSlash(key))
	rel, err := filepath.Rel(l.rootDir, target)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", ErrInvalidKey
	}
	return target, nil
}

func (l *LocalStore) Put(ctx context.Context, key string, r io.Reader, size int64, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if size <= 0 {
		return fmt.Errorf("invalid object size %d", size)
	}
	if size > MaxObjectSizeBytes {
		return ErrTooLarge
	}
	target, err := l.pathForKey(key)
	if err != nil {
		return err
	}
	if _, err := os.Stat(target); err == nil {
		return ErrAlreadyExists
	}
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(target), ".upload-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	written, err := io.Copy(tmp, io.LimitReader(r, size+1))
	if err != nil {
		return err
	}
	if written != size {
		return fmt.Errorf("upload size mismatch: wrote %d, expected %d", written, size)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Link(tmpPath, target); err != nil {
		if os.IsExist(err) {
			return ErrAlreadyExists
		}
		return err
	}
	_ = os.Remove(tmpPath)
	cleanup = false
	return nil
}

func (l *LocalStore) Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, ObjectInfo{}, err
	}
	target, err := l.pathForKey(key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	st, err := os.Stat(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ObjectInfo{}, ErrNotFound
		}
		return nil, ObjectInfo{}, err
	}
	f, err := os.Open(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ObjectInfo{}, ErrNotFound
		}
		return nil, ObjectInfo{}, err
	}
	return f, ObjectInfo{
		Key:         key,
		SizeBytes:   st.Size(),
		ContentType: contentTypeForKey(key),
	}, nil
}

func (l *LocalStore) Head(ctx context.Context, key string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	target, err := l.pathForKey(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	st, err := os.Stat(target)
	if err != nil {
		if os.IsNotExist(err) {
			return ObjectInfo{}, ErrNotFound
		}
		return ObjectInfo{}, err
	}
	return ObjectInfo{
		Key:         key,
		SizeBytes:   st.Size(),
		ContentType: contentTypeForKey(key),
	}, nil
}

func (l *LocalStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target, err := l.pathForKey(key)
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (l *LocalStore) List(ctx context.Context, prefix string, limit, offset int) ([]ListEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	cleanPrefix := strings.Trim(strings.TrimSpace(prefix), "/")
	targetDir := l.rootDir
	if cleanPrefix != "" {
		targetDir = filepath.Join(l.rootDir, filepath.FromSlash(cleanPrefix))
	}
	dirEntries, err := os.ReadDir(targetDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	matched := make([]ListEntry, 0, len(dirEntries))
	for _, d := range dirEntries {
		if strings.HasPrefix(d.Name(), ".upload-") {
			continue
		}
		key := d.Name()
		if cleanPrefix != "" {
			key = cleanPrefix + "/" + d.Name()
		}
		if d.IsDir() {
			matched = append(matched, ListEntry{Key: key, IsFolder: true})
			continue
		}
		info, err := d.Info()
		if err != nil {
			return nil, err
		}
		matched = append(matched, ListEntry{
			Key:         key,
			IsFolder:    false,
			SizeBytes:   info.Size(),
			ContentType: contentTypeForKey(key),
		})
	}
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].Key < matched[j].Key
	})
	if offset >= len(matched) {
		return nil, nil
	}
	end := offset + limit
	if end > len(matched) {
		end = len(matched)
	}
	return matched[offset:end], nil
}

func contentTypeForKey(key string) string {
	if strings.HasSuffix(key, ".pdf") {
		return "application/pdf"
	}
	return "application/octet-stream"
}
