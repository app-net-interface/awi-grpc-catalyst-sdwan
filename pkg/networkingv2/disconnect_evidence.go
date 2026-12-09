package networkingv2

import (
	"context"
	"encoding/json"
	"slices"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const disconnectIngressReason = "effective GCP ingress may permit traffic across the peering"
const disconnectEvidenceTrailer = "awi-disconnect-firewall-bin"

type disconnectEvidence struct {
	LinkID     string           `json:"linkId"`
	Rules      []disconnectRule `json:"rules"`
	Incomplete bool             `json:"incomplete,omitempty"`
	index      map[disconnectRuleKey]int
}

type disconnectRuleKey struct {
	Source       string `json:"source"`
	Destination  string `json:"destination"`
	Type         string `json:"type"`
	Name         string `json:"name,omitempty"`
	Policy       string `json:"policy,omitempty"`
	Priority     int64  `json:"priority"`
	PolicyRegion string `json:"policyRegion,omitempty"`
}

type disconnectRule struct {
	disconnectRuleKey
	Action          string              `json:"action"`
	Match           string              `json:"match"`
	Region          string              `json:"region"`
	SourceCIDR      string              `json:"sourceCidr"`
	DestinationCIDR string              `json:"destinationCidr"`
	SourceRanges    []string            `json:"sourceRanges,omitempty"`
	TargetTags      []string            `json:"targetTags,omitempty"`
	Traffic         []disconnectTraffic `json:"traffic"`
}

type disconnectTraffic struct {
	Protocol  int `json:"protocol"`
	FirstPort int `json:"firstPort"`
	LastPort  int `json:"lastPort"`
}

// Keep a representative matching subnet pair per rule. Other regions still
// contribute rules, including rules defined only on a regional policy.
func (e *disconnectEvidence) add(src, dst firewallEndpoint, rule matchingFirewallRule, protocol int, ports portInterval) {
	key := disconnectRuleKey{
		Source: src.network.name, Destination: dst.network.name, Type: rule.policyType,
		Name: rule.name, Policy: rule.policy, Priority: rule.priority,
	}
	if key.Type == "NETWORK_REGIONAL" || key.Type == "SYSTEM_REGIONAL" {
		key.PolicyRegion = dst.region
	}
	if e.index == nil {
		e.index = make(map[disconnectRuleKey]int)
	}
	index, exists := e.index[key]
	if !exists {
		if len(e.Rules) >= 16 {
			e.Incomplete = true
			return
		}
		index = len(e.Rules)
		e.index[key] = index
		row := disconnectRule{
			disconnectRuleKey: key, Action: "allow", Match: "full", Region: dst.region,
			SourceCIDR: src.prefix.String(), DestinationCIDR: dst.prefix.String(),
			TargetTags: slices.Clone(rule.targetTags[:min(len(rule.targetTags), 8)]),
		}
		if rule.action == fwUnknown {
			row.Action = "unknown"
		}
		if rule.coverage != fullMatch {
			row.Match = "possible"
		}
		for _, prefix := range rule.srcRanges {
			if len(row.SourceRanges) == 8 {
				break
			}
			if prefix.Overlaps(src.prefix) {
				row.SourceRanges = append(row.SourceRanges, prefix.String())
			}
		}
		e.Rules = append(e.Rules, row)
	}
	row := &e.Rules[index]
	if row.Region != dst.region || row.SourceCIDR != src.prefix.String() || row.DestinationCIDR != dst.prefix.String() {
		return
	}
	if n := len(row.Traffic); n > 0 {
		last := &row.Traffic[n-1]
		if last.Protocol == protocol && ports.first <= last.LastPort+1 {
			last.LastPort = max(last.LastPort, ports.last)
			return
		}
		if n == 12 {
			e.Incomplete = true
			return
		}
	}
	row.Traffic = append(row.Traffic, disconnectTraffic{protocol, ports.first, ports.last})
}

// Leave the existing response message and FAILED_PRECONDITION contract intact.
// Bound the binary trailer so it fits gRPC-Web and HTTP/2 metadata limits.
func (e *disconnectEvidence) send(ctx context.Context) {
	for len(e.Rules) > 0 {
		wire, err := json.Marshal(e)
		if err != nil {
			return
		}
		if len(wire) <= 5000 {
			_ = grpc.SetTrailer(ctx, metadata.Pairs(disconnectEvidenceTrailer, string(wire)))
			return
		}
		e.Rules = e.Rules[:len(e.Rules)-1]
		e.Incomplete = true
	}
}

func firewallRegionBatches(endpoints []firewallEndpoint) [][][]firewallEndpoint {
	const batchSize = 8
	var regions [][]firewallEndpoint
	for _, endpoint := range endpoints {
		if i := len(regions) - 1; i >= 0 && regions[i][0].region == endpoint.region {
			regions[i] = append(regions[i], endpoint)
		} else {
			regions = append(regions, []firewallEndpoint{endpoint})
		}
	}
	var batches [][][]firewallEndpoint
	for len(regions) > 0 {
		size := min(batchSize, len(regions))
		batches = append(batches, regions[:size])
		regions = regions[size:]
	}
	return batches
}

type firewallRegionView struct {
	view *effectiveFirewallView
	err  error
}

func (f *gcpFirewalls) readFirewallRegionBatch(ctx context.Context, network *gcpNetwork, regions [][]firewallEndpoint) []firewallRegionView {
	result := make([]firewallRegionView, len(regions))
	var group sync.WaitGroup
	for i, region := range regions {
		group.Add(1)
		go func(i int, region string) {
			defer group.Done()
			result[i].view, result[i].err = f.effectiveView(ctx, network, region)
		}(i, region[0].region)
	}
	group.Wait()
	return result
}
