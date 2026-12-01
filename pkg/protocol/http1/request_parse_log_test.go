package http1

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	inStats "github.com/cloudwego/hertz/internal/stats"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/hlog"
	"github.com/cloudwego/hertz/pkg/common/test/mock"
	"github.com/cloudwego/hertz/pkg/common/tracer/stats"
	"github.com/cloudwego/hertz/pkg/common/tracer/traceinfo"
	"github.com/cloudwego/hertz/pkg/protocol"
	"github.com/cloudwego/hertz/pkg/protocol/http1/resp"
)

type parseLogEntry struct{ id, message string }
type parseLogRecorder struct {
	hlog.FullLogger
	entries []parseLogEntry
}

func (l *parseLogRecorder) CtxErrorf(c context.Context, f string, args ...interface{}) {
	id, _ := c.Value("K_LOGID").(string)
	l.entries = append(l.entries, parseLogEntry{id, fmt.Sprintf(f, args...)})
}

type parseLogConn struct{ *mock.Conn }

func (*parseLogConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 12345}
}

func malformedMultipart(id, expect string) string {
	header := ""
	if id != "" {
		header = "x-tt-logid: " + id + "\r\n"
	}
	if expect != "" {
		header += "Expect: 100-continue\r\n"
	}
	body := "--boundary\r\nBroken MIME header SECRET_BODY\r\n\r\nhello\r\n--boundary--\r\n"
	return fmt.Sprintf("POST /callback?token=SECRET_QUERY HTTP/1.1\r\nHost: example.invalid\r\n%sContent-Type: multipart/form-data; boundary=boundary\r\nContent-Length: %d\r\n\r\n%s", header, len(body), body)
}

func TestRequestParseLog(t *testing.T) {
	oldEnabled := requestParseErrorLogEnabled
	oldLogger := hlog.SystemLogger()
	recorder := &parseLogRecorder{FullLogger: oldLogger}
	hlog.SetSystemLogger(recorder)
	t.Cleanup(func() { requestParseErrorLogEnabled = oldEnabled; hlog.SetSystemLogger(oldLogger) })
	for _, tc := range []struct {
		name, id, source, prefix, expect                                string
		stream, trace, disableNormalizing, disabled, valid, headerError bool
		wantHandled                                                     int
	}{
		{name: "multipart", id: "20261201_ORIGINAL", source: "upstream_header"},
		{name: "missing", source: "missing"},
		{name: "invalid", id: "not a logid", source: "invalid"},
		{name: "overlong", id: strings.Repeat("a", 129), source: "invalid"},
		{name: "stream", id: "STREAM", source: "upstream_header", stream: true},
		{name: "expect_continue", id: "CONTINUE", source: "upstream_header", expect: "yes"},
		{name: "stream_expect_continue", id: "STREAM_CONTINUE", source: "upstream_header", expect: "yes", stream: true},
		{name: "tracing", id: "TRACED", source: "upstream_header", trace: true},
		{name: "noncanonical_header", id: "LOWERCASE", source: "upstream_header", disableNormalizing: true},
		{name: "keepalive_new_id", id: "SECOND", source: "upstream_header", prefix: "GET /first HTTP/1.1\r\nHost: example.invalid\r\nX-Tt-Logid: FIRST\r\n\r\n", wantHandled: 1},
		{name: "keepalive_missing_id", source: "missing", prefix: "GET /first HTTP/1.1\r\nHost: example.invalid\r\nX-Tt-Logid: FIRST\r\n\r\n", wantHandled: 1},
		{name: "header_error_after_keepalive", source: "header_unavailable", headerError: true, prefix: "GET /first HTTP/1.1\r\nHost: example.invalid\r\nX-Tt-Logid: FIRST\r\n\r\n", wantHandled: 1},
		{name: "disabled", id: "DISABLED", disabled: true},
		{name: "valid_request", id: "VALID", valid: true, wantHandled: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requestParseErrorLogEnabled = !tc.disabled
			recorder.entries = nil
			handled := 0
			s := NewServer()
			s.StreamRequestBody, s.EnableTrace = tc.stream, tc.trace
			s.DisableHeaderNamesNormalizing = tc.disableNormalizing
			s.IdleTimeout = time.Second
			s.Core = &mockCore{
				ctxPool: &sync.Pool{New: func() interface{} {
					r := app.NewContext(0)
					ti := traceinfo.NewTraceInfo()
					ti.Stats().SetLevel(stats.LevelDetailed)
					r.SetTraceInfo(ti)
					return r
				}},
				controller: &inStats.Controller{},
				isRunning:  true,
				mockHandler: func(_ context.Context, r *app.RequestContext) {
					handled++
					r.SetStatusCode(200)
				},
			}
			raw := tc.prefix + malformedMultipart(tc.id, tc.expect)
			if tc.valid {
				raw = "GET /ok HTTP/1.1\r\nHost: example.invalid\r\nConnection: close\r\nX-Tt-Logid: VALID\r\n\r\n"
			}
			if tc.headerError {
				raw = tc.prefix + "ErrorFirstLine\r\n\r\n"
			}
			conn := &parseLogConn{mock.NewConn(raw)}
			// An inherited connection ID must never become the request's LogID.
			err := s.Serve(context.WithValue(context.Background(), "K_LOGID", "CONNECTION_ID"), conn)
			if !tc.valid && !tc.headerError && (err == nil || !strings.Contains(err.Error(), "malformed MIME header")) {
				t.Fatalf("parse error=%v", err)
			}
			if handled != tc.wantHandled {
				t.Fatalf("handler calls=%d want=%d", handled, tc.wantHandled)
			}
			if tc.disabled || tc.valid {
				if len(recorder.entries) != 0 {
					t.Fatalf("unexpected diagnostic logs: %+v", recorder.entries)
				}
				return
			}
			if len(recorder.entries) != 1 {
				t.Fatalf("diagnostic count=%d", len(recorder.entries))
			}
			e := recorder.entries[0]
			wantID := tc.id
			if tc.source != "upstream_header" {
				wantID = ""
			}
			if e.id != wantID {
				t.Fatalf("logger context LogID=%q want=%q", e.id, wantID)
			}
			for _, want := range []string{"request_parse_failed", "logid_source=" + tc.source, "peer_addr=\"192.0.2.1:12345\""} {
				if !strings.Contains(e.message, want) {
					t.Fatalf("missing %q: %s", want, e.message)
				}
			}
			if !tc.headerError && !strings.Contains(e.message, "method=\"POST\" path=\"/callback\"") {
				t.Fatalf("lost request metadata: %s", e.message)
			}
			for _, secret := range []string{"SECRET", "token=", "FIRST", "CONNECTION_ID"} {
				if strings.Contains(e.message, secret) {
					t.Fatalf("unexpected field %q: %s", secret, e.message)
				}
			}
			// Consume any successful/100-continue responses before the final 400.
			w := conn.WriterRecorder()
			for i := 0; i <= tc.wantHandled; i++ {
				var response protocol.Response
				if e := resp.Read(&response, w); e != nil {
					t.Fatalf("read response: %v", e)
				}
				if i == tc.wantHandled && response.StatusCode() != 400 {
					t.Fatalf("expected unchanged 400, got %d", response.StatusCode())
				}
			}
			t.Logf("context_logid=%q %s", e.id, e.message)
		})
	}
}
