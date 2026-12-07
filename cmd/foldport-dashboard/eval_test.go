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
	if resp.Report == nil || resp.Report.Window != "3h" || resp.Report.Health.Status != "insufficient_data" || resp.Report.Health.Grade != "N/A" {
		t.Fatalf("empty state must return insufficient_data/N/A, got %+v", resp.Report)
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

	// POST /api/eval/run-l2 runs deterministic L2 replay and records into eval_runs.
	l2Req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18645/api/eval/run-l2", nil)
	l2Req.Header.Set("Origin", "http://127.0.0.1:18645")
	l2Rec := httptest.NewRecorder()
	d.serveEvalRunL2(l2Rec, l2Req)
	if l2Rec.Code != http.StatusOK {
		t.Fatalf("POST /api/eval/run-l2 status=%d body=%s", l2Rec.Code, l2Rec.Body.String())
	}

	// POST /api/eval/run-quality runs L3 summary quality audit and records into eval_runs.
	qReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18645/api/eval/run-quality", nil)
	qReq.Header.Set("Origin", "http://127.0.0.1:18645")
	qRec := httptest.NewRecorder()
	d.serveEvalRunQuality(qRec, qReq)
	if qRec.Code != http.StatusOK {
		t.Fatalf("POST /api/eval/run-quality status=%d body=%s", qRec.Code, qRec.Body.String())
	}

	// Subsequent GET /api/eval reflects both newly persisted eval_runs.
	checkReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18645/api/eval?window=3h", nil)
	checkRec := httptest.NewRecorder()
	d.serveEval(checkRec, checkReq)
	var after evalAPIResponse
	if err := json.Unmarshal(checkRec.Body.Bytes(), &after); err != nil {
		t.Fatalf("decode after-runs response: %v", err)
	}
	if len(after.Report.Runs) != 2 {
		t.Fatalf("expected 2 eval_runs after L2 + L3 runs, got %d", len(after.Report.Runs))
	}
	foundInsufficient := false
	for _, r := range after.Report.Runs {
		if r.Kind == "l3_quality" && r.Status == "insufficient_data" && !r.Passed {
			foundInsufficient = true
		}
	}
	if !foundInsufficient {
		t.Fatalf("expected empty-state l3_quality run to record status=insufficient_data, got %+v", after.Report.Runs)
	}
}
