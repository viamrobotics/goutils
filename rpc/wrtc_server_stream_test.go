package rpc

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edaniels/golog"
	"go.viam.com/test"
	"google.golang.org/grpc/metadata"

	"go.viam.com/utils"
	echopb "go.viam.com/utils/proto/rpc/examples/echo/v1"
	"go.viam.com/utils/testutils"
)

func TestWebRTCServerStreamHeaderRace(t *testing.T) {
	testutils.SkipUnlessInternet(t)
	logger := golog.NewTestLogger(t)
	pc1, pc2, dc1, dc2 := setupWebRTCPeers(t)
	defer utils.UncheckedErrorFunc(pc1.GracefulClose)
	defer utils.UncheckedErrorFunc(pc2.GracefulClose)

	// clientCh is not used directly in the test but the test will leak goroutines if not used.
	clientCh := newWebRTCClientChannel(pc1, dc1, nil, utils.Sublogger(logger, "client"), nil, nil)
	defer func() {
		test.That(t, clientCh.Close(), test.ShouldBeNil)
	}()

	server := newWebRTCServer(logger)
	defer server.Stop()

	serverCh := newWebRTCServerChannel(server, pc2, dc2, []string{"one", "two"}, "", nil, false, logger)
	defer serverCh.Close()

	<-clientCh.Ready()
	<-serverCh.Ready()

	stream := newWebRTCServerStream(context.Background(), nil, "", serverCh, nil, nil, logger)
	defer stream.CloseRecv()

	var wg sync.WaitGroup

	wg.Add(2)
	go func() {
		defer wg.Done()
		stream.SendHeader(metadata.New(map[string]string{"abc": "def"}))
	}()
	go func() {
		defer wg.Done()
		stream.SetHeader(metadata.New(map[string]string{"hello": "world"}))
	}()
	wg.Wait()
}

// recvOnceEchoServer's EchoBiDi reads one message, waits until released, then
// returns, leaving any further client messages unread.
type recvOnceEchoServer struct {
	echopb.UnimplementedEchoServiceServer
	release chan struct{}
}

func (srv *recvOnceEchoServer) Echo(_ context.Context, req *echopb.EchoRequest) (*echopb.EchoResponse, error) {
	return &echopb.EchoResponse{Message: req.GetMessage()}, nil
}

func (srv *recvOnceEchoServer) EchoBiDi(server echopb.EchoService_EchoBiDiServer) error {
	_, err := server.Recv()
	<-srv.release
	return err
}

// A bidi handler that returns while the client is still sending used to deadlock
// closeRecv against the data channel's single reader, wedging every later RPC on
// the connection.
func TestWebRTCServerStreamHandlerReturnsWhileClientSends(t *testing.T) {
	testutils.SkipUnlessInternet(t)
	logger := golog.NewTestLogger(t)
	pc1, pc2, dc1, dc2 := setupWebRTCPeers(t)
	defer utils.UncheckedErrorFunc(pc1.GracefulClose)
	defer utils.UncheckedErrorFunc(pc2.GracefulClose)

	clientCh := newWebRTCClientChannel(pc1, dc1, nil, utils.Sublogger(logger, "client"), nil, nil)
	defer func() {
		test.That(t, clientCh.Close(), test.ShouldBeNil)
	}()

	server := newWebRTCServer(logger)
	defer server.Stop()
	release := make(chan struct{})
	// Runs before server.Stop (LIFO), so an early abort can't leave the handler blocked.
	releaseHandler := sync.OnceFunc(func() { close(release) })
	defer releaseHandler()
	server.RegisterService(&echopb.EchoService_ServiceDesc, &recvOnceEchoServer{release: release})

	serverCh := newWebRTCServerChannel(server, pc2, dc2, []string{"one", "two"}, "", nil, false, logger)
	defer serverCh.Close()

	<-clientCh.Ready()
	<-serverCh.Ready()

	client := echopb.NewEchoServiceClient(clientCh)

	streamCtx, streamCancel := context.WithCancel(context.Background())
	defer streamCancel()
	bidi, err := client.EchoBiDi(streamCtx)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, bidi.Send(&echopb.EchoBiDiRequest{Message: "first"}), test.ShouldBeNil)
	// Keep sending without waiting, like a client streaming at a fixed rate. Sends
	// after the server's trailers arrive may fail; that is fine.
	for i := 0; i < 50; i++ {
		bidi.Send(&echopb.EchoBiDiRequest{Message: "more"})
	}
	// Let the extra messages reach the server's reader while the handler is still alive.
	time.Sleep(100 * time.Millisecond)
	releaseHandler()

	// A unary call on the same connection must still be served.
	unaryCtx, unaryCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer unaryCancel()
	resp, err := client.Echo(unaryCtx, &echopb.EchoRequest{Message: "still alive"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp.GetMessage(), test.ShouldEqual, "still alive")
}

