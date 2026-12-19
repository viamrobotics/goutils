package rpc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"github.com/viamrobotics/webrtc/v3"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"go.viam.com/utils"
	webrtcpb "go.viam.com/utils/proto/rpc/webrtc/v1"
)

const (
	peerLivenessInterval        = time.Second
	peerMembershipInterval      = 5 * time.Second
	peerMembershipMinInterval   = time.Second
	peerPresenceProbeTimeout    = 2 * time.Second
	peerOfferUUIDOwnerSeparator = "."
)

// A PeerResolver returns the addresses of the SignalingPeerService of every live instance
// of a signaling deployment. The result may include the calling instance's own address.
type PeerResolver func(ctx context.Context) ([]string, error)

// PeerWebRTCCallQueueConfig configures a PeerWebRTCCallQueue.
type PeerWebRTCCallQueueConfig struct {
	// OperatorID labels this instance's metrics.
	OperatorID string
	// SelfAddress is the address other instances reach this instance's SignalingPeerService
	// at, exactly as ResolvePeers reports it.
	SelfAddress  string
	ResolvePeers PeerResolver
	// MaxHostCallers bounds the offers in flight to one host on this instance.
	MaxHostCallers uint64
	// OnAnswererLiveness, if set, is called about once a second with the hosts that have an
	// answerer connected to this instance.
	OnAnswererLiveness func(hostnames []string, atTime time.Time)
}

// A PeerWebRTCCallQueue is a call queue for deployments of many signaling instances that
// share no database. Answerers stay in the in-memory queue of the instance they connected
// to. An offer made on an instance that holds no answerer for the host is relayed over the
// SignalingPeerService to an instance that does.
//
// The UUID of an offer names the instance that holds it, so that an update arriving at any
// instance can be sent straight to the holder.
type PeerWebRTCCallQueue struct {
	operatorID         string
	selfToken          string
	resolvePeers       PeerResolver
	maxHostCallers     int
	onAnswererLiveness func(hostnames []string, atTime time.Time)
	logger             utils.ZapCompatibleLogger

	local   WebRTCCallQueue
	workers *utils.StoppableWorkers

	mu                 sync.Mutex
	hostLoads          map[string]hostLoad
	exchangeOutcomes   map[string]*callExchangeOutcome
	peers              map[string]*signalingPeer
	peersLastRefreshed time.Time
}

type hostLoad struct {
	waitingAnswerers    int
	exchangingAnswerers int
	callers             int
}

func (l hostLoad) answerers() int {
	return l.waitingAnswerers + l.exchangingAnswerers
}

type signalingPeer struct {
	token  string
	conn   *grpc.ClientConn
	client webrtcpb.SignalingPeerServiceClient
}

func signalingPeerToken(address string) string {
	sum := sha256.Sum256([]byte(address))
	return hex.EncodeToString(sum[:8])
}

// NewPeerWebRTCCallQueue returns a call queue that relays offers between signaling
// instances. RegisterPeerService must be called with a server listening on
// config.SelfAddress for other instances to reach this one.
func NewPeerWebRTCCallQueue(config PeerWebRTCCallQueueConfig, logger utils.ZapCompatibleLogger) (*PeerWebRTCCallQueue, error) {
	if config.SelfAddress == "" {
		return nil, errors.New("expected non-empty self address")
	}
	if config.ResolvePeers == nil {
		return nil, errors.New("expected a peer resolver")
	}
	queue := &PeerWebRTCCallQueue{
		operatorID:         config.OperatorID,
		selfToken:          signalingPeerToken(config.SelfAddress),
		resolvePeers:       config.ResolvePeers,
		maxHostCallers:     int(config.MaxHostCallers),
		onAnswererLiveness: config.OnAnswererLiveness,
		logger:             logger,
		local:              NewMemoryWebRTCCallQueue(logger),
		hostLoads:          map[string]hostLoad{},
		exchangeOutcomes:   map[string]*callExchangeOutcome{},
		peers:              map[string]*signalingPeer{},
	}
	queue.workers = utils.NewBackgroundStoppableWorkers(
		func(ctx context.Context) {
			runEvery(ctx, peerLivenessInterval, queue.reportAnswererLiveness)
		},
		func(ctx context.Context) {
			queue.refreshPeers(ctx, 0)
			runEvery(ctx, peerMembershipInterval, func() { queue.refreshPeers(ctx, 0) })
		},
	)
	return queue, nil
}

