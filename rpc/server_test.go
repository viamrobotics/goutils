package rpc

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edaniels/golog"
	"github.com/golang-jwt/jwt/v4"
	"go.viam.com/test"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	"go.viam.com/utils"
	pb "go.viam.com/utils/proto/rpc/examples/echo/v1"
	rpcpb "go.viam.com/utils/proto/rpc/v1"
	echoserver "go.viam.com/utils/rpc/examples/echo/server"
	"go.viam.com/utils/testutils"
)

func TestServer(t *testing.T) {
	t.Setenv(testDelayAnswererNegotiationVar, "t")
	testutils.SkipUnlessInternet(t)
	logger := golog.NewTestLogger(t)

	_, certFile, keyFile, certPool, err := testutils.GenerateSelfSignedCertificate("localhost")
	test.That(t, err, test.ShouldBeNil)

	testPubKey, testPrivKey, err := ed25519.GenerateKey(rand.Reader)
	test.That(t, err, test.ShouldBeNil)

	hosts := []string{"yeehaw", "woahthere"}
	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprintf("with secure=%t", secure), func(t *testing.T) {
			for _, host := range hosts {
				t.Run(host, func(t *testing.T) {
					for _, withAuthentication := range []bool{false, true} {
						t.Run(fmt.Sprintf("with authentication=%t", withAuthentication), func(t *testing.T) {
							serverOpts := []ServerOption{
								WithWebRTCServerOptions(WebRTCServerOptions{
									Enable:                 true,
									InternalSignalingHosts: hosts,
								}),
							}
							if withAuthentication {
								keyOpt, _ := WithAuthED25519PrivateKey(testPrivKey)
								serverOpts = append(serverOpts,
									WithAuthHandler("fake", AuthHandlerFunc(func(ctx context.Context, entity, payload string) (map[string]string, error) {
										return map[string]string{}, nil
									})),
									keyOpt,
								)
							} else {
								serverOpts = append(serverOpts, WithUnauthenticated())
							}
							rpcServer, err := NewServer(
								logger,
								serverOpts...,
							)
							test.That(t, err, test.ShouldBeNil)

							es := echoserver.Server{}
							err = rpcServer.RegisterServiceServer(
								context.Background(),
								&pb.EchoService_ServiceDesc,
								&es,
								pb.RegisterEchoServiceHandlerFromEndpoint,
							)
							test.That(t, err, test.ShouldBeNil)

							listener, err := net.Listen("tcp", "localhost:0")
							test.That(t, err, test.ShouldBeNil)

							errChan := make(chan error)
							go func() {
								if secure {
									errChan <- rpcServer.ServeTLS(listener, certFile, keyFile, &tls.Config{
										MinVersion: tls.VersionTLS12,
										RootCAs:    certPool,
									})
								} else {
									errChan <- rpcServer.Serve(listener)
								}
							}()

							// standard grpc
							tlsConf := &tls.Config{
								MinVersion: tls.VersionTLS12,
								RootCAs:    certPool,
								ServerName: "localhost",
							}
							grpcOpts := []grpc.DialOption{grpc.WithBlock()} //nolint:staticcheck
							if secure {
								grpcOpts = append(
									grpcOpts,
									grpc.WithTransportCredentials(credentials.NewTLS(tlsConf)),
								)
							} else {
								grpcOpts = append(grpcOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
							}
							conn, err := grpc.DialContext(context.Background(), listener.Addr().String(), grpcOpts...) //nolint:staticcheck
							test.That(t, err, test.ShouldBeNil)
							defer func() {
								test.That(t, conn.Close(), test.ShouldBeNil)
							}()
							client := pb.NewEchoServiceClient(conn)

							echoResp, err := client.Echo(context.Background(), &pb.EchoRequest{Message: "hello"})
							ctx := context.Background()
							var bearer string
							if withAuthentication {
								test.That(t, err, test.ShouldNotBeNil)
								test.That(t, err.Error(), test.ShouldContainSubstring, "authentication")
								authClient := rpcpb.NewAuthServiceClient(conn)
								_, err = authClient.Authenticate(context.Background(), &rpcpb.AuthenticateRequest{Entity: "foo", Credentials: &rpcpb.Credentials{
									Type:    "notfake",
									Payload: "something",
								}})
								test.That(t, err, test.ShouldNotBeNil)
								test.That(t, err.Error(), test.ShouldContainSubstring, "do not know how")

								authResp, err := authClient.Authenticate(
									context.Background(), &rpcpb.AuthenticateRequest{Entity: "foo", Credentials: &rpcpb.Credentials{
										Type:    "fake",
										Payload: "something",
									}},
								)
								test.That(t, err, test.ShouldBeNil)

								// Validate the JWT token/header from the Authenticate call.
								token, err := jwt.Parse(authResp.GetAccessToken(), func(token *jwt.Token) (interface{}, error) {
									return testPubKey, nil
								})
								test.That(t, err, test.ShouldBeNil)
								thumbprint := base64.RawURLEncoding.EncodeToString(testPubKey)
								test.That(t, token.Header["kid"], test.ShouldEqual, thumbprint)

								md := make(metadata.MD)
								bearer = fmt.Sprintf("Bearer %s", authResp.GetAccessToken())
								md.Set("authorization", bearer)
								ctx = metadata.NewOutgoingContext(context.Background(), md)
							} else {
								test.That(t, err, test.ShouldBeNil)
								test.That(t, echoResp.GetMessage(), test.ShouldEqual, "hello")
							}

							es.SetFail(true)
							_, err = client.Echo(ctx, &pb.EchoRequest{Message: "hello"})
							test.That(t, err, test.ShouldNotBeNil)
							test.That(t, status.Convert(err).Message(), test.ShouldEqual, "whoops")
							es.SetFail(false)

							var scheme string
							if secure {
								scheme = "https"
							} else {
								scheme = "http"
							}

							transport := &http.Transport{TLSClientConfig: tlsConf}
							httpClient := &http.Client{Transport: transport}
							defer transport.CloseIdleConnections()

							// grpc-web
							httpURL := fmt.Sprintf("%s://%s/proto.rpc.examples.echo.v1.EchoService/Echo", scheme, listener.Addr().String())
							grpcWebReq := `AAAAAAYKBGhleSE=`
							req, err := http.NewRequest(http.MethodPost, httpURL, strings.NewReader(grpcWebReq))
							test.That(t, err, test.ShouldBeNil)
							req.Header.Add("content-type", "application/grpc-web-text")
							httpResp1, err := httpClient.Do(req)
							test.That(t, err, test.ShouldBeNil)
							defer httpResp1.Body.Close()
							test.That(t, httpResp1.StatusCode, test.ShouldEqual, 200)
							rd, err := io.ReadAll(httpResp1.Body)
							test.That(t, err, test.ShouldBeNil)
							if withAuthentication {
								test.That(t, httpResp1.Header["Grpc-Message"], test.ShouldResemble, []string{"authentication required"})
								test.That(t, string(rd), test.ShouldResemble, "")

								req, err := http.NewRequest(http.MethodPost, httpURL, strings.NewReader(grpcWebReq))
								test.That(t, err, test.ShouldBeNil)
								req.Header.Add("content-type", "application/grpc-web-text")
								req.Header.Add("authorization", bearer)
								httpResp2, err := httpClient.Do(req)
								test.That(t, err, test.ShouldBeNil)
								defer httpResp2.Body.Close()
								test.That(t, httpResp2.StatusCode, test.ShouldEqual, 200)
								rd, err = io.ReadAll(httpResp2.Body)
								test.That(t, err, test.ShouldBeNil)
							}
							// it says hey!
							test.That(t, string(rd), test.ShouldResemble, "AAAAAAYKBGhleSE=gAAAABBncnBjLXN0YXR1czogMA0K")

							es.SetFail(true)
							req, err = http.NewRequest(http.MethodPost, httpURL, strings.NewReader(grpcWebReq))
							test.That(t, err, test.ShouldBeNil)
							req.Header.Add("content-type", "application/grpc-web-text")
							if withAuthentication {
								req.Header.Add("authorization", bearer)
							}
							httpResp2, err := httpClient.Do(req)
							test.That(t, err, test.ShouldBeNil)
							defer httpResp2.Body.Close()
							test.That(t, httpResp2.StatusCode, test.ShouldEqual, 200)
							es.SetFail(false)
							rd, err = io.ReadAll(httpResp2.Body)
							test.That(t, err, test.ShouldBeNil)
							// it says hey!
							test.That(t, httpResp2.Header["Grpc-Message"], test.ShouldResemble, []string{"whoops"})
							test.That(t, string(rd), test.ShouldResemble, "")

							// JSON
							httpURL = fmt.Sprintf("%s://%s/rpc/examples/echo/v1/echo", scheme, listener.Addr().String())
							req, err = http.NewRequest(http.MethodPost, httpURL, strings.NewReader(`{"message": "world"}`))
							test.That(t, err, test.ShouldBeNil)
							req.Header.Add("content-type", "application/json")
							httpResp3, err := httpClient.Do(req)
							test.That(t, err, test.ShouldBeNil)
							defer httpResp3.Body.Close()
							if withAuthentication {
								test.That(t, httpResp3.StatusCode, test.ShouldEqual, 401)
								req, err = http.NewRequest(http.MethodPost, httpURL, strings.NewReader(`{"message": "world"}`))
								test.That(t, err, test.ShouldBeNil)
								req.Header.Add("content-type", "application/json")
								req.Header.Add("authorization", bearer)
								httpResp3, err = httpClient.Do(req)
								test.That(t, err, test.ShouldBeNil)
								defer httpResp3.Body.Close()
							} else {
								test.That(t, httpResp3.StatusCode, test.ShouldEqual, 200)
							}
							dec := json.NewDecoder(httpResp3.Body)
							var echoM map[string]interface{}
							test.That(t, dec.Decode(&echoM), test.ShouldBeNil)
							test.That(t, echoM, test.ShouldResemble, map[string]interface{}{"message": "world"})

							es.SetFail(true)
							req, err = http.NewRequest(http.MethodPost, httpURL, strings.NewReader(`{"message": "world"}`))
							test.That(t, err, test.ShouldBeNil)
							req.Header.Add("content-type", "application/json")
							if withAuthentication {
								req.Header.Add("authorization", bearer)
							}
							httpResp4, err := httpClient.Do(req)
							test.That(t, err, test.ShouldBeNil)
							defer httpResp4.Body.Close()
							test.That(t, httpResp4.StatusCode, test.ShouldEqual, 500)
							es.SetFail(false)

							// WebRTC
							_, _, err = dialWebRTC(context.Background(), listener.Addr().String(), "", dialOptions{
								tlsConfig: tlsConf,
								webrtcOpts: DialWebRTCOptions{
									SignalingInsecure: !secure,
								},
								webrtcOptsSet: true,
							}, logger)
							test.That(t, err, test.ShouldNotBeNil)
							if withAuthentication {
								test.That(t, err.Error(), test.ShouldContainSubstring, "authentication required")
							} else {
								test.That(t, err.Error(), test.ShouldContainSubstring, "non-empty rpc-host")
							}

							rtcConn, _, err := dialWebRTC(context.Background(), listener.Addr().String(), host, dialOptions{
								tlsConfig: tlsConf,
								webrtcOpts: DialWebRTCOptions{
									SignalingInsecure: !secure,
								},
								webrtcOptsSet: true,
							}, logger)
							if withAuthentication {
								test.That(t, err.Error(), test.ShouldContainSubstring, "authentication required")
								rtcConn, _, err = dialWebRTC(context.Background(), listener.Addr().String(), host, dialOptions{
									tlsConfig: tlsConf,
									webrtcOpts: DialWebRTCOptions{
										SignalingInsecure: !secure,
										SignalingCreds:    Credentials{Type: "fake"},
									},
									webrtcOptsSet: true,
								}, logger)
							}
							test.That(t, err, test.ShouldBeNil)
							defer func() {
								test.That(t, rtcConn.Close(), test.ShouldBeNil)
							}()
							client = pb.NewEchoServiceClient(rtcConn)

							echoResp, err = client.Echo(context.Background(), &pb.EchoRequest{Message: "hello"})
							test.That(t, err, test.ShouldBeNil)
							test.That(t, echoResp.GetMessage(), test.ShouldEqual, "hello")

							es.SetFail(true)
							_, err = client.Echo(context.Background(), &pb.EchoRequest{Message: "hello"})
							test.That(t, err, test.ShouldNotBeNil)
							test.That(t, status.Convert(err).Message(), test.ShouldEqual, "whoops")
							es.SetFail(false)

							test.That(t, rpcServer.Stop(), test.ShouldBeNil)
							err = <-errChan
							test.That(t, err, test.ShouldBeNil)
						})
					}
				})
			}
		})
	}
}

