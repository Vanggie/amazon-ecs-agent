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

// Package hostsfile builds and updates the /etc/hosts file that the ECS agent
// bind mounts into Service Connect task containers, replacing Docker's
// --add-host.
//
// Why a bind mount: with --add-host, dockerd owns the container's /etc/hosts and
// writes it exactly once at container creation. That makes it impossible for the
// SC Agent to add DNS name -> VIP entries after the task is running, which is
// what dynamic discovery requires. Staging the file on the host and bind mounting
// it into every container in the task lets the SC Agent rewrite the managed
// region in place; application containers observe the change on their next
// getaddrinfo() call, with no restart.
//
// The cost of taking over the file is that dockerd no longer contributes
// anything to it, so everything it used to write has to be reproduced here: the
// IPv4/IPv6 localhost boilerplate, the container's own hostname -> IP "self"
// record, and any task definition extraHosts.
//
// Content and ordering are modelled on moby v27.3.1
// libnetwork/etchosts/etchosts.go (Record.WriteTo uses "%s\t%s\n"; defaults are
// emitted first, then extraContent) and libnetwork/sandbox_dns_unix.go
// (buildHostsFile writes defaults + extraHosts, then addHostsEntries appends the
// self record on endpoint join). Preserving that order matters because glibc's
// nss_files returns the first matching line for a name, so a collision between an
// SC DNS name and a user extraHost resolves the same way it does today.
//
// This package deliberately has no dependency on the agent's task or config
// types so that it can be built and tested on any platform.
package hostsfile

import (
	"bytes"
	"fmt"
	"os"
	"strings"
)

const (
	// PathContainer is the mount destination inside every container.
	PathContainer = "/etc/hosts"

	// FileName is the staged file name on the host.
	FileName = "hosts"

	// DirName is appended to the agent's per-task Service Connect directory. That
	// directory is 0700 and owned by the AppNet UID so only the SC Agent can reach
	// the admin socket, and this subdirectory keeps the same mode.
	DirName = "etc"

	// DirMode is 0700, deliberately matching the parent per-task directory rather
	// than being world-traversable.
	//
	// Application containers do not traverse this path. The bind mount source is
	// resolved by dockerd as root at mount time, so inside the container the file
	// appears at /etc/hosts and only the FILE's mode governs the app's access.
	// Verified: with both this directory and its parent at 0700 owned by another
	// UID, a container running as an unrelated UID still reads the file.
	//
	// This matters because os.MkdirAll creates missing parents with this mode, and
	// the parent here is the per-task directory holding the appnet admin socket.
	// Using 0755 would silently loosen it from 0700, since MkdirAll will not
	// tighten a directory that already exists.
	DirMode = 0700

	// FileMode matches the mode dockerd writes (moby etchosts.build uses 0o644).
	// The owner is the AppNet UID, giving the SC Agent read AND write so it can
	// rewrite entries at runtime; the world read bit is what lets an application
	// container running as an arbitrary customer-chosen UID read it. Non-owner
	// containers cannot write, which is the same as today (dockerd's file is
	// root-owned 0644).
	FileMode = 0644

	// BlockBegin and BlockEnd delimit the region the SC Agent owns. Everything
	// outside the markers is agent-generated and preserved verbatim across
	// updates, so the managed region can be rewritten without regenerating the
	// surrounding records.
	BlockBegin = "# BEGIN ECS SERVICE CONNECT MANAGED BLOCK - DO NOT EDIT"
	BlockEnd   = "# END ECS SERVICE CONNECT MANAGED BLOCK"
)

// Record is a single /etc/hosts line. Mirrors libnetwork/etchosts.Record.
type Record struct {
	IP    string
	Hosts string
}

func (r Record) String() string {
	return fmt.Sprintf("%s\t%s\n", r.IP, r.Hosts)
}