func runEvery(ctx context.Context, interval time.Duration, work func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			work()
		}
	}
}

// RegisterPeerService registers the service other instances use to relay offers to this
// queue. The service does no authentication, so the server must only be reachable by
// instances of the same deployment.
func (queue *PeerWebRTCCallQueue) RegisterPeerService(registrar grpc.ServiceRegistrar) {
	webrtcpb.RegisterSignalingPeerServiceServer(registrar, &signalingPeerServer{queue: queue})
}

func (queue *PeerWebRTCCallQueue) reportAnswererLiveness() {
	queue.mu.Lock()
	hosts := make([]string, 0, len(queue.hostLoads))
	for host, load := range queue.hostLoads {
		if load.answerers() > 0 {
			hosts = append(hosts, host)
		}
	}
	queue.mu.Unlock()

	activeHosts.Set(queue.operatorID, int64(len(hosts)))
	if queue.onAnswererLiveness != nil {
		queue.onAnswererLiveness(hosts, time.Now())
	}
}

// refreshPeers brings the set of peers in line with the resolver unless that was last done
// less than minInterval ago. It reports whether any peer was added.
func (queue *PeerWebRTCCallQueue) refreshPeers(ctx context.Context, minInterval time.Duration) bool {
	queue.mu.Lock()
	if time.Since(queue.peersLastRefreshed) < minInterval {
		queue.mu.Unlock()
		return false
	}
	queue.peersLastRefreshed = time.Now()
	queue.mu.Unlock()

	addresses, err := queue.resolvePeers(ctx)
	if err != nil {
		queue.logger.Warnw("failed to resolve signaling peers; keeping the current set", "error", err)
		return false
	}
	resolved := make(map[string]string, len(addresses))
	for _, address := range addresses {
		if token := signalingPeerToken(address); token != queue.selfToken {
			resolved[token] = address
		}
	}

	queue.mu.Lock()
	defer queue.mu.Unlock()
	for token, peer := range queue.peers {
		if _, ok := resolved[token]; !ok {
			delete(queue.peers, token)
			utils.UncheckedError(peer.conn.Close())
		}
	}
	var added bool
	for token, address := range resolved {
		if _, ok := queue.peers[token]; ok {
			continue
		}
		conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			queue.logger.Warnw("failed to make a client for signaling peer", "address", address, "error", err)
			continue
		}
		queue.peers[token] = &signalingPeer{token: token, conn: conn, client: webrtcpb.NewSignalingPeerServiceClient(conn)}
		added = true
	}
	return added
}

func (queue *PeerWebRTCCallQueue) currentPeers() []*signalingPeer {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	peers := make([]*signalingPeer, 0, len(queue.peers))
	for _, peer := range queue.peers {
		peers = append(peers, peer)
	}
	return peers
}

func (queue *PeerWebRTCCallQueue) hostLoad(host string) hostLoad {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return queue.hostLoads[host]
}

// updateHostLoads applies update to the load of every host if admit allows all of them.
func (queue *PeerWebRTCCallQueue) updateHostLoads(hosts []string, admit func(hostLoad) bool, update func(*hostLoad)) bool {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	for _, host := range hosts {
		if !admit(queue.hostLoads[host]) {
			return false
		}
	}
	for _, host := range hosts {
		load := queue.hostLoads[host]
		update(&load)
		if load == (hostLoad{}) {
			delete(queue.hostLoads, host)
		} else {
			queue.hostLoads[host] = load
		}
	}
	return true
}

func (queue *PeerWebRTCCallQueue) adjustHostLoads(hosts []string, update func(*hostLoad)) {
	queue.updateHostLoads(hosts, func(hostLoad) bool { return true }, update)
}

