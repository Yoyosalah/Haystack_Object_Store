package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"haystack-store/internal/volume"
)

func setupTestRouter(t *testing.T) http.Handler {
	t.Helper()
	st, err := volume.Open(t.TempDir())
	if err != nil {
		t.Fatalf("volume.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return NewRouter(st)
}

func TestStoreHTTPContract(t *testing.T) {
	router := setupTestRouter(t)

	// 1. Health check
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz expected 200, got %d", rec.Code)
	}

	// 2. PUT full and thumb variants
	fullBytes := []byte("webp-full-image-data")
	thumbBytes := []byte("webp-thumb")

	putFull := httptest.NewRecorder()
	router.ServeHTTP(putFull, httptest.NewRequest(http.MethodPut, "/v/img-42/full", bytes.NewReader(fullBytes)))
	if putFull.Code != http.StatusCreated {
		t.Fatalf("PUT full expected 201, got %d (%s)", putFull.Code, putFull.Body.String())
	}

	var storedRec volume.Record
	if err := json.Unmarshal(putFull.Body.Bytes(), &storedRec); err != nil {
		t.Fatalf("failed to decode PUT response JSON: %v", err)
	}
	if storedRec.Offset != 0 || storedRec.Length <= int64(len(fullBytes)) {
		t.Fatalf("unexpected record metadata: %+v", storedRec)
	}

	putThumb := httptest.NewRecorder()
	router.ServeHTTP(putThumb, httptest.NewRequest(http.MethodPut, "/v/img-42/thumb", bytes.NewReader(thumbBytes)))
	if putThumb.Code != http.StatusCreated {
		t.Fatalf("PUT thumb expected 201, got %d", putThumb.Code)
	}

	// 3. GET full and verify bytes + Content-Type
	getFull := httptest.NewRecorder()
	router.ServeHTTP(getFull, httptest.NewRequest(http.MethodGet, "/v/img-42/full", nil))
	if getFull.Code != http.StatusOK {
		t.Fatalf("GET full expected 200, got %d", getFull.Code)
	}
	if ct := getFull.Header().Get("Content-Type"); ct != "image/webp" {
		t.Fatalf("expected Content-Type image/webp, got %q", ct)
	}
	if !bytes.Equal(getFull.Body.Bytes(), fullBytes) {
		t.Fatalf("GET full bytes mismatch: got %q, want %q", getFull.Body.String(), string(fullBytes))
	}

	// 4. GET unknown ID returns 404
	getMissing := httptest.NewRecorder()
	router.ServeHTTP(getMissing, httptest.NewRequest(http.MethodGet, "/v/does-not-exist/full", nil))
	if getMissing.Code != http.StatusNotFound {
		t.Fatalf("GET missing expected 404, got %d", getMissing.Code)
	}

	// 5. DELETE removes both sizes and subsequent GETs return 404
	delResp := httptest.NewRecorder()
	router.ServeHTTP(delResp, httptest.NewRequest(http.MethodDelete, "/v/img-42", nil))
	if delResp.Code != http.StatusNoContent {
		t.Fatalf("DELETE expected 204, got %d", delResp.Code)
	}

	for _, sz := range []string{"full", "thumb"} {
		afterDel := httptest.NewRecorder()
		router.ServeHTTP(afterDel, httptest.NewRequest(http.MethodGet, "/v/img-42/"+sz, nil))
		if afterDel.Code != http.StatusNotFound {
			t.Fatalf("GET %s after DELETE expected 404, got %d", sz, afterDel.Code)
		}
	}

	// 6. POST /admin/compact succeeds
	compactResp := httptest.NewRecorder()
	router.ServeHTTP(compactResp, httptest.NewRequest(http.MethodPost, "/admin/compact", nil))
	if compactResp.Code != http.StatusOK {
		t.Fatalf("POST /admin/compact expected 200, got %d", compactResp.Code)
	}

	// 7. GET /metrics exposes Prometheus text with 1.00 disk ops per read
	metricsResp := httptest.NewRecorder()
	router.ServeHTTP(metricsResp, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if metricsResp.Code != http.StatusOK {
		t.Fatalf("GET /metrics expected 200, got %d", metricsResp.Code)
	}
	body := metricsResp.Body.String()
	if !strings.Contains(body, "haystack_store_disk_ops_per_read 1.00") {
		t.Fatalf("expected haystack_store_disk_ops_per_read 1.00 in metrics, got:\n%s", body)
	}
}

func TestBadRequests(t *testing.T) {
	router := setupTestRouter(t)

	// Empty payload -> 400
	emptyPut := httptest.NewRecorder()
	router.ServeHTTP(emptyPut, httptest.NewRequest(http.MethodPut, "/v/img-1/full", nil))
	if emptyPut.Code != http.StatusBadRequest {
		t.Fatalf("empty PUT expected 400, got %d", emptyPut.Code)
	}

	// Invalid size variant -> 400
	badSize := httptest.NewRecorder()
	router.ServeHTTP(badSize, httptest.NewRequest(http.MethodPut, "/v/img-1/medium", bytes.NewReader([]byte("data"))))
	if badSize.Code != http.StatusBadRequest {
		t.Fatalf("invalid size PUT expected 400, got %d", badSize.Code)
	}
}