package utils

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// W3C Trace Context (https://www.w3.org/TR/trace-context/)
//
// The hub stamps every request it relays to a node with a traceparent header;
// nodes continue that trace instead of starting a new one. Spans from the hub
// and the nodes then share one trace ID and link up parent→child, so a request
// can be followed across the mesh in any OTLP backend.

// TraceparentHeader is the W3C trace context header name.
const TraceparentHeader = "traceparent"

// FormatTraceparent renders a version-00, sampled traceparent value.
func FormatTraceparent(traceID, spanID string) string {
	return "00-" + traceID + "-" + spanID + "-01"
}

// ParseTraceparent extracts the trace ID and parent span ID from a traceparent
// value. ok is false for anything malformed, which callers treat as "no
// incoming trace" per the spec.
func ParseTraceparent(v string) (traceID, parentSpanID string, ok bool) {
	v = strings.TrimSpace(v)
	parts := strings.Split(v, "-")
	if len(parts) < 4 {
		return "", "", false
	}
	version, traceID, parentSpanID, flags := parts[0], parts[1], parts[2], parts[3]
	if !isLowerHex(version, 2) || version == "ff" || !isLowerHex(flags, 2) {
		return "", "", false
	}
	// Version 00 has exactly four fields; later versions may append more.
	if version == "00" && len(parts) != 4 {
		return "", "", false
	}
	if !isLowerHex(traceID, 32) || allZero(traceID) || !isLowerHex(parentSpanID, 16) || allZero(parentSpanID) {
		return "", "", false
	}
	return traceID, parentSpanID, true
}

// InjectTraceContext sets the traceparent header on h from the trace and span
// in ctx. It does nothing when ctx carries no trace.
func InjectTraceContext(ctx context.Context, h http.Header) {
	if v := TraceparentFromContext(ctx); v != "" {
		h.Set(TraceparentHeader, v)
	}
}

// TraceparentFromContext returns the traceparent value for ctx, or "".
func TraceparentFromContext(ctx context.Context) string {
	traceID, spanID := TraceIDFromContext(ctx), SpanIDFromContext(ctx)
	if traceID == "" || spanID == "" {
		return ""
	}
	return FormatTraceparent(traceID, spanID)
}

// StartClientSpan starts a client span for an outgoing request, a child of the
// span in ctx. The returned context carries the client span, so
// InjectTraceContext on it makes the remote server span its child. Call end
// with the response status (0 if there was none) and the request error.
// Without a trace in ctx, it returns ctx unchanged and end does nothing.
func StartClientSpan(ctx context.Context, name string, attrs map[string]string) (context.Context, func(status int, err error)) {
	traceID, parent := TraceIDFromContext(ctx), SpanIDFromContext(ctx)
	if traceID == "" {
		return ctx, func(int, error) {}
	}
	spanID := NewSpanID()
	start := time.Now()
	return WithTraceContext(ctx, traceID, spanID), func(status int, err error) {
		e := TraceEntry{
			TraceID:      traceID,
			SpanID:       spanID,
			ParentSpanID: parent,
			Name:         name,
			Service:      "scutum",
			Kind:         "client",
			Time:         start,
			DurationMs:   time.Since(start).Milliseconds(),
			Status:       "ok",
			Source:       "internal",
			Attributes:   map[string]string{},
		}
		for k, v := range attrs {
			e.Attributes[k] = v
		}
		if status > 0 {
			e.Attributes["http.status_code"] = strconv.Itoa(status)
		}
		if err != nil {
			e.Status, e.Error = "error", err.Error()
		} else if status >= 400 {
			e.Status, e.Error = "error", "HTTP "+strconv.Itoa(status)
		}
		AppendSpan(e)
	}
}

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func allZero(s string) bool {
	return strings.Trim(s, "0") == ""
}
