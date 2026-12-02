package logging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/regexp"
)

const (
	diagnosticLogRuneLimit     = 300
	diagnosticLogScanRuneLimit = 600
	credentialFieldName        = `(?:access[\s_-]*token|refresh[\s_-]*token|session[\s_-]*token|id[\s_-]*token|api[\s_-]*key|client[\s_-]*secret|private[\s_-]*key|code[\s_-]*verifier|proxy[\s_-]*authorization|authorization|password|credential|token|secret)`
)

var (
	accessTokenExpiredLogPattern  = regexp.MustCompile(`(?i)access token expired`)
	sensitiveLogAssignmentPattern = regexp.MustCompile(`(?i)(["']?` + credentialFieldName + `["']?\s*[:=]\s*)(?:(?:bearer|basic)\s+[^\s,;]+|"(?:\\.|[^"])*"|'(?:\\.|[^'])*'|[^\s,;&}\]]+)`)
	sensitiveBodyFieldPattern     = regexp.MustCompile(`(?i)` + credentialFieldName + `(?:\\*["'])?\s*[:=]`)
	authorizationLogPattern       = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[^\s,;]+`)
	bodyAuthorizationPattern      = regexp.MustCompile(`(?i)\b(bearer|basic)[ \t]+([a-z0-9._~+/$=-]+)`)
	opaqueCredentialLogPattern    = regexp.MustCompile(`\b(?:devin-session-token(?:\$|%24)[A-Za-z0-9._+/=$-]+|sk-[A-Za-z0-9._-]{16,}|ya29\.[A-Za-z0-9._-]+|1//[A-Za-z0-9._-]+|eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)`)
	urlUserinfoLogPattern         = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s@]+@`)
	diagnosticStatusPattern       = regexp.MustCompile(`(?i)\bstatus(?:\s+code)?\s*[:=]?\s*([1-5][0-9]{2})\b`)
)

// SafeDiagnosticForLog returns a bounded, single-line diagnostic suitable for
// ordinary application logs. It preserves the access-token-expired signal while
// redacting credential values and URL userinfo.
func SafeDiagnosticForLog(message string) string {
	excerpt, sourceTruncated := diagnosticRunePrefix(message, diagnosticLogScanRuneLimit)
	if sourceTruncated && !accessTokenExpiredLogPattern.MatchString(excerpt) {
		if marker := accessTokenExpiredLogPattern.FindString(message); marker != "" {
			excerpt += " ... " + marker
		}
	}

	excerpt = strings.Join(strings.Fields(excerpt), " ")
	if excerpt == "" {
		return ""
	}
	excerpt = urlUserinfoLogPattern.ReplaceAllString(excerpt, `${1}[REDACTED]@`)
	excerpt = sensitiveLogAssignmentPattern.ReplaceAllString(excerpt, `${1}"[REDACTED]"`)
	excerpt = authorizationLogPattern.ReplaceAllString(excerpt, `${1} [REDACTED]`)
	excerpt = opaqueCredentialLogPattern.ReplaceAllString(excerpt, "[REDACTED]")
	return truncateDiagnosticLogExcerpt(excerpt, sourceTruncated)
}

// RedactBodyForLog omits a body containing credential markers. A credential
// value can span nested or escaped JSON, so a partial excerpt is unsafe.
func RedactBodyForLog(body []byte) []byte {
	if sensitiveBodyFieldPattern.Match(body) || opaqueCredentialLogPattern.Match(body) ||
		urlUserinfoLogPattern.Match(body) || bodyHasAuthorizationValue(body) {
		return []byte(`{"redacted":"credential material"}`)
	}
	return body
}

func bodyHasAuthorizationValue(body []byte) bool {
	for _, match := range bodyAuthorizationPattern.FindAllSubmatch(body, -1) {
		if bytes.EqualFold(match[1], []byte("bearer")) {
			return true
		}
		// Bare Basic credentials use Devin's key-key form or an encoded user:password.
		value := match[2]
		mid := len(value) / 2
		if mid > 0 && value[mid] == '-' && bytes.Equal(value[:mid], value[mid+1:]) {
			return true
		}
		decoded, err := base64.RawStdEncoding.DecodeString(string(bytes.TrimRight(value, "=")))
		if err == nil && bytes.IndexByte(decoded, ':') >= 0 {
			return true
		}
	}
	return false
}

// SafeErrorDiagnostic extracts only allowlisted failure signals from an
// arbitrary error. It never carries the original free-form error text.
func SafeErrorDiagnostic(err error) string {
	if err == nil {
		return ""
	}
	parts := make([]string, 0, 4)
	appendPart := func(part string) {
		if part == "" {
			return
		}
		for _, existing := range parts {
			if existing == part {
				return
			}
		}
		parts = append(parts, part)
	}

	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		appendPart("unexpected_EOF")
	case errors.Is(err, io.EOF):
		appendPart("EOF")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		appendPart("timeout")
	}
	if errors.Is(err, context.Canceled) {
		appendPart("canceled")
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr != nil && netErr.Timeout() {
		appendPart("timeout")
	}

	rawOriginal := err.Error()
	raw := strings.ToLower(rawOriginal)
	if strings.EqualFold(strings.TrimSpace(rawOriginal), "EOF") {
		appendPart("EOF")
	}
	if strings.Contains(raw, "socks") && (strings.Contains(raw, "authentication failed") || strings.Contains(raw, "authentication required")) {
		appendPart("proxy_authentication_failed")
	}
	for _, signal := range []struct {
		needle string
		label  string
	}{
		{needle: "socks", label: "proxy=socks"},
		{needle: "proxyconnect", label: "proxy_connect_failed"},
		{needle: "proxy connect", label: "proxy_connect_failed"},
		{needle: "dial ", label: "dial_failed"},
		{needle: "dial failed", label: "dial_failed"},
		{needle: "connection refused", label: "connection_refused"},
		{needle: "connection reset", label: "connection_reset"},
		{needle: "connection aborted", label: "connection_aborted"},
		{needle: "stream reset", label: "stream_reset"},
		{needle: "network is unreachable", label: "network_unreachable"},
		{needle: "no route to host", label: "network_unreachable"},
		{needle: "no such host", label: "dns_not_found"},
		{needle: "server misbehaving", label: "dns_failure"},
		{needle: "tls handshake timeout", label: "tls_handshake_timeout"},
		{needle: "i/o timeout", label: "timeout"},
		{needle: "deadline exceeded", label: "timeout"},
		{needle: "unexpected eof", label: "unexpected_EOF"},
		{needle: "certificate", label: "tls_certificate_error"},
		{needle: "invalid character", label: "invalid_response_json"},
		{needle: "cannot unmarshal", label: "invalid_response_json"},
		{needle: "invalid_grant", label: "oauth_error=invalid_grant"},
		{needle: "refresh_token_expired", label: "oauth_error=refresh_token_expired"},
		{needle: "refresh_token_revoked", label: "oauth_error=refresh_token_revoked"},
		{needle: "refresh_token_reused", label: "oauth_error=refresh_token_reused"},
	} {
		if strings.Contains(raw, signal.needle) {
			appendPart(signal.label)
		}
	}
	if match := diagnosticStatusPattern.FindStringSubmatch(rawOriginal); len(match) == 2 {
		appendPart("status=" + match[1])
	}
	if len(parts) == 0 {
		appendPart(fmt.Sprintf("error_type=%T", err))
	}
	return strings.Join(parts, " ")
}

func diagnosticRunePrefix(value string, limit int) (string, bool) {
	if limit <= 0 {
		return "", value != ""
	}
	count := 0
	for index := range value {
		if count == limit {
			return value[:index], true
		}
		count++
	}
	return value, false
}

func truncateDiagnosticLogExcerpt(message string, sourceTruncated bool) string {
	runes := []rune(message)
	if len(runes) <= diagnosticLogRuneLimit {
		if sourceTruncated {
			return message + "..."
		}
		return message
	}

	output := string(runes[:diagnosticLogRuneLimit])
	if match := accessTokenExpiredLogPattern.FindStringIndex(message); match != nil {
		markerStart := utf8.RuneCountInString(message[:match[0]])
		markerEnd := markerStart + utf8.RuneCountInString(message[match[0]:match[1]])
		if markerEnd > diagnosticLogRuneLimit {
			separator := " ... "
			prefixLimit := diagnosticLogRuneLimit - len([]rune(separator)) - (markerEnd - markerStart)
			if prefixLimit < 0 {
				prefixLimit = 0
			}
			output = string(runes[:prefixLimit]) + separator + string(runes[markerStart:markerEnd])
		}
	}
	return output + "..."
}
