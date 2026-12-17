package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap/zapcore"

	"code.cloudfoundry.org/gorouter/common/secure"
	routerconfig "code.cloudfoundry.org/gorouter/config"
	"code.cloudfoundry.org/gorouter/errorwriter"
	fakeRegistry "code.cloudfoundry.org/gorouter/registry/fakes"
	"code.cloudfoundry.org/gorouter/route"
	"code.cloudfoundry.org/gorouter/routeservice"
	"code.cloudfoundry.org/gorouter/test_util"
)

var _ = Describe("Untrusted route service signature logging", func() {
	const message = "route-service-signature-not-bound-to-destination"
	var (
		rs     *RouteService
		req    *http.Request
		info   *RequestInfo
		crypto *secure.AesGCM
		logger *test_util.TestLogger
	)

	setSignature := func(serviceURL string, requested time.Time) {
		signature, metadata, err := routeservice.BuildSignatureAndMetadata(crypto, &routeservice.SignatureContents{
			ForwardedUrl: "https://app.example/path", RouteServiceUrl: serviceURL, RequestedTime: requested,
		})
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set(routeservice.HeaderKeySignature, signature)
		req.Header.Set(routeservice.HeaderKeyMetadata, metadata)
	}
	lines := func(level zapcore.Level) string {
		return strings.Join(logger.Lines(level), "\n")
	}
	// Exercise the same classification/validation ordering as the proxy chain.
	// The marker after clientcert stands in for CfIdentity and later handlers.
	serve := func(request *http.Request) (*httptest.ResponseRecorder, bool) {
		cfg, err := routerconfig.DefaultConfig()
		Expect(err).NotTo(HaveOccurred())
		clientcert := NewClientCert(rs.IsRouteServiceTraffic, func(r *http.Request) (bool, error) {
			_, err := rs.ArrivedViaRouteService(r, logger.Logger)
			return false, err
		}, routerconfig.ALWAYS_FORWARD, cfg, logger.Logger, errorwriter.NewPlaintextErrorWriter())
		response := httptest.NewRecorder()
		afterClientCert := false
		clientcert.ServeHTTP(response, request, func(w http.ResponseWriter, r *http.Request) {
			afterClientCert = true
			rs.IsRouteServiceTraffic(r) // X-Forwarded-Proto classification.
			rs.ServeHTTP(w, r, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
		})
		return response, afterClientCert
	}

	BeforeEach(func() {
		logger = test_util.NewTestLogger("test")
		var err error
		crypto, err = secure.NewAesGCM([]byte("ABCDEFGHIJKLMNOP"))
		Expect(err).NotTo(HaveOccurred())
		pool := route.NewPool(&route.PoolOpts{Logger: logger.Logger, Host: "app.example", ContextPath: "/path"})
		reg := &fakeRegistry.FakeRegistry{}
		reg.LookupReturns(pool)
		cfg := routeservice.NewRouteServiceConfig(logger.Logger, true, false, nil, time.Minute, crypto, nil, true, false, false, true, nil)
		rs = NewRouteService(cfg, reg, logger.Logger, errorwriter.NewPlaintextErrorWriter()).(*RouteService)
		info = &RequestInfo{RoutePool: pool, TraceInfo: TraceInfo{TraceID: "trace-id", SpanID: "span-id"}}
		req = httptest.NewRequest(http.MethodGet, "https://app.example/path?token=secret", nil)
		req = req.WithContext(context.WithValue(req.Context(), RequestInfoCtxKey, info))
		req.Header.Set("Authorization", "private-authorization")
		req.Header.Set("X-Forwarded-Client-Cert", "private-identity")
	})

	for _, strict := range []bool{false, true} {
		Context(fmt.Sprintf("strict validation %t", strict), func() {
			BeforeEach(func() {
				rs.config = routeservice.NewRouteServiceConfig(logger.Logger, true, false, nil, time.Minute, crypto, nil, true, strict, false, true, nil)
			})
			DescribeTable("logs one decision with its reason and outcome", func(signedURL, currentService, reason string) {
				if currentService != "" {
					info.RoutePool.Put(route.NewEndpoint(&route.EndpointOpts{RouteServiceUrl: currentService}))
				}
				setSignature(signedURL, time.Now())
				Expect(rs.IsRouteServiceTraffic(req)).To(BeFalse())
				Expect(rs.IsRouteServiceTraffic(req)).To(BeFalse())
				Expect(logger.TestSink.Lines()).To(BeEmpty())

				response, afterClientCert := serve(req)
				expectedStatus, outcome, level := http.StatusNoContent, "allowed", zapcore.InfoLevel
				if currentService != "" {
					expectedStatus, outcome, level = http.StatusBadGateway, "rejected", zapcore.ErrorLevel
					Expect(afterClientCert).To(BeFalse())
					Expect(response.Header().Get("X-Cf-Routererror")).To(BeEmpty())
				} else {
					Expect(afterClientCert).To(BeTrue())
					if strict {
						expectedStatus, outcome, level = http.StatusBadRequest, "rejected", zapcore.ErrorLevel
					}
				}
				Expect(response.Code).To(Equal(expectedStatus))
				Expect(strings.Count(strings.Join(logger.TestSink.Lines(), "\n"), message)).To(Equal(1))
				Expect(logger.Lines(level)).To(HaveLen(1))
				if outcome == "allowed" {
					Expect(logger.Lines(zapcore.ErrorLevel)).To(BeEmpty())
				} else {
					Expect(lines(zapcore.InfoLevel)).NotTo(ContainSubstring(message))
				}
				var entry struct{ Data map[string]interface{} }
				Expect(json.Unmarshal([]byte(logger.Lines(level)[0]), &entry)).To(Succeed())
				for key, value := range map[string]string{
					"reason": reason, "outcome": outcome, "host": "app.example", "path": "/path",
					"trace-id": "trace-id", "span-id": "span-id",
				} {
					Expect(entry.Data).To(HaveKeyWithValue(key, value))
				}
				for _, secret := range []string{"token=secret", "private-authorization", "private-identity", req.Header.Get(routeservice.HeaderKeySignature)} {
					Expect(strings.Join(logger.TestSink.Lines(), "\n")).NotTo(ContainSubstring(secret))
				}
			},
				Entry("different destination host", "https://other.example/path", "", "destination_mismatch"),
				Entry("different destination port", "https://app.example:444/path", "", "destination_mismatch"),
				Entry("different destination path", "https://app.example/other", "", "destination_mismatch"),
				Entry("disallowed legacy token", "", "", "binding_not_trusted"),
				Entry("malformed signed service URL", "mailto:service@example.com", "", "binding_not_trusted"),
				Entry("route rebound to another service", "https://old.example", "https://new.example", "binding_not_trusted"),
				Entry("disallowed legacy callback", "", "https://service.example", "binding_not_trusted"),
				Entry("malformed current service URL", "https://service.example", "https://%zz", "binding_not_trusted"),
			)
		})
	}

	DescribeTable("logs each request with the matched route, without a host cache", func(matchedHost string, hosts []string) {
		info.RoutePool = route.NewPool(&route.PoolOpts{Logger: logger.Logger, Host: matchedHost, ContextPath: "/path"})
		setSignature("", time.Now())
		for _, host := range hosts {
			request := req.Clone(req.Context())
			request.Host = host
			response, _ := serve(request)
			Expect(response.Code).To(Equal(http.StatusNoContent))
		}
		Expect(strings.Count(lines(zapcore.InfoLevel), message)).To(Equal(len(hosts)))
		var entry struct{ Data map[string]interface{} }
		for _, line := range logger.Lines(zapcore.InfoLevel) {
			Expect(json.Unmarshal([]byte(line), &entry)).To(Succeed())
			Expect(entry.Data).To(HaveKeyWithValue("host", matchedHost))
			Expect(entry.Data).To(HaveKeyWithValue("path", "/path"))
		}
	},
		Entry("repeated host, ports and case", "app.example", []string{"app.example", "app.example", "app.example:1", "APP.EXAMPLE"}),
		Entry("wildcard subdomains", "*.example", []string{"one.example", "two.example", "THREE.EXAMPLE:443"}),
	)

	DescribeTable("does not report trusted or invalid signatures as binding misuse", func(serviceURL string, expired, corrupt, trusted bool) {
		requested := time.Now()
		if expired {
			requested = requested.Add(-2 * time.Minute)
		}
		setSignature(serviceURL, requested)
		if corrupt {
			req.Header.Set(routeservice.HeaderKeySignature, "invalid")
		}
		Expect(rs.IsRouteServiceTraffic(req)).To(Equal(trusted))
		response, _ := serve(req)
		Expect(response.Code).To(Equal(http.StatusNoContent))
		Expect(strings.Join(logger.TestSink.Lines(), "\n")).NotTo(ContainSubstring(message))
		// Existing crypto/expiry diagnostics are separate from the handler's
		// decision log, which must not report an allowed request as rejected.
		Expect(lines(zapcore.ErrorLevel)).NotTo(ContainSubstring("signature-validation-failed"))
	},
		Entry("matching destination", "https://app.example/path", false, false, true),
		Entry("expired token", "https://other.example/path", true, false, false),
		Entry("invalid token", "https://other.example/path", false, true, false),
	)
})