// SendOfferInit offers to an answerer on this instance if one is waiting and otherwise to
// one on a peer. It returns ErrHostOffline if no instance has an answerer for the host.
func (queue *PeerWebRTCCallQueue) SendOfferInit(
	ctx context.Context,
	host, sdp string,
	disableTrickle bool,
	callerAuthEntity string,
	callerAuthMetadata map[string]string,
	mustAuthCaller bool,
) (string, <-chan WebRTCCallAnswer, <-chan struct{}, func(), error) {
	labels, sdkTypeRaw := callMetricLabelsFromCtx(ctx)
	if sdkTypeRaw != "" {
		queue.logger.Infow("unclassified client SDK", "host", host, "sdk_type_raw", sdkTypeRaw)
	}
	connectionEstablishmentAttempts.Inc(labels.sdkType, labels.organizationID)

	uuid, respCh, respDone, cancel, err := queue.placeOffer(ctx, &webrtcpb.SendOfferInitRequest{
		Host:                 host,
		Sdp:                  sdp,
		DisableTrickle:       disableTrickle,
		CallerAuthEntity:     callerAuthEntity,
		CallerAuthMetadata:   callerAuthMetadata,
		MustAuthCaller:       mustAuthCaller,
		CallerSdkType:        labels.sdkType,
		CallerOrganizationId: labels.organizationID,
	})
	if err != nil {
		// This queue does not track whether a host was online recently.
		connectionEstablishmentExpectedFailures.Inc(
			labels.sdkType, labels.organizationID, expectedFailureReason(err), "unknown")
		return "", nil, nil, nil, err
	}
	return uuid, respCh, respDone, cancel, nil
}

func (queue *PeerWebRTCCallQueue) placeOffer(ctx context.Context, req *webrtcpb.SendOfferInitRequest) (
	string, <-chan WebRTCCallAnswer, <-chan struct{}, func(), error,
) {
	holder, online := queue.findAnswererHolder(ctx, req.GetHost())
	if !online {
		select {
		case <-time.After(offlineHostRetryDelay):
			return "", nil, nil, nil, ErrHostOffline
		case <-ctx.Done():
			return "", nil, nil, nil, ctx.Err()
		}
	}
	if holder != nil {
		return queue.offerToPeer(holder, req)
	}
	localUUID, respCh, respDone, cancel, err := queue.offerLocally(ctx, req)
	if err != nil {
		return "", nil, nil, nil, err
	}
	return queue.ownedOfferUUID(localUUID), respCh, respDone, cancel, nil
}

func (queue *PeerWebRTCCallQueue) ownedOfferUUID(localUUID string) string {
	return queue.selfToken + peerOfferUUIDOwnerSeparator + localUUID
}

// findAnswererHolder picks the instance an offer for host should be placed on: one with a
// waiting answerer if there is any, otherwise one whose answerers are all mid-exchange. A
// nil peer means this instance. online is false if no instance has an answerer for host.
func (queue *PeerWebRTCCallQueue) findAnswererHolder(ctx context.Context, host string) (holder *signalingPeer, online bool) {
	local := queue.hostLoad(host)
	if local.waitingAnswerers > 0 {
		return nil, true
	}

	for {
		var waiting, exchanging []*signalingPeer
		for _, presence := range queue.probePeers(ctx, host) {
			switch {
			case presence.resp.GetWaiting() > 0:
				waiting = append(waiting, presence.peer)
			case presence.resp.GetExchanging() > 0:
				exchanging = append(exchanging, presence.peer)
			}
		}
		switch {
		case len(waiting) > 0:
			//nolint:gosec
			return waiting[rand.Intn(len(waiting))], true
		case local.exchangingAnswerers > 0:
			return nil, true
		case len(exchanging) > 0:
			//nolint:gosec
			return exchanging[rand.Intn(len(exchanging))], true
		}
		// An answerer may be on an instance that started since the last refresh.
		if !queue.refreshPeers(ctx, peerMembershipMinInterval) {
			return nil, false
		}
	}
}

type peerHostPresence struct {
	peer *signalingPeer
	resp *webrtcpb.HostPresenceResponse
}

