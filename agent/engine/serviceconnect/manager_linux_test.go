//go:build linux && unit
// +build linux,unit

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

package serviceconnect

import (
	"io/fs"
	"os"
	"strings"
	"testing"

	apicontainer "github.com/aws/amazon-ecs-agent/agent/api/container"
	"github.com/aws/amazon-ecs-agent/agent/api/serviceconnect"
	apitask "github.com/aws/amazon-ecs-agent/agent/api/task"
	"github.com/aws/amazon-ecs-agent/agent/dockerclient/dockerapi"
	"github.com/aws/amazon-ecs-agent/agent/engine/serviceconnect/hostsfile"
	"github.com/aws/amazon-ecs-agent/ecs-agent/ipcompatibility"
	dockertypes "github.com/docker/docker/api/types"
	dockercontainer "github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDNSConfigToDockerExtraHostsFormat(t *testing.T) {
	tt := []struct {
		dnsConfigs      []serviceconnect.DNSConfigEntry
		expectedRestult []string
	}{
		{
			dnsConfigs: []serviceconnect.DNSConfigEntry{
				{
					HostName: "my.test.host",
					Address:  "169.254.1.1",
				},
				{
					HostName: "my.test.host2",
					Address:  "ff06::c3",
				},
			},
			expectedRestult: []string{
				"my.test.host:169.254.1.1",
				"my.test.host2:ff06::c3",
			},
		},
		{
			dnsConfigs:      nil,
			expectedRestult: nil,
		},
	}

	for _, tc := range tt {
		res := DNSConfigToDockerExtraHostsFormat(tc.dnsConfigs)
		assert.Equal(t, tc.expectedRestult, res, "Wrong docker host config ")
	}
}

// TestPauseContainerModificationsForServiceConnect verifies that Service Connect
// DNS entries are delivered through a bind mounted /etc/hosts rather than
// dockerd's --add-host. The pause container used to be the only container that
// received the entries (dockerd shares its hosts file with the rest of the
// network namespace); now every participating container mounts the same
// host-side file so the SC Agent can rewrite it while the task runs.
// stageHostsFile runs once per container but all containers in a task share one
// file, so a later container must not wipe records an earlier one produced. This
// is the bug that made every bridge-mode self record disappear: the file was
// fully re-rendered on each container create, and the last container won.
// The self record must name the pause container's hostname, because dockerd copies
// that hostname into every container joining its network namespace -- so it is what
// gethostname() returns inside the application containers.
//
// Measured against a stock agent on a bridge SC task:
//
//	pause container ID acc1186876fa5adad...  Config.Hostname "acc1186876fa"
//	app container joined via --network container:acc1186876fa5adad...
//	  gethostname() -> "acc1186876fa"
//	  dockerd self record -> "172.17.0.3  acc1186876fa"
//
// An earlier version used the application container name ("app-one"), which never
// matched gethostname() and so left the container unable to resolve itself.
func TestDockerDefaultHostnameMatchesPauseContainerHostname(t *testing.T) {
	assert.Equal(t, "acc1186876fa",
		dockerDefaultHostname("acc1186876fa5adad0ca1c3108f15b0bf8ff2c3df1b2762a493cf52e7a9678e3"),
		"must be the 12-character prefix dockerd uses as the default hostname")

	// Short or empty IDs must not panic; the caller treats "" as an error.
	assert.Equal(t, "abc", dockerDefaultHostname("abc"))
	assert.Equal(t, "", dockerDefaultHostname(""))
}

func TestStageHostsFilePreservesRecordsAppendedAfterStaging(t *testing.T) {
	origMkdir := mkdirAllAndChown
	mkdirAllAndChown = func(p string, perm fs.FileMode, uid, gid int) error {
		return os.MkdirAll(p, perm)
	}
	origChown := chownFile
	chownFile = func(string, int, int) error { return nil }
	defer func() {
		mkdirAllAndChown = origMkdir
		chownFile = origChown
	}()

	m := &manager{statusPathHostRoot: t.TempDir()}
	scope := "task-abc"
	spec := hostsfile.Spec{
		Managed: []hostsfile.Record{{IP: "127.255.0.1", Hosts: "backend.prod"}},
	}

	// First container in the task stages the file.
	path, err := m.stageHostsFile(scope, spec)
	require.NoError(t, err)

	// A pause container starts and its self record is appended, exactly as
	// UpdateHostsFileSelfRecordBridge does.
	existing, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, hostsfile.WriteInPlace(path,
		hostsfile.UpsertRecord(existing, hostsfile.Record{IP: "172.17.0.2", Hosts: "app-one"})))

	// A second container in the same task is now created, which stages again.
	_, err = m.stageHostsFile(scope, spec)
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(got), "172.17.0.2\tapp-one\n",
		"staging a later container must not wipe an earlier self record")
	assert.Contains(t, string(got), "127.255.0.1\tbackend.prod\n")
	assert.Equal(t, 1, strings.Count(string(got), hostsfile.BlockBegin),
		"managed block must not be duplicated")
}

