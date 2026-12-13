package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"duckapi/internal/duck"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message, typ, code, param string) {
	writeJSON(w, status, ErrorResponse{Error: errorDetail(message, typ, code, param)})
}

func errorDetail(message, typ, code, param string) ErrorDetail {
	d := ErrorDetail{Message: message, Type: typ}
	if code != "" {
		d.Code = &code
	}
	if param != "" {
		d.Param = &param
	}
	return d
}

// upstreamError maps a client error to an HTTP status, a client-facing
// message, and the OpenAI error type and code. Upstream refusals are
// named plainly: 451 means the service does not serve this network, and
// a persistent 429 is the rate limit (the daily limit resets at
// midnight UTC).
func upstreamError(err error) (int, string, string, string) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return 499, "the client disconnected or the request timed out", "api_error", ""
	}
	msg := err.Error()
	var de *duck.Error
	if errors.As(err, &de) {
		switch de.Status {
		case 451:
			return 451, "Duck.ai is unavailable from this network: the upstream returned 451 (unavailable for legal reasons), so the service does not serve this region or egress. A proxy or a different network is required.", "api_error", "upstream_unavailable"
		case 429:
			return 429, msg + " — upstream rate limit; if this is the daily limit, it resets at midnight UTC", "rate_limit_error", "rate_limit_exceeded"
		case 404:
			return 404, msg, "invalid_request_error", "model_not_found"
		case 400:
			return 400, msg, "invalid_request_error", ""
		}
	}
	switch {
	case strings.Contains(msg, "returned 429"):
		return 429, msg, "rate_limit_error", "rate_limit_exceeded"
	case strings.Contains(msg, "returned 404"):
		return 404, msg, "invalid_request_error", "model_not_found"
	case strings.Contains(msg, "returned 400"):
		return 400, msg, "invalid_request_error", ""
	}
	return 502, msg, "api_error", ""
}

// secondsToUTCMidnight is the Retry-After value for the daily limit.
func secondsToUTCMidnight() int {
	now := time.Now().UTC()
	next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	return int(time.Until(next).Seconds())
}
