package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type logEntry struct {
	Time    string `json:"time"`
	Service string `json:"service"`
	Level   string `json:"level"`
	Msg     string `json:"msg"`
	Code    string `json:"code,omitempty"`
	Raw     string `json:"raw,omitempty"`
}

type logsResponse struct {
	Entries []logEntry `json:"entries"`
}

// lokiBodyMax is the most bytes of a Loki query response Nas reads; log lines can be large, so
// a query over it is refused rather than held in memory.
const lokiBodyMax = 32 << 20

// handleLogs is GET /logs: entries from Loki filtered by services, level and text over
// [from, to) (the last hour by default), newest first, up to limit.
func handleLogs(w http.ResponseWriter, r *http.Request, lokiURL string) {
	q := r.URL.Query()
	services := strings.TrimSpace(q.Get("services"))
	level := strings.ToLower(strings.TrimSpace(q.Get("level")))
	text := strings.TrimSpace(q.Get("q"))
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 1000 {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "limit must be an integer from 1 to 1000")
			return
		}
		limit = n
	}

	now := time.Now().UTC()
	end := now
	start := now.Add(-1 * time.Hour)
	if raw := strings.TrimSpace(q.Get("from")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "from must be RFC3339")
			return
		}
		start = t
	}
	if raw := strings.TrimSpace(q.Get("to")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "to must be RFC3339")
			return
		}
		end = t
	}
	if !end.After(start) {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "to must be after from")
		return
	}

	selector := `{service=~".+"}`
	if services != "" {
		parts := strings.Split(services, ",")
		escaped := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if strings.ContainsAny(p, `.|+*?[](){}\`) {
				writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "services must be plain names")
				return
			}
			escaped = append(escaped, p)
		}
		if len(escaped) == 0 {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "services must list at least one name")
			return
		}
		selector = fmt.Sprintf(`{service=~"%s"}`, strings.Join(escaped, "|"))
	}

	logql := selector
	if text != "" {
		logql += fmt.Sprintf(` |= %q`, text)
	}
	logql += ` | json`
	if level != "" {
		switch level {
		case "debug", "info", "warn", "error":
			logql += fmt.Sprintf(` | level="%s"`, level)
		default:
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "level must be debug, info, warn, or error")
			return
		}
	}

	endpoint, err := url.Parse(strings.TrimRight(lokiURL, "/") + "/loki/api/v1/query_range")
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeLogQueryFailed, "invalid LOKI_URL")
		return
	}
	params := endpoint.Query()
	params.Set("query", logql)
	params.Set("start", strconv.FormatInt(start.UnixNano(), 10))
	params.Set("end", strconv.FormatInt(end.UnixNano(), 10))
	params.Set("limit", strconv.Itoa(limit))
	params.Set("direction", "backward")
	endpoint.RawQuery = params.Encode()

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(endpoint.String())
	if err != nil {
		slog.Error("loki query failed", "code", CodeLogQueryFailed, "err", err)
		writeError(w, r, http.StatusBadGateway, CodeLogQueryFailed, "loki query failed")
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, lokiBodyMax+1))
	if err != nil {
		writeError(w, r, http.StatusBadGateway, CodeLogQueryFailed, "read loki response")
		return
	}
	if len(body) > lokiBodyMax {
		writeError(w, r, http.StatusBadGateway, CodeLogQueryFailed, fmt.Sprintf("loki response over %d bytes; narrow the query or lower limit", lokiBodyMax))
		return
	}
	if resp.StatusCode != http.StatusOK {
		slog.Error("loki returned error", "code", CodeLogQueryFailed, "status", resp.StatusCode, "body", string(body))
		writeError(w, r, http.StatusBadGateway, CodeLogQueryFailed, "loki query failed")
		return
	}

	entries, err := parseLokiRange(body, limit)
	if err != nil {
		slog.Error("parse loki response", "code", CodeLogQueryFailed, "err", err)
		writeError(w, r, http.StatusBadGateway, CodeLogQueryFailed, "parse loki response")
		return
	}
	writeJSON(w, http.StatusOK, logsResponse{Entries: entries})
}

type lokiLabelValues struct {
	Data []string `json:"data"`
}

type logServicesResponse struct {
	Services []string `json:"services"`
}

// handleLogServices is GET /logs/services — Loki `service` label values unioned
// with the modules Nas health-checks, so chips exist before a service has logs.
func handleLogServices(w http.ResponseWriter, r *http.Request, lokiURL, runtime string) {
	q := r.URL.Query()
	now := time.Now().UTC()
	end := now
	start := now.Add(-24 * time.Hour)
	if raw := strings.TrimSpace(q.Get("from")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "from must be RFC3339")
			return
		}
		start = t
	}
	if raw := strings.TrimSpace(q.Get("to")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "to must be RFC3339")
			return
		}
		end = t
	}
	if !end.After(start) {
		writeError(w, r, http.StatusBadRequest, CodeInvalidRequest, "to must be after from")
		return
	}

	endpoint, err := url.Parse(strings.TrimRight(lokiURL, "/") + "/loki/api/v1/label/service/values")
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, CodeLogQueryFailed, "invalid LOKI_URL")
		return
	}
	params := endpoint.Query()
	params.Set("start", strconv.FormatInt(start.UnixNano(), 10))
	params.Set("end", strconv.FormatInt(end.UnixNano(), 10))
	endpoint.RawQuery = params.Encode()

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(endpoint.String())
	if err != nil {
		slog.Error("loki label query failed", "code", CodeLogQueryFailed, "err", err)
		writeError(w, r, http.StatusBadGateway, CodeLogQueryFailed, "loki query failed")
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		writeError(w, r, http.StatusBadGateway, CodeLogQueryFailed, "read loki response")
		return
	}
	if resp.StatusCode != http.StatusOK {
		slog.Error("loki returned error", "code", CodeLogQueryFailed, "status", resp.StatusCode, "body", string(body))
		writeError(w, r, http.StatusBadGateway, CodeLogQueryFailed, "loki query failed")
		return
	}

	fromLoki, err := parseLokiLabelValues(body)
	if err != nil {
		slog.Error("parse loki label values", "code", CodeLogQueryFailed, "err", err)
		writeError(w, r, http.StatusBadGateway, CodeLogQueryFailed, "parse loki response")
		return
	}
	writeJSON(w, http.StatusOK, logServicesResponse{
		Services: mergeLogServices(knownLogServices(runtime), fromLoki),
	})
}

// knownLogServices is the module names Nas health-checks, plus nas itself.
func knownLogServices(runtime string) []string {
	targets := healthTargets(runtime)
	names := make([]string, 0, len(targets)+1)
	for _, t := range targets {
		names = append(names, t.name)
	}
	names = append(names, "nas")
	return names
}

// mergeLogServices unions known module names with Loki label values, sorted.
func mergeLogServices(known, fromLoki []string) []string {
	set := make(map[string]struct{}, len(known)+len(fromLoki))
	for _, n := range known {
		n = strings.TrimSpace(n)
		if n != "" {
			set[n] = struct{}{}
		}
	}
	for _, n := range fromLoki {
		n = strings.TrimSpace(n)
		if n != "" {
			set[n] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// parseLokiLabelValues decodes GET /loki/api/v1/label/service/values.
func parseLokiLabelValues(body []byte) ([]string, error) {
	var parsed lokiLabelValues
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	return parsed.Data, nil
}

type lokiRangeResponse struct {
	Data struct {
		Result []struct {
			Stream map[string]string `json:"stream"`
			Values [][]string        `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

var jsonLogServices = map[string]struct{}{
	"hath":   {},
	"yaad":   {},
	"dwar":   {},
	"nas":    {},
	"thaali": {},
	"ghar":   {},
	"chaavi": {},
}

// parseLokiRange turns a Loki query_range response into log entries, newest first, at most
// limit. JSON lines contribute their msg, level, service, code and time; services in
// jsonLogServices drop lines that are not structured JSON.
func parseLokiRange(body []byte, limit int) ([]logEntry, error) {
	var parsed lokiRangeResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	out := make([]logEntry, 0, limit)
	for _, series := range parsed.Data.Result {
		service := series.Stream["service"]
		_, requireJSON := jsonLogServices[service]
		for _, pair := range series.Values {
			if len(pair) < 2 {
				continue
			}
			ns, err := strconv.ParseInt(pair[0], 10, 64)
			if err != nil {
				continue
			}
			raw := strings.TrimSpace(pair[1])
			if raw == "" {
				continue
			}
			entry := logEntry{
				Time:    time.Unix(0, ns).UTC().Format(time.RFC3339Nano),
				Service: service,
				Level:   "info",
				Msg:     raw,
				Raw:     raw,
			}
			var fields map[string]any
			if err := json.Unmarshal([]byte(raw), &fields); err != nil {
				if requireJSON {
					continue
				}
			} else {
				if msg, ok := fields["msg"].(string); ok {
					entry.Msg = msg
				} else if message, ok := fields["message"].(string); ok {
					entry.Msg = message
				} else if requireJSON {
					continue
				}
				if lvl, ok := fields["level"].(string); ok {
					entry.Level = strings.ToLower(lvl)
				}
				if svc, ok := fields["service"].(string); ok && svc != "" {
					entry.Service = svc
				}
				if code, ok := fields["code"].(string); ok && code != "" {
					entry.Code = code
				}
				if t, ok := fields["time"].(string); ok && t != "" {
					entry.Time = t
				} else if n, ok := fields["time"].(float64); ok {
					entry.Time = time.UnixMilli(int64(n)).UTC().Format(time.RFC3339Nano)
				}
			}
			out = append(out, entry)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return logEntryTime(out[i]).After(logEntryTime(out[j]))
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// logEntryTime parses an entry's time for newest-first ordering; zero if unparseable.
func logEntryTime(entry logEntry) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, entry.Time); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, entry.Time); err == nil {
		return t
	}
	return time.Time{}
}
