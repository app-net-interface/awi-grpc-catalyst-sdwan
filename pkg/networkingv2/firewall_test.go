package networkingv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
)

func TestReadSubnetsFetchesRegionalSubnetsConcurrently(t *testing.T) {
	const network = "projects/pilot/global/networks/pilot-vpc"
	const subnets = "projects/pilot/regions/us-east1/subnetworks/"
	bothStarted := make(chan struct{})
	var started atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/"+subnets)
		if r.Method != http.MethodGet || (name != "first" && name != "second") {
			http.NotFound(w, r)
			return
		}
		if started.Add(1) == 2 {
			close(bothStarted)
		}
		// Neither response can complete until both reads are in flight.
		select {
		case <-bothStarted:
		case <-r.Context().Done():
			return
		}
		id, cidr := uint64(1), "10.0.0.0/24"
		if name == "second" {
			id, cidr = 2, "10.0.1.0/24"
		}
		_ = json.NewEncoder(w).Encode(compute.Subnetwork{
			Id: id, SelfLink: subnets + name, Network: network, IpCidrRange: cidr,
		})
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	service, err := compute.NewService(ctx, option.WithoutAuthentication(), option.WithEndpoint(server.URL+"/"))
	if err != nil {
		t.Fatal(err)
	}
	net := &gcpNetwork{
		path: network, subnetRefs: []string{subnets + "first", subnets + "second"},
		subnets: make(map[uint64]gcpSubnet),
	}
	if reason, err := readSubnets(ctx, service, "pilot", net); err != nil || reason != "" {
		t.Fatalf("readSubnets returned reason %q, error %v", reason, err)
	}
	if len(net.subnets) != 2 || net.subnets[2].path != subnets+"second" {
		t.Fatalf("unexpected regional subnet inventory: %v", net.subnets)
	}
}

func TestPermitsRequiresCompleteCoverage(t *testing.T) {
	src := firewallEndpoint{prefix: netip.MustParsePrefix("10.0.0.10/32")}
	dst := firewallEndpoint{prefix: netip.MustParsePrefix("10.0.1.0/24")}
	allow := func(ports, destination string) *compute.Firewall {
		return &compute.Firewall{Direction: "INGRESS", DestinationRanges: []string{destination},
			Allowed: []*compute.FirewallAllowed{{IPProtocol: "tcp", Ports: []string{ports}}}}
	}
	deny := func(ports string) *compute.Firewall {
		return &compute.Firewall{Direction: "INGRESS", Priority: 20, SourceRanges: []string{"10.0.0.0/24"},
			Denied: []*compute.FirewallDenied{{IPProtocol: "6", Ports: []string{ports}}}}
	}
	first := allow("443-445", "10.0.1.0/24")
	first.Priority = 10
	second := allow("446-450", "10.0.1.0/24")
	withPriority := func(row *compute.Firewall, priority int64) *compute.Firewall {
		row.Priority = priority
		return row
	}
	for _, tt := range []struct {
		name  string
		rules []*compute.Firewall
		want  bool
	}{
		{"combined port coverage", []*compute.Firewall{first, second}, true},
		{"partial CIDR coverage", []*compute.Firewall{allow("443-450", "10.0.1.0/25")}, false},
		{"missed port", []*compute.Firewall{first}, false},
		{"winning deny", []*compute.Firewall{deny("445"), withPriority(allow("443-445", "10.0.1.0/24"), 20), second}, false},
		{"earlier allow resolves a denied port", []*compute.Firewall{first, deny("445"), second}, true},
		{"implied ingress denial", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rules, reason := classicRules(&gcpNetwork{}, tt.rules)
			if reason != "" {
				t.Fatal(reason)
			}
			if got := (firewallStack{rules}).permits("INGRESS", src, dst, 6, portInterval{443, 450}); got != tt.want {
				t.Fatalf("permits = %v, want %v", got, tt.want)
			}
		})
	}
	if !(firewallStack(nil)).permits("EGRESS", src, dst, 6, portInterval{443, 450}) {
		t.Fatal("expected implied egress allow")
	}
}