func TestServerWithInternalBindAddress(t *testing.T) {
	testutils.SkipUnlessInternet(t)
	logger := golog.NewTestLogger(t)
	port, err := utils.TryReserveRandomPort()
	test.That(t, err, test.ShouldBeNil)

	bindAddr := fmt.Sprintf("127.0.0.1:%d", port)
	rpcServer, err := NewServer(logger, WithUnauthenticated(), WithInternalBindAddress(bindAddr))
	test.That(t, err, test.ShouldBeNil)
	test.That(t, rpcServer.Start(), test.ShouldBeNil)
	test.That(t, rpcServer.InternalAddr().String(), test.ShouldEqual, bindAddr)

	conn, err := Dial(context.Background(), bindAddr, logger, WithInsecure())
	test.That(t, err, test.ShouldBeNil)
	test.That(t, conn.Close(), test.ShouldBeNil)

	test.That(t, rpcServer.Stop(), test.ShouldBeNil)
}

func TestServerWithExternalListenerAddress(t *testing.T) {
	testutils.SkipUnlessInternet(t)
	logger := golog.NewTestLogger(t)

	listener, err := net.Listen("tcp", "localhost:0")
	test.That(t, err, test.ShouldBeNil)

	listenerAddr, ok := listener.Addr().(*net.TCPAddr)
	test.That(t, ok, test.ShouldBeTrue)
	rpcServer, err := NewServer(
		logger,
		WithUnauthenticated(),
		WithExternalListenerAddress(listenerAddr),
	)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, rpcServer.InternalAddr().String(), test.ShouldNotEqual, listener.Addr().String())

	errChan := make(chan error)
	go func() {
		errChan <- rpcServer.Serve(listener)
	}()

	// prove mDNS is broadcasting our listener address
	conn, err := Dial(
		context.Background(),
		rpcServer.InstanceNames()[0],
		logger,
		WithInsecure(),
		WithDialDebug(),
	)

	test.That(t, err, test.ShouldBeNil)
	test.That(t, conn.(GrpcOverHTTPClientConn).Target(), test.ShouldEqual, listener.Addr().String())
	test.That(t, conn.Close(), test.ShouldBeNil)

	test.That(t, rpcServer.Stop(), test.ShouldBeNil)
	err = <-errChan
	test.That(t, err, test.ShouldBeNil)
}

