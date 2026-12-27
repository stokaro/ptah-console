package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	consolev1alpha1 "github.com/stokaro/ptah-console/api/v1alpha1"
	"github.com/stokaro/ptah-console/internal/agentlink"
	"github.com/stokaro/ptah-console/internal/audit"
	"github.com/stokaro/ptah-console/internal/enrollment"
	consolev1 "github.com/stokaro/ptah-console/internal/gen/ptah/console/v1"
	"github.com/stokaro/ptah-console/internal/gen/ptah/console/v1/consolev1connect"
	"github.com/stokaro/ptah-console/internal/kube"
	"github.com/stokaro/ptah-console/internal/registry"
)

// ConnectionService serves ConnectionService.
type ConnectionService struct {
	consolev1connect.UnimplementedConnectionServiceHandler

	factory      kube.ClientFactory
	housekeeping client.Client
	self         enrollment.Self
	now          func() time.Time
	audit        *audit.Logger
	// Validity is how long an activated connection's channel credential is
	// accepted from the enrollment's completion.
	Validity time.Duration
	// Activated is told the connection UID of each activated enrollment, so
	// the agent's pending channel ends and opens again as the connection's.
	Activated func(connectionUID string)
	// Ended is told the connection UID of each connection quarantined or
	// removed, so its open channel ends.
	Ended func(connectionUID string)
	// Connected reports whether a connection's channel is open now.
	Connected func(connectionUID string) bool
	// PendingConnected checks the current lease of an enrolled agent.
	PendingConnected func(context.Context, string) (bool, error)
	// ThisCluster is the connection UID of the cluster the console runs in.
	ThisCluster string
}

// NewConnectionService returns the ConnectionService of a console that
// serves agents. housekeeping is the console's own identity, which records
// what the person's request created.
func NewConnectionService(factory kube.ClientFactory, housekeeping client.Client, self enrollment.Self, now func() time.Time, auditLog *audit.Logger) *ConnectionService {
	if now == nil {
		now = time.Now
	}
	return &ConnectionService{factory: factory, housekeeping: housekeeping, self: self, now: now, audit: auditLog}
}

// CreateEnrollment creates the enrollment as the person, and answers with its
// file once.
func (s *ConnectionService) CreateEnrollment(ctx context.Context, request *consolev1.CreateEnrollmentRequest) (*consolev1.CreateEnrollmentResponse, error) {
	user, principal, err := actor(ctx, s.factory)
	if err != nil {
		return nil, err
	}
	accounts := make([]enrollment.Account, 0, len(request.GetAccounts()))
	for _, account := range request.GetAccounts() {
		accounts = append(accounts, enrollment.Account{ID: account.GetId(), Roles: account.GetRoles()})
	}
	file, err := enrollment.Create(ctx, user, s.housekeeping, s.self, enrollment.Request{
		ClusterName: request.GetClusterName(), Namespaces: request.GetNamespaces(), Accounts: accounts,
		ApproverClusterRole: request.GetApproverClusterRole(),
	}, s.now())
	event := audit.Event{
		Action: "create-enrollment", Context: principal.Context, AccountID: principal.AccountID,
		Namespace: s.self.Namespace, Kind: "ConsoleClusterEnrollment", Name: request.GetClusterName(), Outcome: audit.Admitted,
	}
	if file != nil {
		event.UID = file.Identity.ConnectionUID
	}
	if err != nil {
		event.Outcome = audit.Refused
	}
	s.audit.Record(ctx, event)
	if err != nil {
		return nil, enrollmentError(err)
	}
	encoded, err := file.Marshal()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "the enrollment file could not be written").WithCause(err)
	}
	return &consolev1.CreateEnrollmentResponse{
		EnrollmentFile: encoded, Fingerprint: file.Fingerprint, ExpiresAt: timestamppb.New(file.ExpiresAt),
		ConnectionUid: file.Identity.ConnectionUID,
	}, nil
}