// A DNS update that lands between two container creates must also survive.
func TestStageHostsFileRefreshesManagedBlockWithoutLosingSelfRecords(t *testing.T) {
	origMkdir := mkdirAllAndChown
	mkdirAllAndChown = func(p string, perm fs.FileMode, uid, gid int) error {
		return os.MkdirAll(p, perm)
	}
	origChown := chownFile
	chownFile = func(string, int, int) error { return nil }
	defer func() {
		mkdirAllAndChown = origMkdir
		chownFile = origChown
	}()

	m := &manager{statusPathHostRoot: t.TempDir()}
	scope := "task-xyz"

	path, err := m.stageHostsFile(scope, hostsfile.Spec{
		Managed: []hostsfile.Record{{IP: "127.255.0.1", Hosts: "backend.prod"}},
	})
	require.NoError(t, err)

	existing, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, hostsfile.WriteInPlace(path,
		hostsfile.UpsertRecord(existing, hostsfile.Record{IP: "172.17.0.9", Hosts: "app-two"})))

	// Second create carries an additional discovered service.
	_, err = m.stageHostsFile(scope, hostsfile.Spec{
		Managed: []hostsfile.Record{
			{IP: "127.255.0.1", Hosts: "backend.prod"},
			{IP: "127.255.0.2", Hosts: "payments.prod"},
		},
	})
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(got), "127.255.0.2\tpayments.prod\n", "new SC entry should land")
	assert.Contains(t, string(got), "172.17.0.9\tapp-two\n", "self record must survive")
}

