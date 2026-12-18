package rpc

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/edaniels/golog"
	"github.com/viamrobotics/webrtc/v3"
	"go.viam.com/test"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"go.viam.com/utils"
	"go.viam.com/utils/perf/statz/statztest"
	echopb "go.viam.com/utils/proto/rpc/examples/echo/v1"
	webrtcpb "go.viam.com/utils/proto/rpc/webrtc/v1"
	echoserver "go.viam.com/utils/rpc/examples/echo/server"
	"go.viam.com/utils/testutils"
)

// peerQueueCluster is a set of peer call queues that resolve each other over localhost.
type peerQueueCluster struct {
	queues []*PeerWebRTCCallQueue

	mu        sync.Mutex
	addresses []string
}

func (cluster *peerQueueCluster) resolve(context.Context) ([]string, error) {
	cluster.mu.Lock()
	defer cluster.mu.Unlock()
	return append([]string(nil), cluster.addresses...), nil
}

// forget makes the resolver stop reporting the instance at idx.
func (cluster *peerQueueCluster) forget(idx int) {
	cluster.mu.Lock()
	defer cluster.mu.Unlock()
	cluster.addresses = slices.Delete(cluster.addresses, idx, idx+1)
}

func newPeerQueueCluster(
	t *testing.T, size int, onAnswererLiveness func(instance int, hostnames []string),
) (*peerQueueCluster, func()) {
	t.Helper()
	logger := golog.NewTestLogger(t)

	cluster := &peerQueueCluster{}
	listeners := make([]net.Listener, size)
	for idx := range listeners {
		listener, err := net.Listen("tcp", "localhost:0")
		test.That(t, err, test.ShouldBeNil)
		listeners[idx] = listener
		cluster.addresses = append(cluster.addresses, listener.Addr().String())
	}

	servers := make([]*grpc.Server, size)
	for idx, listener := range listeners {
		config := PeerWebRTCCallQueueConfig{
			OperatorID:     listener.Addr().String(),
			SelfAddress:    listener.Addr().String(),
			ResolvePeers:   cluster.resolve,
			MaxHostCallers: 50,
		}
		if onAnswererLiveness != nil {
			config.OnAnswererLiveness = func(hostnames []string, _ time.Time) {
				onAnswererLiveness(idx, hostnames)
			}
		}
		queue, err := NewPeerWebRTCCallQueue(config, logger)
		test.That(t, err, test.ShouldBeNil)
		cluster.queues = append(cluster.queues, queue)

		server := grpc.NewServer()
		queue.RegisterPeerService(server)
		servers[idx] = server
		utils.PanicCapturingGo(func() {
			utils.UncheckedError(server.Serve(listener))
		})
	}
	for _, queue := range cluster.queues {
		queue.refreshPeers(context.Background(), 0)
	}

	return cluster, func() {
		for _, queue := range cluster.queues {
			test.That(t, queue.Close(), test.ShouldBeNil)
		}
		for _, server := range servers {
			server.Stop()
		}
	}
}

func TestPeerWebRTCCallQueue(t *testing.T) {
	for name, instances := range map[string]struct{ caller, answerer int }{
		"caller and answerer on the same instance":   {caller: 0, answerer: 0},
		"caller and answerer on different instances": {caller: 0, answerer: 1},
	} {
		t.Run(name, func(t *testing.T) {
			testWebRTCCallQueue(t, func(t *testing.T) (WebRTCCallQueue, WebRTCCallQueue, func()) {
				t.Helper()
				cluster, teardown := newPeerQueueCluster(t, 2, nil)
				return cluster.queues[instances.caller], cluster.queues[instances.answerer], teardown
			})
		})
	}
}

