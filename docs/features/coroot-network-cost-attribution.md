# Pod network cost attribution with coroot-node-agent

|                    |                                                                                                                                                                                                                                                                                  |
| ------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Owner              | Team Cirrus                                                                                                                                                                                                                                                                      |
| Reviewers          | Kubernetes team, Billing team, Product                                                                                                                                                                                                                                           |
| Ticket             | none assigned                                                                                                                                                                                                                                                                    |
| Date               | 2026-12-16                                                                                                                                                                                                                                                                       |
| Status             | Draft                                                                                                                                                                                                                                                                            |
| Decision requested | Approve this design for integrating coroot-node-agent: the agent ships its two TCP byte counters unchanged, the operator supplies a CIDR table in chart values, and the platform classifies and sums. The platform and Billing teams agree to the work listed under Dependencies |

## Summary

Cloud providers bill data transfer per node. A cluster of 10 nodes running 200 pods
produces 10 data-transfer line items. The bill does not identify the workload that caused
a cross-zone, cross-region, or internet egress charge, so the charge cannot be reduced or
allocated to a team or a workload.

The open-source coroot-node-agent reports TCP bytes per container and per destination
address. This design deploys it unmodified. The agent chart adds a DaemonSet, a scrape job,
and metric filter entries. The platform classifies each destination against an
operator-supplied table of address ranges and produces per-pod network bytes by traffic
type. CloudZero maintains no eBPF code.

The integration check on a test cluster is estimated at 2–3 days and the chart change at
3–5 days. The platform work is not estimated.

## Problem

Cloud providers bill data transfer per instance or per VPC. The Cost and Usage Report,
Azure Cost Management export, and GCP billing export each carry one data-transfer line per
node. Kubernetes places many pods from many teams on that node.

The CloudZero agent attributes CPU and memory to pods. Its network data is limited to
cAdvisor's per-pod byte totals, which carry no destination. Same-zone traffic is free and cross-zone
traffic is charged, so a total without a destination cannot be priced.

Evidence of customer demand and of data-transfer spend as a share of customer bills has
not been gathered. See R1.

## Goals

- Per-pod TCP bytes labelled same-zone, cross-zone, cross-region, or NAT-bound, on AWS
  clusters.
- The only input from the cluster operator is a static table of private address ranges.
- No eBPF code and no fork owned by CloudZero.
- Off by default. No effect on CPU and memory collection when off, or when the node agent
  fails.

## Non-goals

- UDP bytes.
- Attributing bytes to the pod that accepted a connection.
- Discovering address ranges from the cloud provider's API.
- Telling same-zone from cross-zone traffic where a subnet spans zones (GCP, Azure, overlay
  pod networks).
- DNS, HTTP, or other application-protocol detail.
- Windows nodes.
- Replacing cAdvisor as the source of CPU and memory metrics.

## Proposal

### Data flow: metrics and labels at each hop

The diagram lists the metrics and labels present at each stage between the node agent and
the platform.

```text
coroot-node-agent                     DaemonSet, one pod per node, unmodified upstream image
  │  GET /metrics
  │  container_net_tcp_bytes_sent_total{container_id, destination, actual_destination}
  │  container_net_tcp_bytes_received_total{container_id, destination, actual_destination}
  ▼
CloudZero agent scrape job            keeps those two metrics, adds node and node_ip
  │  remote_write
  ▼
collector                             cost metric filter admits both metrics, names and values unchanged
  │  metric files
  ▼
shipper → CloudZero platform          classifies each destination with the CIDR table, sums per pod

config loader job → CloudZero platform    posts the chart values, which hold the CIDR table
```

A single block of chart values enables the integration and contains the CIDR table.

```yaml
integrations:
  coroot:
    enabled: false
    nodeAgent:
      # false scrapes a coroot-node-agent the cluster operator installed.
      deploy: true
      image:
        repository: ghcr.io/coroot/coroot-node-agent
        tag: "" # pinned by the chart
    scrapeInterval: 60s
    # Private address ranges the cluster uses or routes to. The most specific match wins.
    # A public address outside this table is leaving through the source subnet's exit.
    cidrs:
      # Subnets that hold the cluster's nodes and pods.
      - cidr: 10.0.0.0/19
        zone: use1-az1
        region: us-east-1
        exit: nat
      - cidr: 10.0.32.0/19
        zone: use1-az2
        region: us-east-1
        exit: nat
      - cidr: 10.0.64.0/22
        zone: use1-az1
        region: us-east-1
        exit: internet-gateway
      # Peered VPC in another account.
      - cidr: 10.8.0.0/16
        region: us-west-2
        account: "210987654321"
        kind: peering
      # On-premises network.
      - cidr: 192.168.0.0/16
        kind: vpn
      # S3 gateway endpoint prefix list.
      - cidr: 52.216.0.0/15
        region: us-east-1
        kind: gateway-endpoint
      # Interface endpoint address.
      - cidr: 10.0.5.17/32
        zone: use1-az1
        region: us-east-1
        kind: interface-endpoint
```