func TestPauseContainerModificationsForServiceConnect(t *testing.T) {
	scTask, pauseContainer, serviceConnectContainer := getAWSVPCTask(t)
	// Production tasks always have this set by Task.initNetworkMode during
	// post-unmarshal (an empty value from ACS defaults to bridge). The fixture
	// does not run that path, so set it explicitly: the hosts file scope is keyed
	// off the network mode.
	scTask.NetworkMode = apitask.AWSVPCNetworkMode
	// mockENI carries no PrivateDNSName, so there would be no self record to
	// assert. Set one (and restore it, since mockENI is shared across tests) so
	// the hostname -> IP record dockerd used to append on endpoint join is
	// actually covered.
	primaryENI := scTask.GetPrimaryENI()
	primaryENI.PrivateDNSName = "eni.ip.region.compute.internal"
	defer func() { primaryENI.PrivateDNSName = "" }()

	type testCase struct {
		name             string
		container        *apicontainer.Container
		expectHostsMount bool
		needsImage       bool
	}
	testcases := []testCase{
		{
			name:             "Pause container mounts the hosts file",
			container:        pauseContainer,
			expectHostsMount: true,
		},
	}
	// Every container in the task mounts the same file, including the SC Agent
	// container: it inherits the SC entries today via the shared network sandbox,
	// so excluding it would silently change its own name resolution.
	for _, container := range scTask.Containers {
		if container == pauseContainer {
			continue
		}
		testcases = append(testcases, testCase{
			name:             container.Name,
			container:        container,
			expectHostsMount: true,
			needsImage:       container == serviceConnectContainer,
		})
	}

	// One shared root for the whole test, so every subtest resolves to the same
	// host path and the shared-file contract is actually asserted.
	statusRoot := t.TempDir()
	relayRoot := t.TempDir()
	var sharedHostsPath string

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			origMkdir := mkdirAllAndChown
			mkdirAllAndChown = func(path string, perm fs.FileMode, uid, gid int) error {
				return os.MkdirAll(path, perm)
			}
			// Unit tests run unprivileged, so they cannot hand the file to the
			// AppNet UID the way the agent does as root.
			origChown := chownFile
			chownFile = func(string, int, int) error { return nil }
			defer func() {
				mkdirAllAndChown = origMkdir
				chownFile = origChown
			}()

			hostConfig := &dockercontainer.HostConfig{}
			scManager := &manager{
				agentContainerImageName: "container_image",
				agentContainerTag:       "tag",
				statusPathHostRoot:      statusRoot,
				statusFileName:          defaultStatusFileName,
				relayPathHost:           relayRoot,
			}
			err := scManager.AugmentTaskContainer(scTask, tc.container, hostConfig,
				ipcompatibility.NewIPv4OnlyCompatibility())
			require.NoError(t, err)

			// The SC VIPs must no longer be handed to dockerd.
			assert.Empty(t, hostConfig.ExtraHosts,
				"SC DNS entries must travel via the bind mounted hosts file, not --add-host")

			hostsPath := scManager.hostsFileHostPath(scTask.GetID())
			expectedBind := hostsPath + ":" + hostsfile.PathContainer
			if !tc.expectHostsMount {
				assert.NotContains(t, hostConfig.Binds, expectedBind)
				return
			}
			assert.Contains(t, hostConfig.Binds, expectedBind)
			// Every participating container must resolve to the SAME host path:
			// the SC Agent is the writer and the application containers are the
			// readers, so they have to share one inode for a rewrite to be visible.
			if sharedHostsPath == "" {
				sharedHostsPath = hostsPath
			}
			assert.Equal(t, sharedHostsPath, hostsPath,
				"all containers in the task must mount the same hosts file")

			contents, err := os.ReadFile(hostsPath)
			require.NoError(t, err)
			got := string(contents)

			// Docker's default records must survive; dockerd no longer writes them.
			assert.Contains(t, got, "127.0.0.1\tlocalhost\n")
			// SC VIP lands inside the managed block.
			assert.Contains(t, got, "169.254.1.1\thost1.my.corp\n")
			assert.Contains(t, got, hostsfile.BlockBegin)
			assert.Contains(t, got, hostsfile.BlockEnd)
			// The task ENI self record dockerd used to append on endpoint join.
			assert.Contains(t, got, "10.0.0.1\teni.ip.region.compute.internal\n")
			// Both address families of the SC VIP are kept, even though this
			// instance is IPv4-only. Filtering the IPv6 VIP would change which
			// address clients resolve to, which is a product decision rather than
			// something this plumbing should silently do.
			assert.Contains(t, got, "ff06::c4\thost1.my.corp\n")
			// Docker's IPv6 default records must survive; dockerd emits them even
			// on IPv4-only instances and no longer writes this file at all.
			assert.Contains(t, got, "::1\tlocalhost ip6-localhost ip6-loopback\n")
			assert.Contains(t, got, "ff02::2\tip6-allrouters\n")
		})
	}
}

func TestAgentContainerModificationsForServiceConnect_NonPrivileged(t *testing.T) {
	testAgentContainerModificationsForServiceConnect(t, false)
}

func TestGetECSAgentLogPathContainer(t *testing.T) {
	oldVal := os.Getenv(ecsAgentLogFileENV)
	defer func() {
		if oldVal != "" {
			os.Setenv(ecsAgentLogFileENV, oldVal)
		}
	}()

	type testCase struct {
		envVal   string
		expected string
	}
	testcases := []testCase{
		{
			envVal:   "/log/ecs-agent.log",
			expected: "/log",
		},
		{
			envVal:   "/some/path/to/log/ecs-agent.log",
			expected: "/some/path/to/log",
		},
		{
			envVal:   "",
			expected: "/log",
		},
	}
	for _, tc := range testcases {
		t.Run("", func(t *testing.T) {
			if tc.envVal == "" {
				os.Unsetenv(ecsAgentLogFileENV)
			} else {
				os.Setenv(ecsAgentLogFileENV, tc.envVal)
			}
			actualPath := getECSAgentLogPathContainer()
			assert.Equal(t, tc.expected, actualPath)

		})
	}
}

func TestGetSupportedAppnetInterfaceVerToCapabilities(t *testing.T) {
	testCases := []struct {
		name                 string
		appNetAgentVersion   string
		expectedCapabilities []string
	}{
		{
			name:                 "test supported service connect capabilities for AppNet agent version v1",
			appNetAgentVersion:   "",
			expectedCapabilities: nil,
		},
		{
			name:                 "test supported service connect capabilities for AppNet agent version v1",
			appNetAgentVersion:   "v1",
			expectedCapabilities: []string{"ecs.capability.service-connect-v1"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			scManager := &manager{}
			scCapabilities, err := scManager.GetCapabilitiesForAppnetInterfaceVersion(tc.appNetAgentVersion)
			assert.NoError(t, err)
			assert.Equal(t, tc.expectedCapabilities, scCapabilities)
		})
	}
}

