package objectstore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

type fakeObject struct {
	data        []byte
	contentType string
}

// FakeStore is an in-memory object store with deterministic failure-injection hooks for tests.
type FakeStore struct {
	mu      sync.Mutex
	objects map[string]fakeObject

	// Optional hooks invoked without holding mu so tests can inject delays,
	// simulate delayed PUT completion, or return deterministic errors.
	OnPut    func(ctx context.Context, key string, data []byte, contentType string) error
	OnGet    func(ctx context.Context, key string) error
	OnHead   func(ctx context.Context, key string) error
	OnDelete func(ctx context.Context, key string) error
	OnList   func(ctx context.Context, prefix string) error
}

func NewFakeStore() *FakeStore {
	return &FakeStore{
		objects: make(map[string]fakeObject),
	}
}

func (f *FakeStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateKey(key); err != nil {
		return err
	}
	if size <= 0 {
		return fmt.Errorf("invalid object size %d", size)
	}
	if size > MaxObjectSizeBytes {
		return ErrTooLarge
	}

	data, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("upload size mismatch: got %d, expected %d", len(data), size)
	}

	if f.OnPut != nil {
		if err := f.OnPut(ctx, key, data, contentType); err != nil {
			return err
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.objects[key]; exists {
		return ErrAlreadyExists
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	f.objects[key] = fakeObject{data: cp, contentType: contentType}
	return nil
}

// PutDirect writes an object directly (useful for simulating delayed PUT completion after timeout/delete).
func (f *FakeStore) PutDirect(key string, data []byte, contentType string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	f.objects[key] = fakeObject{data: cp, contentType: contentType}
}

func (f *FakeStore) Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, ObjectInfo{}, err
	}
	if err := ValidateKey(key); err != nil {
		return nil, ObjectInfo{}, err
	}
	if f.OnGet != nil {
		if err := f.OnGet(ctx, key); err != nil {
			return nil, ObjectInfo{}, err
		}
	}

	f.mu.Lock()
	obj, ok := f.objects[key]
	f.mu.Unlock()
	if !ok {
		return nil, ObjectInfo{}, ErrNotFound
	}
	cp := make([]byte, len(obj.data))
	copy(cp, obj.data)
	return io.NopCloser(bytes.NewReader(cp)), ObjectInfo{
		Key:         key,
		SizeBytes:   int64(len(cp)),
		ContentType: obj.contentType,
	}, nil
}

func (f *FakeStore) Head(ctx context.Context, key string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	if err := ValidateKey(key); err != nil {
		return ObjectInfo{}, err
	}
	if f.OnHead != nil {
		if err := f.OnHead(ctx, key); err != nil {
			return ObjectInfo{}, err
		}
	}

	f.mu.Lock()
	obj, ok := f.objects[key]
	f.mu.Unlock()
	if !ok {
		return ObjectInfo{}, ErrNotFound
	}
	return ObjectInfo{
		Key:         key,
		SizeBytes:   int64(len(obj.data)),
		ContentType: obj.contentType,
	}, nil
}

func (f *FakeStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateKey(key); err != nil {
		return err
	}
	if f.OnDelete != nil {
		if err := f.OnDelete(ctx, key); err != nil {
			return err
		}
	}

	f.mu.Lock()
	delete(f.objects, key)
	f.mu.Unlock()
	return nil
}

func (f *FakeStore) List(ctx context.Context, prefix string, limit, offset int) ([]ListEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.OnList != nil {
		if err := f.OnList(ctx, prefix); err != nil {
			return nil, err
		}
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	cleanPrefix := strings.Trim(strings.TrimSpace(prefix), "/")
	matchPrefix := ""
	if cleanPrefix != "" {
		matchPrefix = cleanPrefix + "/"
	}

	f.mu.Lock()
	byChild := make(map[string]ListEntry)
	for k, v := range f.objects {
		if matchPrefix != "" && !strings.HasPrefix(k, matchPrefix) {
			continue
		}
		rest := strings.TrimPrefix(k, matchPrefix)
		if rest == "" {
			continue
		}
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			folderKey := matchPrefix + rest[:idx]
			if _, exists := byChild[folderKey]; !exists {
				byChild[folderKey] = ListEntry{Key: folderKey, IsFolder: true}
			}
			continue
		}
		byChild[k] = ListEntry{
			Key:         k,
			IsFolder:    false,
			SizeBytes:   int64(len(v.data)),
			ContentType: v.contentType,
		}
	}
	f.mu.Unlock()

	out := make([]ListEntry, 0, len(byChild))
	for _, entry := range byChild {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Key < out[j].Key
	})
	if offset >= len(out) {
		return nil, nil
	}
	end := offset + limit
	if end > len(out) {
		end = len(out)
	}
	return out[offset:end], nil
}

// CreateSignedUploadToken implements SignedUploadSigner for unit tests.
func (f *FakeStore) CreateSignedUploadToken(ctx context.Context, key string) (SignedUploadGrant, error) {
	if err := ctx.Err(); err != nil {
		return SignedUploadGrant{}, err
	}
	if err := ValidateKey(key); err != nil {
		return SignedUploadGrant{}, err
	}
	return SignedUploadGrant{
		Bucket:         DefaultDocumentsBucket,
		Endpoint:       "https://fake.storage.supabase.co/storage/v1/upload/resumable/sign",
		Token:          "fake_signed_token_for_" + key,
		TokenExpiresAt: time.Now().UTC().Add(2 * time.Hour),
	}, nil
}

// Keys returns all stored object keys sorted lexicographically (test helper).
func (f *FakeStore) Keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := make([]string, 0, len(f.objects))
	for k := range f.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
