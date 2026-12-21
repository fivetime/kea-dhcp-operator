# Downstream releases

## v0.0.39-fivetime.1 (2026-12-21)

Based on MoOyeg/kea-dhcp-operator main at a451ad1, not an upstream release.
The operator image is built from 19e7022. Only tests, packaging, release metadata
and documentation differ from that build. No OLM bundle is published.

- Image: `ghcr.io/fivetime/kea-dhcp-operator:v0.0.39-fivetime.1`
- Verified digest: `sha256:18d8e811408a76ba4a2bc5c262e1687e8dc070668fcbc5b99a4d32e809db30a0`
- [Build](https://github.com/fivetime/kea-dhcp-operator/actions/runs/50715611875)

### Changes

- Scoped manager, optional direct Secret reads, deletion guards and authenticated
  loopback checks for Kea 3.2.1. See upstream [#28](https://github.com/MoOyeg/kea-dhcp-operator/pull/28),
  [#30](https://github.com/MoOyeg/kea-dhcp-operator/pull/30) and
  [#31](https://github.com/MoOyeg/kea-dhcp-operator/pull/31) for related subsets.
- [Managed DHCPv6 hot standby](docs/crds.md#keadhcp6server-kd6) with durable
  per-peer identities, migration guards and UDP6 readiness checks.
- [PostgreSQL peer selection](docs/crds.md#postgresql-lease-databases-for-managed-pairs)
  and [separate HA and management mTLS](docs/ha.md#ha-mutual-tls).
- Opt-in IPv4 announcement after successful secondary address assignment.

### Before deploying

Use matching CRDs from this tag. Pin the manager image by digest. The default
manifests are not a restricted install: pre-create an isolated namespace,
set `--watch-namespace=<namespace>` and `--disable-secret-watch`, and replace
cluster-wide manager and pod-exec bindings with reviewed namespaced permissions.
Restrict credential reads and exec targets by name. Account for new rendered
Secret names on configuration changes. Trigger reconciliation after rotation.
Do not co-locate unrelated Secrets with a controller that can create workloads.

Review existing HA TLS blocks before upgrading. Do not roll mixed HTTP and
HTTPS peers. Do not scale a standalone deployment directly into a managed pair.
Roll back with the prior matching manifests and image only after checking CR
compatibility and preserving leases, identities and credentials.

### Acceptance

Isolated Podman tests covered Kea 3.0.5 and 3.2.1 with shared and separate
PostgreSQL databases. Kubernetes testing used Kea 3.2.1, two nodes, separate
Multus bridges, simulated relays and one disposable PostgreSQL 18 database.
The initial IPv4 timeout after replacement was reproduced and the opt-in
announcement passed a repeat takeover and failback. This does not certify
physical network failover, database replication or production readiness.

### Release procedure

Build a candidate on `test/dual-mtls`. After verification record its full
commit and GHCR digest in `hack/verified-image.txt`. Merge to fork main after
CI. Push a new `vX.Y.Z-fivetime.N` tag from main. The scoped image workflow
checks build inputs and promotes the verified digest, without updating latest.
Never move an existing release tag.
