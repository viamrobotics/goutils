package rpc

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"google.golang.org/grpc/metadata"
)

// callMetricLabels identify the caller in connection establishment metrics.
type callMetricLabels struct {
	sdkType        string
	organizationID string
}

// callMetricLabelsFromCtx reads the labels of the caller whose request ctx belongs to.
// sdkTypeRaw is only set when the client reported an SDK that could not be fully classified.
func callMetricLabelsFromCtx(ctx context.Context) (labels callMetricLabels, sdkTypeRaw string) {
	labels = callMetricLabels{sdkType: "unknown", organizationID: "unknown"}
	sdkInfo := SDKInfoFromCtx(ctx)
	if label := sdkInfo.Label(); label != "" {
		labels.sdkType = label
	}

	// TODO(RSDK-11875): Use an actual database (or, likely, cache) lookup to determine
	// the organization ID for this host based on its DNS name.
	//
	// The "org" in the "cookie" field is only present for the TypeScript SDK. The field
	// usually has the structure "session-id=[uuid]; org=[uuid]".
	if md, exists := metadata.FromIncomingContext(ctx); exists {
		if cookieMD, exists := md[CookieMetadataField]; exists && len(cookieMD) > 0 {
			for _, cookieField := range strings.Split(cookieMD[0], ";") {
				cookieField = strings.TrimSpace(cookieField)
				if strings.HasPrefix(cookieField, "org=") {
					labels.organizationID = strings.TrimPrefix(cookieField, "org=")
					break
				}
			}
		}
	}
	return labels, sdkInfo.Raw
}

// expectedFailureReason classifies an error that made the signaling server refuse an offer
// before queueing it.
func expectedFailureReason(err error) string {
	switch {
	case errors.Is(err, ErrHostOffline):
		return "answerers_offline"
	case errors.Is(err, errTooManyConns):
		return "too_many_callers"
	default:
		return "other"
	}
}

// callerFailureReason classifies an error reported through SendOfferError. known is false
// for an error that fits no specific reason.
func callerFailureReason(err error) (reason string, known bool) {
	switch {
	case strings.HasPrefix(err.Error(), "error from answerer"):
		// SendOfferError may actually be reporting an error from the answerer's side.
		return answererFailureReason(err)
	case errors.Is(err, context.DeadlineExceeded):
		return "caller_timeout", true
	case errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "client channel is closed"):
		// Both a context.Canceled or a "client channel is closed" error can indicate the
		// caller canceled the exchange. See RSDK-13058.
		return "caller_cancel", true
	default:
		return "caller_other", false
	}
}

// answererFailureReason classifies an error the answerer responded with. known is false for
// an error that fits no specific reason.
func answererFailureReason(err error) (reason string, known bool) {
	switch {
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "DeadlineExceeded"):
		// Answerer timeouts may not actually be (or wrap) context.DeadlineExceeded.
		// See RSDK-13058.
		return "answerer_timeout", true
	case errors.Is(err, context.Canceled):
		return "answerer_cancel", true
	default:
		return "answerer_other", false
	}
}

// recordExchangeFailure counts an exchange that started at startedAt and failed for reason.
// Either side canceling an exchange is an expected failure.
func (labels callMetricLabels) recordExchangeFailure(reason string, startedAt time.Time) {
	if reason == "caller_cancel" || reason == "answerer_cancel" {
		// Assume the answerer was online recently if the exchange got this far.
		connectionEstablishmentExpectedFailures.Inc(labels.sdkType, labels.organizationID, reason, "true")
	} else {
		connectionEstablishmentFailures.Inc(labels.sdkType, labels.organizationID, reason)
	}
	callExchangeDuration.Observe(
		float64(time.Since(startedAt).Milliseconds()), labels.sdkType, labels.organizationID, exchangeFailed)
}

// callExchangeOutcome records the outcome of one call exchange exactly once: its failure as
// soon as either side reports one, or its completion once both sides are done.
type callExchangeOutcome struct {
	labels    callMetricLabels
	startedAt time.Time

	mu           sync.Mutex
	callerDone   bool
	answererDone bool
	recorded     bool
}

func (outcome *callExchangeOutcome) fail(reason string) {
	outcome.mu.Lock()
	defer outcome.mu.Unlock()
	if outcome.recorded {
		return
	}
	outcome.recorded = true
	outcome.labels.recordExchangeFailure(reason, outcome.startedAt)
}

func (outcome *callExchangeOutcome) sideDone(side *bool) {
	outcome.mu.Lock()
	defer outcome.mu.Unlock()
	*side = true
	if outcome.recorded || !outcome.callerDone || !outcome.answererDone {
		return
	}
	outcome.recorded = true
	callExchangeDuration.Observe(float64(time.Since(outcome.startedAt).Milliseconds()),
		outcome.labels.sdkType, outcome.labels.organizationID, exchangeFinished)
}
