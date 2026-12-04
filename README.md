<!--
  Copyright (C) 2026 StackGen, Inc. All rights reserved.
  SPDX-License-Identifier: Apache-2.0
-->

# chinit — ClickHouse Node Bootstrapper for Cloud VMs

**chinit prepares a ClickHouse server to join its cluster on cloud VMs — automatically, reliably, and without a pile of fragile boot scripts.**

When you run ClickHouse on virtual machines instead of Kubernetes, every new server has work to do before it becomes a functioning cluster member: detect which cloud and role it belongs to, fetch its configuration, claim its identity, prepare its disks, join the cluster, and run ongoing maintenance throughout its lifecycle. Doing this with cloud-init shell scripts works at first, until a node gets replaced by a spot interruption or scale-in event and the scripts race the cluster into an inconsistent state.

`chinit` replaces those scripts with **a single static binary** that runs the same tested logic on every node and cloud:

```
instance launches → chinit boot → node is a healthy cluster member (~2-3 min)
```

[![Go Reference](https://pkg.go.dev/badge/github.com/stackgenhq/chinit.svg)](https://pkg.go.dev/github.com/stackgenhq/chinit)
[![CI](https://github.com/stackgenhq/chinit/actions/workflows/ci.yml/badge.svg)](https://github.com/stackgenhq/chinit/actions/workflows/ci.yml)
[![codecov](https://codecov.io/gh/stackgenhq/chinit/graph/badge.svg)](https://app.codecov.io/gh/stackgenhq/chinit)
[![GitHub release](https://img.shields.io/github/v/release/stackgenhq/chinit?include_prereleases)](https://github.com/stackgenhq/chinit/releases)
[![Go version](https://img.shields.io/github/go-mod/go-version/stackgenhq/chinit)](https://img.shields.io/github/go-mod/go-version/stackgenhq/chinit)
[![License](https://img.shields.io/github/license/stackgenhq/chinit)](./LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/stackgenhq/chinit)](https://goreportcard.com/report/github.com/stackgenhq/chinit)

**See it heal.** Below, a real recording of the [local demo](#see-it-heal-replace-a-node): reader-0's VM is terminated, and a brand-new VM with a new IP and an empty disk takes over its name and data, with no human in the loop.

![chinit self-healing demo: a replacement VM takes over reader-0's identity and its 1,000 rows](docs/assets/demo/self-heal.gif)

## What It Does

- **Identifies the node**: Detects the cloud provider (AWS or Azure, with a provider registry for additional clouds), reads instance metadata, and determines the node's role (`writer`, `reader`, `keeper`, or `backup`) from a declarative spec.
- **Fetches configuration safely**: Downloads a versioned configuration bundle from object storage and verifies its SHA-256 digest before applying anything.
- **Prepares the machine**: Mounts and formats disks by filesystem label, applies OS-level tuning for ClickHouse, and installs validated configuration files.
- **Claims a stable identity**: Assigns a deterministic identity (via a lease table or static IP offset) so a database node keeps the same hostname and DNS record even when the underlying VM is replaced.
- **Joins the cluster**: Creates schemas, syncs replicas, and registers with peer nodes.
- **Runs ongoing maintenance**: Executes recurring background tasks (schema sync, replica sync, lease renewal, health checks, disk autoscaling, backups, and spot interruption draining) as systemd timers and services calling `chinit` subcommands.
- **Drains cleanly on shutdown**: Releases its identity lease, removes DNS records, and drops replica registrations through a single systemd shutdown hook.

From first boot to termination, the entire lifecycle is driven by one binary and one YAML spec per role.

## Where It Fits

ClickHouse on Kubernetes is well served by operators ([Altinity's operator](https://github.com/Altinity/clickhouse-operator) and [the official ClickHouse operator](https://github.com/ClickHouse/clickhouse-operator)). This project targets **stateful ClickHouse fleets on cloud VMs** — EC2 Auto Scaling Groups and Azure VM Scale Sets — where you want direct NVMe/EBS storage access, spot instance economics, kernel-level tuning, and no Kubernetes control plane in the middle.

The companion **Packer templates** in [`images/`](./images) pre-bake ClickHouse, `chinit`, backup tools, and OS settings into a VM image for AWS and Azure, reducing node bootstrap time from 8–12 minutes to 2–3 minutes.

## Key Features

- **Single static binary**: No external agents or runtime dependencies; requires only a ~1.5 KB user-data wrapper to launch a node.
- **Cloud-adaptive**: Built-in support for AWS and Azure via a clean provider interface.
- **Checksum-verified config bundles**: Pulls configuration from S3 or Azure Blob Storage and enforces SHA-256 verification.
- **Declarative node specs (`chinit.yaml`)**: Typed and validated configuration per node role.
- **Convergent, resumable boot**: Probes actual machine state before each step, records progress in `/var/lib/chinit/state.json`, and safely resumes interrupted boots.
- **Stable node identity**: Supports both static IP-offset mapping and lease-claimed ordinals (DynamoDB on AWS, Table Storage on Azure) for auto-scaling groups.
- **Graceful spot & shutdown draining**: Drains replication queues, drops replicas, and releases leases on spot notices or OS shutdown.
- **Keeper quorum protection**: Verifies ClickHouse Keeper (`mntr`) quorum health before rolling or stopping keeper nodes.
- **Built-in maintenance subcommands**: Installed as simple one-line systemd units and timers.
- **Pre-baked golden images**: Ready-to-use Packer definitions for AWS AMIs and Azure Compute Gallery images.

## Getting Started

### Try It Locally with Docker Compose (Copy & Paste)

Want to see `chinit` bootstrap a 3-node ClickHouse + Keeper cluster (`keeper-0`, `writer-0`, `reader-0`) with full `systemd` timer parity on your laptop before touching AWS or Azure?

One command, no clone, no file (Docker Compose 2.34 or later):

```bash
docker compose -f oci://ghcr.io/stackgenhq/chinit-demo:latest up -d --wait
```

Our GitHub Actions workflow publishes a prebuilt multi-arch (`linux/amd64`, `linux/arm64`) node image to `ghcr.io/stackgenhq/chinit-node:latest` with the default configuration bundle, secrets, and per-role specs baked in, and publishes the compose file below as that `chinit-demo` artifact. On an older Compose, drop this `compose.yaml` into any empty directory and run `docker compose up -d --wait`:

```yaml
name: chinit-demo

x-chinit-node: &chinit-node
  image: ghcr.io/stackgenhq/chinit-node:latest
  privileged: true
  cgroup: host
  stop_signal: SIGRTMIN+3
  stop_grace_period: 30s
  tmpfs:
    - /run
    - /run/lock
  ulimits:
    nofile:
      soft: 262144
      hard: 262144

services:
  otel-collector:
    image: otel/opentelemetry-collector-contrib:0.118.0
    command:
      - |
        --config=yaml:
        receivers:
          otlp:
            protocols:
              http:
                endpoint: 0.0.0.0:4318
        processors:
          batch: {}
        exporters:
          debug:
            verbosity: detailed
        service:
          pipelines:
            logs:
              receivers: [otlp]
              processors: [batch]
              exporters: [debug]
            metrics:
              receivers: [otlp]
              processors: [batch]
              exporters: [debug]
            traces:
              receivers: [otlp]
              processors: [batch]
              exporters: [debug]
    ports:
      - "4318:4318"
    networks:
      chnet:
        ipv4_address: 10.142.0.5

  keeper-0:
    <<: *chinit-node
    hostname: keeper-0
    environment:
      CHINIT_CLOUD: compose
      CHINIT_ROLE: keeper
      CHINIT_REGION: local
      CHINIT_PRIVATE_IP: 10.142.0.20
      CHINIT_INSTANCE_ID: compose-keeper-0
    volumes:
      - /sys/fs/cgroup:/sys/fs/cgroup:rw
      - ch-leases:/var/lib/chinit-cluster
      - keeper-0-data:/var/lib/clickhouse-keeper
      - keeper-0-ch:/var/lib/clickhouse
    networks:
      chnet:
        ipv4_address: 10.142.0.20
        aliases:
          - keeper-0
          - keeper-0.ch.local
    healthcheck:
      test: ["CMD-SHELL", "test -f /var/lib/cloud/instance/boot-finished && systemctl is-active --quiet clickhouse-keeper"]
      interval: 5s
      timeout: 5s
      retries: 24
      start_period: 15s

  writer-0:
    <<: *chinit-node
    hostname: writer-node-0
    depends_on:
      otel-collector:
        condition: service_started
      keeper-0:
        condition: service_healthy
    environment:
      CHINIT_CLOUD: compose
      CHINIT_ROLE: writer
      CHINIT_REGION: local
      CHINIT_PRIVATE_IP: 10.142.0.10
      CHINIT_INSTANCE_ID: compose-writer-0
    volumes:
      - /sys/fs/cgroup:/sys/fs/cgroup:rw
      - ch-leases:/var/lib/chinit-cluster
      - writer-0-data:/var/lib/clickhouse
    ports:
      - "8123:8123"
      - "9000:9000"
      - "9150:9150"
    networks:
      chnet:
        ipv4_address: 10.142.0.10
    healthcheck:
      test: ["CMD-SHELL", "test -f /var/lib/cloud/instance/boot-finished && curl -sf http://localhost:8123/ping"]
      interval: 5s
      timeout: 5s
      retries: 30
      start_period: 20s

  reader-0:
    <<: *chinit-node
    hostname: reader-node-0
    depends_on:
      otel-collector:
        condition: service_started
      keeper-0:
        condition: service_healthy
    environment:
      CHINIT_CLOUD: compose
      CHINIT_ROLE: reader
      CHINIT_REGION: local
      CHINIT_PRIVATE_IP: 10.142.0.30
      CHINIT_INSTANCE_ID: compose-reader-0
    volumes:
      - /sys/fs/cgroup:/sys/fs/cgroup:rw
      - ch-leases:/var/lib/chinit-cluster
      - reader-0-data:/var/lib/clickhouse
    ports:
      - "18123:8123"
      - "19150:9150"
    networks:
      chnet:
        ipv4_address: 10.142.0.30
    healthcheck:
      test: ["CMD-SHELL", "test -f /var/lib/cloud/instance/boot-finished && curl -sf http://localhost:8123/ping"]
      interval: 5s
      timeout: 5s
      retries: 30
      start_period: 20s

  # A brand-new VM for the self-healing demo: new instance id, new IP,
  # empty disk. Not started by `up`; launch it after stopping reader-0:
  #   docker compose --profile replacement up -d --wait reader-replacement
  reader-replacement:
    <<: *chinit-node
    profiles: [replacement]
    hostname: reader-node-r1
    depends_on:
      keeper-0:
        condition: service_healthy
    environment:
      CHINIT_CLOUD: compose
      CHINIT_ROLE: reader
      CHINIT_REGION: local
      CHINIT_PRIVATE_IP: 10.142.0.31
      CHINIT_INSTANCE_ID: compose-reader-r1
    volumes:
      - /sys/fs/cgroup:/sys/fs/cgroup:rw
      - ch-leases:/var/lib/chinit-cluster
    networks:
      chnet:
        ipv4_address: 10.142.0.31
    healthcheck:
      test: ["CMD-SHELL", "test -f /var/lib/cloud/instance/boot-finished && curl -sf http://localhost:8123/ping"]
      interval: 5s
      timeout: 5s
      retries: 30
      start_period: 20s

networks:
  chnet:
    driver: bridge
    ipam:
      config:
        - subnet: 10.142.0.0/24

volumes:
  ch-leases:
  keeper-0-data:
  keeper-0-ch:
  writer-0-data:
  reader-0-data:
```

Boot the cluster, inspect fleet health, and verify `ReplicatedMergeTree` replication from `writer-0` to `reader-0`:

```bash
docker compose up -d --wait

# Inspect settled leases, node health, and active systemd maintenance timers
docker compose -p chinit-demo exec writer-0 chinit fleet-status
docker compose -p chinit-demo exec writer-0 systemctl list-timers 'chinit-*' --no-pager

# Write a row on writer-0 and read it back from reader-0
docker compose -p chinit-demo exec writer-0 clickhouse-client --user admin --password compose-admin-pass \
  --query "INSERT INTO default.events (source, message) VALUES ('compose', 'hello chinit')"
docker compose -p chinit-demo exec reader-0 clickhouse-client --user admin --password compose-admin-pass \
  --query "SELECT * FROM default.events"
```

#### See it heal: replace a node

Cloud VMs are disposable: Spot reclaims them, health checks replace them, image rolls recycle them. With chinit, the replacement takes over the old node's identity and data. You can watch it happen in a couple of minutes:

```bash
# 1. Write 1,000 rows to keep
docker compose -p chinit-demo exec writer-0 clickhouse-client --user admin --password compose-admin-pass \
  --query "INSERT INTO default.events (source, message) SELECT 'heal', concat('row ', toString(number)) FROM numbers(1000)"

# 2. Terminate reader-0. Its shutdown drain stops replication and releases the reader-0 lease.
docker compose -p chinit-demo stop reader-0

# 3. Launch a replacement VM: new instance id, new IP (10.142.0.31), empty disk
docker compose -f oci://ghcr.io/stackgenhq/chinit-demo:latest --profile replacement up -d --wait reader-replacement
# (with your own compose.yaml: docker compose --profile replacement up -d --wait reader-replacement)

# 4. The new VM is now reader-0, and the data replicated back to it
docker compose -p chinit-demo exec reader-replacement clickhouse-client --user admin --password compose-admin-pass \
  --query "SELECT hostName() AS vm, getMacro('replica') AS identity, count() AS rows FROM default.events WHERE source = 'heal'"
docker compose -p chinit-demo exec writer-0 getent hosts reader-0   # peers now resolve reader-0 to the new IP
docker compose -p chinit-demo exec writer-0 chinit fleet-status
```

Step 4 prints `reader-node-r1  reader-0  1000` and `10.142.0.31  reader-0 reader-0.ch.local`.

Use `kill` instead of `stop` to simulate a Spot reclaim with no warning. The drain never runs, so `reader-0` stays leased until its lease expires, and the replacement claims the next free slot, `reader-1`. Its boot also waits a few minutes on the unreachable `reader-0` before it finishes. `fleet-status` reports a node that stopped publishing as `unknown` after five minutes, and the writer's dead-replica GC removes its Keeper registration.

From a clone of the repository, [`deploy/compose/demo/heal-demo.sh`](https://github.com/stackgenhq/chinit/blob/main/deploy/compose/demo/heal-demo.sh) runs the same steps with narration, booting the cluster first if needed. It is also what produced the recording.

Tear down when finished:

```bash
docker compose -p chinit-demo down -v
```

See [`deploy/compose/README.md`](./deploy/compose/README.md) for custom bundle/spec mounts and the end-to-end Ginkgo acceptance suite.

### Deploy on AWS or Azure with Terraform

The quickest way to deploy a full cloud cluster is with the **Terraform modules**, which provision the lease table, private DNS zone, secrets, instance IAM/RBAC roles, SHA-verified configuration bundle, and the four node roles (`writer`, `reader`, `keeper`, and optional `backup`):

```hcl
provider "aws" {
  region = "us-west-2"
}

module "clickhouse" {
  source = "github.com/stackgenhq/chinit//terraform/aws?ref=<release-tag>"

  cluster_name = "demo"
  region       = "us-west-2"
  alert_emails = ["ops@example.com"]
  # golden_ami_id = null resolves the public golden AMI (us-west-2);
  # in other regions copy it there or build images/aws and pass its id
}
```

```bash
tofu init && tofu apply
eval "$(tofu output -raw shell_writer)"   # SSM shell on a writer, then run: tofu output -raw connect_writer
```

On Azure, use `.../terraform/azure` with a Compute Gallery image built from [`images/azure`](./images/azure).

See [`terraform/`](./terraform) for full module documentation and examples.

To install the `chinit` binary directly on a Linux host:

```bash
CHINIT_VERSION=v0.1.0
curl -fsSL -o chinit \
  "https://github.com/stackgenhq/chinit/releases/download/${CHINIT_VERSION}/chinit-linux-arm64"
curl -fsSL "https://github.com/stackgenhq/chinit/releases/download/${CHINIT_VERSION}/chinit-SHA256SUMS" \
  | grep linux-arm64 | sed 's|chinit-linux-arm64|chinit|' | sha256sum -c -
sudo install -m 0755 chinit /usr/local/bin/chinit
```

Then run `chinit boot -spec /var/lib/clickhouse-bootstrap/chinit.yaml`. See the [Operator's Guide](./docs/chinit.md) for full details on the spec format, boot pipeline, and maintenance subcommands, and [images/BOOT.md](./images/BOOT.md) for a walkthrough of the boot sequence.

## Documentation

**Using chinit**

- [Quickstart](./docs/quickstart.md) — Install the binary, write a spec, and boot a node
- [Operator's Guide](./docs/chinit.md) — Spec configuration, boot pipeline, and maintenance subcommands
- [CLI Reference](./docs/cli.md) — Subcommands, flags, and exit codes
- [Spec Reference (`chinit.yaml`)](./docs/spec.md) — Complete configuration reference
- [Node Boot Procedure](./images/BOOT.md) — Step-by-step lifecycle from instance launch to `boot-finished`
- [Terraform Modules](./terraform/README.md) — Deploy a complete cluster on AWS or Azure

**Building Images & Contributing**

- [Golden Images](./images/README.md) — Packer templates for AWS and Azure
- [Architecture](./docs/chinit-architecture.md) — Internal package layout, boot engine, identity model, and conformance tests
- [Contributing Guide](./CONTRIBUTING.md) — Development workflow and pull request guidelines

## Community & Support

- Open a [GitHub issue](https://github.com/stackgenhq/chinit/issues) to report bugs or request features.
- Read [CONTRIBUTING.md](./CONTRIBUTING.md) before submitting a pull request.
- See [SECURITY.md](./SECURITY.md) for reporting security vulnerabilities.

## Requirements

- Linux VMs on AWS or Azure (`arm64` or `amd64`)
- ClickHouse 24.8+ recommended (tested with 25.12 and 26.x)
- Object storage bucket/container (AWS S3 or Azure Blob Storage) for the configuration bundle

## Releases

- Pushing a `v0.*` tag triggers CI to build and publish static binaries (`linux`/`darwin`, `arm64`/`amd64`) along with `chinit-SHA256SUMS` via GoReleaser.
- Release asset names (`chinit-<os>-<arch>` and `chinit-SHA256SUMS`) are stable so golden-image builds and bootstrap wrappers can pin and verify them before installation.
- Multi-arch Docker Compose node images (`linux/amd64` and `linux/arm64`) are built and published to GitHub Container Registry at `ghcr.io/stackgenhq/chinit-node:latest` (and versioned tags `ghcr.io/stackgenhq/chinit-node:v0.*`) via [`.github/workflows/publish-compose-image.yaml`](./.github/workflows/publish-compose-image.yaml).

## License

Copyright (C) 2026 StackGen, Inc. All rights reserved.

`chinit` is licensed under the Apache License, Version 2.0. See [LICENSE](./LICENSE) and [NOTICE](./NOTICE).

This project was originally extracted from a fork of the [Altinity Kubernetes Operator for ClickHouse](https://github.com/Altinity/clickhouse-operator) (Apache-2.0); extracted portions are Copyright (C) 2019 Altinity Ltd and/or its affiliates. Third-party Go dependency attributions are listed in [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md).
