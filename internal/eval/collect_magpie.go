package eval

import (
	"bufio"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"foldport/internal/ompwire"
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
	main                     TrafficStats
	side                     TrafficStats
	sideByPurpose            map[string]TrafficStats
	trackedSide              TrafficStats
	advisor                  TrafficStats
	aux                      TrafficStats
	upstreamCacheDiscountUSD float64
	bySession                map[string][]magpieReq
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
		sideByPurpose: make(map[string]TrafficStats),
		bySession:     make(map[string][]magpieReq),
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

		channel, purpose := classifyMagpieChannel(rec)
		switch channel {
		case "main":
			addTraffic(&out.main, rec, model, isIncremental, isFull)
			out.upstreamCacheDiscountUSD += estimateUncachedDeltaUSD(model, rec.CacheRead)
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
			side := out.sideByPurpose[purpose]
			addTraffic(&side, rec, model, isIncremental, isFull)
			out.sideByPurpose[purpose] = side
		case "advisor":
			addTraffic(&out.advisor, rec, model, isIncremental, isFull)
			out.upstreamCacheDiscountUSD += estimateUncachedDeltaUSD(model, rec.CacheRead)
		case "aux":
			addTraffic(&out.aux, rec, model, isIncremental, isFull)
		}
	}
	for _, purpose := range slices.Sorted(maps.Keys(out.sideByPurpose)) {
		side := out.sideByPurpose[purpose]
		finalizeTraffic(&side)
		out.sideByPurpose[purpose] = side
		mergeTraffic(&out.side, side)
		if !acceptedSidePurpose(purpose) {
			mergeTraffic(&out.trackedSide, side)
		}
	}
	finalizeTraffic(&out.main)
	finalizeTraffic(&out.side)
	finalizeTraffic(&out.trackedSide)
	finalizeTraffic(&out.advisor)
	finalizeTraffic(&out.aux)
	return out, true, scanner.Err()
}

func classifyMagpieChannel(rec magpieRecord) (channel, purpose string) {
	switch rec.Agent {
	case "omp":
		if purpose := ompwire.SidePurpose(rec.Session); purpose != "" {
			return "side", purpose
		}
		if strings.HasPrefix(rec.Session, "omp-advisor-") {
			return "advisor", ""
		}
		if rec.Session != "" {
			return "main", ""
		}
	case "Go-http-client":
	default:
		return "", ""
	}
	reqLower := strings.ToLower(rec.Req)
	if strings.Contains(reqLower, "foldport") || strings.Contains(reqLower, "jev") {
		return "aux", ""
	}
	if rec.Agent == "omp" {
		// Older OMP background requests can arrive without a routing identity.
		return "side", "unknown"
	}
	return "", ""
}

func acceptedSidePurpose(purpose string) bool {
	switch purpose {
	case "composer-prediction", "recap", "task-completion-probe":
		return true
	default:
		return false
	}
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

func mergeTraffic(s *TrafficStats, from TrafficStats) {
	s.Requests += from.Requests
	s.FullResends += from.FullResends
	s.IncrementalWS += from.IncrementalWS
	s.ZeroCache += from.ZeroCache
	s.UncachedTokens += from.UncachedTokens
	s.CachedTokens += from.CachedTokens
	s.OutputTokens += from.OutputTokens
	s.EstimatedUSD += from.EstimatedUSD
}

func finalizeTraffic(s *TrafficStats) {
	tot := s.UncachedTokens + s.CachedTokens
	if tot > 0 {
		s.CacheHitRate = float64(s.CachedTokens) / float64(tot)
	}
}