func (queue *PeerWebRTCCallQueue) probePeers(ctx context.Context, host string) []peerHostPresence {
	ctx, cancel := context.WithTimeout(ctx, peerPresenceProbeTimeout)
	defer cancel()

	peers := queue.currentPeers()
	results := make(chan peerHostPresence, len(peers))
	for _, peer := range peers {
		utils.PanicCapturingGo(func() {
			resp, err := peer.client.HostPresence(ctx, &webrtcpb.HostPresenceRequest{Host: host})
			if err != nil {
				queue.logger.Debugw("failed to ask signaling peer for host presence", "host", host, "error", err)
			}
			results <- peerHostPresence{peer: peer, resp: resp}
		})
	}
	presences := make([]peerHostPresence, 0, len(peers))
	for range peers {
		presences = append(presences, <-results)
	}
	return presences
}

// offerLocally places an offer on this instance's in-memory queue. The returned UUID is
// the in-memory queue's.
func (queue *PeerWebRTCCallQueue) offerLocally(ctx context.Context, req *webrtcpb.SendOfferInitRequest) (
	string, <-chan WebRTCCallAnswer, <-chan struct{}, func(), error,
) {
	hosts := []string{req.GetHost()}
	admitted := queue.updateHostLoads(hosts,
		func(load hostLoad) bool { return queue.maxHostCallers <= 0 || load.callers < queue.maxHostCallers },
		func(load *hostLoad) { load.callers++ },
	)
	if !admitted {
		return "", nil, nil, nil, errTooManyConns
	}
	releaseCaller := func() {
		queue.adjustHostLoads(hosts, func(load *hostLoad) { load.callers-- })
	}

	localUUID, respCh, respDone, cancel, err := queue.local.SendOfferInit(
		ctx, req.GetHost(), req.GetSdp(), req.GetDisableTrickle(),
		req.GetCallerAuthEntity(), req.GetCallerAuthMetadata(), req.GetMustAuthCaller(),
	)
	if err != nil {
		releaseCaller()
		return "", nil, nil, nil, err
	}
	utils.PanicCapturingGo(func() {
		<-respDone
		releaseCaller()
	})

	queue.mu.Lock()
	queue.exchangeOutcomes[localUUID] = &callExchangeOutcome{
		labels:    callMetricLabels{sdkType: req.GetCallerSdkType(), organizationID: req.GetCallerOrganizationId()},
		startedAt: time.Now(),
	}
	queue.mu.Unlock()
	// The caller may still report done or an error after the answerer is done, up until the
	// offer's deadline.
	time.AfterFunc(getDefaultOfferDeadline(), func() {
		queue.mu.Lock()
		defer queue.mu.Unlock()
		delete(queue.exchangeOutcomes, localUUID)
	})
	return localUUID, respCh, respDone, cancel, nil
}

