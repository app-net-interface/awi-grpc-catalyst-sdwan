package networkingv2

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/api/compute/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type effectiveFirewallView struct {
	Firewalls []*compute.Firewall
	Policies  []*effectiveFirewallPolicy `json:"firewallPolicys"`
}

type effectiveFirewallPolicy struct {
	Name     string
	Type     string
	Priority *int64
	Rules    []json.RawMessage
}

type policyRuleJSON struct {
	RuleName              string
	Action                string
	Direction             string
	Disabled              bool
	Match                 json.RawMessage
	Priority              int64
	TargetResources       []string
	TargetServiceAccounts []string
	TargetSecureTags      []*compute.FirewallPolicyRuleSecureTag
	TargetType            string
	TargetForwardingRules []string
}

type policyMatchJSON struct {
	SrcIPRanges       []string
	DestIPRanges      []string
	SrcAddressGroups  []string
	DestAddressGroups []string
	SrcSecureTags     []*compute.FirewallPolicyRuleSecureTag
	Layer4Configs     []*compute.FirewallPolicyRuleMatcherLayer4Config
}

// The pinned Compute SDK omits association priority and newer selectors. Read
// this response through the same authenticated transport to preserve them.
func (f *gcpFirewalls) effectiveView(ctx context.Context, network *gcpNetwork, region string) (*effectiveFirewallView, error) {
	query := url.Values{"network": {network.path}}
	endpoint := f.service.compute.BasePath + "projects/" + f.project + "/regions/" +
		region + "/firewallPolicies/getEffectiveFirewalls?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "could not construct an effective GCP firewall request")
	}
	response, err := f.service.http.Do(req)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "could not read regional effective GCP firewalls")
	}
	defer response.Body.Close()
	const limit = 8 << 20
	if response.StatusCode != http.StatusOK {
		return nil, status.Error(codes.Unavailable, "could not read regional effective GCP firewalls")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	view := &effectiveFirewallView{}
	if err != nil || len(body) > limit || json.Unmarshal(body, &view) != nil || view == nil {
		return nil, status.Error(codes.Unavailable, "GCP returned an unreadable effective firewall view")
	}
	return view, nil
}

type policyStage struct {
	policy *effectiveFirewallPolicy
	rules  []firewallRule
	rank   int64
}

const classicFirewallType = "CLASSIC"

func (f *gcpFirewalls) policyStack(ctx context.Context, network *gcpNetwork, region string, view *effectiveFirewallView) (firewallStack, string, error) {
	classic, reason := classicRules(network, view.Firewalls)
	if reason != "" {
		return nil, reason, nil
	}
	var hierarchy, system, global, regional []policyStage
	for _, policy := range view.Policies {
		if policy == nil {
			return nil, "GCP returned an incomplete effective firewall policy", nil
		}
		policyRegion := ""
		if policy.Type == "NETWORK_REGIONAL" || policy.Type == "SYSTEM_REGIONAL" {
			policyRegion = region
		}
		rules, reason := f.policyRules(ctx, network, policyRegion, policy.Rules)
		if reason != "" {
			return nil, reason, nil
		}
		if len(rules) == 0 {
			continue
		}
		for i := range rules {
			rules[i].policy = policy.Name
			rules[i].policyType = policy.Type
		}
		stage := policyStage{policy: policy, rules: rules}
		switch policy.Type {
		case "HIERARCHY":
			hierarchy = append(hierarchy, stage)
		case "SYSTEM_REGIONAL":
			system = append(system, stage)
		case "NETWORK":
			global = append(global, stage)
		case "NETWORK_REGIONAL":
			regional = append(regional, stage)
		default:
			return nil, "GCP returned an effective firewall policy type with unverified precedence", nil
		}
	}
	if reason, err := f.orderHierarchy(ctx, hierarchy); reason != "" || err != nil {
		return nil, reason, err
	}
	for _, stages := range [][]policyStage{system, global, regional} {
		if len(stages) < 2 {
			continue
		}
		priorities := make(map[int64]bool, len(stages))
		for _, stage := range stages {
			if stage.policy.Priority == nil || *stage.policy.Priority < 1 || priorities[*stage.policy.Priority] {
				return nil, "GCP firewall policy association order could not be verified", nil
			}
			priorities[*stage.policy.Priority] = true
		}
		sort.Slice(stages, func(i, j int) bool {
			return *stages[i].policy.Priority < *stages[j].policy.Priority
		})
	}
	var stack firewallStack
	for _, stages := range [][]policyStage{hierarchy, system} {
		for _, stage := range stages {
			stack = append(stack, stage.rules)
		}
	}
	switch network.firewallOrder {
	case "", "AFTER_CLASSIC_FIREWALL":
		stack = append(stack, classic)
	case "BEFORE_CLASSIC_FIREWALL":
	default:
		return nil, "GCP network firewall policy enforcement order is unknown", nil
	}
	for _, stages := range [][]policyStage{global, regional} {
		for _, stage := range stages {
			stack = append(stack, stage.rules)
		}
	}
	if network.firewallOrder == "BEFORE_CLASSIC_FIREWALL" {
		stack = append(stack, classic)
	}
	return stack, "", nil
}

