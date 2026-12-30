package rpc

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/edaniels/golog"
	"github.com/pion/turn/v2"
	"github.com/viamrobotics/webrtc/v3"
	"github.com/viamrobotics/webrtc/v3/pkg/media"
	"go.uber.org/atomic"
	"go.viam.com/test"
)

// Perform signaling and answering necessary to establish the connection. Note, this function can
// return before the input `PeerConnection` state reports `PeerConnectionStateConnected`. That state
// isn't considered useful for callers. Notably because being connected does not imply it is safe to
// start sending messages over pre-negotiated `DataChannel`s.
func signalPair(t *testing.T, left, right *webrtc.PeerConnection) {
	t.Helper()

	leftOffer, err := left.CreateOffer(nil)
	test.That(t, err, test.ShouldBeNil)
	err = left.SetLocalDescription(leftOffer)
	test.That(t, err, test.ShouldBeNil)
	<-webrtc.GatheringCompletePromise(left)

	leftOffer.SDP = left.LocalDescription().SDP
	err = right.SetRemoteDescription(leftOffer)
	test.That(t, err, test.ShouldBeNil)

	rightAnswer, err := right.CreateAnswer(nil)
	test.That(t, err, test.ShouldBeNil)
	err = right.SetLocalDescription(rightAnswer)
	test.That(t, err, test.ShouldBeNil)
	<-webrtc.GatheringCompletePromise(right)

	err = left.SetRemoteDescription(rightAnswer)
	test.That(t, err, test.ShouldBeNil)
}

func TestRenegotation(t *testing.T) {
	logger := golog.NewTestLogger(t)

	var (
		clientNegChannelOpened <-chan struct{}
		clientNegChannelClosed <-chan struct{}
		serverNegChannelOpened <-chan struct{}
		serverNegChannelClosed <-chan struct{}
	)

	// A raw `webrtc.PeerConnection` is suitable for this test. As opposed to our helper
	// constructors.
	client, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	test.That(t, err, test.ShouldBeNil)
	defer func() {
		client.GracefulClose()
		<-clientNegChannelClosed
	}()

	server, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	test.That(t, err, test.ShouldBeNil)
	defer func() {
		server.GracefulClose()
		<-serverNegChannelClosed
	}()

	// Add a renegotation channel. Set these channels up before signaling/answering.
	clientNegChannelOpened, clientNegChannelClosed, err = ConfigureForRenegotiation(client, PeerRoleClient, logger)
	test.That(t, err, test.ShouldBeNil)

	serverNegChannelOpened, serverNegChannelClosed, err = ConfigureForRenegotiation(server, PeerRoleServer, logger)
	test.That(t, err, test.ShouldBeNil)

	// Run signaling/answering such that the client + server can connect to each other.
	signalPair(t, client, server)

	// Wait for the negotiation channels to be ready.
	<-clientNegChannelOpened
	<-serverNegChannelOpened

	// This test observes a successful renegotiation by having a server create a video track, and
	// communicating this to the client via the `negotiation` DataChannel. And then sending data
	// over the video track. Install the `OnTrack` callback before kicking off the renegotiation via
	// the (server) `AddTrack` call.
	onTrack := atomic.Bool{}
	client.OnTrack(func(track *webrtc.TrackRemote, r *webrtc.RTPReceiver) {
		onTrack.Store(true)
	})

	trackLocal, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: "video/H264"},
		"video", "main+camera")
	test.That(t, err, test.ShouldBeNil)

	// `AddTrack` triggers the `PeerConnection.OnNegotiationNeeded` callback. Which will
	// asynchronously start our custom renegotiation code that sends offer/answer messages over the
	// `negotiation` DataChannel.
	_, err = server.AddTrack(trackLocal)
	test.That(t, err, test.ShouldBeNil)

	// Send data over the track until we observe the `OnTrack` callback is invoked.
	//
	// Dan: I gave this logic a very lenient 10 second timeout to work before determining the test
	// is a failure. Locally, this loop works after ~20-30ms. The extra budget is FUD (fear,
	// uncertainty, doubt) over the performance of our CI runners, or running under CPU emulation.
	for start := time.Now(); time.Since(start) < 10*time.Second; {
		err = trackLocal.WriteSample(media.Sample{Data: []byte{0, 0, 0, 0, 0}, Timestamp: time.Now(), Duration: time.Millisecond})
		test.That(t, err, test.ShouldBeNil)
		if onTrack.Load() == true {
			break
		}
		time.Sleep(time.Millisecond)
	}
	test.That(t, onTrack.Load(), test.ShouldBeTrue)
}

