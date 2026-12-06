package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
)

const (
	// MaxObjectSizeBytes is the hard ceiling for any stored customer document or generated output.
	MaxObjectSizeBytes int64 = 50_000_000

	// DefaultDocumentsBucket is the default private Supabase Storage bucket name.
	DefaultDocumentsBucket = "xeroxgo-documents"
)

var (
	ErrNotFound      = errors.New("object not found")
	ErrAlreadyExists = errors.New("object already exists")
	ErrTooLarge      = errors.New("object exceeds maximum size of 50000000 bytes")
	ErrInvalidKey    = errors.New("invalid object key")
	ErrConfigMissing = errors.New("object storage configuration required in production mode")
)

// ObjectInfo describes metadata for a stored object.
type ObjectInfo struct {
	Key         string
	SizeBytes   int64
	ContentType string
}

// ListEntry represents an immediate child entry (folder prefix or object) returned by List.
type ListEntry struct {
	Key         string
	IsFolder    bool
	SizeBytes   int64
	ContentType string
}

// Store is a bucket-scoped object storage abstraction for durable customer documents.
type Store interface {
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error
	Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error)
	Head(ctx context.Context, key string) (ObjectInfo, error)
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix string, limit, offset int) ([]ListEntry, error)
}

// Config holds validated object storage settings.
type Config struct {
	StorageURL string
	SecretKey  string
	Bucket     string
}

// ResolveConfigFromEnv resolves and validates object storage configuration.
// In production (!devMode), XEROXGO_STORAGE_URL (https) and XEROXGO_STORAGE_SECRET_KEY are required.
// In development (devMode), empty storage settings permit explicit local development storage.
func ResolveConfigFromEnv(devMode bool) (Config, error) {
	return ResolveConfig(
		os.Getenv("XEROXGO_STORAGE_URL"),
		os.Getenv("XEROXGO_STORAGE_SECRET_KEY"),
		os.Getenv("XEROXGO_STORAGE_DOCUMENTS_BUCKET"),
		devMode,
	)
}

// ResolveConfig validates explicit storage configuration values.
func ResolveConfig(rawURL, rawSecretKey, rawBucket string, devMode bool) (Config, error) {
	storageURL := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	secretKey := strings.TrimSpace(rawSecretKey)
	bucket := strings.TrimSpace(rawBucket)
	if bucket == "" {
		bucket = DefaultDocumentsBucket
	}

	if storageURL == "" && secretKey == "" {
		if devMode {
			return Config{Bucket: bucket}, nil
		}
		return Config{}, ErrConfigMissing
	}

	if storageURL == "" || secretKey == "" {
		return Config{}, errors.New("both XEROXGO_STORAGE_URL and XEROXGO_STORAGE_SECRET_KEY must be set together")
	}

	if strings.ContainsAny(storageURL, "?#") {
		return Config{}, errors.New("XEROXGO_STORAGE_URL must not contain query or fragment")
	}
	u, err := url.Parse(storageURL)
	if err != nil {
		return Config{}, fmt.Errorf("invalid XEROXGO_STORAGE_URL: %w", err)
	}
	if u.User != nil {
		return Config{}, errors.New("XEROXGO_STORAGE_URL must not contain credentials")
	}
	if u.Host == "" || u.Hostname() == "" {
		return Config{}, errors.New("XEROXGO_STORAGE_URL must have a valid host")
	}
	if !devMode && !strings.EqualFold(u.Scheme, "https") {
		return Config{}, errors.New("XEROXGO_STORAGE_URL must use https in production mode")
	}
	if devMode && !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return Config{}, errors.New("XEROXGO_STORAGE_URL must use http or https")
	}
	if strings.ContainsAny(bucket, "/\\?# ") {
		return Config{}, errors.New("invalid XEROXGO_STORAGE_DOCUMENTS_BUCKET")
	}

	return Config{
		StorageURL: strings.ToLower(u.Scheme) + "://" + u.Host + strings.TrimRight(u.Path, "/"),
		SecretKey:  secretKey,
		Bucket:     bucket,
	}, nil
}

// ValidateKey checks that an object key is safe, normalized, and matches an allowed D2.1 key prefix.
func ValidateKey(key string) error {
	if key == "" || strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") {
		return ErrInvalidKey
	}
	if strings.ContainsAny(key, "\\?#\x00\r\n") {
		return ErrInvalidKey
	}
	parts := strings.Split(key, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return ErrInvalidKey
		}
	}
	switch parts[0] {
	case "orders":
		// orders/{order_id}/{job_id}.pdf
		if len(parts) != 3 || !strings.HasSuffix(parts[2], ".pdf") || len(parts[2]) <= 4 {
			return ErrInvalidKey
		}
		return nil
	case "conversions":
		// conversions/{conversion_id}/source or conversions/{conversion_id}/{attempt_id}.pdf
		if len(parts) != 3 {
			return ErrInvalidKey
		}
		if parts[2] == "source" {
			return nil
		}
		if strings.HasSuffix(parts[2], ".pdf") && len(parts[2]) > 4 {
			return nil
		}
		return ErrInvalidKey
	default:
		return ErrInvalidKey
	}
}

// OrderJobObjectKey returns the canonical immutable object key for a job's printable PDF.
func OrderJobObjectKey(orderID, jobID string) (string, error) {
	key := fmt.Sprintf("orders/%s/%s.pdf", strings.TrimSpace(orderID), strings.TrimSpace(jobID))
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	return key, nil
}

// ConversionSourceObjectKey returns the canonical immutable object key for a conversion source upload.
func ConversionSourceObjectKey(conversionID string) (string, error) {
	key := fmt.Sprintf("conversions/%s/source", strings.TrimSpace(conversionID))
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	return key, nil
}

// ConversionResultObjectKey returns the canonical immutable object key for a conversion attempt output PDF.
func ConversionResultObjectKey(conversionID, attemptID string) (string, error) {
	key := fmt.Sprintf("conversions/%s/%s.pdf", strings.TrimSpace(conversionID), strings.TrimSpace(attemptID))
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	return key, nil
}
