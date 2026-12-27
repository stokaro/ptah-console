package agentlink

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	consolev1alpha1 "github.com/stokaro/ptah-console/api/v1alpha1"
	"github.com/stokaro/ptah-console/internal/enrollment"
	agentv1 "github.com/stokaro/ptah-console/internal/gen/ptah/console/agent/v1"
	"github.com/stokaro/ptah-console/internal/gen/ptah/console/agent/v1/agentv1connect"
	"github.com/stokaro/ptah-console/internal/wire"
)

type pendingChannel struct {
	end   context.CancelFunc
	owner owner
}

func pendingLease(connectionUID string) string { return "pending:" + connectionUID }

// pendingEnrollment is the completed enrollment, still within its
// activation window, whose credential the agent presented.
func (h *Hub) pendingEnrollment(ctx context.Context, presented string, now time.Time) (*consolev1alpha1.ConsoleClusterEnrollment, bool, error) {
	enrollments := &consolev1alpha1.ConsoleClusterEnrollmentList{}
	if err := h.housekeeping.List(ctx, enrollments, client.InNamespace(h.namespace)); err != nil {
		return nil, false, err
	}
	verifier := []byte(Verifier(presented))
	var found *consolev1alpha1.ConsoleClusterEnrollment
	for index := range enrollments.Items {
		completion := enrollments.Items[index].Status.Completion
		if completion == nil || !now.Before(completion.CompletedAt.Add(enrollment.ActivationWindow)) {
			continue
		}
		if subtle.ConstantTimeCompare(verifier, []byte(completion.CredentialVerifier)) == 1 {
			found = &enrollments.Items[index]
		}
	}
	return found, found != nil, nil
}

// servePending holds the channel of an enrollment waiting for activation:
// the console records that the agent connected, and sends it nothing. The
// channel ends when the enrollment is activated, so the agent opens it again
// as the connection's.
func (h *Hub) servePending(ctx context.Context, stream agentv1connect.AgentServiceChannelServerStream, pending *consolev1alpha1.ConsoleClusterEnrollment) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	if first.GetHello().GetProtocol() != wire.Protocol {
		return connect.Errorf(connect.CodeFailedPrecondition, "the agent has to open with a hello for protocol %d", wire.Protocol)
	}
	binding := &agentv1.Binding{ConnectionUid: pending.Spec.ConnectionUID, ConnectionGeneration: 1}
	if !proto.Equal(first.GetBinding(), binding) {
		return connect.Errorf(connect.CodePermissionDenied, "the agent bound its channel to connection %s generation %d; its credential is for %s generation 1",
			first.GetBinding().GetConnectionUid(), first.GetBinding().GetConnectionGeneration(), binding.GetConnectionUid())
	}
	key := client.ObjectKeyFromObject(pending)
	uid := binding.GetConnectionUid()
	ctx, end := context.WithDeadline(ctx, pending.Status.Completion.CompletedAt.Add(enrollment.ActivationWindow))
	defer end()
	open := &pendingChannel{end: end}
	if h.peers != nil {
		var err error
		open.owner, err = h.peers.claim(ctx, pendingLease(uid), binding.GetConnectionGeneration())
		if err != nil {
			return connect.NewError(connect.CodeUnavailable, "the console could not claim the pending channel").WithCause(err)
		}
		defer h.peers.release(pendingLease(uid), open.owner)
		go h.peers.maintain(ctx, pendingLease(uid), open.owner, end)
	}
	if err := h.installPending(ctx, key, uid, open); err != nil {
		return connect.NewError(connect.CodeUnavailable, "the console could not record the agent").WithCause(err)
	}
	h.logger.Info("the agent of a pending enrollment connected", "connection", uid, "cluster", pending.Spec.ClusterName)
	defer h.closePending(key, uid, open)

	received := make(chan error, 1)
	go func() {
		for {
			if _, err := stream.Receive(); err != nil {
				received <- err
				return
			}
		}
	}()
	select {
	case err := <-received:
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	case <-ctx.Done():
		return nil
	}
}

func (h *Hub) installPending(ctx context.Context, key client.ObjectKey, uid string, open *pendingChannel) error {
	if h.peers != nil {
		held, release, err := h.peers.hold(ctx, pendingLease(uid), open.owner.epoch)
		if err != nil {
			return err
		}
		defer release()
		ctx = held
	}
	if err := h.agentConnected(ctx, key, uid, metav1.ConditionTrue); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if older := h.pending[uid]; older != nil {
		older.end()
	}
	h.pending[uid] = open
	return nil
}

func (h *Hub) closePending(key client.ObjectKey, uid string, open *pendingChannel) {
	h.mu.Lock()
	if h.pending[uid] != open {
		h.mu.Unlock()
		return
	}
	delete(h.pending, uid)
	h.mu.Unlock()

	recording, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if h.peers != nil {
		held, release, err := h.peers.hold(recording, pendingLease(uid), open.owner.epoch)
		if err != nil {
			return
		}
		defer release()
		recording = held
	}
	_ = h.agentConnected(recording, key, uid, metav1.ConditionFalse)
}

// agentConnected records whether a pending enrollment's agent is connected.
// An enrollment already gone, as one just activated, is left alone.
func (h *Hub) agentConnected(ctx context.Context, key client.ObjectKey, uid string, status metav1.ConditionStatus) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		pending := &consolev1alpha1.ConsoleClusterEnrollment{}
		if err := h.housekeeping.Get(ctx, key, pending); err != nil {
			if apierrors.IsNotFound(err) && status == metav1.ConditionFalse {
				return nil
			}
			return err
		}
		if pending.Spec.ConnectionUID != uid {
			return errNotAccepted
		}
		reason, message := "ChannelOpen", "the agent's channel is open; nothing is sent until the connection is activated"
		if status == metav1.ConditionFalse {
			reason, message = "ChannelClosed", "the agent's channel is closed"
		}
		meta.SetStatusCondition(&pending.Status.Conditions, metav1.Condition{
			Type: consolev1alpha1.ConditionAgentConnected, Status: status, Reason: reason, Message: message,
			ObservedGeneration: pending.Generation,
		})
		return h.housekeeping.Status().Update(ctx, pending)
	})
}

// PendingConnected checks the live enrollment owner's lease. The registry's
// last observed condition can outlive a restarted replica.
func (h *Hub) PendingConnected(ctx context.Context, connectionUID string) (bool, error) {
	if h.peers == nil {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.pending[connectionUID] != nil, nil
	}
	_, err := h.peers.lookup(ctx, pendingLease(connectionUID))
	if errors.Is(err, ErrNotConnected) {
		return false, nil
	}
	return err == nil, err
}

// EndPending ends the channel of a pending enrollment, as its activation
// does, so the agent opens it again as the connection's.
func (h *Hub) EndPending(connectionUID string) {
	if h.peers != nil {
		h.peers.end(pendingLease(connectionUID))
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if current := h.pending[connectionUID]; current != nil {
		current.end()
	}
}