func TestServerMutlicastDNS(t *testing.T) {
	testutils.SkipUnlessInternet(t)
	logger := golog.NewTestLogger(t)

	rpcServer, err := NewServer(
		logger,
		WithUnauthenticated(),
	)
	test.That(t, err, test.ShouldBeNil)

	test.That(t, rpcServer.Start(), test.ShouldBeNil)

	conn, err := Dial(
		context.Background(),
		rpcServer.InstanceNames()[0],
		logger,
		WithInsecure(),
		WithDialDebug(),
	)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, conn.Close(), test.ShouldBeNil)

	test.That(t, rpcServer.Stop(), test.ShouldBeNil)
}

func TestServerWithDisableMulticastDNS(t *testing.T) {
	testutils.SkipUnlessInternet(t)
	logger := golog.NewTestLogger(t)

	rpcServer, err := NewServer(
		logger,
		WithUnauthenticated(),
		WithDisableMulticastDNS(),
	)
	test.That(t, err, test.ShouldBeNil)

	test.That(t, rpcServer.Start(), test.ShouldBeNil)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = Dial(
		ctx,
		rpcServer.InstanceNames()[0],
		logger,
		WithInsecure(),
		WithDialDebug(),
	)
	test.That(t, err, test.ShouldResemble, context.DeadlineExceeded)

	conn, err := Dial(
		context.Background(),
		rpcServer.InternalAddr().String(),
		logger,
		WithInsecure(),
		WithDialDebug(),
	)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, conn.Close(), test.ShouldBeNil)

	test.That(t, rpcServer.Stop(), test.ShouldBeNil)
}