// largeReplyEchoServer's EchoMultiple sends one large message and reports what Send returned.
type largeReplyEchoServer struct {
	echopb.UnimplementedEchoServiceServer
	reply   string
	sending chan struct{}
	sendErr chan error
}

func (srv *largeReplyEchoServer) Echo(_ context.Context, req *echopb.EchoRequest) (*echopb.EchoResponse, error) {
	return &echopb.EchoResponse{Message: req.GetMessage()}, nil
}

func (srv *largeReplyEchoServer) EchoMultiple(_ *echopb.EchoMultipleRequest, server echopb.EchoService_EchoMultipleServer) error {
	close(srv.sending)
	err := server.Send(&echopb.EchoMultipleResponse{Message: srv.reply})
	srv.sendErr <- err
	return err
}

// A client that resets a stream while the server is part way through a large message used to
// be sent the rest of it anyway, holding up every later request on the connection until it was
// all written.
func TestWebRTCServerStreamResetStopsLargeSend(t *testing.T) {
	testutils.SkipUnlessInternet(t)
	logger := golog.NewTestLogger(t)
	pc1, pc2, dc1, dc2 := setupWebRTCPeers(t)
	defer utils.UncheckedErrorFunc(pc1.GracefulClose)
	defer utils.UncheckedErrorFunc(pc2.GracefulClose)

	clientCh := newWebRTCClientChannel(pc1, dc1, nil, utils.Sublogger(logger, "client"), nil, nil)
	defer func() {
		test.That(t, clientCh.Close(), test.ShouldBeNil)
	}()

	server := newWebRTCServer(logger)
	defer server.Stop()
	echoServer := &largeReplyEchoServer{
		// Hundreds of packets, so the reset arrives long before the last one is written.
		reply:   strings.Repeat("a", MaxMessageSize-1024),
		sending: make(chan struct{}),
		sendErr: make(chan error, 1),
	}
	server.RegisterService(&echopb.EchoService_ServiceDesc, echoServer)

	serverCh := newWebRTCServerChannel(server, pc2, dc2, []string{"one", "two"}, "", nil, false, logger)
	defer serverCh.Close()

	<-clientCh.Ready()
	<-serverCh.Ready()

	client := echopb.NewEchoServiceClient(clientCh)

	streamCtx, streamCancel := context.WithCancel(context.Background())
	defer streamCancel()
	_, err := client.EchoMultiple(streamCtx, &echopb.EchoMultipleRequest{Message: "large"})
	test.That(t, err, test.ShouldBeNil)

	<-echoServer.sending
	streamCancel()

	select {
	case sendErr := <-echoServer.sendErr:
		test.That(t, sendErr, test.ShouldNotBeNil)
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the handler's Send to return")
	}

	// A unary call on the same connection must still be served.
	unaryCtx, unaryCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer unaryCancel()
	resp, err := client.Echo(unaryCtx, &echopb.EchoRequest{Message: "still alive"})
	test.That(t, err, test.ShouldBeNil)
	test.That(t, resp.GetMessage(), test.ShouldEqual, "still alive")
}