The node agent supplies the kernel-level collection described in
[Node Agent Design — Network Cost Attribution via eBPF](https://docs.google.com/document/d/1Z0tsAOWe5HAkP0gl1BRM9nf66C6yxFph).

coroot-node-agent metrics are shipped under their original names. All changes in this
repository are in the Helm chart. No Go code is changed.

### Components

The integration consists of the following components. The table gives the location and function of each.

| Component                   | Location                                                              | What it does                                                                                                  |
| --------------------------- | --------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------- |
| coroot-node-agent DaemonSet | `helm/templates/coroot-daemonset.yaml`                                | Runs the upstream Apache-2.0 image, privileged with `hostPID`, on every worker node                           |
| Scrape job                  | `helm/templates/_cm_helpers.tpl`, `helm/templates/_alloy_helpers.tpl` | Scrapes each node agent pod, keeps the two byte counters, attaches the node's name and address                |
| Cost metric filter          | `metricFilters.cost` in `helm/templates/_defaults.tpl`                | Admits the two metric names and the labels `container_id`, `destination`, `actual_destination`, and `node_ip` |
| CIDR table                  | `integrations.coroot.cidrs` in `helm/values.yaml`                     | Maps private address ranges to a zone, region, account, exit, and kind                                        |
| Config loader job           | `app/functions/cluster-config/loader/`                                | Posts the chart values, which hold the CIDR table, to the platform. Unchanged                                 |
| CloudZero platform          | outside this repository                                               | Classifies each destination and sums bytes per pod                                                            |

The chart adds a scrape job for coroot-node-agent pods. The collector, the shipper, and the
config loader are unchanged.

The following diagram shows the relationships between the components.

```mermaid
flowchart LR
    subgraph node["Worker node"]
        kernel["Linux kernel tracepoints"]
        coroot["coroot-node-agent"]
    end
    subgraph chart["CloudZero agent chart"]
        scrape["Scrape job"]
        collector["Collector"]
        shipper["Shipper"]
        loader["Config loader job"]
        cidrs["CIDR table in chart values"]
    end
    k8s["Kubernetes API"]
    platform["CloudZero platform"]

    kernel -->|"TCP connection and byte events"| coroot
    k8s -->|"pod list and node addresses"| scrape
    scrape -->|"GET /metrics"| coroot
    scrape -->|"remote_write"| collector
    collector -->|"metric files"| shipper
    shipper -->|"upload"| platform
    cidrs --> loader
    loader -->|"chart values"| platform
```

### One scrape cycle

The sequence applies to one node for one scrape interval. It includes the case where the
node agent does not respond.

```mermaid
sequenceDiagram
    participant Scrape as Scrape job
    participant Coroot as coroot-node-agent
    participant Collector
    participant Shipper
    participant Platform as CloudZero platform

    Scrape->>Coroot: GET /metrics
    alt node agent answers
        Coroot-->>Scrape: all coroot metrics
        Scrape->>Scrape: keep the two byte counters, add node and node_ip
        Scrape->>Collector: remote_write
        Collector->>Collector: cost metric filter admits both metrics
        Collector->>Shipper: metric files
        Shipper->>Platform: upload
        loop each series
            alt container_id is not a Kubernetes pod, or destination is loopback or link-local
                Platform->>Platform: ignore
            else destination matches a CIDR table entry
                Platform->>Platform: set traffic_type by comparing the entry with the source entry for node_ip
            else no entry, private address
                Platform->>Platform: set traffic_type to unknown
            else no entry, public address
                Platform->>Platform: set traffic_type to nat-bound or internet-direct from the source entry's exit
            end
        end
        Platform->>Platform: sum rate by pod and traffic_type, join to billing data
    else node agent is down or failed to load its eBPF programs
        Coroot--xScrape: no response
        Note over Scrape,Platform: No network samples for that node until the next successful scrape. CPU and memory metrics are unaffected.
    end
```

### Scrape job

The job discovers node agent pods by label. In federated mode each agent scrapes the pod
on its own node. In the other modes the single agent scrapes all of them.

- `metric_relabel_configs` keeps `container_net_tcp_bytes_sent_total` and
  `container_net_tcp_bytes_received_total` and drops every other coroot metric.
- The node name is copied to `node` and the node's address to `node_ip`. Both values are
  taken from pod discovery metadata.

### Collector

The collector's cost metric filter is a list of metric names and a list of label names. It
drops any metric or label not on them. The following entries are added in `helm/templates/_defaults.tpl`.

| List                              | Added                                                                          |
| --------------------------------- | ------------------------------------------------------------------------------ |
| `metricFilters.cost.name.exact`   | `container_net_tcp_bytes_sent_total`, `container_net_tcp_bytes_received_total` |
| `metricFilters.cost.labels.exact` | `container_id`, `destination`, `actual_destination`, `node_ip`                 |

`node` is on the label list. Metric names and values pass through unchanged, as they do
for cAdvisor's metrics.

The number of series shipped per node equals the number of (container, destination address
and port) pairs coroot-node-agent reports.

### Platform classification

Classification is performed by the platform backend. The agent does not classify. The
platform must do the following for each cluster.

- Read `integrations.coroot.cidrs` from the chart values that the config loader job posts.
- Store the table for the cluster and replace it when new values are posted.
- Use the stored table to classify every series of the two counters, as specified below.

The platform reads `namespace`, `pod`, and `container` from
`container_id="/k8s/<namespace>/<pod>/<container>"`. It ignores series whose `container_id`
does not start with `/k8s/`. Those are host processes and systemd units.

`actual_destination` is the address after Service DNAT, so a connection to a ClusterIP is
classified by the backend pod's address.

The platform looks up two addresses in the CIDR table. `node_ip` gives the source entry,
and the address in `actual_destination` gives the destination entry. The most specific
entry containing an address is used. The first matching row applies.

| Match                                                                     | `traffic_type`    |
| ------------------------------------------------------------------------- | ----------------- |
| No source entry                                                           | `unknown`         |
| Destination entry `zone` equals source `zone`                             | `same-zone`       |
| Destination entry `region` equals source `region`, and its `zone` differs | `cross-az`        |
| Destination entry `region` equals source `region`, and it has no `zone`   | `same-region`     |
| Destination entry `region` differs from source `region`                   | `cross-region`    |
| Destination entry has no `region`                                         | `private-other`   |
| No destination entry, private address (RFC 1918, RFC 6598, IPv6 ULA)      | `unknown`         |
| No destination entry, public address, source `exit` is `nat`              | `nat-bound`       |
| No destination entry, public address, source `exit` is `internet-gateway` | `internet-direct` |

`nat-bound` is assigned by elimination. The table lists every private range the cluster can
reach, so traffic to a public address outside the table is routed through the NAT gateway. It covers
traffic to the internet and traffic to the cloud provider's public service addresses.

Loopback and link-local destinations are ignored.

The platform computes the rate of each series and sums it by pod and `traffic_type`. A
corrected CIDR table can be applied to data already received.

### CIDR table

The cluster operator supplies the table at install time. It holds network layout that
changes only when the network changes, and it is the only input the classification needs
from the operator. Nothing is discovered at run time.

The config loader job posts the chart values to the platform on install and upgrade. The
table is part of those values. The platform backend must extract it and use it, as
specified under Platform classification. The agent does not read the table.

Each table entry has the following fields.

| Field     | Required                            | Meaning                                                                                                    |
| --------- | ----------------------------------- | ---------------------------------------------------------------------------------------------------------- |
| `cidr`    | yes                                 | The address range                                                                                          |
| `zone`    | for subnets that belong to one zone | The zone. On AWS this is the AZ ID, such as `use1-az1`                                                     |
| `region`  | for cloud ranges                    | The region                                                                                                 |
| `account` | no                                  | The owning account                                                                                         |
| `exit`    | for subnets that hold nodes         | How the subnet reaches public addresses: `nat` or `internet-gateway`                                       |
| `kind`    | no                                  | How the range is reached: `peering`, `transit-gateway`, `vpn`, `gateway-endpoint`, or `interface-endpoint` |

The table must contain the following entries.

- Each subnet used by the cluster's nodes and pods, with `zone`, `region`, and `exit`.
- Each peered VPC, cross-account VPC, and on-premises range the cluster routes to, with
  `region`, `account`, and `kind` where they apply.
- The cluster's service range, and its pod range where pods use an overlay network.

The table may contain the following entries.

- The prefix-list ranges of S3 and DynamoDB gateway endpoints, with
  `kind: gateway-endpoint`. These are public addresses that are not routed through the NAT
  gateway. If omitted, their traffic is classified as `nat-bound`.
- The address of each interface endpoint, with `kind: interface-endpoint`. If omitted, its
  traffic is classified as traffic inside the VPC.

A node's or pod's zone is determined by the subnet that contains its address. Creating or
deleting nodes and pods does not change the table.

AWS zone names such as `us-east-1a` refer to different physical zones in different
accounts. AZ IDs refer to the same zone in every account, so the table uses AZ IDs.

The table contents are available from the operator's Terraform state and from
`aws ec2 describe-subnets`. The table can be generated from either.

#### Coverage by cloud

The information the table can provide depends on how each cloud provider assigns subnets to zones.

| Cloud                | The table provides                            | The table does not provide                                                                                                                                                                                        |
| -------------------- | --------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| AWS with the VPC CNI | Zone, region, account, `nat-bound`, endpoints | The cloud provider's public service ranges, which change often. The platform can match them from the address in `actual_destination`                                                                              |
| Azure                | Region, peered VNets, exit type               | Zone, because a subnet spans every zone in its region. Whether Azure bills traffic between zones is unconfirmed (R9). AKS clusters also exit through a load balancer or a firewall, which need more `exit` values |
| GCP                  | Region, peered networks, `nat-bound`          | Zone, because a subnet spans every zone in its region, and GCP bills traffic between zones. Pod-to-pod zone needs each node's pod range and zone from the Kubernetes API                                          |

Where the table cannot provide the zone, the operator lists the range with a `region` and
no `zone`. Its traffic is reported as `same-region`. The bytes are counted per pod, and the
split between same-zone and cross-zone is not known.

### What coroot-node-agent does not report

- UDP bytes. Only TCP byte counters exist.
- Bytes on connections a container accepted. The counters are keyed by destination, so
  both directions of a connection are attributed to the pod that opened it.
- A zone, region, or traffic type on any network metric.

### Security and footprint

The node agent pod is privileged, uses `hostPID`, and mounts `/sys/kernel/tracing`,
`/sys/kernel/debug`, and `/sys/fs/cgroup`. Clusters that enforce the restricted Pod
Security Standard reject it, so `integrations.coroot.enabled` defaults to `false`.

The DaemonSet sets the flags that disable log parsing, L7 tracing, profiling, and the
ICMP pinger. Only the TCP connection tracking is used.

The minimum kernel is 4.16 with `CONFIG_BPF_EVENTS=y`.

## Alternatives considered

These options were considered for getting per-pod network bytes.

| Option                                                                                                                                                     | What it adds                                                                                         | What it costs                                                                                                                          |
| ---------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------- |
| A. Deploy unmodified coroot-node-agent (chosen)                                                                                                            | Per-pod TCP bytes by destination, with a chart-only change in the agent                              | One series per container and destination leaves the cluster; no UDP; zone only where a subnet belongs to one zone                      |
| B. Build a CloudZero eBPF node agent on Coroot's code, as in the [Node Agent Design](https://docs.google.com/document/d/1Z0tsAOWe5HAkP0gl1BRM9nf66C6yxFph) | UDP, classification and per-pod sums on the node, pod address to zone lookup from the Kubernetes API | A new privileged binary with six subsystems, tests across a kernel version matrix, and a fork that must be updated as upstream changes |
| C. Use cAdvisor's per-pod network counters alone                                                                                                           | No new component                                                                                     | No destination, so no traffic type and no price                                                                                        |

Option A is selected. Option B was evaluated first and rejected. The decision is recorded below.

### Decision: coroot-node-agent, not a CloudZero eBPF agent

coroot-node-agent is used for kernel-level network collection. CloudZero does not build an
eBPF agent.

The decision is based on research into building a CloudZero eBPF agent, recorded in the
[Node Agent Design](https://docs.google.com/document/d/1Z0tsAOWe5HAkP0gl1BRM9nf66C6yxFph).
The research evaluated kprobe socket capture, tc hooks on veth interfaces, XDP packet
inspection, and kernel tracepoints. A CloudZero prototype used the same tracepoint design
as coroot-node-agent.

The research produced the following findings.

- coroot-node-agent's collection is more complete than the prototype's. It handles kernel
  version portability, conntrack lookup of Service destinations, and event buffer
  management, and it is used in production clusters.
- coroot-node-agent reports the TCP data that network cost attribution requires. This is
  bytes per container and destination, with the destination resolved through Service DNAT. It does
  not report UDP bytes.
- coroot-node-agent also reports per-container CPU and memory. It is therefore a candidate
  replacement for cAdvisor as the source of those metrics. This proposal does not replace
  cAdvisor.

## Risks and unknowns

Each risk has an owner and a recommended default that applies if no one decides otherwise.

| #   | Risk or unknown                                                                                                                                                                                           | Owner                    | Recommended default                                                                                             |
| --- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------ | --------------------------------------------------------------------------------------------------------------- |
| R1  | No evidence gathered of customer demand or of data-transfer spend share                                                                                                                                   | Product                  | Collect customer requests and spend share before the build step                                                 |
| R2  | Series per node may exceed what the collector and platform accept                                                                                                                                         | Team Cirrus              | Measure in the check and agree a limit with the platform owners                                                 |
| R3  | Customer security policy may refuse a privileged DaemonSet                                                                                                                                                | Product, Kubernetes team | State the privileged requirement in the chart docs                                                              |
| R4  | The CIDR table goes stale when a subnet is added                                                                                                                                                          | Team Cirrus              | Bytes to unlisted private ranges are reported as `unknown`, so a rising `unknown` share shows the drift         |
| R5  | TCP-only counting misses UDP and QUIC bytes                                                                                                                                                               | Kubernetes team          | Measure the gap against node interface counters in the check; accept under 15%                                  |
| R6  | A coroot-node-agent release renames a metric or label                                                                                                                                                     | Team Cirrus              | Pin the image tag in the chart and run the contract test on each upgrade                                        |
| R7  | The `container_id` format, the feature-off flags, the mounts, and initiator-only counting are taken from Coroot's docs and prior knowledge, not observed                                                  | Team Cirrus              | Each is a row in the Verification table                                                                         |
| R8  | Gateway-endpoint prefix lists change, and a stale entry counts that traffic as `nat-bound`                                                                                                                | Team Cirrus              | Regenerate the table when it is deployed; later, match these ranges on the platform from published cloud ranges |
| R9  | Cloud billing facts used here are unconfirmed: same-region cloud service traffic through NAT pays the NAT fee and no internet transfer fee; gateway endpoints skip NAT; Azure does not bill between zones | Billing team             | Confirm against current pricing pages before step 3                                                             |

## Verification

Each check is run against an unmodified coroot-node-agent on a non-production cluster
before the chart change. The checks confirm integration details. A failed check requires a
change to the scrape job or the filter entries. It does not reopen the selection of
coroot-node-agent.

| Check                                                                             | Pass                                                                                                 |
| --------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------- |
| `container_id` format on Kubernetes pods                                          | Matches `/k8s/<namespace>/<pod>/<container>`                                                         |
| Series per node for the two byte counters under production-like traffic           | Count is recorded and accepted by the collector and platform owners                                  |
| Per-node sum of sent bytes against the node interface counters in `/proc/net/dev` | Within 15%                                                                                           |
| Flags to turn off log parsing, L7 tracing, profiling, and the pinger              | Present in the pinned release                                                                        |
| Node agent CPU and memory with those flags set                                    | Under 50m CPU and 100 MiB                                                                            |
| `node_ip` from pod discovery in both the Prometheus and Alloy scrape jobs         | Present on every sample and matches the node's VPC address                                           |
| Bytes on accepted connections                                                     | Absent, confirming initiator attribution                                                             |
| Shipped metric files after the filter change                                      | Both metrics present with `container_id`, `destination`, `actual_destination`, `node`, and `node_ip` |
| Chart values posted by the config loader job                                      | `integrations.coroot.cidrs` present as the operator set it                                           |

Helm coverage follows `tests/helm/README.md`. It consists of a helm-unittest suite for the
DaemonSet and scrape job, and schema entries for `integrations.coroot`.

## Rollout

The integration is released in steps. Each step has a pass condition that must be met
before the next step begins.

| Step | Action                                                    | Pass                                                                                          |
| ---- | --------------------------------------------------------- | --------------------------------------------------------------------------------------------- |
| 1    | Run the Verification checks on a non-production cluster   | The first three checks pass                                                                   |
| 2    | Add the DaemonSet, scrape job, filter entries, and values | `make -j test-all` passes; both counters appear in shipped metric files from the test cluster |
| 3    | Turn on for opt-in AWS clusters with a CIDR table         | One week with `unknown` under an agreed share of bytes                                        |
| 4    | Turn on platform attribution                              | Pod-attributed bytes within 5% of billed data transfer                                        |

## Dependencies

The rollout steps depend on this platform and billing work outside the agent chart.

| Dependency                                                                                         | Owner        | Needed for |
| -------------------------------------------------------------------------------------------------- | ------------ | ---------- |
| Platform reads `integrations.coroot.cidrs` from the chart values the config loader job posts       | Team Cirrus  | Step 4     |
| Platform ingests the two counters, classifies each destination, and sums the rate per pod and hour | Team Cirrus  | Step 4     |
| Join of per-pod bytes to data-transfer billing lines                                               | Billing team | Step 4     |
