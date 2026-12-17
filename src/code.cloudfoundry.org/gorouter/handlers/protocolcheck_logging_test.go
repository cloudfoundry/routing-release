package handlers_test

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap/zapcore"

	"code.cloudfoundry.org/gorouter/accesslog/schema"
	"code.cloudfoundry.org/gorouter/config"
	"code.cloudfoundry.org/gorouter/errorwriter"
	"code.cloudfoundry.org/gorouter/handlers"
	"code.cloudfoundry.org/gorouter/test_util"
)

var _ = Describe("Rejected request target logging", func() {
	DescribeTable("redacts credentials and queries without changing the request", func(target, loggedTarget string) {
		logger := test_util.NewTestLogger("protocolcheck")
		req, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET " + target + " HTTP/1.1\r\nHost: app.example\r\n\r\n")))
		Expect(err).NotTo(HaveOccurred())
		originalURL := req.URL.String()
		resp := httptest.NewRecorder()
		handlers.NewProtocolCheck(logger.Logger, errorwriter.NewPlaintextErrorWriter(), false).ServeHTTP(resp, req, func(http.ResponseWriter, *http.Request) {
			Fail("rejected request was forwarded")
		})

		Expect(resp.Code).To(Equal(http.StatusBadRequest))
		Expect(resp.Header().Get("X-Cf-RouterError")).To(Equal("invalid_request_target"))
		Expect(req.RequestURI).To(Equal(target))
		Expect(req.URL.String()).To(Equal(originalURL))
		infoLines := logger.Lines(zapcore.InfoLevel)
		Expect(strings.Join(infoLines, "\n")).NotTo(ContainSubstring("password"))
		Expect(strings.Join(infoLines, "\n")).NotTo(ContainSubstring("secret"))
		var entry struct {
			Message string            `json:"message"`
			Data    map[string]string `json:"data"`
		}
		Expect(json.Unmarshal([]byte(infoLines[0]), &entry)).To(Succeed())
		Expect(entry.Message).To(Equal("invalid-request-target"))
		Expect(entry.Data["request-target"]).To(Equal(loggedTarget))
		Expect(entry.Data["method"]).To(Equal("GET"))
	},
		Entry("missing authority", "http:/path?token=secret", "/path"),
		Entry("userinfo and empty host", "http://user:password@/path?token=secret", "/path"),
		Entry("malformed authority", "ws://user:password@host:80:90/path?token=secret", "host:80:90/path"),
		Entry("opaque credentials", "x:user:password@host/path?token=secret", ""),
		Entry("escaped path", "http:/path%2Fpart?token=secret", "/path%2Fpart"),
	)

	It("does not expose query values hidden by access log redaction", func() {
		logger := test_util.NewTestLogger("protocolcheck")
		req, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET http:/path?token=secret HTTP/1.1\r\nHost: app.example\r\n\r\n")))
		Expect(err).NotTo(HaveOccurred())
		req.RemoteAddr = "127.0.0.1:12345"
		resp := httptest.NewRecorder()
		handlers.NewProtocolCheck(logger.Logger, errorwriter.NewPlaintextErrorWriter(), false).ServeHTTP(resp, req, func(http.ResponseWriter, *http.Request) {
			Fail("rejected request was forwarded")
		})
		record := schema.AccessLogRecord{Request: req, RedactQueryParams: config.REDACT_QUERY_PARMS_ALL}
		Expect(record.LogMessage()).NotTo(ContainSubstring("secret"))
		Expect(strings.Join(logger.Lines(zapcore.InfoLevel), "\n")).NotTo(ContainSubstring("secret"))
	})

	It("limits the logged target to 256 bytes", func() {
		logger := test_util.NewTestLogger("protocolcheck")
		target := "http:/" + strings.Repeat("p", 1024) + "?token=secret"
		req, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET " + target + " HTTP/1.1\r\nHost: app.example\r\n\r\n")))
		Expect(err).NotTo(HaveOccurred())
		resp := httptest.NewRecorder()
		handlers.NewProtocolCheck(logger.Logger, errorwriter.NewPlaintextErrorWriter(), false).ServeHTTP(resp, req, func(http.ResponseWriter, *http.Request) {
			Fail("rejected request was forwarded")
		})
		var entry struct {
			Data map[string]string `json:"data"`
		}
		Expect(json.Unmarshal([]byte(logger.Lines(zapcore.InfoLevel)[0]), &entry)).To(Succeed())
		Expect(entry.Data["request-target"]).To(HaveLen(256))
		Expect(entry.Data["request-target"]).To(HavePrefix("/"))
		Expect(entry.Data["request-target"]).To(HaveSuffix("..."))
	})
})
