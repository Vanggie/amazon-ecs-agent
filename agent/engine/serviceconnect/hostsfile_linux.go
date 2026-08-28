//go:build linux
// +build linux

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

// Manager-bound half of the /etc/hosts bind mount implementation: staging files
// on the host, locating them per container, and updating them at runtime. The
// content model and the in-place writer live in hostsfile.go.

package serviceconnect

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	apicontainer "github.com/aws/amazon-ecs-agent/agent/api/container"
	apiserviceconnect "github.com/aws/amazon-ecs-agent/agent/api/serviceconnect"
	apitask "github.com/aws/amazon-ecs-agent/agent/api/task"
	"github.com/aws/amazon-ecs-agent/agent/engine/serviceconnect/hostsfile"
	"github.com/aws/amazon-ecs-agent/ecs-agent/ipcompatibility"
	"github.com/aws/amazon-ecs-agent/ecs-agent/logger"
	"github.com/aws/amazon-ecs-agent/ecs-agent/logger/field"
)

// hostsDirHostPath returns the host directory holding a staged hosts file.
// scopeKey is the task ID for awsvpc (one shared file for the whole task, since
// every container shares the task ENI and therefore the same self record) and
// taskID/<pause container name> for bridge mode, where each application container
// sits behind its own pause container with its own IP and so needs its own self
// record.
func (m *manager) hostsDirHostPath(scopeKey string) string {
	return filepath.Join(m.statusPathHostRoot, scopeKey, hostsfile.DirName)
}

func (m *manager) hostsFileHostPath(scopeKey string) string {
	return filepath.Join(m.hostsDirHostPath(scopeKey), hostsfile.FileName)
}

// stageHostsFile creates the host-side hosts file for a scope and returns its
// path, ready to be bind mounted.
//
// This runs once per container, but all containers in a task share one file, so it
// must not clobber what earlier containers produced. Only the first call renders
// the whole file; later calls refresh just the managed block. That matters because
// two things append records after staging: bridge-mode self records (added once
// each pause container has an address) and, at runtime, the SC Agent's own DNS
// updates. A full re-render on every container create would wipe both -- in bridge
// mode it wiped every self record, since the last container created always won.
func (m *manager) stageHostsFile(scopeKey string, spec hostsfile.Spec) (string, error) {
	hostsWriteLock.Lock()
	defer hostsWriteLock.Unlock()

	dir := m.hostsDirHostPath(scopeKey)
	// Owned by AppNetUID so the SC Agent, which runs as that UID, can traverse and
	// write. mkdirAllAndChown creates any missing parent with this same mode, which
	// is why DirMode is 0700: the parent is the per-task directory holding the
	// appnet admin socket, and it must not be loosened.
	if err := mkdirAllAndChown(dir, hostsfile.DirMode, apiserviceconnect.AppNetUID, os.Getegid()); err != nil {
		return "", fmt.Errorf("service connect hosts file: creating %s: %w", dir, err)
	}

	path := m.hostsFileHostPath(scopeKey)
	existing, readErr := os.ReadFile(path)
	switch {
	case readErr == nil:
		// Already staged by an earlier container in this task. Preserve everything
		// outside the managed block.
		updated := hostsfile.ReplaceManagedBlock(existing, spec.Managed)
		if !bytes.Equal(existing, updated) {
			if err := hostsfile.WriteInPlace(path, updated); err != nil {
				return "", err
			}
		}
	case os.IsNotExist(readErr):
		if err := hostsfile.WriteInPlace(path, hostsfile.Render(spec)); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("service connect hosts file: reading %s: %w", path, readErr)
	}

	// Hand the file to the SC Agent's UID: as owner it gets read AND write, which
	// is what lets it rewrite DNS entries while the task runs.
	if err := chownFile(path, apiserviceconnect.AppNetUID, os.Getegid()); err != nil {
		return "", fmt.Errorf("service connect hosts file: chown %s: %w", path, err)
	}
	// Explicit chmod because the mode passed to OpenFile is masked by umask and has
	// no effect at all on a pre-existing file. Application containers run as an
	// arbitrary customer-chosen UID and must be able to read this.
	if err := os.Chmod(path, hostsfile.FileMode); err != nil {
		return "", fmt.Errorf("service connect hosts file: chmod %s: %w", path, err)
	}
	return path, nil
}

// UpdateServiceConnectDNSEntries rewrites the managed block of every hosts file
// belonging to a task. This is the entry point dynamic discovery drives: the SC
// Agent learns new DNS name -> VIP mappings over RTDS and the entries become
// visible to already-running application containers without a restart.
func (m *manager) UpdateServiceConnectDNSEntries(
	task *apitask.Task, dnsConfigs []apiserviceconnect.DNSConfigEntry,
) error {
	hostsWriteLock.Lock()
	defer hostsWriteLock.Unlock()

	records := dnsConfigToHostsRecords(dnsConfigs)
	scopeKeys, err := m.hostsScopeKeysForTask(task)
	if err != nil {
		return err
	}

	for _, scopeKey := range scopeKeys {
		path := m.hostsFileHostPath(scopeKey)
		existing, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				// Nothing staged for this scope yet; the file will be generated with
				// the current DNS config when the container is created.
				continue
			}
			return fmt.Errorf("service connect hosts file: reading %s: %w", path, err)
		}
		updated := hostsfile.ReplaceManagedBlock(existing, records)
		if bytes.Equal(existing, updated) {
			continue
		}
		if err := hostsfile.WriteInPlace(path, updated); err != nil {
			return err
		}
		logger.Debug("Updated Service Connect managed hosts entries", logger.Fields{
			field.TaskID: task.GetID(),
			"path":       path,
			"entries":    len(records),
		})
	}
	return nil
}