// TestRenegotiationBeforeNegotiationChannelOpens asserts that a negotiation that becomes necessary
// before the `negotiation` DataChannel is open still happens. Pion raises `OnNegotiationNeeded`
// once per negotiation; a request that is dropped because the channel was still opening is never
// re-raised, leaving the peers permanently out of sync.
func TestRenegotiationBeforeNegotiationChannelOpens(t *testing.T) {
	logger := golog.NewTestLogger(t)

	var (
		clientNegChannelOpened <-chan struct{}
		clientNegChannelClosed <-chan struct{}
		serverNegChannelClosed <-chan struct{}
	)

	client, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	test.That(t, err, test.ShouldBeNil)
	defer func() {
		client.GracefulClose()
		<-clientNegChannelClosed
	}()

	server, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	test.That(t, err, test.ShouldBeNil)
	defer func() {
		server.GracefulClose()
		<-serverNegChannelClosed
	}()

	clientNegChannelOpened, clientNegChannelClosed, err = ConfigureForRenegotiation(client, PeerRoleClient, logger)
	test.That(t, err, test.ShouldBeNil)

	_, serverNegChannelClosed, err = ConfigureForRenegotiation(server, PeerRoleServer, logger)
	test.That(t, err, test.ShouldBeNil)

	onTrack := atomic.Bool{}
	client.OnTrack(func(track *webrtc.TrackRemote, r *webrtc.RTPReceiver) {
		onTrack.Store(true)
	})

	trackLocal, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: "video/H264"},
		"video", "main+camera")
	test.That(t, err, test.ShouldBeNil)

	// Add the video track before the peers have connected. The server's answer cannot carry the
	// video track -- the client's offer has no video section -- so a renegotiation is required
	// while the `negotiation` DataChannel is still opening.
	_, err = server.AddTrack(trackLocal)
	test.That(t, err, test.ShouldBeNil)

	signalPair(t, client, server)

	// Barrier until the connection is established. Wait on the client's channel, not the server's,
	// to keep the test's timing independent of the server negotiation it is exercising.
	<-clientNegChannelOpened

	for start := time.Now(); time.Since(start) < 10*time.Second; {
		err = trackLocal.WriteSample(media.Sample{Data: []byte{0, 0, 0, 0, 0}, Timestamp: time.Now(), Duration: time.Millisecond})
		test.That(t, err, test.ShouldBeNil)
		if onTrack.Load() {
			break
		}
		time.Sleep(time.Millisecond)
	}
	test.That(t, onTrack.Load(), test.ShouldBeTrue)
}

// A TURN server reached over TCP must still allocate a UDP relay address. The fork's RFC 6062 TCP
// relay candidates cannot be reached by peers that gather and dial only UDP candidates.
func TestTURNOverTCPUsesUDPRelay(t *testing.T) {
	logger := golog.NewTestLogger(t)

	const (
		realm    = "viam.test"
		username = "user"
		password = "pass"
	)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	test.That(t, err, test.ShouldBeNil)
	server, err := turn.NewServer(turn.ServerConfig{
		Realm: realm,
		AuthHandler: func(user, realm string, _ net.Addr) ([]byte, bool) {
			return turn.GenerateAuthKey(user, realm, password), user == username
		},
		ListenerConfigs: []turn.ListenerConfig{{
			Listener: listener,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{
				RelayAddress: net.ParseIP("127.0.0.1"),
				Address:      "127.0.0.1",
			},
		}},
	})
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, server.Close(), test.ShouldBeNil) }()

	api, err := newWebRTCAPI(logger)
	test.That(t, err, test.ShouldBeNil)

	client, err := api.NewPeerConnection(webrtc.Configuration{})
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, client.GracefulClose(), test.ShouldBeNil) }()

	machine, err := api.NewPeerConnection(webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{{
			URLs:       []string{fmt.Sprintf("turn:%s?transport=tcp", listener.Addr())},
			Username:   username,
			Credential: password,
		}},
		ICETransportPolicy: webrtc.ICETransportPolicyRelay,
	})
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, machine.GracefulClose(), test.ShouldBeNil) }()

	var relayProtocols []webrtc.ICEProtocol
	machine.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate != nil && candidate.Typ == webrtc.ICECandidateTypeRelay {
			relayProtocols = append(relayProtocols, candidate.Protocol)
		}
	})

	opened := make(chan struct{})
	channel, err := client.CreateDataChannel("test", nil)
	test.That(t, err, test.ShouldBeNil)
	channel.OnOpen(func() { close(opened) })

	signalPair(t, client, machine)
	test.That(t, relayProtocols, test.ShouldResemble, []webrtc.ICEProtocol{webrtc.ICEProtocolUDP})

	select {
	case <-opened:
	case <-time.After(20 * time.Second):
		t.Fatal("peers did not connect through the TURN server")
	}
}