// Docker's built-in records, copied verbatim from moby v27.3.1
// libnetwork/etchosts/etchosts.go. Dropping any of these is a behavioural
// regression: images and applications do look for ip6-localhost and friends, and
// omitting "::1 localhost" changes IPv6 loopback resolution.
var (
	DefaultRecordsIPv4 = []Record{
		{IP: "127.0.0.1", Hosts: "localhost"},
	}
	DefaultRecordsIPv6 = []Record{
		{IP: "::1", Hosts: "localhost ip6-localhost ip6-loopback"},
		{IP: "fe00::0", Hosts: "ip6-localnet"},
		{IP: "ff00::0", Hosts: "ip6-mcastprefix"},
		{IP: "ff02::1", Hosts: "ip6-allnodes"},
		{IP: "ff02::2", Hosts: "ip6-allrouters"},
	}
)

// Spec is the full description of one hosts file.
type Spec struct {
	// ExtraHosts are the task definition's extraHosts, i.e. what used to be
	// passed to dockerd as --add-host.
	ExtraHosts []Record
	// Managed are the Service Connect DNS name -> VIP records. These live inside
	// the marker block and are the only records rewritten at runtime.
	//
	// Both IPv4 and IPv6 VIPs are emitted verbatim. Filtering by address family
	// would change which address clients connect to, which is a product decision
	// and not something this plumbing should decide.
	Managed []Record
	// Self is the container's own hostname -> IP record(s). dockerd appends this
	// on endpoint join, so it is emitted last.
	Self []Record
}

// Render produces the complete file contents.
//
// The IPv4 and IPv6 default records are always emitted, matching
// libnetwork/etchosts.Build. dockerd has a BuildNoIPv6 variant that drops the
// IPv6 records, but it is only used when a sandbox has IPv6 explicitly disabled;
// on ordinary instances -- including IPv4-only ones -- dockerd emits them, and
// this was verified against a stock agent on the same host. Omitting them changes
// IPv6 loopback resolution and breaks images that expect ip6-localhost and
// friends.
func Render(spec Spec) []byte {
	var buf bytes.Buffer
	for _, r := range DefaultRecordsIPv4 {
		buf.WriteString(r.String())
	}
	for _, r := range DefaultRecordsIPv6 {
		buf.WriteString(r.String())
	}
	for _, r := range spec.ExtraHosts {
		buf.WriteString(r.String())
	}
	buf.Write(RenderManagedBlock(spec.Managed))
	for _, r := range spec.Self {
		buf.WriteString(r.String())
	}
	return buf.Bytes()
}

// RenderManagedBlock renders the marker-delimited SC region. The markers are
// always emitted, even with no records, so the region can be located and
// populated later without rewriting the whole file.
func RenderManagedBlock(records []Record) []byte {
	var buf bytes.Buffer
	buf.WriteString(BlockBegin + "\n")
	for _, r := range records {
		buf.WriteString(r.String())
	}
	buf.WriteString(BlockEnd + "\n")
	return buf.Bytes()
}

// ReplaceManagedBlock swaps the marker-delimited region of an existing file for a
// new set of records, leaving everything outside the markers untouched. If the
// markers are absent (a file this package did not generate) the block is
// appended.
func ReplaceManagedBlock(existing []byte, records []Record) []byte {
	begin := bytes.Index(existing, []byte(BlockBegin))
	if begin < 0 {
		return append(append([]byte{}, existing...), RenderManagedBlock(records)...)
	}
	end := bytes.Index(existing[begin:], []byte(BlockEnd))
	if end < 0 {
		// Truncated marker block, most likely a partially written file. Replace
		// everything from the begin marker onwards.
		return append(append([]byte{}, existing[:begin]...), RenderManagedBlock(records)...)
	}
	tailStart := begin + end + len(BlockEnd)
	if tailStart < len(existing) && existing[tailStart] == '\n' {
		tailStart++
	}

	var buf bytes.Buffer
	buf.Write(existing[:begin])
	buf.Write(RenderManagedBlock(records))
	buf.Write(existing[tailStart:])
	return buf.Bytes()
}