func TestServerUnauthenticatedOption(t *testing.T) {
	logger := golog.NewTestLogger(t)

	_, err := NewServer(
		logger,
		WithUnauthenticated(),
		WithAuthHandler("fake", AuthHandlerFunc(func(ctx context.Context, entity, payload string) (map[string]string, error) {
			return map[string]string{}, nil
		})),
	)
	test.That(t, err, test.ShouldEqual, errMixedUnauthAndAuth)
}

type fakeStatsHandler struct {
	serverConnections int
	clientConnections int
	mu                sync.Mutex
}

func (s *fakeStatsHandler) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	return ctx
}
func (s *fakeStatsHandler) HandleRPC(ctx context.Context, info stats.RPCStats) {}
func (s *fakeStatsHandler) TagConn(ctx context.Context, info *stats.ConnTagInfo) context.Context {
	return ctx
}

// HandleConn processes the Conn stats.
func (s *fakeStatsHandler) HandleConn(ctx context.Context, info stats.ConnStats) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if info.IsClient() {
		if _, ok := info.(*stats.ConnBegin); ok {
			s.clientConnections++
		}
	} else {
		if _, ok := info.(*stats.ConnBegin); ok {
			s.serverConnections++
		}
	}
}

func TestWithStatsHandler(t *testing.T) {
	// This test asserts that two grpc connections are made to the server from a single `rpc.Dial`
	// invocation. By using grpc's `StatsHandler.HandleConn` instrumentation.
	logger := golog.NewTestLogger(t)

	handler := fakeStatsHandler{}

	rpcServer, err := NewServer(
		logger,
		WithUnauthenticated(),
		WithStatsHandler(&handler),
	)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, rpcServer.Start(), test.ShouldBeNil)

	// This will make two grpc connections. The first is to the signaling server. Because connecting
	// over signaling/webrtc logically fails (for some reason), `Dial` will make a fallback plain
	// grpc connection.
	conn, err := Dial(
		context.Background(),
		rpcServer.InternalAddr().String(),
		logger,
		WithInsecure(),
		WithDialDebug(),
	)
	test.That(t, err, test.ShouldBeNil)

	// The stats callback is invoked when the grpc stream is opened. Which happens in a separate
	// goroutine. So we must be willing to wait to observe the connection counter tick to two.
	testutils.WaitForAssertion(t, func(tb testing.TB) {
		handler.mu.Lock()
		test.That(tb, handler.serverConnections, test.ShouldBeGreaterThan, 1)
		handler.mu.Unlock()
	})

	test.That(t, conn.Close(), test.ShouldBeNil)
	test.That(t, rpcServer.Stop(), test.ShouldBeNil)
}

