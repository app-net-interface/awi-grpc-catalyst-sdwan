// Package networkingv2 connects AWI's read-only planning service to live
// Infra Guard inventory without changing the v1 controller's provider SDK.
package networkingv2

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sort"
	"strings"
	"time"

	"awi-grpc-catalyst-sdwan/pkg/db"

	planner "github.com/app-net-interface/awi-grpc/networking/v2"
	pb "github.com/app-net-interface/awi-grpc/pb/networking/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type config struct {
	InfraGuardAddress string               `json:"infra_guard_address"`
	Workspaces        map[string]workspace `json:"workspaces"`
}

type workspace struct {
	TokenSHA256    string            `json:"token_sha256"`
	Authorities    []authority       `json:"authorities"`
	Links          []linkBinding     `json:"links"`
	AccessPolicies []json.RawMessage `json:"access_policies"`
	digest         []byte
	policies       []*pb.AccessPolicyRevision
}

type authority struct {
	Provider  string `json:"provider"`
	AccountID string `json:"account_id"`
	Partition string `json:"partition"`
	Region    string `json:"region"`
	TenantID  string `json:"tenant_id,omitempty"`
}

type backend struct {
	inventory  *infraClient
	linkState  linkStateReader
	checkCloud cloudCheck
	workspaces map[string]workspace
	directAWI  bool
}

type linkStateReader interface {
	ReadV2LinkState([]string) (map[string]db.ConnectionRequest, map[string]bool, error)
}

