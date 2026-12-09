package networkingv2

import (
	"context"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/api/compute/v1"
)

type firewallAction uint8

const (
	fwAllow firewallAction = 1 << iota
	fwDeny
	fwUnknown
	fwNext
)

type firewallTuple struct {
	protocol int
	ports    []portInterval
}

const anyProtocol = -1

type firewallRule struct {
	name             string
	policy           string
	policyType       string
	priority         int64
	direction        string
	action           firewallAction
	srcRanges        []netip.Prefix
	dstRanges        []netip.Prefix
	srcUncertain     bool
	dstUncertain     bool
	srcGroups        bool
	dstGroups        bool
	srcGroupUnknown  bool
	dstGroupUnknown  bool
	srcSecureTags    []secureTag
	targetSecureTags []secureTag
	targetUncertain  bool
	targetTags       []string
	targetAccounts   []string
	tuples           []firewallTuple
}

type firewallStack [][]firewallRule

type portInterval struct{ first, last int }

type matchCoverage uint8

const (
	noMatch matchCoverage = iota
	partialMatch
	fullMatch
)

func containsPrefix(outer, inner netip.Prefix) bool {
	return outer.Bits() <= inner.Bits() && outer.Contains(inner.Masked().Addr())
}

func cidrMatch(ranges []netip.Prefix, prefix netip.Prefix) matchCoverage {
	best := noMatch
	for _, rulePrefix := range ranges {
		if containsPrefix(rulePrefix, prefix) {
			return fullMatch
		}
		if rulePrefix.Overlaps(prefix) {
			best = partialMatch
		}
	}
	return best
}

func addressCoverage(endpoint firewallEndpoint, ranges []netip.Prefix, group, groupUnknown bool, tags []secureTag, uncertain bool) matchCoverage {
	if uncertain {
		return partialMatch
	}
	if len(ranges) == 0 && !group && len(tags) == 0 {
		return fullMatch
	}
	match := max(cidrMatch(ranges, endpoint.prefix), secureTagCoverage(tags, endpoint))
	if groupUnknown {
		match = max(match, partialMatch)
	}
	return match
}

func (r firewallRule) coverage(direction string, src, dst firewallEndpoint) matchCoverage {
	if r.direction != "" && r.direction != direction {
		return noMatch
	}
	target := dst
	if direction == "EGRESS" {
		target = src
	}
	targetCoverage := targetMatch(r.targetTags, r.targetAccounts, target.instance)
	if len(r.targetSecureTags) > 0 {
		targetCoverage = min(targetCoverage, secureTagCoverage(r.targetSecureTags, target))
	}
	if r.targetUncertain {
		targetCoverage = min(targetCoverage, partialMatch)
	}
	return min(addressCoverage(src, r.srcRanges, r.srcGroups, r.srcGroupUnknown, r.srcSecureTags, r.srcUncertain),
		addressCoverage(dst, r.dstRanges, r.dstGroups, r.dstGroupUnknown, nil, r.dstUncertain), targetCoverage)
}

func targetMatch(tags, accounts []string, vm *compute.Instance) matchCoverage {
	if len(tags) == 0 && len(accounts) == 0 {
		return fullMatch
	}
	if vm == nil {
		return partialMatch
	}
	if vm.Tags != nil {
		for _, tag := range vm.Tags.Items {
			if slices.Contains(tags, tag) {
				return fullMatch
			}
		}
	}
	for _, account := range vm.ServiceAccounts {
		if account != nil && slices.Contains(accounts, account.Email) {
			return fullMatch
		}
	}
	return noMatch
}

type matchingFirewallRule struct {
	*firewallRule
	coverage matchCoverage
}

func (stack firewallStack) usesSecureTags() bool {
	for _, stage := range stack {
		for _, rule := range stage {
			for _, tags := range [][]secureTag{rule.srcSecureTags, rule.targetSecureTags} {
				for _, tag := range tags {
					if tag.value != "" && !tag.inactive {
						return true
					}
				}
			}
		}
	}
	return false
}

func (stack firewallStack) matching(direction string, src, dst firewallEndpoint) [][]matchingFirewallRule {
	stages := make([][]matchingFirewallRule, 0, len(stack))
	for _, policy := range stack {
		var stage []matchingFirewallRule
		for i := range policy {
			rule := &policy[i]
			if coverage := rule.coverage(direction, src, dst); coverage != noMatch {
				stage = append(stage, matchingFirewallRule{rule, coverage})
			}
		}
		if len(stage) > 0 {
			stages = append(stages, stage)
		}
	}
	return stages
}