func TestPeerWebRTCCallQueueUpdateFromThirdInstance(t *testing.T) {
	cluster, teardown := newPeerQueueCluster(t, 3, nil)
	defer teardown()
	callerQueue, answererQueue, otherQueue := cluster.queues[0], cluster.queues[1], cluster.queues[2]
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const host = "robot-host"
	exchanges := make(chan WebRTCCallOfferExchange, 1)
	go func() {
		exchange, err := answererQueue.RecvOffer(ctx, []string{host})
		test.That(t, err, test.ShouldBeNil)
		exchanges <- exchange
	}()
	waitForAnswererOnline(ctx, t, []string{host}, answererQueue)

	offerUUID, _, _, cancelOffer, err := callerQueue.SendOfferInit(ctx, host, "hello", false, "", nil, false)
	test.That(t, err, test.ShouldBeNil)
	defer cancelOffer()
	exchange := <-exchanges
	test.That(t, exchange.UUID(), test.ShouldEqual, offerUUID)

	candidate := webrtc.ICECandidateInit{Candidate: "c1"}
	updateErr := make(chan error, 1)
	go func() {
		updateErr <- otherQueue.SendOfferUpdate(ctx, host, offerUUID, candidate)
	}()
	test.That(t, <-exchange.CallerCandidates(), test.ShouldResemble, candidate)
	test.That(t, <-updateErr, test.ShouldBeNil)

	test.That(t, otherQueue.SendOfferDone(ctx, host, offerUUID), test.ShouldBeNil)
	<-exchange.CallerDone()
	test.That(t, exchange.CallerErr(), test.ShouldBeNil)
	test.That(t, exchange.AnswererDone(ctx), test.ShouldBeNil)
}

func TestPeerWebRTCCallQueueRejectsUnknownOfferHolder(t *testing.T) {
	cluster, teardown := newPeerQueueCluster(t, 2, nil)
	defer teardown()
	ctx := context.Background()

	for name, offerUUID := range map[string]string{
		"no holder":                  "insecure-uuid-1",
		"holder is not a peer":       signalingPeerToken("203.0.113.7:8081") + ".some-uuid",
		"peer does not hold offer":   cluster.queues[1].ownedOfferUUID("some-uuid"),
		"this instance has no offer": cluster.queues[0].ownedOfferUUID("some-uuid"),
	} {
		t.Run(name, func(t *testing.T) {
			err := cluster.queues[0].SendOfferDone(ctx, "robot-host", offerUUID)
			var inactive inactiveOfferError
			test.That(t, errors.As(err, &inactive), test.ShouldBeTrue)
		})
	}
}

func TestPeerWebRTCCallQueuePrefersWaitingAnswerer(t *testing.T) {
	cluster, teardown := newPeerQueueCluster(t, 3, nil)
	defer teardown()
	callerQueue, busyQueue, waitingQueue := cluster.queues[0], cluster.queues[1], cluster.queues[2]
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const host = "robot-host"
	recvOn := func(queue *PeerWebRTCCallQueue) <-chan WebRTCCallOfferExchange {
		exchanges := make(chan WebRTCCallOfferExchange, 1)
		go func() {
			exchange, err := queue.RecvOffer(ctx, []string{host})
			test.That(t, err, test.ShouldBeNil)
			exchanges <- exchange
		}()
		waitForAnswererOnline(ctx, t, []string{host}, queue)
		return exchanges
	}

	busyExchanges := recvOn(busyQueue)
	firstUUID, _, _, cancelFirst, err := callerQueue.SendOfferInit(ctx, host, "first", false, "", nil, false)
	test.That(t, err, test.ShouldBeNil)
	defer cancelFirst()
	busyExchange := <-busyExchanges
	test.That(t, busyExchange.UUID(), test.ShouldEqual, firstUUID)

	waitingExchanges := recvOn(waitingQueue)
	secondUUID, _, _, cancelSecond, err := callerQueue.SendOfferInit(ctx, host, "second", false, "", nil, false)
	test.That(t, err, test.ShouldBeNil)
	defer cancelSecond()
	test.That(t, (<-waitingExchanges).UUID(), test.ShouldEqual, secondUUID)
}

func TestPeerWebRTCCallQueueRelaysCallerIdentityAndAnswererAuth(t *testing.T) {
	cluster, teardown := newPeerQueueCluster(t, 2, nil)
	defer teardown()
	callerQueue, answererQueue := cluster.queues[0], cluster.queues[1]
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const host = "robot-host"
	answererErr := make(chan error, 1)
	go func() {
		exchange, err := answererQueue.RecvOffer(ctx, []string{host})
		if err != nil {
			answererErr <- err
			return
		}
		test.That(t, exchange.DisableTrickleICE(), test.ShouldBeTrue)
		test.That(t, exchange.CallerAuthEntity(), test.ShouldEqual, "someone")
		test.That(t, exchange.CallerAuthMetadata(), test.ShouldResemble, map[string]string{"k": "v"})
		test.That(t, exchange.MustAuthCaller(), test.ShouldBeTrue)
		sdp := "world"
		answererErr <- exchange.AnswererRespond(ctx, WebRTCCallAnswer{InitialSDP: &sdp, CanAuthCallers: true})
	}()
	waitForAnswererOnline(ctx, t, []string{host}, answererQueue)

	_, answers, _, cancelOffer, err := callerQueue.SendOfferInit(
		ctx, host, "hello", true, "someone", map[string]string{"k": "v"}, true)
	test.That(t, err, test.ShouldBeNil)
	defer cancelOffer()
	answer := <-answers
	test.That(t, *answer.InitialSDP, test.ShouldEqual, "world")
	test.That(t, answer.CanAuthCallers, test.ShouldBeTrue)
	test.That(t, <-answererErr, test.ShouldBeNil)
}

