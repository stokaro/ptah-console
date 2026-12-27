package hosted

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/stokaro/ptah-console/internal/audit"
	"github.com/stokaro/ptah-console/internal/auth/accounts"
	"github.com/stokaro/ptah-console/internal/auth/session"
	"github.com/stokaro/ptah-console/internal/gen/ptah/console/v1/consolev1connect"
	"github.com/stokaro/ptah-console/internal/kube"
	"github.com/stokaro/ptah-console/internal/route"
)

const methodPrefix = "/ptah.console.v1."

type policyKey struct {
	account    string
	connection string
	procedure  string
}

type orgPolicy struct {
	allowed map[policyKey]bool
	home    string
	audit   *audit.Logger
}

func compilePolicy(config *accounts.Config, log *audit.Logger) (*orgPolicy, error) {
	if config.Policy == nil {
		return nil, nil
	}
	policy := &orgPolicy{allowed: make(map[policyKey]bool), audit: log}
	if config.Registry != nil {
		policy.home = config.Registry.ConnectionUID
	}
	for _, rule := range config.Policy.Rules {
		connection := policy.normalize(rule.Connection)
		for _, method := range rule.Methods {
			procedure := methodPrefix + method
			if !policyProcedure(procedure) || (!route.Routed(procedure) && connection != kube.HostedConnection) {
				return nil, fmt.Errorf("policy: %q is not an allowed method for connection %q", method, rule.Connection)
			}
			for _, account := range rule.Accounts {
				policy.allowed[policyKey{account, connection, procedure}] = true
			}
		}
	}
	return policy, nil
}

func policyProcedure(procedure string) bool {
	if route.Routed(procedure) {
		return true
	}
	switch procedure {
	case consolev1connect.ConnectionServiceCreateEnrollmentProcedure,
		consolev1connect.ConnectionServiceListEnrollmentsProcedure,
		consolev1connect.ConnectionServiceActivateEnrollmentProcedure,
		consolev1connect.ConnectionServiceSetConnectionEnabledProcedure,
		consolev1connect.ConnectionServiceQuarantineConnectionProcedure,
		consolev1connect.ConnectionServiceRemoveConnectionProcedure,
		consolev1connect.ConnectionServiceIssueChannelCredentialProcedure,
		consolev1connect.ConnectionServiceListConnectionsProcedure:
		return true
	}
	return false
}

func (p *orgPolicy) normalize(uid string) string {
	if uid == "" || uid == p.home {
		return kube.HostedConnection
	}
	return uid
}

func (p *orgPolicy) intercept(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		current, authenticated := session.FromContext(ctx)
		if !authenticated || strings.HasPrefix(spec.Procedure, methodPrefix+"SessionService/") {
			return next(ctx, spec, stream)
		}
		connection := kube.HostedConnection
		if route.Routed(spec.Procedure) {
			info, _ := connect.CallInfoForServerContext(ctx)
			connection = p.normalize(info.RequestHeader().Get(route.Header))
		}
		account := current.Principal().AccountID
		if p.allowed[policyKey{account, connection, spec.Procedure}] {
			return next(ctx, spec, stream)
		}
		p.audit.Record(ctx, audit.Event{
			Action: strings.TrimPrefix(spec.Procedure, methodPrefix), Outcome: audit.Refused,
			AccountID: account, Context: connection, Reason: "organization policy refused the operation",
		})
		return connect.NewError(connect.CodePermissionDenied, "the organization policy does not allow this operation")
	}
}