func classicRules(network *gcpNetwork, firewalls []*compute.Firewall) ([]firewallRule, string) {
	var rules []firewallRule
	for _, row := range firewalls {
		if row == nil {
			return nil, "GCP returned an incomplete effective firewall rule"
		}
		if row.Disabled {
			continue
		}
		if row.Network != "" && resourcePath(row.Network) != network.path && row.Network != "global/networks/"+network.name {
			return nil, "an effective firewall rule is outside the enrolled GCP network"
		}
		direction := row.Direction
		if direction == "" {
			direction = "INGRESS"
		}
		if (direction != "INGRESS" && direction != "EGRESS") ||
			(len(row.Allowed) == 0) == (len(row.Denied) == 0) || row.Priority < 0 || row.Priority > 65535 {
			return nil, "GCP returned an unsupported effective firewall rule"
		}
		// Classic source identities match only inside the rule's own VPC.
		if direction == "INGRESS" && len(row.SourceRanges) == 0 &&
			(len(row.SourceTags) > 0 || len(row.SourceServiceAccounts) > 0) {
			continue
		}
		rule := firewallRule{name: row.Name, policyType: classicFirewallType, priority: row.Priority, direction: direction, action: fwAllow,
			targetTags: row.TargetTags, targetAccounts: row.TargetServiceAccounts}
		if !setCIDRs(&rule, row.SourceRanges, row.DestinationRanges) {
			return nil, "GCP returned an invalid classic firewall CIDR"
		}
		if len(row.Denied) > 0 {
			rule.action = fwDeny
		}
		for _, allow := range row.Allowed {
			if allow == nil || !appendTuple(&rule, allow.IPProtocol, allow.Ports) {
				return nil, "GCP returned an invalid classic firewall protocol or port"
			}
		}
		for _, deny := range row.Denied {
			if deny == nil || !appendTuple(&rule, deny.IPProtocol, deny.Ports) {
				return nil, "GCP returned an invalid classic firewall protocol or port"
			}
		}
		rules = append(rules, rule)
	}
	sort.SliceStable(rules, func(i, j int) bool {
		if rules[i].priority != rules[j].priority {
			return rules[i].priority < rules[j].priority
		}
		if rules[i].action != rules[j].action {
			return rules[i].action == fwDeny
		}
		return rules[i].name < rules[j].name
	})
	return rules, ""
}