func TestPeerWebRTCCallQueueLivenessAndMembership(t *testing.T) {
	var mu sync.Mutex
	liveHosts := map[int][]string{}
	cluster, teardown := newPeerQueueCluster(t, 2, func(instance int, hostnames []string) {
		mu.Lock()
		defer mu.Unlock()
		liveHosts[instance] = hostnames
	})
	defer teardown()
	callerQueue, answererQueue := cluster.queues[0], cluster.queues[1]
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const host = "robot-host"
	go func() {
		answererQueue.RecvOffer(ctx, []string{host})
	}()
	waitForAnswererOnline(ctx, t, []string{host}, answererQueue)

	testutils.WaitForAssertion(t, func(tb testing.TB) {
		tb.Helper()
		mu.Lock()
		defer mu.Unlock()
		test.That(tb, liveHosts[1], test.ShouldResemble, []string{host})
		test.That(tb, liveHosts[0], test.ShouldBeEmpty)
	})

	cluster.forget(1)
	callerQueue.refreshPeers(ctx, 0)
	offerUUID, answers, _, _, err := callerQueue.SendOfferInit(ctx, host, "hello", false, "", nil, false)
	test.That(t, err, test.ShouldBeError, ErrHostOffline)
	test.That(t, offerUUID, test.ShouldBeEmpty)
	test.That(t, answers, test.ShouldBeNil)
}

func TestWebRTCSignalingAcrossPeerQueues(t *testing.T) {
	testutils.SkipUnlessInternet(t)
	logger := golog.NewTestLogger(t)
	cluster, teardown := newPeerQueueCluster(t, 2, nil)
	defer teardown()

	const host = "yeehaw"
	signalingAddresses := make([]string, len(cluster.queues))
	for idx, queue := range cluster.queues {
		signalingServer := NewWebRTCSignalingServer(queue, nil, logger, defaultHeartbeatInterval)
		defer signalingServer.Close()

		listener, err := net.Listen("tcp", "localhost:0")
		test.That(t, err, test.ShouldBeNil)
		grpcServer := grpc.NewServer()
		grpcServer.RegisterService(&webrtcpb.SignalingService_ServiceDesc, signalingServer)
		utils.PanicCapturingGo(func() {
			utils.UncheckedError(grpcServer.Serve(listener))
		})
		defer grpcServer.Stop()
		signalingAddresses[idx] = listener.Addr().String()
	}

	webrtcServer := newWebRTCServer(logger)
	webrtcServer.RegisterService(&echopb.EchoService_ServiceDesc, &echoserver.Server{})
	defer webrtcServer.Stop()
	answerer := newWebRTCSignalingAnswerer(
		signalingAddresses[1],
		[]string{host},
		webrtcServer,
		[]DialOption{WithInsecure()},
		webrtc.Configuration{},
		logger,
	)
	answerer.Start()
	defer answerer.Stop()
	waitForAnswererOnline(context.Background(), t, []string{host}, cluster.queues[1])

	for _, disableTrickle := range []bool{true, false} {
		conn, err := DialWebRTC(
			context.Background(),
			signalingAddresses[0],
			host,
			logger,
			WithWebRTCOptions(DialWebRTCOptions{
				SignalingInsecure: true,
				DisableTrickleICE: disableTrickle,
			}),
		)
		test.That(t, err, test.ShouldBeNil)
		resp, err := echopb.NewEchoServiceClient(conn).Echo(context.Background(), &echopb.EchoRequest{Message: "hello"})
		test.That(t, err, test.ShouldBeNil)
		test.That(t, resp.GetMessage(), test.ShouldEqual, "hello")
		test.That(t, conn.Close(), test.ShouldBeNil)
	}
}

