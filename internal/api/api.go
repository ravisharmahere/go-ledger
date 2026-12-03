// Package api exposes the ledger over a JSON REST API.
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/ravisharmahere/go-ledger/internal/ledger"
)

const maxBodyBytes = 1 << 20

// Handler serves the ledger API.
type Handler struct {
	svc *ledger.Service
	log *slog.Logger
}

// New builds the HTTP handler with routing and middleware.
func New(svc *ledger.Service, log *slog.Logger) http.Handler {
	h := &Handler{svc: svc, log: log}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /v1/accounts", h.createAccount)
	mux.HandleFunc("GET /v1/accounts/{id}", h.getAccount)
	mux.HandleFunc("GET /v1/accounts/{id}/entries", h.listEntries)
	mux.HandleFunc("POST /v1/transfers", h.createTransfer)
	mux.HandleFunc("GET /v1/transfers/{id}", h.getTransfer)
	mux.HandleFunc("POST /v1/transfers/{id}/reverse", h.reverseTransfer)
	mux.HandleFunc("GET /v1/reconciliation", h.reconcile)

	return h.withRequestLog(mux)
}

func (h *Handler) createAccount(w http.ResponseWriter, r *http.Request) {
	var p ledger.CreateAccountParams
	if !decode(w, r, &p) {
		return
	}
	a, err := h.svc.CreateAccount(r.Context(), p)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

func (h *Handler) getAccount(w http.ResponseWriter, r *http.Request) {
	a, err := h.svc.GetAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h *Handler) listEntries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, _ := strconv.ParseInt(q.Get("after_id"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))

	entries, err := h.svc.ListEntries(r.Context(), r.PathValue("id"), after, limit)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	resp := map[string]any{"entries": entries}
	if n := len(entries); n > 0 {
		resp["next_after_id"] = entries[n-1].ID
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) createTransfer(w http.ResponseWriter, r *http.Request) {
	var p ledger.TransferParams
	if !decode(w, r, &p) {
		return
	}
	p.IdempotencyKey = r.Header.Get("Idempotency-Key")

	t, replayed, err := h.svc.Transfer(r.Context(), p)
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeTransfer(w, t, replayed)
}

func (h *Handler) getTransfer(w http.ResponseWriter, r *http.Request) {
	t, err := h.svc.GetTransfer(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h *Handler) reverseTransfer(w http.ResponseWriter, r *http.Request) {
	t, replayed, err := h.svc.Reverse(r.Context(), r.PathValue("id"), r.Header.Get("Idempotency-Key"))
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	writeTransfer(w, t, replayed)
}

func (h *Handler) reconcile(w http.ResponseWriter, r *http.Request) {
	rep, err := h.svc.Reconcile(r.Context())
	if err != nil {
		h.writeErr(w, r, err)
		return
	}
	status := http.StatusOK
	if !rep.OK {
		status = http.StatusConflict
	}
	writeJSON(w, status, rep)
}

func writeTransfer(w http.ResponseWriter, t ledger.Transfer, replayed bool) {
	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
		writeJSON(w, http.StatusOK, t)
		return
	}
	writeJSON(w, http.StatusCreated, t)
}

// errorStatus maps domain errors to HTTP status codes.
func errorStatus(err error) (int, string) {
	switch {
	case errors.Is(err, ledger.ErrInvalidRequest):
		return http.StatusBadRequest, "invalid_request"
	case errors.Is(err, ledger.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, ledger.ErrIdempotencyConflict):
		return http.StatusConflict, "idempotency_conflict"
	case errors.Is(err, ledger.ErrAlreadyReversed):
		return http.StatusConflict, "already_reversed"
	case errors.Is(err, ledger.ErrInsufficientFunds):
		return http.StatusUnprocessableEntity, "insufficient_funds"
	case errors.Is(err, ledger.ErrCurrencyMismatch):
		return http.StatusUnprocessableEntity, "currency_mismatch"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return http.StatusServiceUnavailable, "timeout"
	default:
		return http.StatusInternalServerError, "internal_error"
	}
}

func (h *Handler) writeErr(w http.ResponseWriter, r *http.Request, err error) {
	status, code := errorStatus(err)
	msg := err.Error()
	if status == http.StatusInternalServerError {
		h.log.ErrorContext(r.Context(), "request failed", "err", err, "path", r.URL.Path)
		msg = "internal error" // don't leak internals
	}
	writeJSON(w, status, map[string]string{"error": code, "message": msg})
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (h *Handler) withRequestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := r.Header.Get("X-Request-Id")
		if reqID == "" {
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			reqID = hex.EncodeToString(b)
		}
		w.Header().Set("X-Request-Id", reqID)

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(rec, r)
		h.log.InfoContext(r.Context(), "http",
			"method", r.Method, "path", r.URL.Path, "status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(), "request_id", reqID)
	})
}
