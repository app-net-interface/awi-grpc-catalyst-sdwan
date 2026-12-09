package networkingv2

import (
	"context"
	"net/netip"
	"sort"

	pb "github.com/app-net-interface/awi-grpc/pb/networking/v2"
	"google.golang.org/api/cloudresourcemanager/v3"
)

type gcpFirewalls struct {
	service         *gcpClients
	project         string
	byNetworkRegion map[[2]string]firewallStack
	ancestry        map[string]int64
	policyRanks     map[string]int64
	projectInfo     *cloudresourcemanager.Project
	addressGroups   map[string][]netip.Prefix
	secureTags      map[string]secureTag
	tagKeys         map[string]*cloudresourcemanager.TagKey
	vmTags          map[string]map[string]bool
}

func (f *gcpFirewalls) rules(ctx context.Context, network *gcpNetwork, region string) (firewallStack, string, error) {
	key := [2]string{network.path, region}
	if rules, ok := f.byNetworkRegion[key]; ok {
		return rules, "", nil
	}
	view, err := f.effectiveView(ctx, network, region)
	if err != nil {
		return nil, "", err
	}
	rules, reason, err := f.policyStack(ctx, network, region, view)
	if reason != "" || err != nil {
		return nil, reason, err
	}
	f.byNetworkRegion[key] = rules
	return rules, "", nil
}

func (f *gcpFirewalls) application(ctx context.Context, source, destination *gcpNetwork, sources, destinations []firewallEndpoint, policy *pb.AccessPolicyRevision) (string, error) {
	if len(sources) == 0 || len(destinations) == 0 || len(sources)*len(destinations) > 4096 {
		return "the preview has no verifiable traffic or exceeds the firewall pair limit", nil
	}
	for _, src := range sources {
		egress, reason, err := f.rules(ctx, source, src.region)
		if reason != "" || err != nil {
			return reason, err
		}
		for _, dst := range destinations {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			ingress, reason, err := f.rules(ctx, destination, dst.region)
			if reason != "" || err != nil {
				return reason, err
			}
			if egress.usesSecureTags() || ingress.usesSecureTags() {
				src.tagValues = f.vmTagValues(ctx, src)
				dst.tagValues = f.vmTagValues(ctx, dst)
			}
			for _, requested := range policy.GetRules() {
				for _, ports := range requested.GetPorts() {
					want := portInterval{int(ports.GetFirst()), int(ports.GetLast())}
					protocol := int(requested.GetIpProtocol())
					if !egress.permits("EGRESS", src, dst, protocol, want) {
						return "effective GCP source egress does not prove the requested traffic is allowed", nil
					}
					if !ingress.permits("INGRESS", src, dst, protocol, want) {
						return "effective GCP destination ingress does not prove the requested traffic is allowed", nil
					}
				}
			}
		}
	}
	return "", nil
}

func (f *gcpFirewalls) disconnect(ctx context.Context, a, b *gcpNetwork, evidence *disconnectEvidence) (string, error) {
	src, dst := subnetEndpoints(a), subnetEndpoints(b)
	if len(src)*len(dst) > 4096 {
		return "the enrolled networks exceed the firewall pair limit", nil
	}
	var firstReason string
	var firstError error
	var risk bool
	for _, direction := range []struct {
		dest *gcpNetwork
		from []firewallEndpoint
		to   []firewallEndpoint
	}{{b, src, dst}, {a, dst, src}} {
		for _, regionBatch := range firewallRegionBatches(direction.to) {
			views := f.readFirewallRegionBatch(ctx, direction.dest, regionBatch)
			for index, region := range regionBatch {
				var reason string
				err := views[index].err
				var rules firewallStack
				if err == nil {
					rules, reason, err = f.policyStack(ctx, direction.dest, region[0].region, views[index].view)
				}
				if reason != "" || err != nil {
					if firstReason == "" && firstError == nil {
						firstReason, firstError = reason, err
					}
					evidence.Incomplete = true
					continue
				}
				for _, receiver := range region {
					for _, sender := range direction.from {
						blocked, err := rules.ingressRisk(ctx, sender, receiver, func(rule matchingFirewallRule, protocol int, ports portInterval) {
							evidence.add(sender, receiver, rule, protocol, ports)
						})
						if err != nil {
							if !risk && len(evidence.Rules) == 0 {
								return "", err
							}
							evidence.Incomplete = true
							return disconnectIngressReason, nil
						}
						risk = risk || blocked
					}
				}
			}
			if ctx.Err() != nil {
				evidence.Incomplete = true
				break
			}
		}
	}
	if risk {
		return disconnectIngressReason, nil
	}
	return firstReason, firstError
}

func subnetEndpoints(network *gcpNetwork) []firewallEndpoint {
	var endpoints []firewallEndpoint
	for _, subnet := range network.subnets {
		for _, prefix := range subnet.ranges {
			endpoints = append(endpoints, firewallEndpoint{prefix: prefix, region: subnet.region, network: network})
		}
	}
	sort.Slice(endpoints, func(i, j int) bool {
		if endpoints[i].region != endpoints[j].region {
			return endpoints[i].region < endpoints[j].region
		}
		return endpoints[i].prefix.String() < endpoints[j].prefix.String()
	})
	return endpoints
}