func (f *gcpFirewalls) policyRules(ctx context.Context, network *gcpNetwork, region string, records []json.RawMessage) ([]firewallRule, string) {
	var rules []firewallRule
	priorities := make(map[int64]bool, len(records))
	for _, record := range records {
		var row *policyRuleJSON
		if json.Unmarshal(record, &row) != nil || row == nil {
			return nil, "GCP returned an incomplete effective firewall policy rule"
		}
		if row.Disabled {
			continue
		}
		if (row.Direction != "INGRESS" && row.Direction != "EGRESS") ||
			row.Priority < 0 || row.Priority > 2147483647 || priorities[row.Priority] {
			return nil, "GCP returned invalid firewall policy rule priorities or direction"
		}
		priorities[row.Priority] = true
		networkCoverage := targetsNetwork(row.TargetResources, network)
		if networkCoverage == noMatch {
			continue
		}
		var match *policyMatchJSON
		if len(row.Match) != 0 && json.Unmarshal(row.Match, &match) != nil {
			return nil, "GCP returned an unreadable firewall policy selector"
		}
		rule := firewallRule{name: row.RuleName, priority: row.Priority, direction: row.Direction, action: fwUnknown,
			targetAccounts: row.TargetServiceAccounts, targetUncertain: networkCoverage == partialMatch}
		rule.targetSecureTags = f.resolveSecureTags(ctx, row.TargetSecureTags, "")
		switch row.Action {
		case "allow":
			rule.action = fwAllow
		case "deny":
			rule.action = fwDeny
		case "goto_next":
			rule.action = fwNext
		}
		// Forwarding-rule targets and security inspection are outside the
		// endpoint model. Keep a possible unknown result if they could match.
		if (row.TargetType != "" && row.TargetType != "INSTANCES") || len(row.TargetForwardingRules) > 0 {
			rule.action = fwUnknown
			rule.targetUncertain = true
		}
		rule.targetUncertain = rule.targetUncertain || hasUnmodeledFields(record, policyRuleFields)
		if match == nil {
			rule.targetUncertain = true
		} else {
			if !setCIDRs(&rule, match.SrcIPRanges, match.DestIPRanges) {
				return nil, "GCP returned an invalid firewall policy CIDR"
			}
			rule.srcUncertain, rule.dstUncertain = uncertainMatchers(row.Match)
			rule.srcSecureTags = f.resolveSecureTags(ctx, match.SrcSecureTags, region)
			rule.srcGroups, rule.dstGroups = len(match.SrcAddressGroups) > 0, len(match.DestAddressGroups) > 0
			if rule.srcGroups {
				rule.srcRanges, rule.srcGroupUnknown = f.expandAddressGroups(ctx, region, rule.srcRanges, match.SrcAddressGroups)
			}
			if rule.dstGroups {
				rule.dstRanges, rule.dstGroupUnknown = f.expandAddressGroups(ctx, region, rule.dstRanges, match.DestAddressGroups)
			}
			for _, config := range match.Layer4Configs {
				if config == nil || !appendTuple(&rule, config.IpProtocol, config.Ports) {
					return nil, "GCP returned an invalid firewall policy protocol or port"
				}
			}
		}
		if len(rule.tuples) == 0 {
			rule.tuples = []firewallTuple{{protocol: anyProtocol}}
		}
		rules = append(rules, rule)
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].priority < rules[j].priority })
	for _, rule := range rules {
		if rule.action != fwNext {
			return rules, ""
		}
	}
	return nil, ""
}

func targetsNetwork(targets []string, network *gcpNetwork) matchCoverage {
	if len(targets) == 0 {
		return fullMatch
	}
	best := noMatch
	for _, target := range targets {
		path := resourcePath(target)
		if path == network.path || path == "global/networks/"+network.name {
			return fullMatch
		}
		parts := strings.Split(path, "/")
		if len(parts) == 5 && parts[0] == "projects" && parts[2] == "global" && parts[3] == "networks" {
			// Project numbers may alias the enrolled project ID. If the
			// network name still matches, retain the uncertain outcome.
			if _, err := strconv.ParseUint(parts[1], 10, 64); err == nil && parts[4] == network.name {
				best = partialMatch
			}
		} else if len(parts) != 3 || parts[0] != "global" || parts[1] != "networks" {
			best = partialMatch
		}
	}
	return best
}

func setCIDRs(rule *firewallRule, sources, destinations []string) bool {
	for _, group := range []struct {
		from []string
		to   *[]netip.Prefix
	}{{sources, &rule.srcRanges}, {destinations, &rule.dstRanges}} {
		for _, value := range group.from {
			prefix, err := netip.ParsePrefix(value)
			if err != nil {
				return false
			}
			*group.to = append(*group.to, prefix.Masked())
		}
	}
	return true
}

func appendTuple(rule *firewallRule, protocol string, ports []string) bool {
	tuple, ok := parseTuple(protocol, ports)
	if ok {
		rule.tuples = append(rule.tuples, tuple)
	}
	return ok
}

var policyRuleFields = map[string]bool{
	"kind": true, "ruleName": true, "description": true, "priority": true, "match": true,
	"action": true, "direction": true, "targetResources": true, "enableLogging": true,
	"ruleTupleCount": true, "targetServiceAccounts": true, "disabled": true,
	"targetType": true, "targetForwardingRules": true, "tlsInspect": true, "targetSecureTags": true,
}