// enrollmentError is what the person is told.
func enrollmentError(err error) error {
	var status apierrors.APIStatus
	switch {
	case errors.Is(err, enrollment.ErrNameTaken):
		return connect.NewError(connect.CodeAlreadyExists, err.Error())
	case errors.Is(err, enrollment.ErrTooMany):
		return connect.NewError(connect.CodeResourceExhausted, err.Error())
	case errors.Is(err, enrollment.ErrUnknownAccount):
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	case errors.As(err, &status) && apierrors.IsForbidden(err):
		return connect.NewError(connect.CodePermissionDenied, status.Status().Message).WithCause(err)
	case apierrors.IsInvalid(err):
		return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	default:
		return connect.NewError(connect.CodeUnavailable, "the enrollment could not be created").WithCause(err)
	}
}

// ListEnrollments lists the enrollments the person may read.
func (s *ConnectionService) ListEnrollments(ctx context.Context, _ *consolev1.ListEnrollmentsRequest) (*consolev1.ListEnrollmentsResponse, error) {
	user, _, err := actor(ctx, s.factory)
	if err != nil {
		return nil, err
	}
	list := &consolev1alpha1.ConsoleClusterEnrollmentList{}
	if err := user.List(ctx, list, client.InNamespace(s.self.Namespace)); err != nil {
		return nil, readError(err, "the enrollments")
	}
	response := &consolev1.ListEnrollmentsResponse{}
	for _, item := range list.Items {
		listed := &consolev1.Enrollment{
			ClusterName: item.Spec.ClusterName, ConnectionUid: item.Spec.ConnectionUID, Namespaces: item.Spec.Namespaces,
			ApproverClusterRole: item.Spec.ApproverClusterRole, Fingerprint: item.Status.Fingerprint,
			AgentConnected: meta.IsStatusConditionTrue(item.Status.Conditions, consolev1alpha1.ConditionAgentConnected),
		}
		if listed.AgentConnected && s.PendingConnected != nil {
			connected, err := s.PendingConnected(ctx, listed.ConnectionUid)
			if err != nil {
				return nil, connect.NewError(connect.CodeUnavailable, "the console could not check the enrolled agent's channel").WithCause(err)
			}
			listed.AgentConnected = connected
		}
		for _, account := range item.Spec.Accounts {
			roles := make([]string, 0, len(account.Roles))
			for _, role := range account.Roles {
				roles = append(roles, string(role))
			}
			listed.Accounts = append(listed.Accounts, &consolev1.EnrollmentAccount{Id: account.ID, Roles: roles})
		}
		if item.Status.ExpiresAt != nil {
			listed.ExpiresAt = timestamppb.New(item.Status.ExpiresAt.Time)
		}
		if completion := item.Status.Completion; completion != nil {
			listed.Completion = &consolev1.EnrollmentCompletion{
				TargetServer: completion.TargetServer, TargetCaSha256: completion.TargetCASHA256,
				CompletedAt: timestamppb.New(completion.CompletedAt.Time),
			}
		}
		response.Enrollments = append(response.Enrollments, listed)
	}
	return response, nil
}

// ActivateEnrollment makes a completed enrollment whose agent has connected
// a connection, as the person.
func (s *ConnectionService) ActivateEnrollment(ctx context.Context, request *consolev1.ActivateEnrollmentRequest) (*consolev1.ActivateEnrollmentResponse, error) {
	user, principal, err := actor(ctx, s.factory)
	if err != nil {
		return nil, err
	}
	entry, err := enrollment.ActivateWithConnectionCheck(ctx, user, s.housekeeping, s.self.Namespace,
		request.GetClusterName(), s.now(), s.Validity, s.PendingConnected)
	event := audit.Event{
		Action: "activate-enrollment", Context: principal.Context, AccountID: principal.AccountID,
		Namespace: s.self.Namespace, Kind: "ConsoleCluster", Name: request.GetClusterName(), Outcome: audit.Admitted,
	}
	if err != nil {
		event.Outcome = audit.Refused
	} else {
		event.UID = entry.Spec.ConnectionUID
	}
	s.audit.Record(ctx, event)
	if err != nil {
		return nil, activationError(err)
	}
	if s.Activated != nil {
		s.Activated(entry.Spec.ConnectionUID)
	}
	return &consolev1.ActivateEnrollmentResponse{ConnectionUid: entry.Spec.ConnectionUID}, nil
}