func TestServerMulticastDNSRegistrations(t *testing.T) {
	testutils.SkipUnlessInternet(t)
	logger := golog.NewTestLogger(t)

	for _, tc := range []struct {
		name          string
		instanceNames []string
		expected      int
	}{
		{"one registration per name plus its dashed form", []string{"this.is.a.test.cloud", "another.one.local"}, 4},
		{"names without dots are registered once", []string{"nodots"}, 1},
		{"a name equal to another's dashed form is not registered twice", []string{"a.b", "a-b"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rpcServer, err := NewServer(logger, WithUnauthenticated(), WithInstanceNames(tc.instanceNames...))
			test.That(t, err, test.ShouldBeNil)
			// All names are aggregated onto a single responder; assert it serves the expected
			// number of entries rather than one responder per name.
			mdnsServers := rpcServer.(*simpleServer).mdnsServers
			test.That(t, mdnsServers, test.ShouldHaveLength, 1)
			test.That(t, mdnsServers[0].NumServices(), test.ShouldEqual, tc.expected)
			test.That(t, rpcServer.Stop(), test.ShouldBeNil)
		})
	}

	t.Run("non-loopback listener", func(t *testing.T) {
		rpcServer, err := NewServer(
			logger,
			WithUnauthenticated(),
			WithInstanceNames("this.is.a.test.cloud"),
			WithExternalListenerAddress(&net.TCPAddr{IP: net.IPv4zero, Port: 8080}),
		)
		test.That(t, err, test.ShouldBeNil)
		mdnsServers := rpcServer.(*simpleServer).mdnsServers
		test.That(t, mdnsServers, test.ShouldHaveLength, 1)
		test.That(t, mdnsServers[0].NumServices(), test.ShouldEqual, 2)
		test.That(t, rpcServer.Stop(), test.ShouldBeNil)
	})
}

func TestIsLoopbackOrigin(t *testing.T) {
	for origin, expected := range map[string]bool{
		"http://localhost":            true,
		"http://localhost:5173":       true,
		"https://LOCALHOST:8443":      true,
		"http://127.0.0.1:8080":       true,
		"http://127.1.2.3":            true,
		"http://[::1]:8080":           true,
		"http://localhost.evil.com":   false,
		"http://evil.com":             false,
		"https://app.viam.com":        false,
		"http://192.168.1.10:8080":    false,
		"http://evil.com@localhost":   false,
		"http://localhost@evil.com":   false,
		"file://localhost":            false,
		"chrome-extension://abcdefgh": false,
		"localhost:8080":              false,
		"null":                        false,
		"":                            false,
		"http://%zz":                  false,
	} {
		t.Run(origin, func(t *testing.T) {
			test.That(t, IsLoopbackOrigin(origin), test.ShouldEqual, expected)
		})
	}
}

