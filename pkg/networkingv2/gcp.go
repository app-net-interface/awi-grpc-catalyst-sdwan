package networkingv2

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	pb "github.com/app-net-interface/awi-grpc/pb/networking/v2"
	"golang.org/x/sync/errgroup"
	resources "google.golang.org/api/cloudresourcemanager/v3"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
	googlehttp "google.golang.org/api/transport/http"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type cloudCheck func(context.Context, pb.PlanKind, *pb.PlannedLink, *pb.AccessPolicyRevision, *disconnectEvidence) (string, error)

type gcpInspector struct {
	inventory *infraClient
	mu        sync.Mutex
	service   *gcpClients
}

type gcpClients struct {
	http      *http.Client
	compute   *compute.Service
	resources *resources.Service
	addressMu sync.Mutex
	addresses *http.Client
}

func (g *gcpInspector) client(ctx context.Context) (*gcpClients, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.service == nil {
		// ADC can keep this context for token refresh after the request ends.
		base := context.WithoutCancel(ctx)
		client, _, err := googlehttp.NewClient(base, option.WithScopes(compute.ComputeReadonlyScope, resources.CloudPlatformReadOnlyScope))
		if err != nil {
			return nil, status.Error(codes.Unavailable, "GCP read-only credentials are unavailable")
		}
		computeAPI, err := compute.NewService(base, option.WithHTTPClient(client))
		if err != nil {
			return nil, status.Error(codes.Unavailable, "GCP Compute client is unavailable")
		}
		resourceAPI, err := resources.NewService(base, option.WithHTTPClient(client))
		if err != nil {
			return nil, status.Error(codes.Unavailable, "GCP Resource Manager client is unavailable")
		}
		g.service = &gcpClients{http: client, compute: computeAPI, resources: resourceAPI}
	}
	return g.service, nil
}

type gcpNetwork struct {
	firewallOrder string
	name          string
	path          string
	id            uint64
	peering       []*compute.NetworkPeering
	subnetRefs    []string
	subnets       map[uint64]gcpSubnet
}

type gcpSubnet struct {
	path   string
	region string
	ranges []netip.Prefix
}

type firewallEndpoint struct {
	prefix    netip.Prefix
	region    string
	zone      string
	network   *gcpNetwork
	instance  *compute.Instance
	tagValues map[string]bool
}

var gcpResourceName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func networkPath(project, name string) string {
	return "projects/" + project + "/global/networks/" + name
}

// Compute returns both relative resource names and absolute API URLs. Normalize
// them for identity checks. API calls always use the authenticated SDK endpoint.
func resourcePath(value string) string {
	u, err := url.Parse(value)
	if err != nil || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return ""
	}
	if u.Host != "" && (u.Scheme != "https" || (u.Host != "www.googleapis.com" && u.Host != "compute.googleapis.com")) {
		return ""
	}
	return strings.TrimPrefix(strings.TrimPrefix(u.Path, "/"), "compute/v1/")
}

func readNetwork(ctx context.Context, svc *compute.Service, project string, domain *pb.NetworkDomain) (*gcpNetwork, string, error) {
	name := domain.GetDisplayName()
	if !gcpResourceName.MatchString(name) || domain.GetIdentity().GetAuthority().GetGcp().GetProjectId() != project {
		return nil, "the GCP network identity could not be verified", nil
	}
	row, err := svc.Networks.Get(project, name).Context(ctx).Do()
	if err != nil {
		return nil, "", status.Error(codes.Unavailable, "could not read live GCP network")
	}
	path := networkPath(project, name)
	if row.Id == 0 || strconv.FormatUint(row.Id, 10) != domain.GetIdentity().GetNativeId() ||
		row.Name != name || resourcePath(row.SelfLink) != path {
		return nil, "the live GCP network no longer matches inventory", nil
	}
	if row.IPv4Range != "" {
		return nil, "legacy GCP networks are outside the firewall preview scope", nil
	}
	return &gcpNetwork{firewallOrder: row.NetworkFirewallPolicyEnforcementOrder, name: name, path: path, id: row.Id, peering: row.Peerings, subnetRefs: row.Subnetworks, subnets: make(map[uint64]gcpSubnet)}, "", nil
}

func activePeering(local, peer *gcpNetwork) *compute.NetworkPeering {
	var match *compute.NetworkPeering
	for _, p := range local.peering {
		if p == nil || resourcePath(p.Network) != peer.path {
			continue
		}
		if match != nil || p.Name != local.name+"-to-"+peer.name || p.State != "ACTIVE" {
			return nil
		}
		match = p
	}
	return match
}

