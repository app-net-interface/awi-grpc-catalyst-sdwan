package networkingv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"awi-grpc-catalyst-sdwan/pkg/db"

	planner "github.com/app-net-interface/awi-grpc/networking/v2"
	pb "github.com/app-net-interface/awi-grpc/pb/networking/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// A binding is an operator's authority and ownership assertion. A v1 row alone
// only identifies native endpoints and cannot establish workspace ownership.
type linkBinding struct {
	ID               string `json:"id"`
	ConnectionID     string `json:"connection_id"`
	ProjectID        string `json:"project_id"`
	SourceVPCID      string `json:"source_vpc_id"`
	DestinationVPCID string `json:"destination_vpc_id"`
}

func (link linkBinding) valid() bool {
	return identifier(link.ID) && identifier(link.SourceVPCID) && identifier(link.DestinationVPCID) &&
		!strings.Contains(link.SourceVPCID, ":") && !strings.Contains(link.DestinationVPCID, ":") &&
		link.SourceVPCID != link.DestinationVPCID && link.ConnectionID == link.SourceVPCID+":"+link.DestinationVPCID
}

func gcpScope(projectID string) authority {
	return authority{Provider: "gcp", AccountID: projectID, Region: "global"}
}

func (link linkBinding) matches(row db.ConnectionRequest) bool {
	return row.ID == link.ConnectionID && row.Status == db.StateRunning &&
		row.Source.Type == db.ConnectionTypeVPC && row.Destination.Type == db.ConnectionTypeVPC &&
		strings.EqualFold(row.Source.Provider, "gcp") && strings.EqualFold(row.Destination.Provider, "gcp") &&
		row.Source.Region == "global" && row.Destination.Region == "global" &&
		row.Source.ID == link.SourceVPCID && row.Destination.ID == link.DestinationVPCID
}

func (link linkBinding) reverseID() string {
	return link.DestinationVPCID + ":" + link.SourceVPCID
}

func connectionIDs(bindings []linkBinding) []string {
	ids := make([]string, 0, len(bindings)*2)
	for _, link := range bindings {
		ids = append(ids, link.ConnectionID, link.reverseID())
	}
	return ids
}

func (b *backend) addLinkInventory(ctx context.Context, bindings []linkBinding, snapshot *planner.Snapshot, subnets map[authority]protoreflect.List) error {
	connections, _, err := b.linkState.ReadV2LinkState(connectionIDs(bindings))
	if err != nil {
		return status.Error(codes.Unavailable, "controller link inventory is unavailable")
	}
	domains := make(map[string]*pb.NetworkDomain, len(snapshot.Domains))
	for _, domain := range snapshot.Domains {
		domains[domain.Id] = domain
	}
	loaded := make(map[string]bool)
	for _, binding := range bindings {
		if !binding.matches(connections[binding.ConnectionID]) {
			continue
		}
		scope := gcpScope(binding.ProjectID)
		sourceID, _ := planner.DomainID(domainIdentity(scope, binding.SourceVPCID))
		destinationID, _ := planner.DomainID(domainIdentity(scope, binding.DestinationVPCID))
		if domains[sourceID] == nil || domains[destinationID] == nil {
			continue
		}
		snapshot.Links = append(snapshot.Links, &pb.NetworkLink{
			Id: binding.ID, ConnectionId: binding.ConnectionID, SourceDomainId: sourceID, DestinationDomainId: destinationID,
			Direction: pb.RoutingDirection_ROUTING_DIRECTION_BIDIRECTIONAL,
		})
		for _, id := range []string{sourceID, destinationID} {
			if loaded[id] {
				continue
			}
			workloads, err := b.readWorkloads(ctx, scope, domains[id], subnets[scope])
			if err != nil {
				return err
			}
			snapshot.Workloads = append(snapshot.Workloads, workloads...)
			loaded[id] = true
		}
	}
	sort.Slice(snapshot.Links, func(i, j int) bool { return snapshot.Links[i].Id < snapshot.Links[j].Id })
	sort.Slice(snapshot.Workloads, func(i, j int) bool { return snapshot.Workloads[i].Id < snapshot.Workloads[j].Id })
	return nil
}