func TestFirewallMatchPreservesPeeringScope(t *testing.T) {
	src := firewallEndpoint{prefix: netip.MustParsePrefix("10.0.0.10/32")}
	dst := firewallEndpoint{
		prefix:   netip.MustParsePrefix("10.0.1.20/32"),
		instance: &compute.Instance{Tags: &compute.Tags{Items: []string{"server"}}},
	}
	row := &compute.Firewall{SourceTags: []string{"client"}, TargetTags: []string{"server"},
		Allowed: []*compute.FirewallAllowed{{IPProtocol: "tcp"}}}
	if rules, _ := classicRules(&gcpNetwork{}, []*compute.Firewall{row}); len(rules) != 0 {
		t.Fatal("source tag crossed the peering boundary")
	}
	row.SourceRanges = []string{"10.0.0.0/24"}
	rules, reason := classicRules(&gcpNetwork{}, []*compute.Firewall{row})
	if reason != "" || len(rules) != 1 {
		t.Fatalf("expected a classic rule for the source CIDR: %s", reason)
	}
	if got := rules[0].coverage("INGRESS", src, dst); got != fullMatch {
		t.Fatalf("CIDR and VM target should match: %v", got)
	}
	dst.instance = nil
	if got := rules[0].coverage("INGRESS", src, dst); got != partialMatch {
		t.Fatalf("target tags cannot prove coverage for a subnet: %v", got)
	}
}

func TestDisconnectEvidenceUsesWinningIngressRules(t *testing.T) {
	src := firewallEndpoint{prefix: netip.MustParsePrefix("10.0.0.0/24"), network: &gcpNetwork{name: "source"}}
	dst := firewallEndpoint{prefix: netip.MustParsePrefix("10.0.1.0/24"), region: "us-east1", network: &gcpNetwork{name: "destination"}}
	allow := func(name string, priority int64, port string, tags ...string) *compute.Firewall {
		return &compute.Firewall{Name: name, Priority: priority, TargetTags: tags,
			Allowed: []*compute.FirewallAllowed{{IPProtocol: "tcp", Ports: []string{port}}}}
	}
	classic, reason := classicRules(dst.network, []*compute.Firewall{
		allow("tagged-allow", 100, "443", "https-server"), allow("tied-allow", 100, "443"),
		allow("later-allow", 1000, "443"), allow("equal-priority-denied", 100, "22"),
		{Name: "deny-ssh", Priority: 100, Denied: []*compute.FirewallDenied{{IPProtocol: "tcp", Ports: []string{"22"}}}},
	})
	if reason != "" {
		t.Fatal(reason)
	}
	var evidence disconnectEvidence
	risk, err := (firewallStack{classic}).ingressRisk(context.Background(), src, dst, func(rule matchingFirewallRule, protocol int, ports portInterval) {
		evidence.add(src, dst, rule, protocol, ports)
	})
	if err != nil || !risk || len(evidence.Rules) != 2 {
		t.Fatalf("risk=%v err=%v evidence=%+v", risk, err, evidence.Rules)
	}
	byName := make(map[string]disconnectRule)
	for _, rule := range evidence.Rules {
		byName[rule.Name] = rule
		if len(rule.Traffic) != 1 || rule.Traffic[0] != (disconnectTraffic{6, 443, 443}) {
			t.Fatalf("unexpected winning traffic: %+v", rule)
		}
	}
	if byName["tagged-allow"].Match != "possible" || byName["tied-allow"].Match != "full" {
		t.Fatalf("unexpected matching rules: %+v", byName)
	}
}

func TestPeeringRequiresTheExpectedActivePeer(t *testing.T) {
	a := &gcpNetwork{name: "frontend", path: "projects/fixture-a/global/networks/frontend"}
	b := &gcpNetwork{name: "backend", path: "projects/fixture-a/global/networks/backend"}
	record := &compute.NetworkPeering{Name: "frontend-to-backend", Network: "https://www.googleapis.com/compute/v1/" + b.path, State: "ACTIVE"}
	a.peering = []*compute.NetworkPeering{record}
	if activePeering(a, b) != record {
		t.Fatal("did not recognize expected active peering")
	}
	record.State = "INACTIVE"
	if activePeering(a, b) != nil {
		t.Fatal("accepted inactive peering")
	}
	record.State = "ACTIVE"
	record.Network = "projects/another-project/global/networks/backend"
	if activePeering(a, b) != nil {
		t.Fatal("accepted peering to another project")
	}
}

