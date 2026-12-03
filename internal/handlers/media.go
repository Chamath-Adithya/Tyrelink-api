package handlers

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/solveo/tyrelink/backend/internal/database"
	"github.com/solveo/tyrelink/backend/internal/middleware"
)

var (
	validMediaIDRe = regexp.MustCompile(`^[a-zA-Z0-9._-]{6,80}$`)
	allowedMimeExt = map[string]string{
		"image/webp": ".webp",
		"image/jpeg": ".jpg",
		"image/png":  ".png",
		"image/avif": ".avif",
	}
)

// POST /v1/admin/upload-image
func (h *Handlers) UploadAdminImage(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 512<<10)
	var payload struct {
		DataURL string `json:"dataUrl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		middleware.JSONWrite(w, http.StatusBadRequest, map[string]string{"error": "Invalid upload payload"})
		return
	}

	rawURL := strings.TrimSpace(payload.DataURL)
	if !strings.HasPrefix(rawURL, "data:") {
		middleware.JSONWrite(w, http.StatusBadRequest, map[string]string{"error": "Expected base64 image dataUrl"})
		return
	}
	comma := strings.IndexByte(rawURL, ',')
	if comma < 0 {
		middleware.JSONWrite(w, http.StatusBadRequest, map[string]string{"error": "Malformed dataUrl"})
		return
	}
	header := strings.ToLower(rawURL[5:comma])
	if !strings.HasSuffix(header, ";base64") {
		middleware.JSONWrite(w, http.StatusBadRequest, map[string]string{"error": "Only base64-encoded images are supported"})
		return
	}
	mimeType := strings.TrimSuffix(header, ";base64")
	ext, ok := allowedMimeExt[mimeType]
	if !ok {
		middleware.JSONWrite(w, http.StatusBadRequest, map[string]string{"error": "Unsupported image format (use WebP, JPEG, PNG, or AVIF)"})
		return
	}

	decoded, err := base64.StdEncoding.DecodeString(rawURL[comma+1:])
	if err != nil || len(decoded) == 0 {
		middleware.JSONWrite(w, http.StatusBadRequest, map[string]string{"error": "Invalid base64 image bytes"})
		return
	}
	if len(decoded) > 350*1024 {
		middleware.JSONWrite(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "Optimized image must be 350KB or smaller"})
		return
	}

	sum := sha256.Sum256(decoded)
	id := "img-" + hex.EncodeToString(sum[:12]) + ext

	if err := h.db.SaveMediaAsset(r.Context(), database.MediaAsset{
		ID:          id,
		ContentType: mimeType,
		Data:        decoded,
	}); err != nil {
		middleware.JSONWrite(w, http.StatusInternalServerError, map[string]string{"error": "Failed to store image"})
		return
	}

	middleware.JSONWrite(w, http.StatusCreated, map[string]any{
		"id":          id,
		"url":         "/api/v1/uploads/" + id,
		"contentType": mimeType,
		"byteSize":    len(decoded),
	})
}

// GET /v1/uploads/{id}
func (h *Handlers) GetUploadedImage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validMediaIDRe.MatchString(id) {
		http.NotFound(w, r)
		return
	}

	etag := `"` + id + `"`
	if match := r.Header.Get("If-None-Match"); match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	asset, found, err := h.db.GetMediaAsset(r.Context(), id)
	if err != nil {
		http.Error(w, "Storage error", http.StatusInternalServerError)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", asset.ContentType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(asset.Data)
}
