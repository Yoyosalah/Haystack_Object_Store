package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"haystack-store/internal/needle"
	"haystack-store/internal/volume"
)

type Handler struct {
	store *volume.Store
}

func NewRouter(store *volume.Store) http.Handler {
	h := &Handler{store: store}
	mux := http.NewServeMux()

	mux.HandleFunc("PUT /v/{photo_id}/{size}", h.handlePut)
	mux.HandleFunc("GET /v/{photo_id}/{size}", h.handleGet)
	mux.HandleFunc("DELETE /v/{photo_id}", h.handleDelete)
	mux.HandleFunc("POST /admin/compact", h.handleCompact)
	mux.HandleFunc("GET /healthz", h.handleHealthz)
	mux.HandleFunc("GET /metrics", h.handleMetrics)

	return mux
}

func (h *Handler) handlePut(w http.ResponseWriter, r *http.Request) {
	photoID := r.PathValue("photo_id")
	size := r.PathValue("size")

	data, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	if len(data) == 0 {
		http.Error(w, "empty payload", http.StatusBadRequest)
		return
	}

	rec, err := h.store.Put(photoID, size, data)
	if err != nil {
		if errors.Is(err, needle.ErrInvalidSize) || errors.Is(err, needle.ErrInvalidPhotoID) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(rec)
}

func (h *Handler) handleGet(w http.ResponseWriter, r *http.Request) {
	photoID := r.PathValue("photo_id")
	size := r.PathValue("size")

	data, err := h.store.Get(photoID, size)
	if err != nil {
		if errors.Is(err, volume.ErrNotFound) || errors.Is(err, needle.ErrInvalidSize) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request) {
	photoID := r.PathValue("photo_id")
	if err := h.store.Delete(photoID); err != nil {
		if errors.Is(err, needle.ErrInvalidPhotoID) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleCompact(w http.ResponseWriter, r *http.Request) {
	if err := h.store.Compact(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"compacted"}`))
}

func (h *Handler) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (h *Handler) handleMetrics(w http.ResponseWriter, r *http.Request) {
	st := h.store.Stats()
	opsPerRead := 0.0
	if st.ReadsTotal > 0 {
		opsPerRead = float64(st.DiskOpsTotal) / float64(st.ReadsTotal)
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = fmt.Fprintf(w,
		"# TYPE haystack_store_reads_total counter\n"+
			"haystack_store_reads_total %d\n"+
			"# TYPE haystack_store_disk_ops_total counter\n"+
			"haystack_store_disk_ops_total %d\n"+
			"# TYPE haystack_store_disk_ops_per_read gauge\n"+
			"haystack_store_disk_ops_per_read %.2f\n"+
			"# TYPE haystack_store_writes_total counter\n"+
			"haystack_store_writes_total %d\n"+
			"# TYPE haystack_store_deletes_total counter\n"+
			"haystack_store_deletes_total %d\n"+
			"# TYPE haystack_store_active_needles gauge\n"+
			"haystack_store_active_needles %d\n"+
			"# TYPE haystack_store_volume_bytes gauge\n"+
			"haystack_store_volume_bytes %d\n"+
			"# TYPE haystack_store_deleted_bytes gauge\n"+
			"haystack_store_deleted_bytes %d\n",
		st.ReadsTotal,
		st.DiskOpsTotal,
		opsPerRead,
		st.WritesTotal,
		st.DeletesTotal,
		st.ActiveNeedles,
		st.TotalBytes,
		st.DeletedBytes,
	)
}