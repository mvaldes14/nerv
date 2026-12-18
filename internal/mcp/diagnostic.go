package mcp

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"syscall"
)

// failure contains only locally chosen labels and bounded numeric metadata.
// Never retain transport errors, server headers, or response data here.
type failure struct {
	stage, reason    string
	httpStatus, page int
	limit            int
	kind             error
}

func (f *failure) Error() string { return f.reason }
func (f *failure) Unwrap() error { return f.kind }

func safeFailure(err error) failure {
	var known *failure
	if errors.As(err, &known) {
		return *known
	}
	switch {
	case errors.Is(err, errExpired):
		return failure{reason: "session_expired", kind: errExpired}
	case errors.Is(err, errProtocol):
		return failure{reason: "invalid_response", kind: errProtocol}
	default:
		return failure{reason: "request_failed", kind: errRemote}
	}
}

func atStage(stage string, page int, err error) error {
	f := safeFailure(err)
	f.stage, f.page = stage, page
	return &f
}

func transportFailure(err error) *failure {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var tlsRecord tls.RecordHeaderError
	var netErr net.Error
	reason := "transport_error"
	switch {
	case errors.Is(err, context.Canceled):
		reason = "canceled"
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		reason = "deadline_exceeded"
	case errors.As(err, &dns):
		reason = "dns_lookup_failed"
	case errors.As(err, &cert):
		reason = "tls_verification_failed"
	case errors.Is(err, http.ErrSchemeMismatch):
		reason = "https_endpoint_speaks_http"
	case errors.As(err, &tlsRecord):
		reason = "tls_handshake_failed"
	case errors.Is(err, syscall.ECONNREFUSED):
		reason = "connection_refused"
	}
	return &failure{reason: reason, kind: errRemote}
}

func logDiscoveryFailure(logger *slog.Logger, server string, err error) {
	f := safeFailure(err)
	attrs := []slog.Attr{slog.String("server", server), slog.String("stage", f.stage), slog.String("reason", f.reason)}
	if f.httpStatus >= 100 && f.httpStatus <= 599 {
		attrs = append(attrs, slog.Int("http_status", f.httpStatus))
	}
	if f.page > 0 {
		attrs = append(attrs, slog.Int("page", f.page))
	}
	if f.limit > 0 {
		attrs = append(attrs, slog.Int("limit", f.limit))
	}
	logger.LogAttrs(context.Background(), slog.LevelWarn, "MCP catalog unavailable", attrs...)
}