func TestPeerWebRTCCallQueueRecordsConnectionMetrics(t *testing.T) {
	attempts := statztest.NewCounterRecorder("signaling/connection_establishment_attempts")
	failures := statztest.NewCounterRecorder("signaling/connection_establishment_failures")
	expectedFailures := statztest.NewCounterRecorder("signaling/connection_establishment_expected_failures")
	durations := statztest.NewDistributionRecorder("signaling/call_exchange_duration")

	cluster, teardown := newPeerQueueCluster(t, 3, nil)
	defer teardown()
	callerQueue, answererQueue, otherQueue := cluster.queues[0], cluster.queues[1], cluster.queues[2]
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// A caller label unique to this test keeps its counts apart from other tests' in the
	// process-wide metrics.
	org := "org-" + t.Name()
	callerCtx := metadata.NewIncomingContext(ctx, metadata.Pairs(CookieMetadataField, "session-id=abc; org="+org))
	labels := []string{"sdk_type", "unknown", "organization_id", org}

	const host = "robot-host"
	offer := func() (string, WebRTCCallOfferExchange) {
		exchanges := make(chan WebRTCCallOfferExchange, 1)
		go func() {
			exchange, err := answererQueue.RecvOffer(ctx, []string{host})
			test.That(t, err, test.ShouldBeNil)
			exchanges <- exchange
		}()
		waitForAnswererOnline(ctx, t, []string{host}, answererQueue)
		offerUUID, answers, answersDone, _, err := callerQueue.SendOfferInit(callerCtx, host, "hello", false, "", nil, false)
		test.That(t, err, test.ShouldBeNil)
		go func() {
			for {
				select {
				case <-answers:
				case <-answersDone:
					return
				}
			}
		}()
		return offerUUID, <-exchanges
	}

	t.Run("an exchange both sides finish", func(t *testing.T) {
		offerUUID, exchange := offer()
		test.That(t, exchange.AnswererDone(ctx), test.ShouldBeNil)
		test.That(t, otherQueue.SendOfferDone(ctx, host, offerUUID), test.ShouldBeNil)
		test.That(t, attempts.Value(labels...), test.ShouldEqual, 1)
		test.That(t, durations.Value(append(labels, "result", exchangeFinished)...).Count, test.ShouldEqual, 1)
	})

	t.Run("an exchange the caller fails from another instance", func(t *testing.T) {
		offerUUID, exchange := offer()
		test.That(t, otherQueue.SendOfferError(ctx, host, offerUUID, context.DeadlineExceeded), test.ShouldBeNil)
		test.That(t, exchange.AnswererDone(ctx), test.ShouldBeNil)
		test.That(t, failures.Value(append(labels, "reason", "caller_timeout")...), test.ShouldEqual, 1)
		test.That(t, durations.Value(append(labels, "result", exchangeFailed)...).Count, test.ShouldEqual, 1)
		test.That(t, durations.Value(append(labels, "result", exchangeFinished)...).Count, test.ShouldEqual, 1)
	})

	t.Run("an exchange the answerer cancels", func(t *testing.T) {
		_, exchange := offer()
		test.That(t, exchange.AnswererRespond(ctx, WebRTCCallAnswer{Err: context.Canceled}), test.ShouldBeNil)
		test.That(t, exchange.AnswererDone(ctx), test.ShouldBeNil)
		test.That(t, expectedFailures.Value(
			append(labels, "reason", "answerer_cancel", "online_recently", "true")...), test.ShouldEqual, 1)
	})

	t.Run("an offer to an offline host", func(t *testing.T) {
		offerUUID, answers, _, _, err := callerQueue.SendOfferInit(callerCtx, "offline-host", "hello", false, "", nil, false)
		test.That(t, err, test.ShouldBeError, ErrHostOffline)
		test.That(t, offerUUID, test.ShouldBeEmpty)
		test.That(t, answers, test.ShouldBeNil)
		test.That(t, expectedFailures.Value(
			append(labels, "reason", "answerers_offline", "online_recently", "unknown")...), test.ShouldEqual, 1)
		test.That(t, attempts.Value(labels...), test.ShouldEqual, 4)
	})
}
