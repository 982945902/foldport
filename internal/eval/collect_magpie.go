package eval

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"
)

type magpieRecord struct {
	T          string `json:"t"`
	Agent      string `json:"agent"`
	Provider   string `json:"provider"`
	Req        string `json:"req"`
	Served     string `json:"served"`
	In         int64  `json:"in"`
	Out        int64  `json:"out"`
	CacheRead  int64  `json:"cache_read"`
	UpBytes    int64  `json:"up_bytes"`
	PlainBytes int64  `json:"plain_bytes"`
	WS         *bool  `json:"ws"`
	Session    string `json:"session"`
	Status     int    `json:"status"`
}

type magpieData struct {
	main      TrafficStats
	side      TrafficStats
	aux       TrafficStats
	bySession map[string][]magpieReq
}

func collectMagpieUsage(path string, since, until time.Time) (*magpieData, bool, error) {
	if path == "" {
		return nil, false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer f.Close()

	out := &magpieData{
		bySession: make(map[string][]magpieReq),
	}
	// Quick ASCII date prefix filter avoids unmarshaling weeks of older lines.
	minDate := since.Add(-24 * time.Hour).Format("2006-01-02")

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) < 20 {
			continue
		}
		// Fast skip before full JSON decode when `"t":"YYYY-MM-DD` precedes minDate.
		if idx := strings.Index(string(line[:min(len(line), 80)]), `"t":"`); idx >= 0 {
			start := idx + 5
			if start+10 <= len(line) && string(line[start:start+10]) < minDate {
				continue
			}
		}
		var rec magpieRecord
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		if rec.T == "" {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, rec.T)
		if err != nil {
			continue
		}
		if ts.Before(since) || ts.After(until) {
			continue
		}
		model := rec.Served
		if model == "" {
			model = rec.Req
		}
		ws := rec.WS != nil && *rec.WS
		isIncremental := ws && rec.PlainBytes > 0 && rec.UpBytes > 0 && rec.UpBytes*2 < rec.PlainBytes
		isFull := !isIncremental

		switch classifyMagpieChannel(rec) {
		case "main":
			addTraffic(&out.main, rec, model, isIncremental, isFull)
			out.bySession[rec.Session] = append(out.bySession[rec.Session], magpieReq{
				at:           ts,
				session:      rec.Session,
				model:        model,
				provider:     rec.Provider,
				uncachedIn:   rec.In,
				cachedRead:   rec.CacheRead,
				output:       rec.Out,
				upBytes:      rec.UpBytes,
				plainBytes:   rec.PlainBytes,
				ws:           ws,
				isFullResend: isFull,
			})
		case "side":
			addTraffic(&out.side, rec, model, isIncremental, isFull)
		case "aux":
			addTraffic(&out.aux, rec, model, isIncremental, isFull)
		}
	}
	if err := scanner.Err(); err != nil {
		return out, true, err
	}
	finalizeTraffic(&out.main)
	finalizeTraffic(&out.side)
	finalizeTraffic(&out.aux)
	return out, true, nil
}

func classifyMagpieChannel(rec magpieRecord) string {
	reqLower := strings.ToLower(rec.Req)
	if rec.Agent == "Go-http-client" {
		if strings.Contains(reqLower, "foldport") || strings.Contains(reqLower, "jev") {
			return "aux"
		}
		return ""
	}
	if rec.Agent == "omp" {
		if strings.HasPrefix(rec.Session, "omp-side") {
			return "side"
		}
		if rec.Session != "" {
			return "main"
		}
		// OMP side/background requests without session on auxiliary models.
		if strings.Contains(reqLower, "jev") || strings.Contains(reqLower, "foldport") {
			return "aux"
		}
		return "side"
	}
	return ""
}

func addTraffic(s *TrafficStats, rec magpieRecord, model string, isIncremental, isFull bool) {
	s.Requests++
	if isIncremental {
		s.IncrementalWS++
	}
	if isFull {
		s.FullResends++
	}
	if rec.CacheRead == 0 && (rec.In > 0 || rec.Out > 0) {
		s.ZeroCache++
	}
	s.UncachedTokens += rec.In
	s.CachedTokens += rec.CacheRead
	s.OutputTokens += rec.Out
	s.EstimatedUSD += estimateCostUSD(model, rec.In, rec.CacheRead, rec.Out)
}

func finalizeTraffic(s *TrafficStats) {
	tot := s.UncachedTokens + s.CachedTokens
	if tot > 0 {
		s.CacheHitRate = float64(s.CachedTokens) / float64(tot)
	}
}