func TestPolicyEvaluationUsesPrecedenceAndDelegation(t *testing.T) {
	ctx := context.Background()
	src := firewallEndpoint{prefix: netip.MustParsePrefix("10.0.0.10/32")}
	dst := firewallEndpoint{prefix: netip.MustParsePrefix("10.0.1.0/24")}
	allow443 := json.RawMessage(`{"priority":20,"action":"allow","direction":"INGRESS","match":{"srcIpRanges":["10.0.0.0/24"],"layer4Configs":[{"ipProtocol":"tcp","ports":["443"]}]}}`)
	deny := json.RawMessage(`{"priority":30,"action":"deny","direction":"INGRESS","match":{"srcIpRanges":["10.0.0.0/24"]}}`)
	next := json.RawMessage(`{"priority":10,"action":"goto_next","direction":"INGRESS","match":{}}`)
	classic := &compute.Firewall{Direction: "INGRESS", Allowed: []*compute.FirewallAllowed{{IPProtocol: "tcp", Ports: []string{"443"}}}}
	for _, tt := range []struct {
		name        string
		order       string
		policies    []*effectiveFirewallPolicy
		classic     []*compute.Firewall
		application bool
		disconnect  bool
	}{
		{"hierarchical deny overrides classic", "", []*effectiveFirewallPolicy{{Type: "HIERARCHY", Rules: []json.RawMessage{deny}}}, []*compute.Firewall{classic}, false, true},
		{"goto next skips later deny in hierarchy", "", []*effectiveFirewallPolicy{
			{Type: "HIERARCHY", Rules: []json.RawMessage{deny, next}},
			{Type: "NETWORK", Rules: []json.RawMessage{allow443}},
		}, nil, true, false},
		{"regional deny follows classic by default", "", []*effectiveFirewallPolicy{{Type: "NETWORK_REGIONAL", Rules: []json.RawMessage{deny}}}, []*compute.Firewall{classic}, true, false},
		{"regional deny precedes classic when configured", "BEFORE_CLASSIC_FIREWALL", []*effectiveFirewallPolicy{{Type: "NETWORK_REGIONAL", Rules: []json.RawMessage{deny}}}, []*compute.Firewall{classic}, false, true},
		{"global deny stops regional allow", "", []*effectiveFirewallPolicy{
			{Type: "NETWORK_REGIONAL", Rules: []json.RawMessage{allow443}},
			{Type: "NETWORK", Rules: []json.RawMessage{deny}},
		}, nil, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			firewalls := &gcpFirewalls{}
			stack, reason, err := firewalls.policyStack(ctx, &gcpNetwork{firewallOrder: tt.order}, "",
				&effectiveFirewallView{Policies: tt.policies, Firewalls: tt.classic})
			if err != nil || reason != "" {
				t.Fatalf("policy stack: %s %v", reason, err)
			}
			if allowed := stack.permits("INGRESS", src, dst, 6, portInterval{443, 443}); allowed != tt.application {
				t.Fatalf("application allowed = %v, want %v", allowed, tt.application)
			}
			if risk, err := stack.ingressRisk(ctx, src, dst, nil); err != nil || risk == tt.disconnect {
				t.Fatalf("ingress risk = %v, wanted disconnect=%v (%v)", risk, tt.disconnect, err)
			}
		})
	}
}

