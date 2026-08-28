//go:build unit
// +build unit

// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//	http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package hostsfile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dockerBaseline is exactly what dockerd writes for a dual-stack container with
// no --add-host and no endpoint yet, per moby v27.3.1
// libnetwork/etchosts.defaultContentIPv4 + defaultContentIPv6. If this test
// fails, containers are getting a different /etc/hosts than they do today.
const dockerBaseline = "127.0.0.1\tlocalhost\n" +
	"::1\tlocalhost ip6-localhost ip6-loopback\n" +
	"fe00::0\tip6-localnet\n" +
	"ff00::0\tip6-mcastprefix\n" +
	"ff02::1\tip6-allnodes\n" +
	"ff02::2\tip6-allrouters\n"

func TestRenderMatchesDockerBaseline(t *testing.T) {
	got := string(Render(Spec{}))

	// The managed block is additive; strip it to compare against dockerd.
	withoutBlock := strings.Replace(got, string(RenderManagedBlock(nil)), "", 1)
	assert.Equal(t, dockerBaseline, withoutBlock,
		"agent-generated hosts file must preserve dockerd's default records verbatim")
}

func TestRenderAlwaysEmitsIPv6Defaults(t *testing.T) {
	// dockerd emits these on ordinary instances, including IPv4-only ones --
	// verified against a stock agent on the same host. An earlier version of this
	// code gated them on instance IPv6 compatibility and silently dropped
	// "::1 localhost", which changes IPv6 loopback resolution.
	got := string(Render(Spec{}))
	for _, r := range DefaultRecordsIPv6 {
		assert.Contains(t, got, r.String(),
			"IPv6 default records must always be emitted, as dockerd does")
	}
}

// Service Connect VIPs are emitted verbatim, both families. Filtering IPv6 VIPs
// would change which address clients resolve to (observed flipping
// 2600:f0f0::1 -> 127.255.0.1), which is a product decision, not plumbing.
func TestRenderKeepsIPv6ServiceConnectVIPs(t *testing.T) {
	got := string(Render(Spec{Managed: []Record{
		{IP: "127.255.0.1", Hosts: "backend.prod"},
		{IP: "2600:f0f0::1", Hosts: "backend.prod"},
	}}))
	assert.Contains(t, got, "127.255.0.1\tbackend.prod\n")
	assert.Contains(t, got, "2600:f0f0::1\tbackend.prod\n")
}

func TestRenderOrdering(t *testing.T) {
	out := string(Render(Spec{
		ExtraHosts: []Record{{IP: "10.0.0.9", Hosts: "user-extra"}},
		Managed:    []Record{{IP: "127.255.0.1", Hosts: "backend.prod"}},
		Self:       []Record{{IP: "10.0.1.5", Hosts: "ip-10-0-1-5"}},
	}))

	idxDefault := strings.Index(out, "ff02::2")
	idxExtra := strings.Index(out, "user-extra")
	idxManaged := strings.Index(out, "backend.prod")
	idxSelf := strings.Index(out, "ip-10-0-1-5")

	require.NotEqual(t, -1, idxDefault)
	require.NotEqual(t, -1, idxExtra)
	require.NotEqual(t, -1, idxManaged)
	require.NotEqual(t, -1, idxSelf)

	assert.Less(t, idxDefault, idxExtra, "defaults must precede extraHosts")
	assert.Less(t, idxExtra, idxManaged, "extraHosts must precede SC records")
	assert.Less(t, idxManaged, idxSelf, "SC records must precede the self record")
}

func TestReplaceManagedBlockPreservesSurroundingRecords(t *testing.T) {
	original := Render(Spec{
		ExtraHosts: []Record{{IP: "10.0.0.9", Hosts: "user-extra"}},
		Managed:    []Record{{IP: "127.255.0.1", Hosts: "backend.prod"}},
		Self:       []Record{{IP: "10.0.1.5", Hosts: "ip-10-0-1-5"}},
	})

	updated := string(ReplaceManagedBlock(original, []Record{
		{IP: "127.255.0.1", Hosts: "backend.prod"},
		{IP: "127.255.0.2", Hosts: "payments.prod"}, // discovered at runtime
	}))

	// New entry present.
	assert.Contains(t, updated, "127.255.0.2\tpayments.prod\n")
	// Everything outside the markers survived.
	assert.Contains(t, updated, dockerBaseline)
	assert.Contains(t, updated, "10.0.0.9\tuser-extra\n")
	assert.Contains(t, updated, "10.0.1.5\tip-10-0-1-5\n")
	// Still exactly one marker pair.
	assert.Equal(t, 1, strings.Count(updated, BlockBegin))
	assert.Equal(t, 1, strings.Count(updated, BlockEnd))
}

