package handlers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUploadAndServeOptimizedImage(t *testing.T) {
	h, mw := newTestHandlers("SuperSecret2026!")

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/admin/upload-image", h.UploadAdminImage)
	mux.HandleFunc("GET /v1/uploads/{id}", h.GetUploadedImage)
	wrapped := mw.CacheHeaders(mux)

	sampleBytes := []byte("RIFF\x00\x00\x00\x00WEBPVP8 ")
	dataURL := "data:image/webp;base64," + base64.StdEncoding.EncodeToString(sampleBytes)

	req := httptest.NewRequest(http.MethodPost, "/v1/admin/upload-image", bytes.NewBufferString(`{"dataUrl":"`+dataURL+`"}`))
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	if resp.ID == "" || resp.URL != "/api/v1/uploads/"+resp.ID {
		t.Fatalf("unexpected upload response: %+v", resp)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/v1/uploads/"+resp.ID, nil)
	getRec := httptest.NewRecorder()
	wrapped.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", getRec.Code)
	}
	if got := getRec.Header().Get("Content-Type"); got != "image/webp" {
		t.Fatalf("expected image/webp, got %q", got)
	}
	if got := getRec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("expected immutable Cache-Control, got %q", got)
	}
	if !bytes.Equal(getRec.Body.Bytes(), sampleBytes) {
		t.Fatalf("served bytes mismatch")
	}

	// ETag conditional request returns 304 Not Modified
	condReq := httptest.NewRequest(http.MethodGet, "/v1/uploads/"+resp.ID, nil)
	condReq.Header.Set("If-None-Match", getRec.Header().Get("ETag"))
	condRec := httptest.NewRecorder()
	wrapped.ServeHTTP(condRec, condReq)
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", condRec.Code)
	}
}

func TestUploadImageRejectsUnsafeAndOversized(t *testing.T) {
	h, _ := newTestHandlers("SuperSecret2026!")

	// Reject SVG (XSS vector)
	svgURL := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte("<svg onload=alert(1)/>"))
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/upload-image", bytes.NewBufferString(`{"dataUrl":"`+svgURL+`"}`))
	rec := httptest.NewRecorder()
	h.UploadAdminImage(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for SVG, got %d", rec.Code)
	}

	// Reject >350KB decoded payload
	big := bytes.Repeat([]byte{0x42}, 360*1024)
	bigURL := "data:image/webp;base64," + base64.StdEncoding.EncodeToString(big)
	bigReq := httptest.NewRequest(http.MethodPost, "/v1/admin/upload-image", bytes.NewBufferString(`{"dataUrl":"`+bigURL+`"}`))
	bigRec := httptest.NewRecorder()
	h.UploadAdminImage(bigRec, bigReq)
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized image, got %d", bigRec.Code)
	}

	// Reject invalid upload ID
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/uploads/{id}", h.GetUploadedImage)
	badGet := httptest.NewRequest(http.MethodGet, "/v1/uploads/bad", nil)
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badGet)
	if badRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for invalid/missing id, got %d", badRec.Code)
	}
}