// WriteInPlace overwrites a file's contents while preserving its inode.
//
// Inode preservation is mandatory here, not merely preferable. A bind mount
// resolves to an inode at mount time, so the usual atomic-replace idiom (write a
// temporary file, then rename(2) over the target) would leave every container
// pinned to the old inode and they would never observe the update. That rules out
// atomic replacement entirely and forces an in-place rewrite, which cannot be
// made atomic with respect to concurrent readers.
//
// Two mitigations are applied:
//
//   - flock(LOCK_EX) serialises writers. It does nothing for readers, because the
//     reader is glibc inside the application container and it does not cooperate.
//
//   - The write is issued before the truncate. If the new contents are shorter
//     than the old, a reader racing the write can briefly observe trailing bytes
//     from the previous version. Because the file is line-oriented those bytes are
//     whole stale records, so the reader sees a superset of the intended entries.
//     Truncating first would instead expose a short file and the reader would see
//     a subset, turning the race into a resolution failure. A superset is the
//     strictly safer failure mode.
//
// A torn read is still possible for files larger than glibc's stdio buffer
// (typically 4096 bytes), since nss_files then issues multiple read(2) calls and
// a rewrite can land between them. Keeping the file under one buffer's worth of
// data avoids this; beyond that the residual risk is a single lookup failing and
// being retried.
func WriteInPlace(path string, contents []byte) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, FileMode)
	if err != nil {
		return fmt.Errorf("hosts file: opening %s: %w", path, err)
	}
	defer f.Close()

	unlock, err := lockExclusive(f)
	if err != nil {
		return fmt.Errorf("hosts file: locking %s: %w", path, err)
	}
	defer unlock()

	// WriteAt loops internally until everything is written or an error occurs.
	if _, err := f.WriteAt(contents, 0); err != nil {
		return fmt.Errorf("hosts file: writing %s: %w", path, err)
	}
	if err := f.Truncate(int64(len(contents))); err != nil {
		return fmt.Errorf("hosts file: truncating %s: %w", path, err)
	}
	return nil
}

// ExtraHostsToRecords converts dockerd --add-host strings ("hostname:ip") into
// records, so the task definition's extraHosts can be written into the file the
// agent owns rather than handed to dockerd.
//
// Malformed entries are dropped and reported to the caller so it can log them
// with task context.
func ExtraHostsToRecords(extraHosts []string) (records []Record, malformed []string) {
	for _, entry := range extraHosts {
		// Split on the FIRST colon. The format is "hostname:IP" and a hostname
		// cannot contain a colon, whereas an IPv6 address is nothing but colons.
		// Matches moby's opts.ValidateExtraHost, which uses SplitN(val, ":", 2).
		idx := strings.Index(entry, ":")
		if idx <= 0 || idx == len(entry)-1 {
			malformed = append(malformed, entry)
			continue
		}
		records = append(records, Record{IP: entry[idx+1:], Hosts: entry[:idx]})
	}
	return records, malformed
}

// UpsertRecord adds a record, replacing any existing line that maps the same
// hostname. It is used for the "self" records that bridge mode appends once each
// pause container has an address.
//
// Replacing rather than appending matters for two reasons: the agent may retry,
// and a container can be restarted and come back on a different address. Either
// way a stale line for the same hostname must not survive, because glibc's
// nss_files returns the FIRST match and would keep handing out the old address.
//
// Records are inserted after the managed block, matching where dockerd appends
// the self record on endpoint join.
func UpsertRecord(existing []byte, record Record) []byte {
	var kept []string
	for _, line := range strings.Split(string(existing), "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "#") && recordHostsMatch(line, record.Hosts) {
			continue // drop the stale mapping for this hostname
		}
		kept = append(kept, line)
	}
	kept = append(kept, strings.TrimRight(record.String(), "\n"))
	return []byte(strings.Join(kept, "\n") + "\n")
}

// recordHostsMatch reports whether a hosts file line maps exactly the given
// hostname. It compares the name list rather than doing a substring test so that
// "web" does not match a line for "web-2".
func recordHostsMatch(line, hosts string) bool {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return false
	}
	return strings.Join(fields[1:], " ") == hosts
}