// activationError is what the person is told.
func activationError(err error) error {
	switch {
	case errors.Is(err, enrollment.ErrNotCompleted), errors.Is(err, enrollment.ErrAgentNotConnected):
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	case errors.Is(err, enrollment.ErrExpired):
		return connect.NewError(connect.CodeDeadlineExceeded, err.Error())
	case apierrors.IsNotFound(err):
		return connect.NewError(connect.CodeNotFound, "no enrollment with that name is visible to you").WithCause(err)
	default:
		return enrollmentError(err)
	}
}

// SetConnectionEnabled writes the connection's enabled preference, as the
// person.
func (s *ConnectionService) SetConnectionEnabled(ctx context.Context, request *consolev1.SetConnectionEnabledRequest) (*consolev1.SetConnectionEnabledResponse, error) {
	user, principal, err := actor(ctx, s.factory)
	if err != nil {
		return nil, err
	}
	err = setEnabled(ctx, user, s.self.Namespace, request.GetClusterName(), request.GetEnabled())
	s.record(ctx, principal, "set-connection-enabled", request.GetClusterName(), "", err)
	if err != nil {
		return nil, enrollmentError(err)
	}
	return &consolev1.SetConnectionEnabledResponse{}, nil
}

// setEnabled writes the preferences of the entry named name.
func setEnabled(ctx context.Context, user client.Client, namespace, name string, enabled bool) error {
	entry := &consolev1alpha1.ConsoleCluster{}
	if err := user.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, entry); err != nil {
		return err
	}
	preferences := &consolev1alpha1.ConsoleClusterPreferences{}
	err := user.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, preferences)
	switch {
	case apierrors.IsNotFound(err):
		preferences = &consolev1alpha1.ConsoleClusterPreferences{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: consolev1alpha1.ConsoleClusterPreferencesSpec{
				ClusterRef: consolev1alpha1.ConnectionReference{Name: name, ConnectionUID: entry.Spec.ConnectionUID},
				Enabled:    &enabled,
			},
		}
		return user.Create(ctx, preferences)
	case err != nil:
		return err
	case preferences.Spec.ClusterRef.ConnectionUID != entry.Spec.ConnectionUID:
		return fmt.Errorf("the preferences named %s belong to another connection", name)
	}
	preferences.Spec.Enabled = &enabled
	return user.Update(ctx, preferences)
}

// QuarantineConnection fences the connection, as a person allowed to delete
// it.
func (s *ConnectionService) QuarantineConnection(ctx context.Context, request *consolev1.QuarantineConnectionRequest) (*consolev1.QuarantineConnectionResponse, error) {
	user, principal, err := actor(ctx, s.factory)
	if err != nil {
		return nil, err
	}
	key := client.ObjectKey{Namespace: s.self.Namespace, Name: request.GetClusterName()}
	uid := s.connectionUID(ctx, key)
	generation, err := agentlink.Quarantine(ctx, user, s.housekeeping, key, request.GetReason(), principal.AccountID)
	s.record(ctx, principal, "quarantine-connection", request.GetClusterName(), uid, err)
	if err != nil {
		return nil, revocationError(err)
	}
	if s.Ended != nil {
		s.Ended(uid)
	}
	return &consolev1.QuarantineConnectionResponse{Generation: generation}, nil
}

