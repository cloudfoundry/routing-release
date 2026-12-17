package integration

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"code.cloudfoundry.org/gorouter/config"
	"code.cloudfoundry.org/gorouter/routeservice"
)

var _ = Describe("empty route service signatures", func() {
	for _, mode := range []string{config.ALWAYS_FORWARD, config.FORWARD, config.SANITIZE_SET} {
		Context(mode, func() {
			DescribeTable("rejects malformed callbacks while preserving unbound-route behavior", func(http2, strict bool) {
				state := NewTestState()
				state.cfg.EnableHTTP2 = http2
				state.cfg.ForwardedClientCert = mode
				state.cfg.ClientCertificateValidationString = "request"
				state.cfg.RouteServiceConfig.StrictSignatureValidation = strict
				state.cfg.RouteServiceRecommendHttps = true
				for _, client := range []*http.Client{state.client, state.routeServiceClient} {
					transport := client.Transport.(*http.Transport)
					transport.TLSClientConfig = transport.TLSClientConfig.Clone()
					transport.ForceAttemptHTTP2 = http2
					DeferCleanup(client.CloseIdleConnections)
				}
				state.routeServiceClient.Transport.(*http.Transport).TLSClientConfig.Certificates = state.trustedRouteServiceClientTLSConfig.Certificates
				state.StartGorouterOrFail()
				DeferCleanup(state.StopAndCleanup)

				var appRequests, serviceRequests atomic.Int32
				app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					appRequests.Add(1)
					w.Header().Set("Observed-App-Xfcc", r.Header.Get("X-Forwarded-Client-Cert"))
					w.WriteHeader(http.StatusNoContent)
				}))
				DeferCleanup(app.Close)

				service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer GinkgoRecover()
					serviceRequests.Add(1)
					callback := state.newGetRequest(r.Header.Get(routeservice.HeaderKeyForwardedURL))
					callback.Header = r.Header.Clone()
					response, err := state.routeServiceClient.Do(callback)
					Expect(err).NotTo(HaveOccurred())
					defer func() { Expect(response.Body.Close()).To(Succeed()) }()
					w.Header().Set("Observed-Service-Xfcc", r.Header.Get("X-Forwarded-Client-Cert"))
					w.Header().Set("Observed-App-Xfcc", response.Header.Get("Observed-App-Xfcc"))
					w.WriteHeader(response.StatusCode)
				}))
				DeferCleanup(service.Close)

				const boundHost = "empty-signature-bound.some.domain"
				const unboundHost = "empty-signature-unbound.some.domain"
				const suppliedXFCC = "supplied-client-identity"
				state.register(app, unboundHost)
				state.registerWithInternalRouteService(app, service, boundHost, state.cfg.SSLPort)

				for _, withClientCert := range []bool{false, true} {
					transport := state.client.Transport.(*http.Transport).Clone()
					transport.TLSClientConfig.Certificates = nil
					if withClientCert {
						transport.TLSClientConfig.Certificates = state.trustedClientTLSConfig.Certificates
					}
					client := &http.Client{Transport: transport}
					DeferCleanup(client.CloseIdleConnections)
					expectedIngressXFCC := ""
					switch mode {
					case config.ALWAYS_FORWARD:
						expectedIngressXFCC = suppliedXFCC
					case config.FORWARD:
						if withClientCert {
							expectedIngressXFCC = suppliedXFCC
						}
					case config.SANITIZE_SET:
						if withClientCert {
							expectedIngressXFCC = base64.StdEncoding.EncodeToString(transport.TLSClientConfig.Certificates[0].Certificate[0])
						}
					}

					for _, host := range []string{boundHost, unboundHost} {
						for _, values := range [][]string{
							nil, // Absent signature: normal ingress, with a valid callback on the bound route.
							{""},
							{" \t "},
							{"", "invalid-signature"},
							{"invalid-signature", ""},
							{"", ""},
							{"invalid-signature"},
						} {
							beforeApp, beforeService := appRequests.Load(), serviceRequests.Load()
							request := state.newGetRequest("https://" + host + "/")
							if values != nil {
								request.Header[http.CanonicalHeaderKey(routeservice.HeaderKeySignature)] = values
							}
							request.Header.Set("X-Forwarded-Client-Cert", suppliedXFCC)
							response, err := client.Do(request)
							Expect(err).NotTo(HaveOccurred())
							_, err = io.Copy(io.Discard, response.Body)
							Expect(err).NotTo(HaveOccurred())
							Expect(response.Body.Close()).To(Succeed())
							expectedProtocol := 1
							if http2 {
								expectedProtocol = 2
							}
							Expect(response.ProtoMajor).To(Equal(expectedProtocol))

							expectedStatus := http.StatusNoContent
							expectedRouterError := ""
							if values != nil {
								if host == boundHost {
									expectedStatus = http.StatusBadGateway
								} else if strict {
									expectedStatus = http.StatusBadRequest
									expectedRouterError = "invalid_route_service_signature"
								}
							}
							Expect(response.StatusCode).To(Equal(expectedStatus), "host=%s signatures=%q clientCert=%t", host, values, withClientCert)
							Expect(response.Header.Get("X-Cf-Routererror")).To(Equal(expectedRouterError))
							if expectedStatus != http.StatusNoContent {
								Expect(appRequests.Load()).To(Equal(beforeApp))
								Expect(serviceRequests.Load()).To(Equal(beforeService))
								continue
							}

							Expect(appRequests.Load()).To(Equal(beforeApp + 1))
							expectedAppXFCC := expectedIngressXFCC
							if host == boundHost {
								Expect(serviceRequests.Load()).To(Equal(beforeService + 1))
								Expect(response.Header.Get("Observed-Service-Xfcc")).To(Equal(expectedIngressXFCC))
								// forward deletes XFCC on the validated callback; the other
								// modes preserve the identity delivered to the service.
								if mode == config.FORWARD {
									expectedAppXFCC = ""
								}
							} else {
								Expect(serviceRequests.Load()).To(Equal(beforeService))
							}
							Expect(response.Header.Get("Observed-App-Xfcc")).To(Equal(expectedAppXFCC))
						}
					}
				}
			},
				Entry("HTTP/1.1 with strict validation disabled", false, false),
				Entry("HTTP/1.1 with strict validation enabled", false, true),
				Entry("HTTP/2 with strict validation disabled", true, false),
				Entry("HTTP/2 with strict validation enabled", true, true),
			)
		})
	}
})