func (b *backend) readWorkloads(ctx context.Context, scope authority, domain *pb.NetworkDomain, subnets protoreflect.List) ([]*pb.Workload, error) {
	vpcID := domain.GetIdentity().GetNativeId()
	instances, err := b.inventory.list(ctx, "ListInstances", scope, vpcID)
	if err != nil {
		return nil, err
	}
	var workloads []*pb.Workload
	seen := make(map[string]bool)
	for _, rows := range []struct {
		list     protoreflect.List
		vpcField protoreflect.Name
		kind     pb.WorkloadKind
	}{
		{instances, "vpcId", pb.WorkloadKind_WORKLOAD_KIND_VM},
		{subnets, "vpc_id", pb.WorkloadKind_WORKLOAD_KIND_SUBNET},
	} {
		for i := 0; i < rows.list.Len(); i++ {
			row := rows.list.Get(i).Message()
			if !inAuthority(row, scope) || stringField(row, rows.vpcField) != vpcID {
				continue
			}
			nativeID := stringField(row, "id")
			if !identifier(nativeID) {
				return nil, status.Error(codes.FailedPrecondition, "Infra Guard returned a workload without an ID")
			}
			id := workloadID(domain.Id, rows.kind, nativeID)
			if seen[id] {
				return nil, status.Error(codes.FailedPrecondition, "Infra Guard returned duplicate workloads")
			}
			seen[id] = true
			workloads = append(workloads, &pb.Workload{
				Id: id, DomainId: domain.Id, Kind: rows.kind, Name: stringField(row, "name"), Labels: labelFields(row),
			})
		}
	}
	return workloads, nil
}

func workloadID(domainID string, kind pb.WorkloadKind, nativeID string) string {
	parts, _ := json.Marshal([]string{domainID, kind.String(), nativeID})
	checksum := sha256.Sum256(parts)
	return "wl_" + hex.EncodeToString(checksum[:])
}

type instanceRef struct {
	id   string
	name string
	zone string
}

func (c *infraClient) instanceRefs(ctx context.Context, scope authority, domain *pb.NetworkDomain) (map[string]instanceRef, error) {
	vpcID := domain.GetIdentity().GetNativeId()
	rows, err := c.list(ctx, "ListInstances", scope, vpcID)
	if err != nil {
		return nil, err
	}
	result := make(map[string]instanceRef)
	for i := 0; i < rows.Len(); i++ {
		row := rows.Get(i).Message()
		if !inAuthority(row, scope) || stringField(row, "vpcId") != vpcID {
			continue
		}
		nativeID := stringField(row, "id")
		id := workloadID(domain.Id, pb.WorkloadKind_WORKLOAD_KIND_VM, nativeID)
		if _, duplicate := result[id]; duplicate {
			return nil, status.Error(codes.FailedPrecondition, "Infra Guard returned duplicate VM identities")
		}
		result[id] = instanceRef{id: nativeID, name: stringField(row, "name"), zone: stringField(row, "zone")}
	}
	return result, nil
}

func existingLinkBlocker(entry workspace, link *pb.PlannedLink, connections map[string]db.ConnectionRequest, dependencies map[string]bool) string {
	index := slices.IndexFunc(entry.Links, func(binding linkBinding) bool { return binding.ID == link.GetLink().GetId() })
	if index < 0 {
		return "link is no longer enrolled"
	}
	binding := entry.Links[index]
	row := connections[binding.ConnectionID]
	if !binding.matches(row) || link.GetLink().GetConnectionId() != binding.ConnectionID {
		return "the controller no longer records this link as running"
	}
	if reverse := connections[binding.reverseID()]; reverse.ID != "" {
		return "another controller record references the same peering in reverse"
	}
	if dependencies[binding.ConnectionID] || dependencies["all"] {
		return "the link has existing application dependencies"
	}
	if strings.EqualFold(row.Destination.DefaultAccess, "allow") {
		return "the link has a broad default access rule"
	}
	return ""
}

// The direct AWI adapter can describe additive TCP/UDP allow rules. Reject
// policies that require deny-rule precedence or another enforcement model.
func applicationPolicyBlocker(policy *pb.AccessPolicyRevision) string {
	if policy.GetDefaultAction() != pb.AccessAction_ACCESS_ACTION_DENY || len(policy.GetRules()) == 0 {
		return "application previews require a default-deny policy with explicit allow rules"
	}
	for _, rule := range policy.GetRules() {
		protocol := rule.GetIpProtocol()
		if rule.GetAction() != pb.AccessAction_ACCESS_ACTION_ALLOW || (protocol != 6 && protocol != 17) || len(rule.GetPorts()) == 0 {
			return "application previews support explicit TCP and UDP allow port ranges only"
		}
	}
	return ""
}