// UpdateHostsFileSelfRecordBridge writes the self record for a bridge-mode
// container group once its pause container has an IP.
//
// This closes the ordering problem that exists only in bridge mode: dockerd
// assigns the pause container's address at start time, but the hosts file has to
// exist before the container is created so it can be bind mounted. The file is
// therefore staged without self records and completed here, which is safe because
// each application container is ordered after its pause container and has not
// started yet, so it cannot observe the intermediate state.
//
// The record must name the PAUSE container's hostname, not the application
// container's name. When a container joins another's network namespace via
// --network container:<id>, dockerd copies the target's hostname into the joining
// container's config, so gethostname() inside the application container returns
// the pause container's hostname. Naming anything else leaves the container unable
// to resolve itself, which dockerd does support today. See pauseDockerID.
//
// All containers in the task share one file, so this is called once per pause
// container and the records accumulate. The write is an upsert rather than an
// append: the agent can retry, and a container can restart on a different address,
// either of which would otherwise leave a stale line that glibc would prefer over
// the current one.
func (m *manager) UpdateHostsFileSelfRecordBridge(
	task *apitask.Task, pauseContainerName, pauseDockerID, ipv4Addr, ipv6Addr string,
	instanceIPCompatibility ipcompatibility.IPCompatibility,
) error {
	hostsWriteLock.Lock()
	defer hostsWriteLock.Unlock()

	hostname := dockerDefaultHostname(pauseDockerID)
	if hostname == "" {
		return fmt.Errorf(
			"service connect hosts file: no docker id for pause container %s", pauseContainerName)
	}

	addr := ipv4Addr
	if instanceIPCompatibility.IsIPv6Only() {
		addr = ipv6Addr
	}
	if addr == "" {
		return fmt.Errorf(
			"service connect hosts file: no address for pause container %s", pauseContainerName)
	}

	path := m.hostsFileHostPath(task.GetID())
	existing, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("service connect hosts file: reading %s: %w", path, err)
	}

	updated := hostsfile.UpsertRecord(existing, hostsfile.Record{IP: addr, Hosts: hostname})
	if bytes.Equal(existing, updated) {
		return nil
	}
	if err := hostsfile.WriteInPlace(path, updated); err != nil {
		return err
	}
	logger.Debug("Wrote Service Connect hosts file self record", logger.Fields{
		field.TaskID:    task.GetID(),
		field.Container: pauseContainerName,
		"hostname":      hostname,
		"address":       addr,
	})
	return nil
}

// hostsScopeKeysForTask enumerates the hosts file scopes for a task. There is
// exactly one, in every network mode: a single task-level file shared by the SC
// Agent container and all application containers, so the SC Agent has one file to
// rewrite when DNS entries change.
func (m *manager) hostsScopeKeysForTask(task *apitask.Task) ([]string, error) {
	if !task.IsNetworkModeAWSVPC() && !task.IsNetworkModeBridge() {
		return nil, fmt.Errorf(
			"service connect hosts file: unsupported network mode %q", task.NetworkMode)
	}
	return []string{task.GetID()}, nil
}

// hostsScopeKeyForContainer returns the hosts file scope a container should mount,
// or "" if the container does not participate.
//
// Every container in the task shares one file, including the SC Agent container.
// The SC Agent is the writer and the application containers are the readers, so
// they have to be looking at the same inode for a rewrite to be observable. This
// is also what keeps the SC Agent's own resolution unchanged: today it joins the
// pause container's network sandbox and reads a hosts file that dockerd populated
// with the SC VIPs via --add-host, and a container without an explicit bind falls
// back to dockerd's sandbox file, which no longer carries those entries.
//
// One consequence in bridge mode, where each application container sits behind
// its own pause container with its own address: the shared file accumulates a
// self record per container, so a container's /etc/hosts now also resolves the
// hostnames of its task peers. dockerd would not have included those. This is
// accepted deliberately -- it is within a single task's trust boundary, and the
// alternative (a file per pause container) would mean the SC Agent has to
// discover and rewrite N files on every DNS change.
func (m *manager) hostsScopeKeyForContainer(
	task *apitask.Task, container *apicontainer.Container,
) (string, error) {
	if container.Type == apicontainer.ContainerServiceConnectRelay ||
		container.Type == apicontainer.ContainerManagedDaemon {
		return "", nil
	}
	if !task.IsNetworkModeAWSVPC() && !task.IsNetworkModeBridge() {
		return "", nil
	}
	return task.GetID(), nil
}