// Register mounts v2 on the supplied controller listener. The configuration
// is read from the controller's mounted Secret.
func Register(ctx context.Context, registrar grpc.ServiceRegistrar, path string, directAWI bool, links linkStateReader) (func() error, error) {
	settings, err := readConfig(path)
	if err != nil {
		return nil, err
	}
	connection, err := grpc.DialContext(ctx, settings.InfraGuardAddress, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	inventory := &infraClient{connection: connection}
	cloud := &gcpInspector{inventory: inventory}
	b := &backend{inventory: inventory, linkState: links, checkCloud: cloud.check, workspaces: settings.Workspaces, directAWI: directAWI}
	if err := planner.Register(registrar, b); err != nil {
		connection.Close()
		return nil, err
	}

	return connection.Close, nil
}

func readConfig(path string) (*config, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	settings := &config{}
	if err := decoder.Decode(settings); err != nil {
		return nil, fmt.Errorf("invalid networking v2 configuration: %w", err)
	}
	var extra json.RawMessage
	if !errors.Is(decoder.Decode(&extra), io.EOF) {
		return nil, errors.New("networking v2 configuration requires one JSON object")
	}
	if !identifier(settings.InfraGuardAddress) || len(settings.Workspaces) == 0 {
		return nil, errors.New("networking v2 requires infra_guard_address and workspaces")
	}
	enrolled := make(map[string]bool)
	for id, entry := range settings.Workspaces {
		digest, err := hex.DecodeString(entry.TokenSHA256)
		if err != nil || len(digest) != sha256.Size || !identifier(id) || len(entry.Authorities) == 0 {
			return nil, errors.New("each v2 workspace requires an ID, a SHA-256 token digest, and an authority")
		}
		entry.digest = digest
		seen := make(map[authority]bool, len(entry.Authorities))
		for _, scope := range entry.Authorities {
			if !scope.valid() || seen[scope] {
				return nil, fmt.Errorf("workspace %q has an invalid or duplicate authority", id)
			}
			seen[scope] = true
		}
		linkIDs := make(map[string]bool)
		for _, link := range entry.Links {
			if !link.valid() || !seen[gcpScope(link.ProjectID)] || linkIDs[link.ID] || enrolled[link.ConnectionID] {
				return nil, fmt.Errorf("workspace %q has an invalid or duplicate link binding", id)
			}
			linkIDs[link.ID] = true
			enrolled[link.ConnectionID] = true
		}
		policyRefs := make(map[struct {
			id       string
			revision uint64
		}]bool)
		for _, raw := range entry.AccessPolicies {
			policy := &pb.AccessPolicyRevision{}
			if err := protojson.Unmarshal(raw, policy); err != nil {
				return nil, fmt.Errorf("workspace %q has an invalid access policy", id)
			}
			ref := struct {
				id       string
				revision uint64
			}{policy.GetRef().GetPolicyId(), policy.GetRef().GetRevision()}
			if !identifier(ref.id) || ref.revision == 0 || policyRefs[ref] {
				return nil, fmt.Errorf("workspace %q has an invalid or duplicate access policy revision", id)
			}
			policyRefs[ref] = true
			entry.policies = append(entry.policies, policy)
		}
		settings.Workspaces[id] = entry
	}
	return settings, nil
}

func identifier(value string) bool {
	return value != "" && strings.TrimSpace(value) == value
}

func (scope authority) valid() bool {
	if !identifier(scope.AccountID) {
		return false
	}
	switch scope.Provider {
	case "aws":
		return scope.TenantID == "" && identifier(scope.Partition) && identifier(scope.Region) && scope.Region != "global" && scope.Region != "all"
	case "gcp":
		return scope.TenantID == "" && scope.Partition == "" && scope.Region == "global"
	case "azure":
		return identifier(scope.TenantID) && scope.Partition == "" && identifier(scope.Region) &&
			scope.Region != "global" && scope.Region != "all" &&
			strings.ToLower(scope.TenantID) == scope.TenantID && strings.ToLower(scope.AccountID) == scope.AccountID &&
			strings.ToLower(scope.Region) == scope.Region
	default:
		return false
	}
}

func (b *backend) authorize(ctx context.Context, workspaceID string) (workspace, error) {
	values := metadata.ValueFromIncomingContext(ctx, "authorization")
	if len(values) != 1 {
		return workspace{}, status.Error(codes.Unauthenticated, "a workspace bearer token is required")
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || !identifier(token) {
		return workspace{}, status.Error(codes.Unauthenticated, "a workspace bearer token is required")
	}
	digest := sha256.Sum256([]byte(token))
	entry, ok := b.workspaces[workspaceID]
	if !ok || subtle.ConstantTimeCompare(digest[:], entry.digest) != 1 {
		return workspace{}, status.Error(codes.PermissionDenied, "workspace is not authorized")
	}
	return entry, nil
}

func (b *backend) Snapshot(ctx context.Context, workspaceID string) (*planner.Snapshot, error) {
	entry, err := b.authorize(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	snapshot := &planner.Snapshot{AccessPolicies: entry.policies}
	subnetRows := make(map[authority]protoreflect.List)
	for _, scope := range entry.Authorities {
		networks, err := b.inventory.list(ctx, "ListVPC", scope, "")
		if err != nil {
			return nil, err
		}
		var subnetCIDRs map[string][]string
		if scope.Provider == "gcp" && networks.Len() > 0 {
			subnets, err := b.inventory.list(ctx, "ListSubnets", scope, "")
			if err != nil {
				return nil, err
			}
			subnetRows[scope] = subnets
			subnetCIDRs = projectSubnetCIDRs(subnets, scope)
		}
		for i := 0; i < networks.Len(); i++ {
			row := networks.Get(i).Message()
			// Treat upstream filters as a performance optimization. Check scope
			// on every row before making it visible to the workspace.
			if !inAuthority(row, scope) || stringField(row, "region") != scope.Region {
				continue
			}
			domain, err := toDomain(row, scope, subnetCIDRs[stringField(row, "id")])
			if err != nil {
				return nil, status.Error(codes.FailedPrecondition, "Infra Guard returned invalid domain inventory")
			}
			snapshot.Domains = append(snapshot.Domains, domain)
		}
	}
	sort.Slice(snapshot.Domains, func(i, j int) bool { return snapshot.Domains[i].Id < snapshot.Domains[j].Id })
	if b.directAWI && len(entry.Links) > 0 {
		if err := b.addLinkInventory(ctx, entry.Links, snapshot, subnetRows); err != nil {
			return nil, err
		}
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	checksum := sha256.Sum256(data)
	snapshot.Revision = hex.EncodeToString(checksum[:])
	return snapshot, nil
}

func projectSubnetCIDRs(subnets protoreflect.List, scope authority) map[string][]string {
	byNetwork := make(map[string][]string)
	for i := 0; i < subnets.Len(); i++ {
		row := subnets.Get(i).Message()
		if inAuthority(row, scope) {
			if prefix := stringField(row, "cidr_block"); prefix != "" {
				id := stringField(row, "vpc_id")
				byNetwork[id] = append(byNetwork[id], prefix)
			}
		}
	}
	return byNetwork
}

func inAuthority(row protoreflect.Message, scope authority) bool {
	account := stringField(row, "account_id")
	if scope.Provider == "azure" {
		account = strings.ToLower(account)
	}
	return strings.EqualFold(stringField(row, "provider"), scope.Provider) && account == scope.AccountID
}

func domainIdentity(scope authority, nativeID string) *pb.DomainIdentity {
	identity := &pb.DomainIdentity{Kind: pb.DomainKind_DOMAIN_KIND_VPC, NativeId: nativeID}
	switch scope.Provider {
	case "aws":
		identity.Authority = &pb.Authority{Scope: &pb.Authority_Aws{Aws: &pb.Authority_AwsAccount{Partition: scope.Partition, AccountId: scope.AccountID}}}
		identity.Location = &pb.DomainIdentity_Region{Region: scope.Region}
	case "gcp":
		identity.Authority = &pb.Authority{Scope: &pb.Authority_Gcp{Gcp: &pb.Authority_GcpProject{ProjectId: scope.AccountID}}}
		identity.Location = &pb.DomainIdentity_Global_{Global: &pb.DomainIdentity_Global{}}
	case "azure":
		identity.Authority = &pb.Authority{Scope: &pb.Authority_Azure{Azure: &pb.Authority_AzureSubscription{TenantId: scope.TenantID, SubscriptionId: scope.AccountID}}}
		identity.Kind = pb.DomainKind_DOMAIN_KIND_VNET
		identity.NativeId = strings.ToLower(nativeID)
		identity.Location = &pb.DomainIdentity_Region{Region: scope.Region}
	}
	return identity
}

func toDomain(row protoreflect.Message, scope authority, subnetCIDRs []string) (*pb.NetworkDomain, error) {
	identity := domainIdentity(scope, stringField(row, "id"))
	if scope.Provider == "azure" && !strings.HasPrefix(identity.NativeId, "/subscriptions/"+scope.AccountID+"/") {
		return nil, fmt.Errorf("Azure VNet inventory returned an ID outside the enrolled subscription")
	}
	id, err := planner.DomainID(identity)
	if err != nil {
		return nil, err
	}
	domain := &pb.NetworkDomain{Id: id, Identity: identity, DisplayName: stringField(row, "name"), Labels: labelFields(row)}
	domain.Cidrs, err = domainCIDRs(subnetCIDRs, stringField(row, "ipv4_cidr"), stringField(row, "ipv6_cidr"))
	if err != nil {
		return nil, err
	}
	return domain, nil
}

func domainCIDRs(subnetCIDRs []string, ipv4, ipv6 string) ([]string, error) {
	cidrs := append([]string(nil), subnetCIDRs...)
	// Infra Guard encodes multiple ranges in comma-separated CIDR fields.
	cidrs = append(cidrs, strings.Split(ipv4, ",")...)
	cidrs = append(cidrs, strings.Split(ipv6, ",")...)
	var normalized []string
	seen := make(map[netip.Prefix]bool)
	for _, cidr := range cidrs {
		if cidr == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return nil, err
		}
		prefix = prefix.Masked()
		if !seen[prefix] {
			seen[prefix] = true
			normalized = append(normalized, prefix.String())
		}
	}
	sort.Strings(normalized)
	return normalized, nil
}

func (b *backend) Assess(ctx context.Context, workspaceID string, plan *pb.Plan) ([]planner.LinkAssessment, error) {
	entry, err := b.authorize(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	var connections map[string]db.ConnectionRequest
	var dependencies map[string]bool
	existing := plan.GetKind() == pb.PlanKind_PLAN_KIND_APPLICATION_CONNECTION || plan.GetKind() == pb.PlanKind_PLAN_KIND_DISCONNECT
	if b.directAWI && existing {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		connections, dependencies, err = b.linkState.ReadV2LinkState(connectionIDs(entry.Links))
		if err != nil {
			return nil, status.Error(codes.Unavailable, "controller link inventory is unavailable")
		}
	}
	assessments := make([]planner.LinkAssessment, len(plan.GetLinks()))
	var firstBlock *disconnectEvidence
	blocked := false
	for i, link := range plan.GetLinks() {
		var reason string
		evidence := disconnectEvidence{LinkID: link.GetLink().GetId()}
		switch {
		case b.directAWI && existing:
			reason = existingLinkBlocker(entry, link, connections, dependencies)
			if reason == "" && plan.GetKind() == pb.PlanKind_PLAN_KIND_APPLICATION_CONNECTION {
				reason = applicationPolicyBlocker(plan.GetAccessPolicy())
			}
			if reason == "" {
				reason, err = b.checkCloud(ctx, plan.GetKind(), link, plan.GetAccessPolicy(), &evidence)
				if err != nil {
					return nil, err
				}
			}
		default:
			reason = b.assessLink(plan.GetKind(), link)
		}
		if !blocked && reason != "" {
			blocked = true
			if len(evidence.Rules) > 0 {
				firstBlock = &evidence
			}
		}
		assessments[i] = planner.LinkAssessment{Supported: reason == "", Reason: reason, SLOResult: pb.SloResult_SLO_RESULT_UNVERIFIED}
	}
	if firstBlock != nil {
		firstBlock.send(ctx)
	}
	return assessments, nil
}

func (b *backend) assessLink(kind pb.PlanKind, link *pb.PlannedLink) string {
	if !b.directAWI || kind != pb.PlanKind_PLAN_KIND_NETWORK_CONNECTION {
		return "the live controller can assess direct AWI network plans only"
	}
	sourceProject := link.GetSource().GetIdentity().GetAuthority().GetGcp().GetProjectId()
	destinationProject := link.GetDestination().GetIdentity().GetAuthority().GetGcp().GetProjectId()
	if sourceProject == "" || sourceProject != destinationProject || link.GetLink().GetDirection() != pb.RoutingDirection_ROUTING_DIRECTION_BIDIRECTIONAL {
		return "the live planner supports bidirectional GCP peering within one project"
	}
	sourceCIDRs, destinationCIDRs := link.GetSource().GetCidrs(), link.GetDestination().GetCidrs()
	if len(sourceCIDRs) == 0 || len(destinationCIDRs) == 0 {
		return "both networks need CIDR inventory for the overlap check"
	}
	for _, source := range sourceCIDRs {
		left, err := netip.ParsePrefix(source)
		if err != nil {
			return "network CIDR inventory is invalid"
		}
		for _, destination := range destinationCIDRs {
			right, err := netip.ParsePrefix(destination)
			if err != nil {
				return "network CIDR inventory is invalid"
			}
			if left.Overlaps(right) {
				return "network CIDRs overlap"
			}
		}
	}
	return ""
}