// For a port segment whose rules have constant port coverage, union possible
// decisions over the address ranges. A partial CIDR or selector keeps both
// the match and no-match paths. Full goto_next skips the rest of its policy.
func firewallDecision(stages [][]matchingFirewallRule, protocol, port int, implied firewallAction, observe func(matchingFirewallRule)) firewallAction {
	var result firewallAction
	for _, stage := range stages {
		delegate, full := false, false
		for i, rule := range stage {
			if !rule.matchesPort(protocol, port) {
				continue
			}
			if rule.action == fwNext {
				delegate = true
			} else {
				result |= rule.action
				if observe != nil && (rule.action == fwAllow || rule.action == fwUnknown) {
					observe(rule)
				}
			}
			if rule.coverage == fullMatch {
				// Classic denies are ordered ahead of allows at the same priority.
				// Multiple matching allows can share the winning priority.
				if observe != nil && rule.action == fwAllow && rule.policyType == classicFirewallType {
					for _, peer := range stage[i+1:] {
						if peer.priority != rule.priority {
							break
						}
						if peer.action == fwAllow && peer.matchesPort(protocol, port) {
							observe(peer)
						}
					}
				}
				full = true
				break
			}
		}
		if full && !delegate {
			return result
		}
	}
	return result | implied
}

func (r matchingFirewallRule) matchesPort(protocol, port int) bool {
	for _, tuple := range r.tuples {
		if tuple.protocol != anyProtocol && tuple.protocol != protocol {
			continue
		}
		if len(tuple.ports) == 0 {
			return true
		}
		for _, range_ := range tuple.ports {
			if range_.first <= port && port <= range_.last {
				return true
			}
		}
	}
	return false
}

func portBoundaries(stages [][]matchingFirewallRule, protocol int, want portInterval) []int {
	starts := []int{want.first}
	for _, stage := range stages {
		for _, rule := range stage {
			for _, tuple := range rule.tuples {
				if tuple.protocol != anyProtocol && tuple.protocol != protocol {
					continue
				}
				for _, span := range tuple.ports {
					if want.first < span.first && span.first <= want.last {
						starts = append(starts, span.first)
					}
					if want.first <= span.last && span.last < want.last {
						starts = append(starts, span.last+1)
					}
				}
			}
		}
	}
	slices.Sort(starts)
	return slices.Compact(starts)
}

func (stack firewallStack) permits(direction string, src, dst firewallEndpoint, protocol int, want portInterval) bool {
	stages := stack.matching(direction, src, dst)
	implied := fwDeny
	if direction == "EGRESS" {
		implied = fwAllow
	}
	for _, port := range portBoundaries(stages, protocol, want) {
		if firewallDecision(stages, protocol, port, implied, nil) != fwAllow {
			return false
		}
	}
	return true
}

func (stack firewallStack) ingressRisk(ctx context.Context, src, dst firewallEndpoint, observe func(matchingFirewallRule, int, portInterval)) (bool, error) {
	stages := stack.matching("INGRESS", src, dst)
	protocols := make(map[int]bool)
	for _, stage := range stages {
		for _, rule := range stage {
			for _, tuple := range rule.tuples {
				protocols[tuple.protocol] = true
			}
		}
	}
	risk := false
	ordered := make([]int, 0, len(protocols))
	for protocol := range protocols {
		ordered = append(ordered, protocol)
	}
	slices.Sort(ordered)
	// The wildcard is also a representative for any unlisted protocol.
	for _, protocol := range ordered {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		ports := portBoundaries(stages, protocol, portInterval{0, 65535})
		for i, port := range ports {
			var trace func(matchingFirewallRule)
			if observe != nil {
				segment := portInterval{port, 65535}
				if i+1 < len(ports) {
					segment.last = ports[i+1] - 1
				}
				trace = func(rule matchingFirewallRule) { observe(rule, protocol, segment) }
			}
			if firewallDecision(stages, protocol, port, fwDeny, trace) != fwDeny {
				risk = true
				if observe == nil {
					return true, nil
				}
			}
		}
	}
	return risk, nil
}

func parseTuple(protocol string, ports []string) (firewallTuple, bool) {
	var tuple firewallTuple
	switch strings.ToLower(protocol) {
	case "all":
		tuple.protocol = anyProtocol
	case "tcp":
		tuple.protocol = 6
	case "udp":
		tuple.protocol = 17
	case "icmp":
		tuple.protocol = 1
	case "ipip":
		tuple.protocol = 4
	case "esp":
		tuple.protocol = 50
	case "ah":
		tuple.protocol = 51
	case "sctp":
		tuple.protocol = 132
	default:
		number, err := strconv.Atoi(protocol)
		if err != nil || number < 0 || number > 255 {
			return tuple, false
		}
		tuple.protocol = number
	}
	for _, spec := range ports {
		start, end, isRange := strings.Cut(spec, "-")
		if !isRange {
			end = start
		}
		first, err1 := strconv.Atoi(start)
		last, err2 := strconv.Atoi(end)
		if err1 != nil || err2 != nil || first < 0 || last > 65535 || first > last {
			return tuple, false
		}
		tuple.ports = append(tuple.ports, portInterval{first, last})
	}
	return tuple, true
}
