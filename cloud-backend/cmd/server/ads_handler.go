package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	_ "golang.org/x/image/webp"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/pkg/contracts"
)

const (
	maxAdImageBytes       int64 = 5 * 1024 * 1024
	maxAdImageEdgePixels        = 4096
	maxAdImageTotalPixels int64 = 8_000_000
)

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error": message,
	})
}

func writeAdStoreError(w http.ResponseWriter, err error, fallbackPrefix string) {
	switch {
	case errors.Is(err, store.ErrAdValidation),
		errors.Is(err, store.ErrAdArtifactInvalid),
		errors.Is(err, store.ErrAdSystemCardReserved):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrAdNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("%s: %v", fallbackPrefix, err))
	}
}

// handlePublicAds handles GET /api/ads (public endpoint for mobile portal & kiosk boot)
func (app *appServer) handlePublicAds(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	ads, err := app.db.GetActiveAds(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to fetch ads: %v", err))
		return
	}

	if ads == nil {
		ads = []contracts.AdItem{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=10, stale-while-revalidate=60")
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(ads)
}

// handleAdminAds handles CRUD for /api/admin/ads and /api/admin/ads/reorder
func (app *appServer) handleAdminAds(w http.ResponseWriter, r *http.Request) {
	if _, ok := app.requireAdmin(w, r); !ok {
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/api/admin/ads")
	path = strings.TrimPrefix(path, "/")

	switch {
	case path == "" || path == "/":
		if r.Method == http.MethodGet {
			ads, err := app.db.GetAllAds(r.Context())
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to get ads: %v", err))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"ads": ads})
			return
		} else if r.Method == http.MethodPost {
			var ad contracts.AdItem
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&ad); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			if strings.TrimSpace(ad.ID) == "" {
				b := make([]byte, 8)
				_, _ = rand.Read(b)
				ad.ID = "ad-" + hex.EncodeToString(b)
			}

			if err := app.db.SaveAd(r.Context(), ad); err != nil {
				writeAdStoreError(w, err, "failed to save ad")
				return
			}

			if activeAds, err := app.db.GetActiveAds(r.Context()); err == nil && app.hub != nil {
				app.hub.BroadcastSyncAds(r.Context(), activeAds)
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "ad": ad})
			return
		}
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")

	case path == "reorder":
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			Order []string `json:"order"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if err := app.db.ReorderAds(r.Context(), req.Order); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to reorder ads: %v", err))
			return
		}

		if activeAds, err := app.db.GetActiveAds(r.Context()); err == nil && app.hub != nil {
			app.hub.BroadcastSyncAds(r.Context(), activeAds)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})

	default:
		adID := path
		if r.Method == http.MethodPut {
			var ad contracts.AdItem
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&ad); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			ad.ID = adID
			if err := app.db.SaveAd(r.Context(), ad); err != nil {
				writeAdStoreError(w, err, "failed to update ad")
				return
			}

			if activeAds, err := app.db.GetActiveAds(r.Context()); err == nil && app.hub != nil {
				app.hub.BroadcastSyncAds(r.Context(), activeAds)
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "ad": ad})
			return
		} else if r.Method == http.MethodDelete {
			if err := app.db.DeleteAd(r.Context(), adID); err != nil {
				writeAdStoreError(w, err, "failed to delete ad")
				return
			}

			if activeAds, err := app.db.GetActiveAds(r.Context()); err == nil && app.hub != nil {
				app.hub.BroadcastSyncAds(r.Context(), activeAds)
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
			return
		}
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func validateUploadedAdImage(data []byte) (ext string, contentType string, err error) {
	if int64(len(data)) == 0 {
		return "", "", errors.New("empty image file")
	}
	if int64(len(data)) > maxAdImageBytes {
		return "", "", errors.New("file too large (max 5 MB)")
	}

	sniffLen := len(data)
	if sniffLen > 512 {
		sniffLen = 512
	}
	contentType = http.DetectContentType(data[:sniffLen])
	var expectedFormat string
	switch contentType {
	case "image/png":
		ext = ".png"
		expectedFormat = "png"
	case "image/jpeg":
		ext = ".jpg"
		expectedFormat = "jpeg"
	case "image/webp":
		ext = ".webp"
		expectedFormat = "webp"
	default:
		return "", "", errors.New("unsupported image type (allowed: PNG, JPEG, WebP)")
	}

	cfg, cfgFormat, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfgFormat != expectedFormat {
		return "", "", errors.New("malformed or invalid image header")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxAdImageEdgePixels || cfg.Height > maxAdImageEdgePixels {
		return "", "", fmt.Errorf("image dimensions %dx%d exceed maximum %dx%d", cfg.Width, cfg.Height, maxAdImageEdgePixels, maxAdImageEdgePixels)
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxAdImageTotalPixels {
		return "", "", fmt.Errorf("image pixel count %d exceeds maximum %d", int64(cfg.Width)*int64(cfg.Height), maxAdImageTotalPixels)
	}

	if _, decFormat, err := image.Decode(bytes.NewReader(data)); err != nil || decFormat != expectedFormat {
		return "", "", errors.New("malformed or corrupted image payload")
	}

	return ext, contentType, nil
}

// handleAdminUploadImage handles POST /api/admin/upload-image
func (app *appServer) handleAdminUploadImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := app.requireAdmin(w, r); !ok {
		return
	}

	assetsStore, err := app.getAssetsStore()
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "advertisement asset storage unavailable")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAdImageBytes)
	if err := r.ParseMultipartForm(maxAdImageBytes); err != nil {
		writeJSONError(w, http.StatusBadRequest, "file too large (max 5 MB)")
		return
	}

	file, header, err := r.FormFile("image")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing 'image' file in form")
		return
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, maxAdImageBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read uploaded image")
		return
	}
	ext, contentType, err := validateUploadedAdImage(data)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to generate asset id")
		return
	}
	assetID := hex.EncodeToString(idBytes)
	filename := assetID + ext
	objKey, err := objectstore.AdImageObjectKey(filename)
	if err != nil || !objectstore.IsAssetKey(objKey) {
		writeJSONError(w, http.StatusInternalServerError, "failed to build asset key")
		return
	}

	tmpFile, err := os.CreateTemp("", "adimg-*"+ext)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to stage uploaded image")
		return
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		writeJSONError(w, http.StatusInternalServerError, "failed to write staged image")
		return
	}
	if err := tmpFile.Close(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to close staged image")
		return
	}

	sizeBytes := int64(len(data))
	sum := sha256.Sum256(data)
	sha256Hex := hex.EncodeToString(sum[:])

	opBytes := make([]byte, 12)
	_, _ = rand.Read(opBytes)
	opID := "adup_" + hex.EncodeToString(opBytes)
	now := app.nowUTC()

	stageCtx, stageCancel := context.WithTimeout(r.Context(), 5*time.Second)
	err = app.db.StageArtifact(stageCtx, store.DocumentArtifact{
		ObjectKey:      objKey,
		Kind:           store.ArtifactKindAdImage,
		OwnerID:        assetID,
		SizeBytes:      sizeBytes,
		SHA256Checksum: sha256Hex,
		OperationID:    opID,
		LeaseExpiresAt: now.Add(stagingLeaseDuration),
	})
	stageCancel()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to register asset staging")
		return
	}

	if err := uploadVerifiedFileToStore(r.Context(), assetsStore, objKey, tmpPath, contentType, sizeBytes); err != nil {
		abortCtx, abortCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		_, _ = app.db.AbortStagingToDeletePending(abortCtx, objKey, opID, app.nowUTC())
		abortCancel()
		writeJSONError(w, http.StatusBadGateway, "failed to persist image to durable storage")
		return
	}

	pubCtx, pubCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	pubErr := app.db.PublishArtifact(pubCtx, objKey, store.ArtifactKindAdImage, assetID, opID, sizeBytes, sha256Hex, app.nowUTC())
	pubCancel()
	if pubErr != nil {
		// Handle ambiguous publication outcomes without deleting a committed AVAILABLE artifact.
		chkCtx, chkCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		existing, gErr := app.db.GetArtifact(chkCtx, objKey)
		chkCancel()
		if gErr == nil && existing != nil &&
			existing.State == store.ArtifactStateAvailable &&
			existing.Kind == store.ArtifactKindAdImage &&
			existing.OwnerID == assetID &&
			existing.OperationID == opID &&
			existing.SizeBytes == sizeBytes &&
			strings.EqualFold(existing.SHA256Checksum, sha256Hex) {
			pubErr = nil
		} else {
			abortCtx, abortCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			_, _ = app.db.AbortStagingToDeletePending(abortCtx, objKey, opID, app.nowUTC())
			abortCancel()
			if errors.Is(pubErr, store.ErrArtifactConflict) {
				writeJSONError(w, http.StatusConflict, "upload staging lease expired before publication")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "failed to publish image artifact")
			return
		}
	}

	imageURL := fmt.Sprintf("/api/ads/images/%s", filename)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"ok":        true,
		"image_url": imageURL,
		"filename":  header.Filename,
	})
}

func adImageContentType(filename string) string {
	switch {
	case strings.HasSuffix(filename, ".png"):
		return "image/png"
	case strings.HasSuffix(filename, ".jpg"):
		return "image/jpeg"
	case strings.HasSuffix(filename, ".webp"):
		return "image/webp"
	default:
		return "application/octet-stream"
	}
}

// handleServeAdImage serves AVAILABLE advertisement images at /api/ads/images/{filename}.
func (app *appServer) handleServeAdImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	filename := strings.TrimPrefix(r.URL.Path, "/api/ads/images/")
	if !objectstore.IsValidAdImageFilename(filename) {
		http.NotFound(w, r)
		return
	}
	objKey, err := objectstore.AdImageObjectKey(filename)
	if err != nil || !objectstore.IsAssetKey(objKey) {
		http.NotFound(w, r)
		return
	}

	art, err := app.db.GetArtifact(r.Context(), objKey)
	if err != nil || art == nil || art.Kind != store.ArtifactKindAdImage || art.State != store.ArtifactStateAvailable ||
		art.SizeBytes <= 0 || art.SizeBytes > maxAdImageBytes {
		http.NotFound(w, r)
		return
	}

	assetsStore, err := app.getAssetsStore()
	if err != nil {
		http.Error(w, "advertisement asset storage unavailable", http.StatusServiceUnavailable)
		return
	}

	contentType := adImageContentType(filename)

	if r.Method == http.MethodHead {
		headCtx, cancel := context.WithTimeout(r.Context(), storageOpTimeout)
		info, err := assetsStore.Head(headCtx, objKey)
		cancel()
		if err != nil || info.SizeBytes != art.SizeBytes {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.FormatInt(art.SizeBytes, 10))
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		return
	}

	getCtx, cancel := context.WithTimeout(r.Context(), storageOpTimeout)
	defer cancel()
	rc, _, err := assetsStore.Get(getCtx, objKey)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer rc.Close()

	body, err := io.ReadAll(io.LimitReader(rc, maxAdImageBytes+1))
	if err != nil || int64(len(body)) != art.SizeBytes {
		http.NotFound(w, r)
		return
	}
	if art.SHA256Checksum != "" {
		sum := sha256.Sum256(body)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), art.SHA256Checksum) {
			http.NotFound(w, r)
			return
		}
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