func readSubnets(ctx context.Context, svc *compute.Service, project string, net *gcpNetwork) (string, error) {
	if len(net.subnetRefs) == 0 || len(net.subnetRefs) > 128 {
		return "live subnet inventory is empty or exceeds the preview limit", nil
	}
	type subnetRef struct {
		path   string
		region string
		name   string
	}
	refs := make([]subnetRef, 0, len(net.subnetRefs))
	for _, ref := range net.subnetRefs {
		path := resourcePath(ref)
		parts := strings.Split(path, "/")
		if len(parts) != 6 || parts[0] != "projects" || parts[1] != project || parts[2] != "regions" || parts[4] != "subnetworks" ||
			!gcpResourceName.MatchString(parts[3]) || !gcpResourceName.MatchString(parts[5]) {
			return "the live subnet is outside the enrolled GCP project", nil
		}
		refs = append(refs, subnetRef{path: path, region: parts[3], name: parts[5]})
	}
	rows := make([]*compute.Subnetwork, len(refs))
	group, requestContext := errgroup.WithContext(ctx)
	// Auto-mode VPCs can have a subnet in every region. Bound concurrency
	// so this inventory can be checked within the preview deadline.
	group.SetLimit(8)
	for index, ref := range refs {
		index, ref := index, ref
		group.Go(func() error {
			sub, err := svc.Subnetworks.Get(project, ref.region, ref.name).Context(requestContext).Do()
			rows[index] = sub
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return "", status.Error(codes.Unavailable, "could not read live GCP subnet")
	}
	for index, sub := range rows {
		ref := refs[index]
		if sub.Id == 0 || resourcePath(sub.SelfLink) != ref.path || resourcePath(sub.Network) != net.path || net.subnets[sub.Id].path != "" {
			return "the live subnet identity could not be verified", nil
		}
		cidrs := []string{sub.IpCidrRange}
		for _, alias := range sub.SecondaryIpRanges {
			if alias == nil {
				return "the live subnet returned invalid address ranges", nil
			}
			cidrs = append(cidrs, alias.IpCidrRange)
		}
		subnet := gcpSubnet{path: ref.path, region: ref.region}
		for _, cidr := range cidrs {
			prefix, err := netip.ParsePrefix(cidr)
			if err != nil || !privateIPv4(prefix) {
				return "the preview requires private IPv4 subnet ranges", nil
			}
			subnet.ranges = append(subnet.ranges, prefix.Masked())
		}
		net.subnets[sub.Id] = subnet
	}
	return "", nil
}

var privatePrefixes = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"),
}

func privateIPv4(prefix netip.Prefix) bool {
	for _, allowed := range privatePrefixes {
		if containsPrefix(allowed, prefix) {
			return true
		}
	}
	return false
}

func (g *gcpInspector) check(ctx context.Context, kind pb.PlanKind, link *pb.PlannedLink, policy *pb.AccessPolicyRevision, evidence *disconnectEvidence) (string, error) {
	project := link.GetSource().GetIdentity().GetAuthority().GetGcp().GetProjectId()
	if !gcpResourceName.MatchString(project) || project != link.GetDestination().GetIdentity().GetAuthority().GetGcp().GetProjectId() {
		return "the preview requires a single verified GCP project", nil
	}
	clients, err := g.client(ctx)
	if err != nil {
		return "", err
	}
	svc := clients.compute
	src, reason, err := readNetwork(ctx, svc, project, link.GetSource())
	if reason != "" || err != nil {
		return reason, err
	}
	dst, reason, err := readNetwork(ctx, svc, project, link.GetDestination())
	if reason != "" || err != nil {
		return reason, err
	}
	a, b := activePeering(src, dst), activePeering(dst, src)
	if a == nil || b == nil {
		return "both sides of the enrolled GCP peering must be active", nil
	}
	if (a.StackType != "" && a.StackType != "IPV4_ONLY") || (b.StackType != "" && b.StackType != "IPV4_ONLY") ||
		(a.ImportCustomRoutes && b.ExportCustomRoutes) || (b.ImportCustomRoutes && a.ExportCustomRoutes) {
		return "GCP peering exchanges routes outside the supported private IPv4 subnet scope", nil
	}
	for _, net := range []*gcpNetwork{src, dst} {
		if reason, err := readSubnets(ctx, svc, project, net); reason != "" || err != nil {
			return reason, err
		}
	}
	firewalls := gcpFirewalls{service: clients, project: project, byNetworkRegion: make(map[[2]string]firewallStack)}
	if kind == pb.PlanKind_PLAN_KIND_DISCONNECT {
		return firewalls.disconnect(ctx, src, dst, evidence)
	}
	sources, reason, err := g.endpoints(ctx, svc, project, src, link.GetSource(), link.GetSourceWorkloads())
	if reason != "" || err != nil {
		return reason, err
	}
	destinations, reason, err := g.endpoints(ctx, svc, project, dst, link.GetDestination(), link.GetDestinationWorkloads())
	if reason != "" || err != nil {
		return reason, err
	}
	return firewalls.application(ctx, src, dst, sources, destinations, policy)
}

func (g *gcpInspector) endpoints(ctx context.Context, svc *compute.Service, project string, network *gcpNetwork, domain *pb.NetworkDomain, workloads []*pb.Workload) ([]firewallEndpoint, string, error) {
	instances := make(map[string]instanceRef)
	for _, workload := range workloads {
		if workload.GetKind() == pb.WorkloadKind_WORKLOAD_KIND_VM {
			var err error
			instances, err = g.inventory.instanceRefs(ctx, gcpScope(project), domain)
			if err != nil {
				return nil, "", err
			}
			break
		}
	}
	subnets := make(map[string]gcpSubnet, len(network.subnets))
	for id, subnet := range network.subnets {
		subnets[workloadID(domain.Id, pb.WorkloadKind_WORKLOAD_KIND_SUBNET, strconv.FormatUint(id, 10))] = subnet
	}
	var endpoints []firewallEndpoint
	for _, workload := range workloads {
		switch workload.GetKind() {
		case pb.WorkloadKind_WORKLOAD_KIND_VM:
			ref := instances[workload.GetId()]
			if ref.name == "" || ref.name != workload.GetName() || !gcpResourceName.MatchString(ref.name) || !gcpResourceName.MatchString(ref.zone) {
				return nil, "the VM identity could not be verified", nil
			}
			vm, err := svc.Instances.Get(project, ref.zone, ref.name).Context(ctx).Do()
			if err != nil {
				return nil, "", status.Error(codes.Unavailable, "could not read live GCP VM")
			}
			if vm.Id == 0 || strconv.FormatUint(vm.Id, 10) != ref.id || vm.Name != ref.name || vm.Status != "RUNNING" || !maps.Equal(vm.Labels, workload.GetLabels()) ||
				resourcePath(vm.SelfLink) != fmt.Sprintf("projects/%s/zones/%s/instances/%s", project, ref.zone, ref.name) {
				return nil, "the live GCP VM no longer matches inventory", nil
			}
			endpoint, ok := vmEndpoint(network, vm)
			if !ok {
				return nil, "a unique live private IPv4 VM interface could not be verified", nil
			}
			endpoint.zone = ref.zone
			endpoints = append(endpoints, endpoint)
		case pb.WorkloadKind_WORKLOAD_KIND_SUBNET:
			subnet := subnets[workload.GetId()]
			if subnet.path == "" {
				return nil, "the selected subnet is absent from the live GCP network", nil
			}
			for _, prefix := range subnet.ranges {
				endpoints = append(endpoints, firewallEndpoint{prefix: prefix, region: subnet.region, network: network})
			}
		default:
			return nil, "GCP firewall checks support VM and subnet workloads", nil
		}
		if len(endpoints) > 128 {
			return nil, "the requested workload addresses exceed the firewall preview limit", nil
		}
	}
	return endpoints, "", nil
}

func vmEndpoint(network *gcpNetwork, vm *compute.Instance) (firewallEndpoint, bool) {
	var nic *compute.NetworkInterface
	for _, candidate := range vm.NetworkInterfaces {
		if candidate != nil && resourcePath(candidate.Network) == network.path {
			if nic != nil {
				return firewallEndpoint{}, false
			}
			nic = candidate
		}
	}
	if nic == nil {
		return firewallEndpoint{}, false
	}
	ip, err := netip.ParseAddr(nic.NetworkIP)
	if err != nil || !ip.Is4() {
		return firewallEndpoint{}, false
	}
	for _, subnet := range network.subnets {
		if resourcePath(nic.Subnetwork) == subnet.path && subnet.ranges[0].Contains(ip) {
			return firewallEndpoint{prefix: netip.PrefixFrom(ip, 32), region: subnet.region, network: network, instance: vm}, true
		}
	}
	return firewallEndpoint{}, false
}
