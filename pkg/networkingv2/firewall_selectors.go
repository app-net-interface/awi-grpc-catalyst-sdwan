package networkingv2

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	resources "google.golang.org/api/cloudresourcemanager/v3"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
	googlehttp "google.golang.org/api/transport/http"
)

type secureTag struct {
	value    string
	network  string // Verified name or numeric network ID in the enrolled project.
	region   string
	inactive bool
}

func secureTagCoverage(tags []secureTag, endpoint firewallEndpoint) matchCoverage {
	result := noMatch
	for _, tag := range tags {
		if tag.inactive || (tag.region != "" && tag.region != endpoint.region) {
			continue
		}
		if tag.network != "" && endpoint.network != nil &&
			tag.network != endpoint.network.name && tag.network != strconv.FormatUint(endpoint.network.id, 10) {
			continue
		}
		if endpoint.tagValues == nil || tag.value == "" || endpoint.network == nil {
			// A subnet or an unavailable binding can contain a matching VM.
			result = partialMatch
		} else if endpoint.tagValues[tag.value] {
			return fullMatch
		}
	}
	return result
}

var (
	projectNumberName = regexp.MustCompile(`^projects/[1-9][0-9]*$`)
	tagValueName      = regexp.MustCompile(`^tagValues/[1-9][0-9]*$`)
	tagKeyName        = regexp.MustCompile(`^tagKeys/[1-9][0-9]*$`)
	namespacedTag     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*/[a-zA-Z0-9][a-zA-Z0-9_.-]*/[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	networkTagURL     = regexp.MustCompile(`^https://(?:www\.googleapis\.com|compute\.googleapis\.com)/compute/[a-z0-9_]+/(projects/[a-z0-9-]+/global/networks/[a-z0-9-]+)$`)
	addressGroupName  = regexp.MustCompile(`^(projects/[a-z0-9-]+|organizations/[1-9][0-9]*)/locations/([a-z][a-z0-9-]*)/addressGroups/[a-zA-Z][a-zA-Z0-9_-]{0,62}$`)
)

func (f *gcpFirewalls) enrolledProject(ctx context.Context) (*resources.Project, string, error) {
	if f.projectInfo != nil {
		return f.projectInfo, "", nil
	}
	project, err := f.service.resources.Projects.Get("projects/" + f.project).Context(ctx).Do()
	if err != nil {
		return nil, "", err
	}
	if project == nil || project.ProjectId != f.project || !projectNumberName.MatchString(project.Name) {
		return nil, "the GCP project ancestry does not match the enrolled project", nil
	}
	f.projectInfo = project
	return project, "", nil
}

func (f *gcpFirewalls) projectMatches(ctx context.Context, ref string) matchCoverage {
	if ref == "projects/"+f.project {
		return fullMatch
	}
	if !projectNumberName.MatchString(ref) {
		return noMatch
	}
	project, _, _ := f.enrolledProject(ctx)
	if project == nil {
		return partialMatch
	}
	if project.Name != ref {
		return noMatch
	}
	return fullMatch
}

func (f *gcpFirewalls) organizationMatches(ctx context.Context, ref string) matchCoverage {
	if reason, err := f.loadAncestry(ctx); reason != "" || err != nil {
		return partialMatch
	}
	if _, ok := f.ancestry[ref]; ok {
		return fullMatch
	}
	return noMatch
}

func (f *gcpFirewalls) resolveSecureTags(ctx context.Context, refs []*compute.FirewallPolicyRuleSecureTag, region string) []secureTag {
	tags := make([]secureTag, 0, len(refs))
	for _, ref := range refs {
		tag := secureTag{region: region}
		if ref != nil {
			switch ref.State {
			case "INEFFECTIVE":
				tag.inactive = true
			case "EFFECTIVE":
				tag = f.secureTag(ctx, ref.Name)
				tag.region = region
			}
		}
		tags = append(tags, tag)
	}
	return tags
}

func (f *gcpFirewalls) secureTag(ctx context.Context, name string) secureTag {
	if tag, ok := f.secureTags[name]; ok {
		return tag
	}
	if f.secureTags == nil {
		f.secureTags = make(map[string]secureTag)
	}
	f.secureTags[name] = f.readSecureTag(ctx, name)
	return f.secureTags[name]
}

func (f *gcpFirewalls) readSecureTag(ctx context.Context, name string) secureTag {
	var keyRef string
	valueRef := name
	if key, value, ok := strings.Cut(name, "/tagValues/"); ok && tagKeyName.MatchString(key) {
		keyRef, valueRef = key, "tagValues/"+value
	}
	var value *resources.TagValue
	var err error
	switch {
	case tagValueName.MatchString(valueRef):
		value, err = f.service.resources.TagValues.Get(valueRef).Context(ctx).Do()
	case namespacedTag.MatchString(name):
		value, err = f.service.resources.TagValues.GetNamespaced().Name(name).Context(ctx).Do()
	default:
		return secureTag{}
	}
	if err != nil || value == nil || !tagValueName.MatchString(value.Name) || !tagKeyName.MatchString(value.Parent) ||
		(tagValueName.MatchString(valueRef) && value.Name != valueRef) || (keyRef != "" && value.Parent != keyRef) ||
		(!tagValueName.MatchString(valueRef) && value.NamespacedName != name) {
		return secureTag{}
	}
	if f.tagKeys == nil {
		f.tagKeys = make(map[string]*resources.TagKey)
	}
	key, cached := f.tagKeys[value.Parent]
	if !cached {
		key, err = f.service.resources.TagKeys.Get(value.Parent).Context(ctx).Do()
		if err != nil || key == nil || key.Name != value.Parent || key.Purpose != "GCE_FIREWALL" {
			key = nil
		}
		f.tagKeys[value.Parent] = key
	}
	if key == nil {
		return secureTag{}
	}
	if len(key.PurposeData) != 1 {
		return secureTag{}
	}
	if spec, ok := key.PurposeData["network"]; ok {
		ref := strings.Split(spec, "/")
		if full := networkTagURL.FindStringSubmatch(spec); full != nil {
			parts := strings.Split(full[1], "/")
			ref = []string{parts[1], parts[4]}
		}
		if len(ref) != 2 || (!gcpResourceName.MatchString(ref[0]) && !positiveNumber(ref[0])) ||
			(!gcpResourceName.MatchString(ref[1]) && !positiveNumber(ref[1])) {
			return secureTag{}
		}
		switch f.projectMatches(ctx, "projects/"+ref[0]) {
		case fullMatch:
			return secureTag{value: value.Name, network: ref[1]}
		case noMatch:
			return secureTag{inactive: true}
		}
	} else if key.PurposeData["organization"] == "auto" && strings.HasPrefix(key.Parent, "organizations/") {
		switch f.organizationMatches(ctx, key.Parent) {
		case fullMatch:
			return secureTag{value: value.Name}
		case noMatch:
			return secureTag{inactive: true}
		}
	}
	return secureTag{}
}

func positiveNumber(text string) bool {
	value, err := strconv.ParseUint(text, 10, 64)
	return err == nil && value > 0 && strconv.FormatUint(value, 10) == text
}

func (f *gcpFirewalls) vmTagValues(ctx context.Context, endpoint firewallEndpoint) map[string]bool {
	if endpoint.instance == nil || endpoint.instance.Id == 0 || !gcpResourceName.MatchString(endpoint.zone) {
		return nil
	}
	project, _, _ := f.enrolledProject(ctx)
	if project == nil {
		return nil
	}
	parent := "//compute.googleapis.com/" + project.Name + "/zones/" + endpoint.zone + "/instances/" +
		strconv.FormatUint(endpoint.instance.Id, 10)
	if values, ok := f.vmTags[parent]; ok {
		return values
	}
	if f.vmTags == nil {
		f.vmTags = make(map[string]map[string]bool)
	}
	f.vmTags[parent] = f.readVMTagValues(ctx, endpoint.zone, parent)
	return f.vmTags[parent]
}

func (f *gcpFirewalls) readVMTagValues(ctx context.Context, zone, parent string) map[string]bool {
	api, err := resources.NewService(ctx, option.WithHTTPClient(f.service.http),
		option.WithEndpoint("https://"+zone+"-cloudresourcemanager.googleapis.com/"))
	if err != nil {
		return nil
	}
	values := make(map[string]bool)
	pages := 0
	err = api.TagBindings.List().Parent(parent).Pages(ctx, func(response *resources.ListTagBindingsResponse) error {
		pages++
		if response == nil || pages > 16 {
			return errors.New("incomplete or excessive tag binding pages")
		}
		for _, binding := range response.TagBindings {
			if binding == nil || binding.Parent != parent || !tagValueName.MatchString(binding.TagValue) {
				return errors.New("unverified direct tag binding")
			}
			values[binding.TagValue] = true
		}
		return nil
	})
	if err != nil {
		return nil
	}
	return values
}

func (f *gcpFirewalls) expandAddressGroups(ctx context.Context, region string, ranges []netip.Prefix, refs []string) ([]netip.Prefix, bool) {
	location := region
	if location == "" {
		location = "global"
	}
	unknown := false
	for _, ref := range refs {
		prefixes, ok := f.addressGroup(ctx, location, ref)
		unknown = unknown || !ok
		ranges = append(ranges, prefixes...)
	}
	return compactPrefixes(ranges), unknown
}

func (f *gcpFirewalls) addressGroup(ctx context.Context, location, ref string) ([]netip.Prefix, bool) {
	name := strings.TrimPrefix(ref, "https://networksecurity.googleapis.com/")
	name = strings.TrimPrefix(strings.TrimPrefix(name, "/"), "v1/")
	match := addressGroupName.FindStringSubmatch(name)
	if match == nil || match[2] != location {
		return nil, false
	}
	scope := match[1]
	if strings.HasPrefix(scope, "organizations/") {
		if f.organizationMatches(ctx, scope) != fullMatch {
			return nil, false
		}
	} else if f.projectMatches(ctx, scope) != fullMatch {
		return nil, false
	}
	if f.addressGroups == nil {
		f.addressGroups = make(map[string][]netip.Prefix)
	}
	prefixes, cached := f.addressGroups[name]
	if !cached {
		prefixes = f.readAddressGroup(ctx, name)
		f.addressGroups[name] = prefixes
	}
	return prefixes, prefixes != nil
}

func (g *gcpClients) addressGroupClient(ctx context.Context) (*http.Client, error) {
	g.addressMu.Lock()
	defer g.addressMu.Unlock()
	if g.addresses == nil {
		// Network Security's get method requires this OAuth scope. The
		// client is only used for GET and IAM should grant addressGroups.get.
		client, _, err := googlehttp.NewClient(context.WithoutCancel(ctx), option.WithScopes(compute.CloudPlatformScope))
		if err != nil {
			return nil, err
		}
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		g.addresses = client
	}
	return g.addresses, nil
}

func (f *gcpFirewalls) readAddressGroup(ctx context.Context, name string) []netip.Prefix {
	client, err := f.service.addressGroupClient(ctx)
	if err != nil {
		return nil
	}
	endpoint := &url.URL{Scheme: "https", Host: "networksecurity.googleapis.com", Path: "/v1/" + name}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil
	}
	response, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer response.Body.Close()
	var group struct {
		Name  string
		Type  string
		Items []string
	}
	const maxBody = 1 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if response.StatusCode != http.StatusOK || err != nil || len(body) > maxBody ||
		json.Unmarshal(body, &group) != nil || len(group.Items) > 1000 ||
		(group.Type != "IPV4" && group.Type != "IPV6") || !f.sameAddressGroup(ctx, name, group.Name) {
		return nil
	}
	prefixes := make([]netip.Prefix, 0, len(group.Items))
	for _, item := range group.Items {
		prefix, err := netip.ParsePrefix(item)
		if err != nil {
			address, err := netip.ParseAddr(item)
			if err != nil || address.Zone() != "" {
				return nil
			}
			prefix = netip.PrefixFrom(address, address.BitLen())
		}
		if prefix.Addr().Is4() != (group.Type == "IPV4") {
			return nil
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes
}

func (f *gcpFirewalls) sameAddressGroup(ctx context.Context, request, response string) bool {
	if request == response {
		return true
	}
	expected, actual := addressGroupName.FindStringSubmatch(request), addressGroupName.FindStringSubmatch(response)
	return expected != nil && actual != nil && strings.HasPrefix(expected[1], "projects/") &&
		f.projectMatches(ctx, actual[1]) == fullMatch &&
		strings.TrimPrefix(request, expected[1]) == strings.TrimPrefix(response, actual[1])
}

func compactPrefixes(prefixes []netip.Prefix) []netip.Prefix {
	sort.Slice(prefixes, func(i, j int) bool {
		if order := prefixes[i].Addr().Compare(prefixes[j].Addr()); order != 0 {
			return order < 0
		}
		return prefixes[i].Bits() < prefixes[j].Bits()
	})
	result := prefixes[:0]
	for _, prefix := range prefixes {
		for len(result) > 0 {
			last := result[len(result)-1]
			if containsPrefix(last, prefix) {
				prefix = netip.Prefix{}
				break
			}
			if last.Bits() != prefix.Bits() || prefix.Bits() == 0 {
				break
			}
			parent := netip.PrefixFrom(prefix.Addr(), prefix.Bits()-1).Masked()
			if !parent.Contains(last.Addr()) {
				break
			}
			prefix = parent
			result = slices.Delete(result, len(result)-1, len(result))
		}
		if prefix.IsValid() {
			result = append(result, prefix)
		}
	}
	return result
}
