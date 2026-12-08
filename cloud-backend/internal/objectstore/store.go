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

	// DefaultAssetsBucket is the default Supabase Storage bucket name for advertisement artwork.
	DefaultAssetsBucket = "xeroxgo-assets"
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

// ResolveAssetsConfigFromEnv resolves and validates the advertisement assets bucket configuration.
func ResolveAssetsConfigFromEnv(devMode bool) (Config, error) {
	cfg, err := ResolveConfig(
		os.Getenv("XEROXGO_STORAGE_URL"),
		os.Getenv("XEROXGO_STORAGE_SECRET_KEY"),
		firstNonEmptyBucket(os.Getenv("XEROXGO_STORAGE_ASSETS_BUCKET"), DefaultAssetsBucket),
		devMode,
	)
	if err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ResolveDualBucketConfigsFromEnv resolves both document and asset bucket configurations and
// enforces that they use distinct bucket names.
func ResolveDualBucketConfigsFromEnv(devMode bool) (Config, Config, error) {
	docsCfg, err := ResolveConfigFromEnv(devMode)
	if err != nil {
		return Config{}, Config{}, err
	}
	assetsCfg, err := ResolveAssetsConfigFromEnv(devMode)
	if err != nil {
		return Config{}, Config{}, err
	}
	if strings.EqualFold(docsCfg.Bucket, assetsCfg.Bucket) {
		return Config{}, Config{}, errors.New("XEROXGO_STORAGE_DOCUMENTS_BUCKET and XEROXGO_STORAGE_ASSETS_BUCKET must be distinct")
	}
	return docsCfg, assetsCfg, nil
}

func firstNonEmptyBucket(v, def string) string {
	if t := strings.TrimSpace(v); t != "" {
		return t
	}
	return def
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
	case "ads":
		// ads/{32-character-lowercase-hex-id}.{png|jpg|webp}
		if len(parts) != 2 || !IsValidAdImageFilename(parts[1]) {
			return ErrInvalidKey
		}
		return nil
	case "drafts":
		// drafts/{draft_id}/{document_id}/{attempt_id}/source
		if len(parts) != 5 || parts[4] != "source" {
			return ErrInvalidKey
		}
		return nil
	default:
		return ErrInvalidKey
	}
}

// IsDocumentKey reports whether key is a valid customer document, conversion, or draft source key.
func IsDocumentKey(key string) bool {
	if err := ValidateKey(key); err != nil {
		return false
	}
	return strings.HasPrefix(key, "orders/") || strings.HasPrefix(key, "conversions/") || strings.HasPrefix(key, "drafts/")
}

// IsAssetKey reports whether key is a valid advertisement asset key.
func IsAssetKey(key string) bool {
	if err := ValidateKey(key); err != nil {
		return false
	}
	return strings.HasPrefix(key, "ads/")
}

// IsValidAdImageFilename reports whether name matches {32-lowercase-hex}.{png|jpg|webp}.
func IsValidAdImageFilename(name string) bool {
	dot := strings.IndexByte(name, '.')
	if dot != 32 {
		return false
	}
	idPart := name[:dot]
	ext := name[dot:]
	if ext != ".png" && ext != ".jpg" && ext != ".webp" {
		return false
	}
	for i := 0; i < len(idPart); i++ {
		c := idPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// AdImageObjectKey returns the canonical immutable object key for an advertisement image.
func AdImageObjectKey(filename string) (string, error) {
	filename = strings.TrimSpace(filename)
	if !IsValidAdImageFilename(filename) {
		return "", ErrInvalidKey
	}
	return "ads/" + filename, nil
}

// ParseAdImageURL validates a canonical advertisement image URL (/api/ads/images/{filename})
// and returns its filename and object key.
func ParseAdImageURL(rawURL string) (filename, objectKey string, ok bool) {
	const prefix = "/api/ads/images/"
	if !strings.HasPrefix(rawURL, prefix) {
		return "", "", false
	}
	filename = strings.TrimPrefix(rawURL, prefix)
	if !IsValidAdImageFilename(filename) {
		return "", "", false
	}
	return filename, "ads/" + filename, true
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

// DraftSourceObjectKey returns the canonical immutable attempt-specific object key for an independent draft upload.
func DraftSourceObjectKey(draftID, documentID, attemptID string) (string, error) {
	key := fmt.Sprintf("drafts/%s/%s/%s/source", strings.TrimSpace(draftID), strings.TrimSpace(documentID), strings.TrimSpace(attemptID))
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	return key, nil
}
