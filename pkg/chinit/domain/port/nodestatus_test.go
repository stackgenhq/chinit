// Copyright (C) 2026 StackGen, Inc. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package port

import (
	"testing"
	"time"
)

func TestNodeStatusIsStale(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cases := []struct {
		name      string
		updatedAt int64
		want      bool
	}{
		{"fresh heartbeat", now.Add(-30 * time.Second).Unix(), false},
		{"exactly at the threshold", now.Add(-StatusStaleAfter).Unix(), false},
		{"one second past the threshold", now.Add(-StatusStaleAfter - time.Second).Unix(), true},
		{"never published", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NodeStatus{UpdatedAt: tc.updatedAt}.IsStale(now)
			if got != tc.want {
				t.Fatalf("IsStale() = %v, want %v", got, tc.want)
			}
		})
	}
}
