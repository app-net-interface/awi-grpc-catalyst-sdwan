package networkingv2

import (
	"context"
	"crypto/sha256"
	"testing"

	"awi-grpc-catalyst-sdwan/pkg/db"

	pb "github.com/app-net-interface/awi-grpc/pb/networking/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type linkStateFixture struct {
	connections  map[string]db.ConnectionRequest
	dependencies map[string]bool
}

func (f *linkStateFixture) ReadV2LinkState(ids []string) (map[string]db.ConnectionRequest, map[string]bool, error) {
	connections := make(map[string]db.ConnectionRequest, len(ids))
	for _, id := range ids {
		if row, ok := f.connections[id]; ok {
			connections[id] = row
		}
	}
	return connections, f.dependencies, nil
}

func TestExistingLinkAssessmentChecksCurrentLegacyState(t *testing.T) {
	state := &linkStateFixture{connections: make(map[string]db.ConnectionRequest), dependencies: make(map[string]bool)}
	binding := linkBinding{ID: "frontend-backend", ConnectionID: "101:102", ProjectID: "example", SourceVPCID: "101", DestinationVPCID: "102"}
	digest := sha256.Sum256([]byte("workspace-test-token"))
	check := func(context.Context, pb.PlanKind, *pb.PlannedLink, *pb.AccessPolicyRevision, *disconnectEvidence) (string, error) {
		return "", nil
	}
	b := &backend{directAWI: true, linkState: state, checkCloud: check, workspaces: map[string]workspace{
		"first": {digest: digest[:], Links: []linkBinding{binding}},
	}}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer workspace-test-token"))
	plan := &pb.Plan{
		Kind:  pb.PlanKind_PLAN_KIND_DISCONNECT,
		Links: []*pb.PlannedLink{{Link: &pb.NetworkLink{Id: binding.ID, ConnectionId: binding.ConnectionID}}},
	}
	assess := func() string {
		t.Helper()
		result, err := b.Assess(ctx, "first", plan)
		require.NoError(t, err)
		require.Len(t, result, 1)
		require.Equal(t, result[0].Reason == "", result[0].Supported)
		return result[0].Reason
	}
	row := db.ConnectionRequest{
		ID: binding.ConnectionID, Status: db.StatePending,
		Source:      db.ConnectionRequestSource{ID: "101", Provider: "GCP", Type: db.ConnectionTypeVPC, Region: "global"},
		Destination: db.ConnectionRequestDestination{ID: "102", Provider: "GCP", Type: db.ConnectionTypeVPC, Region: "global"},
	}
	state.connections[row.ID] = row
	require.Contains(t, assess(), "running")
	row.Status = db.StateRunning
	state.connections[row.ID] = row
	require.Empty(t, assess())
	reverse := db.ConnectionRequest{ID: "102:101"}
	state.connections[reverse.ID] = reverse
	require.Contains(t, assess(), "reverse")
	delete(state.connections, reverse.ID)

	state.dependencies["all"] = true
	require.Contains(t, assess(), "application dependencies")
	delete(state.dependencies, "all")
	require.Empty(t, assess())
	delete(state.connections, row.ID)
	require.Contains(t, assess(), "running")
}

func TestWorkspaceAuthorization(t *testing.T) {
	digest := sha256.Sum256([]byte("workspace-test-token"))
	b := &backend{workspaces: map[string]workspace{"first": {digest: digest[:]}}}
	ctx := context.Background()
	_, err := b.Snapshot(ctx, "first")
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", "Bearer workspace-test-token"))
	_, err = b.authorize(ctx, "first")
	require.NoError(t, err)
	_, err = b.Snapshot(ctx, "other")
	require.Equal(t, codes.PermissionDenied, status.Code(err))
}

func TestAWSDomainNormalizesInfraGuardCIDRs(t *testing.T) {
	cidrs, err := domainCIDRs(nil, "10.10.0.0/16", "2600:1f00:10::/56,2600:1f00:10:101::/56,2600:1f00:10::/56,")
	require.NoError(t, err)
	require.Equal(t, []string{"10.10.0.0/16", "2600:1f00:10:100::/56", "2600:1f00:10::/56"}, cidrs)

	_, err = domainCIDRs(nil, "", "2600:1f00:10::/56,invalid,")
	require.Error(t, err)
}

func TestPeeringAssessment(t *testing.T) {
	domain := func(project, cidr string) *pb.NetworkDomain {
		return &pb.NetworkDomain{
			Identity: &pb.DomainIdentity{Authority: &pb.Authority{Scope: &pb.Authority_Gcp{Gcp: &pb.Authority_GcpProject{ProjectId: project}}}},
			Cidrs:    []string{cidr},
		}
	}
	b := &backend{directAWI: true}
	link := &pb.PlannedLink{
		Source: domain("alpha", "10.0.0.0/24"), Destination: domain("alpha", "10.0.1.0/24"),
		Link: &pb.NetworkLink{Direction: pb.RoutingDirection_ROUTING_DIRECTION_BIDIRECTIONAL},
	}
	require.Empty(t, b.assessLink(pb.PlanKind_PLAN_KIND_NETWORK_CONNECTION, link))
	link.Destination = domain("alpha", "10.0.0.128/25")
	require.Contains(t, b.assessLink(pb.PlanKind_PLAN_KIND_NETWORK_CONNECTION, link), "overlap")
	link.Destination = domain("beta", "10.0.1.0/24")
	require.Contains(t, b.assessLink(pb.PlanKind_PLAN_KIND_NETWORK_CONNECTION, link), "within one project")
	link.Destination = domain("alpha", "10.0.1.0/24")
	require.NotEmpty(t, b.assessLink(pb.PlanKind_PLAN_KIND_DISCONNECT, link))
	b.directAWI = false
	require.NotEmpty(t, b.assessLink(pb.PlanKind_PLAN_KIND_NETWORK_CONNECTION, link))
}