func TestReplaceManagedBlockRemovesStaleEntries(t *testing.T) {
	original := Render(Spec{
		Managed: []Record{
			{IP: "127.255.0.1", Hosts: "backend.prod"},
			{IP: "127.255.0.2", Hosts: "payments.prod"},
		},
		Self: []Record{{IP: "10.0.1.5", Hosts: "ip-10-0-1-5"}},
	})

	// payments is deleted from the namespace.
	updated := string(ReplaceManagedBlock(original, []Record{
		{IP: "127.255.0.1", Hosts: "backend.prod"},
	}))

	assert.NotContains(t, updated, "payments.prod")
	assert.Contains(t, updated, "backend.prod")
	assert.Contains(t, updated, "10.0.1.5\tip-10-0-1-5\n",
		"shrinking the managed block must not drop the trailing self record")
}

func TestReplaceManagedBlockIsIdempotent(t *testing.T) {
	records := []Record{{IP: "127.255.0.1", Hosts: "backend.prod"}}
	original := Render(Spec{Managed: records})

	once := ReplaceManagedBlock(original, records)
	twice := ReplaceManagedBlock(once, records)

	assert.Equal(t, string(original), string(once))
	assert.Equal(t, string(once), string(twice))
}

func TestReplaceManagedBlockAppendsWhenMarkersAbsent(t *testing.T) {
	// A file the agent did not generate, e.g. one an application container
	// overwrote. The managed entries must still land.
	foreign := []byte("127.0.0.1\tlocalhost\n")
	updated := string(ReplaceManagedBlock(foreign,
		[]Record{{IP: "127.255.0.1", Hosts: "backend.prod"}}))

	assert.Contains(t, updated, "127.0.0.1\tlocalhost\n")
	assert.Contains(t, updated, "127.255.0.1\tbackend.prod\n")
	assert.Equal(t, 1, strings.Count(updated, BlockBegin))
}

func TestReplaceManagedBlockRepairsTruncatedBlock(t *testing.T) {
	// Simulates a file whose end marker was lost (a partial write). The block
	// should be rebuilt rather than duplicated or left broken.
	broken := []byte("127.0.0.1\tlocalhost\n" + BlockBegin + "\n127.255.0.9\tstale\n")
	updated := string(ReplaceManagedBlock(broken,
		[]Record{{IP: "127.255.0.1", Hosts: "backend.prod"}}))

	assert.Equal(t, 1, strings.Count(updated, BlockBegin))
	assert.Equal(t, 1, strings.Count(updated, BlockEnd))
	assert.NotContains(t, updated, "stale")
	assert.Contains(t, updated, "backend.prod")
}

// The whole design depends on the inode surviving updates: a bind mount resolves
// to an inode at mount time, so a rename-based atomic replace would leave every
// container reading the old file forever. This is the single most important
// invariant in this package.
func TestWriteInPlacePreservesInode(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)

	require.NoError(t, WriteInPlace(path, Render(Spec{
		Managed: []Record{{IP: "127.255.0.1", Hosts: "backend.prod"}},
	})))
	before, err := os.Stat(path)
	require.NoError(t, err)

	// Grow, then shrink, then grow again.
	for _, n := range []int{25, 2, 40} {
		var records []Record
		for i := 0; i < n; i++ {
			records = append(records,
				Record{IP: fmt.Sprintf("127.255.1.%d", i), Hosts: fmt.Sprintf("svc-%d.prod", i)})
		}
		existing, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, WriteInPlace(path, ReplaceManagedBlock(existing, records)))

		after, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, inodeOf(t, before), inodeOf(t, after),
			"inode changed; bind mounted containers would stop seeing updates")

		contents, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, n, strings.Count(string(contents), ".prod\n"),
			"file should contain exactly the requested records")
		// No residue from a longer previous version.
		assert.NotContains(t, string(contents), fmt.Sprintf("svc-%d.prod", n))
	}
}

func TestWriteInPlaceTruncatesTrailingBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	require.NoError(t, WriteInPlace(path, []byte("aaaaaaaaaaaaaaaaaaaaaaaa\n")))
	require.NoError(t, WriteInPlace(path, []byte("bb\n")))

	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "bb\n", string(contents),
		"shorter rewrite must truncate, not leave stale tail bytes")
}

func TestWriteInPlaceSerialisesConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	require.NoError(t, WriteInPlace(path, []byte("seed\n")))

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			records := []Record{{IP: "127.255.0.1", Hosts: fmt.Sprintf("svc-%d.prod", i)}}
			assert.NoError(t, WriteInPlace(path, Render(Spec{Managed: records})))
		}(i)
	}
	wg.Wait()

	// Whichever writer landed last, the file must be a complete well-formed
	// rendering rather than an interleaving of two.
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(contents), BlockBegin))
	assert.Equal(t, 1, strings.Count(string(contents), BlockEnd))
	assert.Equal(t, 1, strings.Count(string(contents), ".prod\n"))
}

