package http1

import (
	"context"
	"fmt"
	"strings"

	"github.com/cloudwego/hertz/pkg/common/hlog"
	"github.com/cloudwego/hertz/pkg/common/utils"
	"github.com/cloudwego/hertz/pkg/network"
	"github.com/cloudwego/hertz/pkg/protocol"
)

// Temporary ByteDance diagnostic patch. Read once at process startup; disabled
// by default. K_LOGID matches middleware/hertz/byted/consts.LOGIDKEY. This is
// intentionally not a general-purpose upstream tracing API.
var requestParseErrorLogEnabled, _ = utils.GetBoolFromEnv("HERTZ_LOG_REQUEST_PARSE_ERROR")

type requestParseLog struct {
	stage, logID, logIDSource, method, path string
}

func (l *requestParseLog) capture(h *protocol.RequestHeader) {
	l.stage = "body"
	l.logIDSource = "missing"
	// Iterate to also support DisableHeaderNamesNormalizing. Header storage can
	// be reset/reused by body parsing, so retain owned strings, never byte slices.
	h.VisitAll(func(k, v []byte) {
		if strings.EqualFold(string(k), "X-Tt-Logid") {
			l.logID = string(v)
		}
	})
	if l.logID != "" {
		l.logIDSource = "upstream_header"
		if !validDiagnosticLogID(l.logID) {
			l.logID, l.logIDSource = "", "invalid"
		}
	}
	l.method = boundedDiagnosticField(string(h.Method()), 32)
	// Only log origin-form paths, with query and fragment excluded. Do not
	// accidentally expose credentials from an absolute-form request target.
	target := string(h.RequestURI())
	if strings.HasPrefix(target, "/") {
		if i := strings.IndexAny(target, "?#"); i >= 0 {
			target = target[:i]
		}
		l.path = boundedDiagnosticField(target, 256)
	}
}

func validDiagnosticLogID(id string) bool {
	if len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func boundedDiagnosticField(s string, max int) string {
	if len(s) > max {
		return s[:max]
	}
	return s
}

func (l *requestParseLog) write(c context.Context, conn network.Conn, err error) {
	if l == nil {
		return
	}
	peer := ""
	if addr := conn.RemoteAddr(); addr != nil {
		peer = boundedDiagnosticField(addr.String(), 256)
	}
	// Override even when missing: a connection-level ID must not be attributed
	// to this request. No synthetic ID is presented as an upstream LogID.
	c = context.WithValue(c, "K_LOGID", l.logID) //nolint:staticcheck // internal logger contract
	// The original framework error remains unchanged. Do not duplicate its raw
	// error text here: MIME parser errors may contain attacker-controlled data.
	// The old internal logger does not implement all fmt verbs (notably %q
	// and %T). Format here so values remain quoted and err is never expanded.
	message := fmt.Sprintf(
		"request_parse_failed stage=%s logid_source=%s request_logid=%q method=%q path=%q peer_addr=%q error_type=%T",
		l.stage, l.logIDSource, l.logID, l.method, l.path, peer, err)
	hlog.SystemLogger().CtxErrorf(c, "%s", message)
}