// RemoveConnection revokes and removes the connection, as a person allowed
// to delete it.
func (s *ConnectionService) RemoveConnection(ctx context.Context, request *consolev1.RemoveConnectionRequest) (*consolev1.RemoveConnectionResponse, error) {
	user, principal, err := actor(ctx, s.factory)
	if err != nil {
		return nil, err
	}
	key := client.ObjectKey{Namespace: s.self.Namespace, Name: request.GetClusterName()}
	uid := s.connectionUID(ctx, key)
	removal, err := agentlink.Remove(ctx, user, s.housekeeping, key, request.GetReason(), principal.AccountID)
	s.record(ctx, principal, "remove-connection", request.GetClusterName(), uid, err)
	if err != nil {
		return nil, revocationError(err)
	}
	if s.Ended != nil {
		s.Ended(removal.ConnectionUID)
	}
	return &consolev1.RemoveConnectionResponse{ConnectionUid: removal.ConnectionUID, CleanupPending: true, CleanupSteps: removal.Cleanup}, nil
}

// IssueChannelCredential gives the connection a new credential, as a person
// allowed to delete it.
func (s *ConnectionService) IssueChannelCredential(ctx context.Context, request *consolev1.IssueChannelCredentialRequest) (*consolev1.IssueChannelCredentialResponse, error) {
	user, principal, err := actor(ctx, s.factory)
	if err != nil {
		return nil, err
	}
	key := client.ObjectKey{Namespace: s.self.Namespace, Name: request.GetClusterName()}
	uid := s.connectionUID(ctx, key)
	now := s.now()
	credential, err := agentlink.IssueAs(ctx, user, s.housekeeping, key, now, s.Validity)
	s.record(ctx, principal, "issue-channel-credential", request.GetClusterName(), uid, err)
	if err != nil {
		return nil, revocationError(err)
	}
	entry := &consolev1alpha1.ConsoleCluster{}
	if err := s.housekeeping.Get(ctx, key, entry); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, "the console could not read the connection back").WithCause(err)
	}
	return &consolev1.IssueChannelCredentialResponse{
		Credential: credential, Generation: entry.Status.Channel.Generation, NotAfter: timestamppb.New(now.Add(s.Validity)),
	}, nil
}

// connectionUID is the entry's connection UID, for the audit, or empty.
func (s *ConnectionService) connectionUID(ctx context.Context, key client.ObjectKey) string {
	entry := &consolev1alpha1.ConsoleCluster{}
	if err := s.housekeeping.Get(ctx, key, entry); err != nil {
		return ""
	}
	return entry.Spec.ConnectionUID
}

// record audits one change to a connection.
func (s *ConnectionService) record(ctx context.Context, principal kube.Principal, action, name, uid string, err error) {
	event := audit.Event{
		Action: action, Context: principal.Context, AccountID: principal.AccountID,
		Namespace: s.self.Namespace, Kind: "ConsoleCluster", Name: name, UID: uid, Outcome: audit.Admitted,
	}
	if err != nil {
		event.Outcome = audit.Refused
	}
	s.audit.Record(ctx, event)
}

// revocationError is what the person is told.
func revocationError(err error) error {
	switch {
	case errors.Is(err, agentlink.ErrNotAllowed):
		return connect.NewError(connect.CodePermissionDenied, err.Error())
	case errors.Is(err, agentlink.ErrRemoved):
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	case errors.Is(err, agentlink.ErrRotationInProgress):
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	case apierrors.IsNotFound(err):
		return connect.NewError(connect.CodeNotFound, "no connection with that name is visible to you").WithCause(err)
	default:
		return enrollmentError(err)
	}
}