func TestExtraHostsToRecords(t *testing.T) {
	records, malformed := ExtraHostsToRecords([]string{
		"db.internal:10.0.0.5",
		"v6.internal:fd00::1", // IPv6 must split on the last colon, not the first
		"nocolon",
		"trailing:",
		":leading",
	})

	assert.Equal(t, []Record{
		{IP: "10.0.0.5", Hosts: "db.internal"},
		{IP: "fd00::1", Hosts: "v6.internal"},
	}, records)
	assert.ElementsMatch(t, []string{"nocolon", "trailing:", ":leading"}, malformed)
}

func TestFilePermissionsGiveAgentWriteAndAppsRead(t *testing.T) {
	// The SC Agent owns the file (chowned to AppNetUID) and must be able to both
	// read and write it, since it rewrites DNS entries while the task runs.
	assert.NotZero(t, FileMode&0o400, "owner (SC Agent) must be able to read")
	assert.NotZero(t, FileMode&0o200, "owner (SC Agent) must be able to write")

	// Application containers run as a UID chosen by the customer's image, not as
	// the AppNet UID. Without the world read bit, name resolution in the
	// application container fails outright.
	assert.NotZero(t, FileMode&0o004, "hosts file must be readable by other UIDs")
	// They must not be able to corrupt the file the SC Agent owns. This matches
	// today, where dockerd's file is root-owned 0644.
	assert.Zero(t, FileMode&0o002, "non-owner containers must not be able to write")
}

func TestDirModeDoesNotLoosenTheParentTaskDirectory(t *testing.T) {
	// This directory is created with os.MkdirAll, which applies the same mode to
	// any missing parent. The parent is the per-task Service Connect directory
	// holding the appnet admin socket, which is 0700 -- and MkdirAll will not
	// tighten a directory that already exists, so a wider mode here would silently
	// downgrade it depending on which container is created first.
	//
	// 0700 is sufficient because application containers never traverse this path:
	// dockerd resolves the bind mount source as root at mount time.
	assert.Equal(t, os.FileMode(0700), os.FileMode(DirMode),
		"DirMode must match the 0700 parent so MkdirAll cannot loosen it")
}

func inodeOf(t *testing.T, fi os.FileInfo) uint64 {
	t.Helper()
	st, ok := fi.Sys().(*syscall.Stat_t)
	require.True(t, ok, "could not read inode from FileInfo")
	return uint64(st.Ino)
}

// In bridge mode every container in the task now shares one hosts file, so the
// file accumulates one self record per pause container as each starts. Appending
// blindly would duplicate on retry, and a container that restarts on a new
// address would leave a stale line that glibc would prefer (first match wins).
func TestUpsertRecordReplacesSameHostname(t *testing.T) {
	base := Render(Spec{
		Managed: []Record{{IP: "127.255.0.1", Hosts: "backend.prod"}},
	})

	// Two different containers in the same task.
	out := UpsertRecord(base, Record{IP: "172.17.0.2", Hosts: "web"})
	out = UpsertRecord(out, Record{IP: "172.17.0.3", Hosts: "worker"})
	assert.Contains(t, string(out), "172.17.0.2\tweb\n")
	assert.Contains(t, string(out), "172.17.0.3\tworker\n")

	// Same call again must not duplicate.
	out = UpsertRecord(out, Record{IP: "172.17.0.2", Hosts: "web"})
	assert.Equal(t, 1, strings.Count(string(out), "\tweb\n"))

	// web restarts on a new address; the stale line must be gone, not merely
	// shadowed.
	out = UpsertRecord(out, Record{IP: "172.17.0.9", Hosts: "web"})
	assert.NotContains(t, string(out), "172.17.0.2")
	assert.Contains(t, string(out), "172.17.0.9\tweb\n")
	assert.Equal(t, 1, strings.Count(string(out), "\tweb\n"))
	// The other container is untouched.
	assert.Contains(t, string(out), "172.17.0.3\tworker\n")
	// Managed block and defaults survive.
	assert.Contains(t, string(out), "127.255.0.1\tbackend.prod\n")
	assert.Contains(t, string(out), "127.0.0.1\tlocalhost\n")
	assert.Equal(t, 1, strings.Count(string(out), BlockBegin))
}

func TestUpsertRecordDoesNotMatchHostnamePrefixes(t *testing.T) {
	out := UpsertRecord([]byte("172.17.0.2\tweb-2\n"), Record{IP: "172.17.0.5", Hosts: "web"})
	// "web" must not clobber "web-2".
	assert.Contains(t, string(out), "172.17.0.2\tweb-2\n")
	assert.Contains(t, string(out), "172.17.0.5\tweb\n")
}

func TestUpsertRecordPreservesComments(t *testing.T) {
	// Marker lines are comments and must never be treated as records.
	base := Render(Spec{Managed: []Record{{IP: "127.255.0.1", Hosts: "backend.prod"}}})
	out := string(UpsertRecord(base, Record{IP: "172.17.0.2", Hosts: "web"}))
	assert.Contains(t, out, BlockBegin)
	assert.Contains(t, out, BlockEnd)
}