func TestUnresolvedPolicySelectorIsNeverUnconditional(t *testing.T) {
	src := firewallEndpoint{prefix: netip.MustParsePrefix("10.0.0.12/32")}
	dst := firewallEndpoint{prefix: netip.MustParsePrefix("10.0.1.0/24")}
	rules, reason := (&gcpFirewalls{}).policyRules(context.Background(), &gcpNetwork{}, "", []json.RawMessage{json.RawMessage(
		`{"action":"allow","direction":"INGRESS","priority":20,"match":{"srcIpRanges":["192.168.0.0/16"],"srcNetworks":["projects/other/global/networks/example"]}}`,
	)})
	if reason != "" {
		t.Fatal(reason)
	}
	stack := firewallStack{rules}
	if stack.permits("INGRESS", src, dst, 6, portInterval{443, 443}) {
		t.Fatal("an unresolved selector cannot prove access")
	}
	if risk, err := stack.ingressRisk(context.Background(), src, dst, nil); err != nil || !risk {
		t.Fatalf("potential policy match must block a disconnect: %v %v", risk, err)
	}
}

func TestSecureTagsRespectInterfaceScopeAndBindingEvidence(t *testing.T) {
	front := &gcpNetwork{name: "front", id: 101}
	back := &gcpNetwork{name: "back", id: 102}
	endpoint := firewallEndpoint{
		network: front, region: "us-central1",
		prefix: netip.MustParsePrefix("10.0.0.12/32"), tagValues: map[string]bool{"tagValues/67": true},
	}
	active := secureTag{value: "tagValues/67", network: "101", region: "us-central1"}
	rule := firewallRule{direction: "INGRESS", srcSecureTags: []secureTag{active}}
	if match := rule.coverage("INGRESS", endpoint, firewallEndpoint{network: back}); match != fullMatch {
		t.Fatalf("expected verified source binding, got %v", match)
	}
	endpoint.network = back
	if match := rule.coverage("INGRESS", endpoint, firewallEndpoint{network: front}); match != noMatch {
		t.Fatalf("binding leaked into a different interface network: %v", match)
	}
	endpoint.network = front
	endpoint.region = "us-east1"
	if match := secureTagCoverage([]secureTag{active}, endpoint); match != noMatch {
		t.Fatalf("regional source tag matched across regions: %v", match)
	}
	endpoint.region = "us-central1"
	endpoint.tagValues = nil
	if match := secureTagCoverage([]secureTag{active}, endpoint); match != partialMatch {
		t.Fatalf("unknown binding produced a definitive match: %v", match)
	}
	endpoint.tagValues = map[string]bool{}
	if match := secureTagCoverage([]secureTag{active}, endpoint); match != noMatch {
		t.Fatalf("an unbound VM matched: %v", match)
	}
	if match := secureTagCoverage([]secureTag{{inactive: true}}, firewallEndpoint{network: front}); match != noMatch {
		t.Fatalf("ineffective tag matched a subnet: %v", match)
	}
}

func TestAddressGroupCoverageDistinguishesEmptyMissingAndComplete(t *testing.T) {
	const first = "projects/fixture-a/locations/global/addressGroups/first"
	const second = "projects/fixture-a/locations/global/addressGroups/second"
	const empty = "projects/fixture-a/locations/global/addressGroups/empty"
	const unavailable = "projects/fixture-a/locations/global/addressGroups/unavailable"
	f := &gcpFirewalls{project: "fixture-a", addressGroups: map[string][]netip.Prefix{
		first:       {netip.MustParsePrefix("10.0.1.0/25")},
		second:      {netip.MustParsePrefix("10.0.1.128/25")},
		empty:       {},
		unavailable: nil,
	}}
	endpoint := firewallEndpoint{prefix: netip.MustParsePrefix("10.0.1.0/24")}
	for _, tc := range []struct {
		name string
		refs []string
		want matchCoverage
	}{
		{"merged sibling CIDRs", []string{second, first}, fullMatch},
		{"partial coverage", []string{second}, partialMatch},
		{"verified empty group", []string{empty}, noMatch},
		{"unavailable group", []string{unavailable}, partialMatch},
		{"unavailable alternative with full CIDR coverage", []string{first, second, unavailable}, fullMatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges, unknown := f.expandAddressGroups(context.Background(), "", nil, tc.refs)
			if match := addressCoverage(endpoint, ranges, true, unknown, nil, false); match != tc.want {
				t.Fatalf("address coverage = %v, want %v", match, tc.want)
			}
		})
	}
}
