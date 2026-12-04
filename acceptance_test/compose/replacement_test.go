// Copyright (C) 2026 StackGen, Inc. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build acceptance

package compose_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// replacementNode is the profile-gated compose service that stands in
// for a freshly launched VM: new instance id, new IP, empty disk.
const replacementNode = "reader-replacement"

// leaseHolders returns hostname -> instance id for every lease row in
// the shared compose lease file, read through writer-0.
func leaseHolders() map[string]string {
	out, err := env.run(env.args("exec", "-T", "writer-0", "cat", "/var/lib/chinit-cluster/leases.json"))
	Expect(err).NotTo(HaveOccurred(), "read lease file:\n%s", out)
	var state struct {
		Leases map[string]struct {
			Hostname   string `json:"hostname"`
			InstanceID string `json:"instance_id"`
		} `json:"leases"`
	}
	Expect(json.Unmarshal([]byte(out), &state)).To(Succeed(), "parse lease file:\n%s", out)
	holders := map[string]string{}
	for _, l := range state.Leases {
		holders[l.Hostname] = l.InstanceID
	}
	return holders
}

// The replacement VM joins a free reader slot rather than taking over
// reader-0, so the rest of the suite keeps its two-node cluster. The
// same claim, catch-up and drain path is what lets a replacement take
// over a terminated node's name (the README's "See it heal" demo).
var _ = Describe("Replacement VM", Ordered, func() {
	replicaMarker := fmt.Sprintf("replacement-%d", time.Now().UnixNano())
	const rows = 500

	AfterAll(func() {
		_, _ = env.composeTry("--profile", "replacement", "rm", "-sf", replacementNode)
		By("reaping the drained replica so the cluster is back to two nodes")
		// dead-replica-gc runs every 5 minutes on its timer; run it now.
		Eventually(func() string {
			_, _ = env.run(env.args("exec", "-T", "writer-0", "systemctl", "start", "dead-replica-gc.service"))
			out, _ := env.chQuery("writer-0",
				"SELECT count() FROM system.replicas ARRAY JOIN mapValues(replica_is_active) AS a WHERE a = 0")
			return strings.TrimSpace(out)
		}, 3*time.Minute, 10*time.Second).Should(Equal("0"), "an inactive replica registration was never reaped")
		// Each node re-renders remote_servers from the live leases on its
		// own one-minute tick, so wait for every surviving node.
		for _, node := range []string{"writer-0", "reader-0"} {
			Eventually(func() string {
				out, _ := env.chQuery(node,
					fmt.Sprintf("SELECT count() FROM system.clusters WHERE cluster = '%s'", env.clusterName))
				return strings.TrimSpace(out)
			}, 3*time.Minute, 10*time.Second).Should(Equal("2"), "%s still lists the drained replica in its cluster", node)
		}
	})

	It("claims a free reader slot with an empty disk and catches up on existing data", func() {
		By("writing rows before the new VM exists")
		env.chQueryOK("writer-0", fmt.Sprintf(
			"INSERT INTO default.events (source, message) SELECT '%s', toString(number) FROM numbers(%d)",
			replicaMarker, rows))

		By("launching the replacement VM")
		out, err := env.composeTry("--profile", "replacement", "up", "-d", "--wait", replacementNode)
		if err != nil {
			env.dumpNodeLogs(replacementNode)
		}
		Expect(err).NotTo(HaveOccurred(), "replacement VM never became healthy:\n%s", out)

		Expect(env.chQueryOK(replacementNode, "SELECT getMacro('replica')")).To(Equal("reader-1"),
			"reader-0 is live, so the new VM must claim the next free slot")
		Expect(leaseHolders()).To(HaveKeyWithValue("reader-1", "compose-reader-r1"))

		By("reading every row on the new VM")
		Eventually(func() string {
			out, _ := env.chQuery(replacementNode, fmt.Sprintf(
				"SELECT count() FROM default.events WHERE source = '%s'", replicaMarker))
			return strings.TrimSpace(out)
		}, 90*time.Second, 2*time.Second).Should(Equal(fmt.Sprint(rows)),
			"the new VM never caught up on rows written before it existed")
	})

	It("releases its lease through the shutdown drain on a graceful stop", func() {
		env.compose("stop the replacement VM", "--profile", "replacement", "stop", replacementNode)
		Expect(leaseHolders()).NotTo(HaveKey("reader-1"),
			"the shutdown drain must release the lease so a successor can claim the slot")
	})
})