func hasUnmodeledFields(value json.RawMessage, known map[string]bool) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(value, &fields) != nil {
		return true
	}
	for name, field := range fields {
		if !known[name] && meaningfulFilter(field) {
			return true
		}
	}
	return false
}

// Future selectors must never be decoded as unconditional CIDR rules.
// Dynamic matchers can expand or narrow an IP filter, so keep both paths.
func uncertainMatchers(value json.RawMessage) (source, destination bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(value, &fields) != nil {
		return true, true
	}
	for name, field := range fields {
		switch name {
		case "srcIpRanges", "destIpRanges", "layer4Configs", "srcAddressGroups", "destAddressGroups", "srcSecureTags":
			continue
		}
		if !meaningfulFilter(field) {
			continue
		}
		switch {
		case strings.HasPrefix(name, "src"):
			source = true
		case strings.HasPrefix(name, "dest"):
			destination = true
		default:
			source, destination = true, true
		}
	}
	return source, destination
}

func meaningfulFilter(value json.RawMessage) bool {
	// Empty objects and unfamiliar values are treated as meaningful.
	switch string(value) {
	case "null", "[]", "\"\"", "\"UNSPECIFIED\"":
		return false
	}
	return true
}

func (f *gcpFirewalls) orderHierarchy(ctx context.Context, stages []policyStage) (string, error) {
	if len(stages) < 2 {
		return "", nil
	}
	if reason, err := f.loadAncestry(ctx); reason != "" || err != nil {
		return reason, err
	}
	seen := make(map[int64]bool, len(stages))
	for i := range stages {
		ref := resourcePath(stages[i].policy.Name)
		id := strings.TrimPrefix(ref, "locations/global/firewallPolicies/")
		number, err := strconv.ParseUint(id, 10, 64)
		if err != nil || number == 0 {
			return "the effective GCP hierarchy policy ID could not be verified", nil
		}
		rank, ok := f.policyRanks[id]
		if !ok {
			row, err := f.service.compute.FirewallPolicies.Get(id).Fields("id", "associations").Context(ctx).Do()
			if err != nil {
				return "", status.Error(codes.Unavailable, "could not read GCP firewall policy associations")
			}
			rank = -1
			if row.Id == number {
				for _, association := range row.Associations {
					if association == nil || (association.FirewallPolicyId != "" && association.FirewallPolicyId != id) {
						continue
					}
					target := strings.TrimPrefix(association.AttachmentTarget, "https://cloudresourcemanager.googleapis.com/v3/")
					if candidate, matches := f.ancestry[target]; matches {
						if rank >= 0 {
							return "the effective GCP hierarchy policy has ambiguous associations", nil
						}
						rank = candidate
					}
				}
			}
			if rank < 0 {
				return "the effective GCP hierarchy policy attachment could not be verified", nil
			}
			f.policyRanks[id] = rank
		}
		if seen[rank] {
			return "multiple GCP hierarchy policies claim the same ancestor", nil
		}
		seen[rank] = true
		stages[i].rank = rank
	}
	sort.Slice(stages, func(i, j int) bool { return stages[i].rank > stages[j].rank })
	return "", nil
}

func (f *gcpFirewalls) loadAncestry(ctx context.Context) (string, error) {
	if f.ancestry != nil {
		return "", nil
	}
	project, reason, err := f.enrolledProject(ctx)
	if err != nil {
		return "", status.Error(codes.Unavailable, "could not read the enrolled GCP project ancestry")
	}
	if reason != "" {
		return reason, nil
	}
	ancestors := make(map[string]int64)
	parent := project.Parent
	for rank := int64(0); rank < 32; rank++ {
		kind, id, ok := strings.Cut(parent, "/")
		number, err := strconv.ParseUint(id, 10, 64)
		if !ok || err != nil || number == 0 {
			break
		}
		if _, seen := ancestors[parent]; seen {
			break
		}
		ancestors[parent] = rank
		if kind == "organizations" {
			f.ancestry, f.policyRanks = ancestors, make(map[string]int64)
			return "", nil
		}
		if kind != "folders" {
			break
		}
		folder, err := f.service.resources.Folders.Get(parent).Context(ctx).Do()
		if err != nil {
			return "", status.Error(codes.Unavailable, "could not read the enrolled GCP folder ancestry")
		}
		if folder.Name != parent {
			break
		}
		parent = folder.Parent
	}
	return "the GCP project ancestry is incomplete", nil
}