func TestServerGRPCWebOrigin(t *testing.T) {
	const (
		foreignOrigin  = "https://evil.example"
		loopbackOrigin = "http://localhost:5173"
	)
	onlyForeign := WithGRPCWebOriginFunc(func(origin string) bool { return origin == foreignOrigin })
	authHandler := WithAuthHandler("fake", AuthHandlerFunc(func(ctx context.Context, entity, payload string) (map[string]string, error) {
		return map[string]string{}, nil
	}))

	for _, tc := range []struct {
		name string
		opts []ServerOption
		// origin -> whether the request is let through to the gRPC-Web handler.
		expected map[string]bool
	}{
		{
			name:     "unauthenticated defaults to loopback origins",
			opts:     []ServerOption{WithUnauthenticated()},
			expected: map[string]bool{"": true, loopbackOrigin: true, foreignOrigin: false, "null": false},
		},
		{
			name:     "authenticated defaults to any origin",
			opts:     []ServerOption{authHandler},
			expected: map[string]bool{"": true, loopbackOrigin: true, foreignOrigin: true},
		},
		{
			name:     "unauthenticated with origin func",
			opts:     []ServerOption{WithUnauthenticated(), onlyForeign},
			expected: map[string]bool{"": true, loopbackOrigin: false, foreignOrigin: true},
		},
		{
			name:     "authenticated with origin func",
			opts:     []ServerOption{authHandler, onlyForeign},
			expected: map[string]bool{"": true, loopbackOrigin: false, foreignOrigin: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := golog.NewTestLogger(t)
			rpcServer, err := NewServer(logger, tc.opts...)
			test.That(t, err, test.ShouldBeNil)
			defer func() {
				test.That(t, rpcServer.Stop(), test.ShouldBeNil)
			}()
			test.That(t, rpcServer.RegisterServiceServer(
				context.Background(),
				&pb.EchoService_ServiceDesc,
				&echoserver.Server{},
				pb.RegisterEchoServiceHandlerFromEndpoint,
			), test.ShouldBeNil)

			for handlerName, handler := range map[string]http.Handler{
				"GRPCHandler": rpcServer.GRPCHandler(),
				"ServeHTTP":   rpcServer,
			} {
				t.Run(handlerName, func(t *testing.T) {
					httpServer := httptest.NewServer(handler)
					defer httpServer.Close()
					httpURL := httpServer.URL + "/proto.rpc.examples.echo.v1.EchoService/Echo"

					for origin, allowed := range tc.expected {
						req, err := http.NewRequest(http.MethodPost, httpURL, strings.NewReader(`AAAAAAYKBGhleSE=`))
						test.That(t, err, test.ShouldBeNil)
						req.Header.Add("content-type", "application/grpc-web-text")
						if origin != "" {
							req.Header.Add("origin", origin)
						}
						resp, err := httpServer.Client().Do(req)
						test.That(t, err, test.ShouldBeNil)
						test.That(t, resp.Body.Close(), test.ShouldBeNil)

						expectedStatus, expectedAllowOrigin := http.StatusForbidden, ""
						if allowed {
							expectedStatus, expectedAllowOrigin = http.StatusOK, origin
						}
						test.That(t, resp.StatusCode, test.ShouldEqual, expectedStatus)
						test.That(t, resp.Header.Get("Access-Control-Allow-Origin"), test.ShouldEqual, expectedAllowOrigin)

						if origin == "" {
							continue
						}
						// The preflight a browser sends ahead of the request above.
						req, err = http.NewRequest(http.MethodOptions, httpURL, nil)
						test.That(t, err, test.ShouldBeNil)
						req.Header.Add("origin", origin)
						req.Header.Add("access-control-request-method", http.MethodPost)
						req.Header.Add("access-control-request-headers", "content-type,x-grpc-web")
						resp, err = httpServer.Client().Do(req)
						test.That(t, err, test.ShouldBeNil)
						test.That(t, resp.Body.Close(), test.ShouldBeNil)
						test.That(t, resp.Header.Get("Access-Control-Allow-Origin"), test.ShouldEqual, expectedAllowOrigin)
					}
				})
			}
		})
	}

	_, err := NewServer(golog.NewTestLogger(t), WithGRPCWebOriginFunc(nil))
	test.That(t, err, test.ShouldNotBeNil)
}