func TestGetRegionFromContainerInstanceARN(t *testing.T) {
	tests := []struct {
		name                 string
		containerInstanceARN string
		expectedRegion       string
	}{
		{
			name:                 "Valid ARN - US West 2",
			containerInstanceARN: "arn:aws:ecs:us-west-2:123456789012:container-instance/12345678-1234-1234-1234-123456789012",
			expectedRegion:       "us-west-2",
		},
		{
			name:                 "Valid ARN - EU Central 1",
			containerInstanceARN: "arn:aws:ecs:eu-central-1:123456789012:container-instance/87654321-4321-4321-4321-210987654321",
			expectedRegion:       "eu-central-1",
		},
		{
			name:                 "Valid ARN - AP Southeast 1",
			containerInstanceARN: "arn:aws:ecs:ap-southeast-1:123456789012:container-instance/11223344-5566-7788-9900-112233445566",
			expectedRegion:       "ap-southeast-1",
		},
		{
			name:                 "Valid ARN - US Gov West 1",
			containerInstanceARN: "arn:aws-us-gov:ecs:us-gov-west-1:123456789012:container-instance/98765432-1234-5678-9012-123456789012",
			expectedRegion:       "us-gov-west-1",
		},
		{
			name:                 "Valid ARN - CN North 1",
			containerInstanceARN: "arn:aws-cn:ecs:cn-north-1:123456789012:container-instance/11223344-5566-7788-9900-112233445566",
			expectedRegion:       "cn-north-1",
		},
		{
			name:                 "Invalid ARN - Missing Region",
			containerInstanceARN: "arn:aws:ecs::123456789012:container-instance/12345678-1234-1234-1234-123456789012",
			expectedRegion:       "",
		},
		{
			name:                 "Invalid ARN - Wrong Service",
			containerInstanceARN: "arn:aws:ec2:us-west-2:123456789012:instance/i-1234567890abcdef0",
			expectedRegion:       "us-west-2",
		},
		{
			name:                 "Invalid ARN Format",
			containerInstanceARN: "invalid:arn:format",
			expectedRegion:       "",
		},
		{
			name:                 "Empty ARN",
			containerInstanceARN: "",
			expectedRegion:       "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getRegionFromContainerInstanceARN(tt.containerInstanceARN)
			assert.Equal(t, tt.expectedRegion, result, "Unexpected region for ARN: %s", tt.containerInstanceARN)
		})
	}
}

func TestIsIsoRegion(t *testing.T) {
	tests := []struct {
		name           string
		region         string
		expectedResult bool
	}{
		{
			name:           "AWS Standard Region - US West 2",
			region:         "us-west-2",
			expectedResult: false,
		},
		{
			name:           "AWS Standard Region - EU Central 1",
			region:         "eu-central-1",
			expectedResult: false,
		},
		{
			name:           "AWS GovCloud Region - US Gov West 1",
			region:         "us-gov-west-1",
			expectedResult: false,
		},
		{
			name:           "AWS GovCloud Region - US Gov East 1",
			region:         "us-gov-east-1",
			expectedResult: false,
		},
		{
			name:           "AWS China Region - CN North 1",
			region:         "cn-north-1",
			expectedResult: false,
		},
		{
			name:           "AWS China Region - CN Northwest 1",
			region:         "cn-northwest-1",
			expectedResult: false,
		},
		{
			name:           "ISO Region - US ISO East 1",
			region:         "us-iso-east-1",
			expectedResult: true,
		},
		{
			name:           "ISO Region - US ISOB East 1",
			region:         "us-isob-east-1",
			expectedResult: true,
		},
		{
			name:           "Unknown Region",
			region:         "unknown-region",
			expectedResult: true,
		},
		{
			name:           "Empty Region",
			region:         "",
			expectedResult: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isIsoRegion(tt.region)
			assert.Equal(t, tt.expectedResult, result, "Unexpected result for region: %s", tt.region)
		})
	}
}

