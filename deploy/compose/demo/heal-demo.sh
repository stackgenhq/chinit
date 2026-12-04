#!/usr/bin/env bash
# Copyright (C) 2026 StackGen, Inc. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Narrated self-healing demo: a reader VM is terminated and a brand-new
# VM (new instance id, new IP, empty disk) takes over its identity and
# data. Boots the demo cluster first if it is not running.
#
#   ./heal-demo.sh                      # uses the published OCI artifact
#   CHINIT_DEMO_FILE=compose.yaml ./heal-demo.sh
#
# Tear down afterwards: docker compose -p chinit-demo down -v
set -euo pipefail

DEMO_FILE="${CHINIT_DEMO_FILE:-oci://ghcr.io/stackgenhq/chinit-demo:latest}"
TYPE_DELAY="${TYPE_DELAY:-0.015}"
PAUSE="${PAUSE:-1.5}"
DC=(docker compose -p chinit-demo -f "$DEMO_FILE")
CH=(clickhouse-client --user admin --password compose-admin-pass)

# say prints a narration line.
say() {
	printf '\n\033[1;36m# %s\033[0m\n' "$*"
	sleep "$PAUSE"
}

# typed echoes a command as if typed at a prompt.
typed() {
	local text="$1" i
	printf '\033[1;32m$\033[0m '
	for ((i = 0; i < ${#text}; i++)); do
		printf '%s' "${text:i:1}"
		sleep "$TYPE_DELAY"
	done
	printf '\n'
}

# run shows the short form a reader would type, then runs the real command.
run() {
	local shown="$1"
	shift
	typed "$shown"
	"$@"
	sleep "$PAUSE"
}

# nodes shows each node's container state (the "VMs" in this demo).
nodes() {
	run "docker compose ps" "${DC[@]}" ps --format 'table {{.Service}}\t{{.Status}}'
}

sql() {
	local node="$1" query="$2"
	run "docker compose exec $node clickhouse-client --query \"$query\"" \
		"${DC[@]}" exec -T "$node" "${CH[@]}" --query "$query"
}

if ! grep -qx reader-0 <<<"$("${DC[@]}" ps --status running --services 2>/dev/null)"; then
	say "Boot a 3-node ClickHouse cluster: keeper-0, writer-0, reader-0 (each a systemd 'VM')"
	run "docker compose up -d --wait" "${DC[@]}" --progress quiet up -d --wait --quiet-pull
	nodes
fi

say "Every node claimed its identity from the lease table and reports in"
run "docker compose exec writer-0 chinit fleet-status" \
	"${DC[@]}" exec -T writer-0 chinit fleet-status

say "Write 1,000 rows on writer-0; they replicate to reader-0"
sql writer-0 "INSERT INTO default.events (source, message) SELECT 'heal', concat('row ', toString(number)) FROM numbers(1000)"
sleep 2
sql reader-0 "SELECT hostName() AS vm, getMacro('replica') AS identity, count() AS rows FROM default.events WHERE source = 'heal'"

say "The cloud terminates reader-0. chinit's shutdown drain releases its lease on the way out"
run "docker compose stop reader-0" "${DC[@]}" --progress quiet stop reader-0

say "The autoscaling group launches a replacement: new instance id, new IP, EMPTY disk"
run "docker compose --profile replacement up -d --wait reader-replacement" \
	"${DC[@]}" --progress quiet --profile replacement up -d --wait --quiet-pull reader-replacement
nodes

say "The new VM claimed reader-0 and pulled every row back from its peers"
sql reader-replacement "SELECT hostName() AS vm, getMacro('replica') AS identity, count() AS rows FROM default.events WHERE source = 'heal'"

say "Peers now resolve reader-0 to the replacement's IP"
run "docker compose exec writer-0 getent hosts reader-0" \
	"${DC[@]}" exec -T writer-0 getent hosts reader-0

say "Same cluster, same names, no human in the loop"
run "docker compose exec writer-0 chinit fleet-status" \
	"${DC[@]}" exec -T writer-0 chinit fleet-status

printf '\n\033[1;36m# Tear down: docker compose -p chinit-demo down -v\033[0m\n'
