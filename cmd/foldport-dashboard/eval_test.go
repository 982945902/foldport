package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEvalEndpoints(t *testing.T) {
	stateDir := t.TempDir()
	d := &dashboard{
		state:       stateDir,
		evalLog:     "none",
		magpieUsage: "none",
	}

	// GET /api/eval returns valid report even when optional adapters are disabled.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18645/api/eval?window=3h", nil)
	rec := httptest.NewRecorder()
	d.serveEval(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/eval status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp evalAPIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Report == nil || resp.Report.Window != "3h" || resp.Report.Health.Grade != "A" {
		t.Fatalf("unexpected report: %+v", resp.Report)
	}

	// POST /api/eval/refresh rejects missing Origin header.
	badReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18645/api/eval/refresh?window=3h", nil)
	badRec := httptest.NewRecorder()
	d.serveEvalRefresh(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without Origin, got %d", badRec.Code)
	}

	// POST /api/eval/refresh with matching Origin persists a snapshot into eval.sqlite.
	okReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18645/api/eval/refresh?window=3h", nil)
	okReq.Header.Set("Origin", "http://127.0.0.1:18645")
	okRec := httptest.NewRecorder()
	d.serveEvalRefresh(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("POST /api/eval/refresh status=%d body=%s", okRec.Code, okRec.Body.String())
	}
	var refreshed evalAPIResponse
	if err := json.Unmarshal(okRec.Body.Bytes(), &refreshed); err != nil {
		t.Fatalf("decode refreshed response: %v", err)
	}
	if len(refreshed.History) != 1 || refreshed.History[0].Window != "3h" {
		t.Fatalf("expected 1 persisted snapshot in history, got %+v", refreshed.History)
	}
}
