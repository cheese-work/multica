package handler

import (
	"bytes"
	"io"
	"net/http"
	"time"

	"github.com/multica-ai/multica/server/internal/rum"
)

func (h *Handler) PostRUM(w http.ResponseWriter, r *http.Request) {
	if h.RUM == nil || h.RUMLimiter == nil {
		http.NotFound(w, r)
		return
	}
	userID := r.Header.Get("X-User-ID")
	if !h.RUMLimiter.Allow(userID, time.Now()) {
		http.Error(w, `{"error":"rate limit exceeded"}`, http.StatusTooManyRequests)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, rum.MaxBatchBytes+1))
	if err != nil {
		http.Error(w, `{"error":"invalid batch"}`, http.StatusBadRequest)
		return
	}
	if len(body) > rum.MaxBatchBytes {
		http.Error(w, `{"error":"batch too large"}`, http.StatusRequestEntityTooLarge)
		return
	}
	if !h.RUMLimiter.AllowInstallation(len(body), time.Now()) {
		http.Error(w, `{"error":"installation limit exceeded"}`, http.StatusTooManyRequests)
		return
	}
	batch, err := rum.DecodeBatch(bytes.NewReader(body))
	if err != nil {
		http.Error(w, `{"error":"invalid batch"}`, http.StatusBadRequest)
		return
	}
	// Queue saturation and storage failures are intentional best-effort drops.
	h.RUM.Submit(batch)
	w.WriteHeader(http.StatusAccepted)
}