func (queue *PeerWebRTCCallQueue) offerToPeer(holder *signalingPeer, req *webrtcpb.SendOfferInitRequest) (
	string, <-chan WebRTCCallAnswer, <-chan struct{}, func(), error,
) {
	streamCtx, cancel := context.WithTimeout(queue.workers.Context(), getDefaultOfferDeadline())
	stream, err := holder.client.SendOfferInit(streamCtx, req)
	if err != nil {
		cancel()
		return "", nil, nil, nil, err
	}
	first, err := stream.Recv()
	if err != nil {
		cancel()
		return "", nil, nil, nil, err
	}
	holderUUID := first.GetUuid()
	if holderUUID == "" {
		cancel()
		return "", nil, nil, nil, errors.New("expected signaling peer to first respond with the offer UUID")
	}

	answers := make(chan WebRTCCallAnswer)
	queue.workers.Add(func(context.Context) {
		defer cancel()
		for {
			resp, err := stream.Recv()
			var answer WebRTCCallAnswer
			switch {
			case errors.Is(err, io.EOF) || streamCtx.Err() != nil:
				return
			case err != nil:
				answer = WebRTCCallAnswer{Err: err}
			default:
				answer = callAnswerFromPeer(resp)
			}
			select {
			case answers <- answer:
			case <-streamCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	})
	return holder.token + peerOfferUUIDOwnerSeparator + holderUUID, answers, streamCtx.Done(), cancel, nil
}

func callAnswerFromPeer(resp *webrtcpb.SendOfferInitResponse) WebRTCCallAnswer {
	switch stage := resp.GetStage().(type) {
	case *webrtcpb.SendOfferInitResponse_Init:
		sdp := stage.Init.GetSdp()
		return WebRTCCallAnswer{InitialSDP: &sdp, CanAuthCallers: stage.Init.GetCanAuthCallers()}
	case *webrtcpb.SendOfferInitResponse_Candidate:
		candidate := iceCandidateFromProto(stage.Candidate)
		return WebRTCCallAnswer{Candidate: &candidate}
	case *webrtcpb.SendOfferInitResponse_Error:
		return WebRTCCallAnswer{Err: errorFromPeerStatus(stage.Error)}
	default:
		return WebRTCCallAnswer{Err: errors.Errorf("unexpected response from signaling peer: %T", stage)}
	}
}

func callAnswerToPeer(answer WebRTCCallAnswer) *webrtcpb.SendOfferInitResponse {
	switch {
	case answer.Err != nil:
		return &webrtcpb.SendOfferInitResponse{Stage: &webrtcpb.SendOfferInitResponse_Error{
			Error: ErrorToStatus(answer.Err).Proto(),
		}}
	case answer.InitialSDP != nil:
		return &webrtcpb.SendOfferInitResponse{Stage: &webrtcpb.SendOfferInitResponse_Init{
			Init: &webrtcpb.AnswerInit{Sdp: *answer.InitialSDP, CanAuthCallers: answer.CanAuthCallers},
		}}
	case answer.Candidate != nil:
		return &webrtcpb.SendOfferInitResponse{Stage: &webrtcpb.SendOfferInitResponse_Candidate{
			Candidate: iceCandidateInitToProto(*answer.Candidate),
		}}
	default:
		return &webrtcpb.SendOfferInitResponse{}
	}
}

// errorFromPeerStatus restores an error that crossed instances as a status so that it
// reads, matches context errors and carries its status code as it did where it was raised.
func errorFromPeerStatus(statusProto *spb.Status) error {
	st := status.FromProto(statusProto)
	if st.Code() == codes.Unknown {
		return errors.New(st.Message())
	}
	return &peerRelayedError{status: st, cause: map[codes.Code]error{
		codes.DeadlineExceeded: context.DeadlineExceeded,
		codes.Canceled:         context.Canceled,
	}[st.Code()]}
}

type peerRelayedError struct {
	status *status.Status
	cause  error
}

func (e *peerRelayedError) Error() string              { return e.status.Message() }
func (e *peerRelayedError) GRPCStatus() *status.Status { return e.status }
func (e *peerRelayedError) Unwrap() error              { return e.cause }

// SendOfferUpdate updates the offer associated with the given UUID with a newly discovered
// ICE candidate.
func (queue *PeerWebRTCCallQueue) SendOfferUpdate(ctx context.Context, host, uuid string, candidate webrtc.ICECandidateInit) error {
	return queue.updateOffer(ctx, uuid, &webrtcpb.SendOfferUpdateRequest{
		Host:   host,
		Update: &webrtcpb.SendOfferUpdateRequest_Candidate{Candidate: iceCandidateInitToProto(candidate)},
	})
}

// SendOfferDone informs the queue that the offer associated with the UUID is done sending any
// more information.
func (queue *PeerWebRTCCallQueue) SendOfferDone(ctx context.Context, host, uuid string) error {
	return queue.updateOffer(ctx, uuid, &webrtcpb.SendOfferUpdateRequest{
		Host:   host,
		Update: &webrtcpb.SendOfferUpdateRequest_Done{Done: true},
	})
}

// SendOfferError informs the queue that the offer associated with the UUID has encountered
// an error.
func (queue *PeerWebRTCCallQueue) SendOfferError(ctx context.Context, host, uuid string, err error) error {
	return queue.updateOffer(ctx, uuid, &webrtcpb.SendOfferUpdateRequest{
		Host:   host,
		Update: &webrtcpb.SendOfferUpdateRequest_Error{Error: ErrorToStatus(err).Proto()},
	})
}

// updateOffer applies req to the offer on whichever instance uuid names as its holder. Only
// instances the resolver reported are ever dialed, whatever uuid a caller sends.
func (queue *PeerWebRTCCallQueue) updateOffer(ctx context.Context, uuid string, req *webrtcpb.SendOfferUpdateRequest) error {
	holderToken, holderUUID, ok := strings.Cut(uuid, peerOfferUUIDOwnerSeparator)
	if !ok {
		return newInactiveOfferErr(uuid)
	}
	req.Uuid = holderUUID
	if holderToken == queue.selfToken {
		return queue.updateLocalOffer(ctx, req)
	}

	holder := queue.peerByToken(holderToken)
	if holder == nil && queue.refreshPeers(ctx, peerMembershipMinInterval) {
		holder = queue.peerByToken(holderToken)
	}
	if holder == nil {
		return newInactiveOfferErr(uuid)
	}
	_, err := holder.client.SendOfferUpdate(ctx, req)
	if status.Code(err) == codes.NotFound {
		return newInactiveOfferErr(uuid)
	}
	return err
}

func (queue *PeerWebRTCCallQueue) peerByToken(token string) *signalingPeer {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return queue.peers[token]
}

func (queue *PeerWebRTCCallQueue) exchangeOutcome(localUUID string) *callExchangeOutcome {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return queue.exchangeOutcomes[localUUID]
}

func (queue *PeerWebRTCCallQueue) updateLocalOffer(ctx context.Context, req *webrtcpb.SendOfferUpdateRequest) error {
	switch update := req.GetUpdate().(type) {
	case *webrtcpb.SendOfferUpdateRequest_Candidate:
		return queue.local.SendOfferUpdate(ctx, req.GetHost(), req.GetUuid(), iceCandidateFromProto(update.Candidate))
	case *webrtcpb.SendOfferUpdateRequest_Done:
		if err := queue.local.SendOfferDone(ctx, req.GetHost(), req.GetUuid()); err != nil {
			return err
		}
		if outcome := queue.exchangeOutcome(req.GetUuid()); outcome != nil {
			outcome.sideDone(&outcome.callerDone)
		}
		return nil
	case *webrtcpb.SendOfferUpdateRequest_Error:
		callerErr := errorFromPeerStatus(update.Error)
		if err := queue.local.SendOfferError(ctx, req.GetHost(), req.GetUuid(), callerErr); err != nil {
			return err
		}
		if outcome := queue.exchangeOutcome(req.GetUuid()); outcome != nil {
			reason, known := callerFailureReason(callerErr)
			if !known && reason == "caller_other" {
				// NetCode uses this log to help catch new types of signaling exchange errors.
				queue.logger.Warnw("unknown candidate exchange error on caller side", "err", callerErr)
			}
			outcome.fail(reason)
		}
		return nil
	default:
		return status.Errorf(codes.InvalidArgument, "unexpected offer update %T", update)
	}
}

// RecvOffer receives the next offer for the given hosts. Answerers are only ever held by
// the instance they connected to.
func (queue *PeerWebRTCCallQueue) RecvOffer(ctx context.Context, hosts []string) (WebRTCCallOfferExchange, error) {
	admitted := queue.updateHostLoads(hosts,
		func(load hostLoad) bool { return load.answerers() < maxHostAnswerersSize*2 },
		func(load *hostLoad) { load.waitingAnswerers++ },
	)
	if !admitted {
		return nil, errTooManyConns
	}

	exchange, err := queue.local.RecvOffer(ctx, hosts)
	if err != nil {
		queue.adjustHostLoads(hosts, func(load *hostLoad) { load.waitingAnswerers-- })
		return nil, err
	}
	queue.adjustHostLoads(hosts, func(load *hostLoad) {
		load.waitingAnswerers--
		load.exchangingAnswerers++
	})
	return &peerWebRTCCallOfferExchange{
		WebRTCCallOfferExchange: exchange,
		uuid:                    queue.ownedOfferUUID(exchange.UUID()),
		outcome:                 queue.exchangeOutcome(exchange.UUID()),
		logger:                  queue.logger,
		releaseAnswerer: sync.OnceFunc(func() {
			queue.adjustHostLoads(hosts, func(load *hostLoad) { load.exchangingAnswerers-- })
		}),
	}, nil
}

// Close stops relaying offers and closes the in-memory queue and all peer connections.
func (queue *PeerWebRTCCallQueue) Close() error {
	queue.workers.Stop()
	err := queue.local.Close()

	queue.mu.Lock()
	defer queue.mu.Unlock()
	for token, peer := range queue.peers {
		delete(queue.peers, token)
		utils.UncheckedError(peer.conn.Close())
	}
	return err
}

type peerWebRTCCallOfferExchange struct {
	WebRTCCallOfferExchange
	uuid string
	// outcome is nil for an offer taken after its deadline.
	outcome         *callExchangeOutcome
	releaseAnswerer func()
	logger          utils.ZapCompatibleLogger
}

func (exchange *peerWebRTCCallOfferExchange) AnswererRespond(ctx context.Context, ans WebRTCCallAnswer) error {
	if err := exchange.WebRTCCallOfferExchange.AnswererRespond(ctx, ans); err != nil {
		return err
	}
	if ans.Err != nil && exchange.outcome != nil {
		reason, known := answererFailureReason(ans.Err)
		if !known {
			// NetCode uses this log to help catch new types of signaling exchange errors.
			exchange.logger.Warnw("unknown candidate exchange error on answerer side", "err", ans.Err)
		}
		exchange.outcome.fail(reason)
	}
	return nil
}

func (exchange *peerWebRTCCallOfferExchange) UUID() string {
	return exchange.uuid
}

func (exchange *peerWebRTCCallOfferExchange) AnswererDone(ctx context.Context) error {
	defer exchange.releaseAnswerer()
	if exchange.outcome != nil {
		exchange.outcome.sideDone(&exchange.outcome.answererDone)
	}
	return exchange.WebRTCCallOfferExchange.AnswererDone(ctx)
}

// signalingPeerServer serves other instances from this instance's in-memory queue only, so
// an offer is never relayed more than once.
type signalingPeerServer struct {
	webrtcpb.UnimplementedSignalingPeerServiceServer
	queue *PeerWebRTCCallQueue
}

func (srv *signalingPeerServer) HostPresence(
	_ context.Context, req *webrtcpb.HostPresenceRequest,
) (*webrtcpb.HostPresenceResponse, error) {
	load := srv.queue.hostLoad(req.GetHost())
	return &webrtcpb.HostPresenceResponse{
		Waiting:    uint32(load.waitingAnswerers),
		Exchanging: uint32(load.exchangingAnswerers),
	}, nil
}

func (srv *signalingPeerServer) SendOfferInit(
	req *webrtcpb.SendOfferInitRequest, stream webrtcpb.SignalingPeerService_SendOfferInitServer,
) error {
	ctx := stream.Context()
	localUUID, respCh, respDone, cancel, err := srv.queue.offerLocally(ctx, req)
	if err != nil {
		return err
	}
	defer cancel()

	if err := stream.Send(&webrtcpb.SendOfferInitResponse{
		Stage: &webrtcpb.SendOfferInitResponse_Uuid{Uuid: localUUID},
	}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-respDone:
			return nil
		case answer := <-respCh:
			if err := stream.Send(callAnswerToPeer(answer)); err != nil {
				return err
			}
		}
	}
}

func (srv *signalingPeerServer) SendOfferUpdate(
	ctx context.Context, req *webrtcpb.SendOfferUpdateRequest,
) (*webrtcpb.SendOfferUpdateResponse, error) {
	err := srv.queue.updateLocalOffer(ctx, req)
	var inactive inactiveOfferError
	if errors.As(err, &inactive) {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	if err != nil {
		return nil, err
	}
	return &webrtcpb.SendOfferUpdateResponse{}, nil
}