// Tests that AugmentTaskContainer returns an error if it fails.
func TestAugmentTaskContainerError(t *testing.T) {
	t.Run("returns an error if container IP mapping could not be generated", func(t *testing.T) {
		// Task containers do not have an IPv6 address
		task := &apitask.Task{
			NetworkMode: apitask.BridgeNetworkMode,
			Containers: []*apicontainer.Container{
				{
					Type: apicontainer.ContainerCNIPause,
					Name: "~internal~ecs~pause-web",
					NetworkSettingsUnsafe: &dockertypes.NetworkSettings{
						DefaultNetworkSettings: dockertypes.DefaultNetworkSettings{
							IPAddress: "1.2.3.4",
						},
					},
				},
				{
					Type: apicontainer.ContainerNormal,
					Name: "web",
				},
				{
					Type: apicontainer.ContainerCNIPause,
					Name: "~internal~ecs~pause-sc-container",
					NetworkSettingsUnsafe: &dockertypes.NetworkSettings{
						DefaultNetworkSettings: dockertypes.DefaultNetworkSettings{
							IPAddress: "1.2.3.5",
						},
					},
				},
				{
					Type: apicontainer.ContainerNormal,
					Name: "sc-container",
				},
			},
			ServiceConnectConfig: &serviceconnect.Config{ContainerName: "sc-container"},
		}
		scManager := &manager{}

		// Instance has IPv6-only compatibility
		err := scManager.AugmentTaskContainer(task, task.Containers[3], nil, ipcompatibility.NewIPv6OnlyCompatibility())
		namedErr, ok := err.(dockerapi.CannotCreateContainerError)
		assert.True(t, ok)
		assert.EqualError(t, namedErr, "instance is IPv6-only but no IPv6 address found for container 'web'")
	})
}

// Verifies the metadata.json reader: happy path, missing file, malformed JSON.
// Failures must degrade gracefully (return "" + warn) so older RPMs without
// metadata.json do not break AppNet container launch.
func TestReadLoadedImageDigest(t *testing.T) {
	const expectedDigest = "sha256:8bdb42f6a48b7422f5eee379a6522a446850269001e9432cea58296f5fbb1169"

	tt := []struct {
		name     string
		readFn   func(string) ([]byte, error)
		expected string
	}{
		{
			name: "valid metadata.json returns digest",
			readFn: func(string) ([]byte, error) {
				return []byte(`{"schemaVersion":1,"digest":"` + expectedDigest + `"}`), nil
			},
			expected: expectedDigest,
		},
		{
			name: "missing file returns empty digest",
			readFn: func(string) ([]byte, error) {
				return nil, os.ErrNotExist
			},
			expected: "",
		},
		{
			name: "malformed JSON returns empty digest",
			readFn: func(string) ([]byte, error) {
				return []byte(`{not valid json`), nil
			},
			expected: "",
		},
		{
			name: "empty digest field returns empty",
			readFn: func(string) ([]byte, error) {
				return []byte(`{"schemaVersion":1,"digest":""}`), nil
			},
			expected: "",
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			origRead := readMetadataFile
			readMetadataFile = tc.readFn
			defer func() { readMetadataFile = origRead }()

			m := &manager{}
			got := m.readLoadedImageDigest("v1")
			assert.Equal(t, tc.expected, got)
		})
	}
}

// Verifies augmentAgentContainer plumbs the cached digest onto the AppNet
// container via SetImageDigest. The non-empty branch is the load-bearing
// behavior (it makes ImageDigest flow to control plane); the empty branch
// guards against overwriting when an older RPM ships no metadata.json.
func TestAugmentTaskContainerSetsImageDigest(t *testing.T) {
	const testDigest = "sha256:8bdb42f6a48b7422f5eee379a6522a446850269001e9432cea58296f5fbb1169"

	tt := []struct {
		name           string
		managerDigest  string
		expectedDigest string
	}{
		{
			name:           "manager has digest, container gets it",
			managerDigest:  testDigest,
			expectedDigest: testDigest,
		},
		{
			name:           "manager has empty digest, container untouched",
			managerDigest:  "",
			expectedDigest: "",
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			origMkdir := mkdirAllAndChown
			mkdirAllAndChown = func(path string, perm fs.FileMode, uid, gid int) error {
				return nil
			}
			defer func() { mkdirAllAndChown = origMkdir }()

			scTask, _, serviceConnectContainer := getAWSVPCTask(t)

			scManager := &manager{
				agentContainerImageName: "container_image",
				agentContainerTag:       "tag",
				appnetImageDigest:       tc.managerDigest,
			}

			err := scManager.AugmentTaskContainer(scTask, serviceConnectContainer,
				&dockercontainer.HostConfig{}, ipcompatibility.NewIPv4OnlyCompatibility())
			assert.NoError(t, err)
			assert.Equal(t, tc.expectedDigest, serviceConnectContainer.GetImageDigest())
		})
	}
}
