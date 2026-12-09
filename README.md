# awi-grpc-catalyst-sdwan

This is the AWI GRPC plugin for Cisco catalyst SDWAN. This plugin can run independently on your laptop or run within your Kubernetes cluster as part of AWI Operator.

## Running

Check out the code and from your CLI pass Catalyst SDWAN auth parameters in command line, or as environment variables.

VMANAGE_USERNAME=<your_username> VMANAGE_PASSWORD=<your_password> make run

Use config.yaml in the root directory for configuration .

### Configuration

Below is the sample configuration in YAML:

```yaml
controllers:
  sdwan:
    controller_connection_retries: 200 # How many times to try before giving up
    name: cisco-sdwan.                 # Controller name
    retries_interval: 5s               # Retry frequency
    secure_connection: false           # Set it to false for self signed certificates.
    url: https://<<catalyst-sdwan-controller-host-name>>:<port>/ # SDWAN controller URL
    vendor: cisco
globals:
  #hostname: 127.0.0.1                 # if empty listen on all available IP addresses
  port: 50051                          # GRPC port number
  controller_connection_retries: 100
  db_name: awi.db                      # Local database port for storing state.
  #log_file: awi.log                   # Log file name
  log_level: DEBUG                     # Log level
  retries_interval: 2s
  secure_connection: false
  #kube_config_file: kubeconfig
```

## Docker instructions

### Building and pushing image

Check out `awi-grpc` next to this repository so the build can use the local v2 contract.

```sh
make docker-image IMAGE_NAME=<your-repo>/<name> IMAGE_TAG=<tag>
```

To build and push the image, use `make publish` with the same image name and tag.

### Read-only networking v2

The controller serves v2 on its existing gRPC listener when `AWI_V2_CONFIG_FILE` points to the v2 JSON configuration. With the full Helm chart, set `Catalyst-SDWAN-AWI-Plugin.config.networkingV2Secret` to a Secret in the release namespace containing the `config.json` key. The chart mounts the file and enables the v2 Envoy routes.

```json
{
  "infra_guard_address": "awi-infra-guard:50052",
  "workspaces": {
    "platform": {
      "token_sha256": "<64 hexadecimal characters>",
      "authorities": [
        { "provider": "gcp", "account_id": "example-project", "region": "global" },
        { "provider": "aws", "account_id": "111111111111", "partition": "aws", "region": "us-east-1" }
      ]
    }
  }
}
```

Use a random bearer token for each workspace and store its SHA-256 digest in the Secret. Send the token in `Authorization: Bearer …` with that workspace ID. Use TLS termination for clients outside the local port-forward. The configured Infra Guard is a trusted internal endpoint and must expose gRPC reflection. Restart the controller after changing the Secret.

The backend reads scoped AWS and GCP VPCs from Infra Guard and includes observed GCP subnet CIDRs. The live planner previews bidirectional GCP peering within one project when the observed address ranges are present and disjoint.

For application and disconnect previews on the direct AWI connector, add a `links` array to the owning workspace. Bind each existing v1 connection ID to its GCP project and its two native VPC IDs, in the stored orientation. The v2 planner uses the configured `id` in `link_ids`. The controller checks the binding against a running controller record and both endpoints against scoped Infra Guard inventory. The binding is the operator's ownership assertion because v1 connection records lack project and workspace fields. Each v1 connection ID may be enrolled once across all workspaces.

```json
{
  "links": [
    {
      "id": "frontend-backend",
      "connection_id": "101:102",
      "project_id": "example-project",
      "source_vpc_id": "101",
      "destination_vpc_id": "102"
    }
  ],
  "access_policies": [
    {
      "ref": { "policy_id": "https", "revision": "1" },
      "default_action": "ACCESS_ACTION_DENY",
      "rules": [
        {
          "priority": 10,
          "action": "ACCESS_ACTION_ALLOW",
          "ip_protocol": 6,
          "ports": [{ "first": 443, "last": 443 }]
        }
      ]
    }
  ]
}
```

Application previews resolve GCP VM and subnet selectors separately on each endpoint. Supply a workspace policy ID and revision from `access_policies`. Publish policy edits under a new revision. The direct adapter accepts explicit TCP and UDP allow port ranges with a default-deny policy. The controller rejects either preview when it finds recorded application dependencies, a reverse connection record, or a broad default allow rule.