// ListConnections lists the connections the person may get, read as the
// person, with what the console's own identity last observed of each.
func (s *ConnectionService) ListConnections(ctx context.Context, _ *consolev1.ListConnectionsRequest) (*consolev1.ListConnectionsResponse, error) {
	user, _, err := actor(ctx, s.factory)
	if err != nil {
		return nil, err
	}
	entries, err := registry.Visible(ctx, s.housekeeping, user, s.self.Namespace)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, "the console could not read its registry").WithCause(err)
	}
	preferences := &consolev1alpha1.ConsoleClusterPreferencesList{}
	if err := s.housekeeping.List(ctx, preferences, client.InNamespace(s.self.Namespace)); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, "the console could not read the connections' preferences").WithCause(err)
	}
	now := s.now()
	response := &consolev1.ListConnectionsResponse{ThisCluster: s.ThisCluster}
	for index := range entries {
		connection, err := s.describe(ctx, &entries[index], preferences.Items, now)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, "the console could not read its revocations").WithCause(err)
		}
		response.Connections = append(response.Connections, connection)
	}
	response.Manage = may(ctx, user, s.self.Namespace, "create", "consoleclusterenrollments")
	return response, nil
}

// describe is one entry as the person sees it.
func (s *ConnectionService) describe(ctx context.Context, entry *consolev1alpha1.ConsoleCluster,
	preferences []consolev1alpha1.ConsoleClusterPreferences, now time.Time,
) (*consolev1.Connection, error) {
	connection := &consolev1.Connection{
		Name: entry.Name, ConnectionUid: entry.Spec.ConnectionUID, Namespaces: entry.Spec.Namespaces,
		Gitops: entry.Spec.ConfigurationOwner == consolev1alpha1.OwnerGitOps, Enabled: true,
	}
	for _, item := range preferences {
		if item.Spec.ClusterRef.ConnectionUID != entry.Spec.ConnectionUID {
			continue
		}
		connection.DisplayName = item.Spec.DisplayName
		connection.Enabled = item.Spec.Enabled == nil || *item.Spec.Enabled
	}
	if entry.Status.LastObservedAt != nil {
		connection.LastObservedAt = timestamppb.New(entry.Status.LastObservedAt.Time)
	}
	if entry.Spec.Profile == consolev1alpha1.ProfileCoLocated {
		connection.Profile, connection.Channel = consolev1.ConnectionProfile_CONNECTION_PROFILE_CO_LOCATED, consolev1.ChannelState_CHANNEL_STATE_IN_CLUSTER
		return connection, nil
	}
	connection.Profile = consolev1.ConnectionProfile_CONNECTION_PROFILE_AGENT
	if entry.Spec.Agent != nil {
		connection.TargetServer = entry.Spec.Agent.TargetServer
	}
	fence, err := agentlink.FenceOf(ctx, s.housekeeping, s.self.Namespace, entry.Spec.ConnectionUID)
	if err != nil {
		return nil, err
	}
	channel := entry.Status.Channel
	if channel != nil {
		connection.Generation = channel.Generation
		if inUse := agentlink.InUse(entry); inUse != nil {
			connection.CredentialExpiresAt = timestamppb.New(inUse.NotAfter.Time)
			connection.RotationDue = !now.Before(inUse.NotAfter.Add(-agentlink.ExpiryWarning))
		}
	}
	switch {
	case channel != nil && fence.Fences(channel.Generation), fence.Removed:
		connection.Channel = consolev1.ChannelState_CHANNEL_STATE_QUARANTINED
	case s.Connected != nil && s.Connected(entry.Spec.ConnectionUID):
		connection.Channel = consolev1.ChannelState_CHANNEL_STATE_CONNECTED
	case entry.Status.LastObservedAt != nil:
		connection.Channel = consolev1.ChannelState_CHANNEL_STATE_DISCONNECTED
	default:
		connection.Channel = consolev1.ChannelState_CHANNEL_STATE_NEVER_CONNECTED
	}
	return connection, nil
}

// may asks the API server whether the person may do verb on resource of the
// registry. An error reads as no.
func may(ctx context.Context, user client.Client, namespace, verb, resource string) bool {
	review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Group: consolev1alpha1.GroupVersion.Group, Resource: resource, Verb: verb, Namespace: namespace,
		},
	}}
	return user.Create(ctx, review) == nil && review.Status.Allowed
}