Both previews read Compute Engine at request time. The controller verifies the enrolled network IDs and reciprocal active AWI peering, then reads live subnet details and the regional effective firewall rules. Application previews require source egress and destination ingress to allow the full requested TCP or UDP port ranges. For VM selectors the check uses the instance's primary IPv4 address on the enrolled network. For subnet selectors it checks the live primary and secondary ranges. This check describes the requested traffic under the current rules. It does not evaluate ports outside the request.

Both previews evaluate hierarchical firewall policies, regional system policies, global and regional network policies, and classic VPC rules in Google Cloud's effective order. The controller verifies organization-to-folder order when multiple hierarchical policies apply and honors the network's classic rule enforcement setting. Each policy evaluates enabled rules by priority. A matching `goto_next` skips the rest of that policy. A matching `allow` or `deny` decides the traffic. Classic VPC denies win ties.

Disconnect previews reject links where ingress could allow new traffic across either side of the peering. The check covers private IPv4 subnet routes and evaluates rule conditions for each direction. Application previews require a supported, provable allow decision across the full selection. IPv6 peering, exchanged custom routes, and ambiguous policy order block previews. The checks use configured rules for new connections and leave existing sessions and traffic usage outside the assessment.

The evaluator loads source and destination address groups referenced by effective rules, including project-scoped and organization-scoped groups. It combines resolved members with explicit IP ranges and distinguishes an empty group from an unavailable or unverified one. For secure tags it verifies the tag key's firewall purpose and VPC or organization scope. For a VM selector it checks direct bindings using the zonal Resource Manager endpoint. A subnet can contain VMs with different bindings, so a tag that could match a VM in the subnet remains a possible match. Ineffective tags and verified scope mismatches cannot match. Missing evidence, unsupported dynamic selectors, and security inspection block a preview when they can change its outcome. [Secure tags](https://docs.cloud.google.com/firewall/docs/tags-firewalls-overview) · [Address groups](https://docs.cloud.google.com/firewall/docs/address-groups-firewall-policies)

The controller uses Application Default Credentials with read-only Compute and Resource Manager access. Grant `compute.networks.get`, `compute.subnetworks.get`, `compute.instances.get`, `compute.networks.getEffectiveFirewalls`, and `compute.networks.getRegionEffectiveFirewalls` on the enrolled project. Secure tag resolution uses `compute.instances.listTagBindings`, `resourcemanager.tagKeys.get`, and `resourcemanager.tagValues.get`. The controller uses `resourcemanager.projects.get` to resolve numeric project IDs and project ancestry. Organization scope and policy ancestry also require `resourcemanager.folders.get` where the project has folder ancestors. Resolving multiple inherited policies also requires `compute.firewallPolicies.get`. Network Security requires the Cloud Platform OAuth scope for its address-group GET endpoint. Grant `networksecurity.addressGroups.get` for the referenced groups. [Regional effective firewall permissions](https://docs.cloud.google.com/firewall/docs/manage-regional-firewall-policies#get_effective_firewall_rules_for_a_region_of_a_network) · [Address group GET permissions](https://docs.cloud.google.com/firewall/docs/reference/network-security/rest/v1/projects.locations.addressGroups/get)

Use `/grpc/awi.networking.v2.ConnectivityService/PlanApplicationConnection` and `/grpc/awi.networking.v2.ConnectivityService/PlanDisconnect` through Envoy. Both RPCs are read-only.

### Running docker image

The awi-grpc-catalyst-sdwan accepts following files:

* /root/config/config.yaml - the configuration file
* /root/.aws/credentials - the credentials for AWS
* /app/gcp-key/gcp-key.json - the credentials for GCP
* /root/.kube/config - configuration and credentials for k8s cluster

In order tp configure and gain access for different providers for awi-grpc-catalyst-sdwan
one need to mount these files while starting container.

To configure VMANAGE Credentials, specify the following environment variables for the container:

* VMANAGE_USERNAME
* VMANAGE_PASSWORD

## Contributing

Thank you for interest in contributing! Please refer to our
[contributing guide](CONTRIBUTING.md).

## License

awi-grpc-catalyst-sdwan is released under the Apache 2.0 license. See
[LICENSE](./LICENSE).

awi-grpc-catalyst-sdwan is also made possible thanks to
[third party open source projects](NOTICE).
