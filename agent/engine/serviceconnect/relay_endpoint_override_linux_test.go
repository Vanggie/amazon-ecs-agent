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
	"testing"

	apicontainer "github.com/aws/amazon-ecs-agent/agent/api/container"
	"github.com/aws/amazon-ecs-agent/agent/config"
	mock_ecs "github.com/aws/amazon-ecs-agent/ecs-agent/api/ecs/mocks"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
)

const testContainerInstanceARN = "arn:aws:ecs:us-west-2:123456789012:container-instance/test/abc"

func relayEndpointEnv(t *testing.T, override string, client *mock_ecs.MockECSClient) string {
	t.Helper()
	return relayEnv(t, override, client)[defaultEndpointENV]
}

func relayEnv(t *testing.T, override string, client *mock_ecs.MockECSClient) map[string]string {
	t.Helper()
	m := NewManager().(*manager)
	m.relayEndpointOverride = parseRelayEndpointOverride(override)
	if client != nil {
		m.SetECSClient(client, testContainerInstanceARN)
	}
	c := &apicontainer.Container{}
	m.initRelayEnvironment(&config.Config{AWSRegion: "us-west-2"}, c)
	return c.Environment
}

func TestInitRelayEnvironment_NoOverride_UsesDiscoveredEndpoint(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := mock_ecs.NewMockECSClient(ctrl)
	client.EXPECT().DiscoverServiceConnectEndpoint(testContainerInstanceARN).
		Return("https://sc.example.com", nil)
	assert.Equal(t, "https://sc.example.com", relayEndpointEnv(t, "", client))
}

func TestInitRelayEnvironment_Override_SkipsDiscovery(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := mock_ecs.NewMockECSClient(ctrl) // no EXPECT: any call fails the test
	env := relayEnv(t, "https://sc.example.com:8443", client)
	assert.Equal(t, "https://sc.example.com", env[defaultEndpointENV])
	assert.Equal(t, "8443", env[managementPortENV])
}

func TestInitRelayEnvironment_OverrideWithoutPort_NoManagementPort(t *testing.T) {
	env := relayEnv(t, "https://sc.example.com", nil)
	assert.Equal(t, "https://sc.example.com", env[defaultEndpointENV])
	_, set := env[managementPortENV]
	assert.False(t, set)
}

func TestInitRelayEnvironment_NoOverride_NoManagementPort(t *testing.T) {
	_, set := relayEnv(t, "", nil)[managementPortENV]
	assert.False(t, set)
}

func TestInitRelayEnvironment_Override_NoECSClient(t *testing.T) {
	env := relayEnv(t, " https://sc.example.com:8443 ", nil)
	assert.Equal(t, "https://sc.example.com", env[defaultEndpointENV])
	assert.Equal(t, "8443", env[managementPortENV])
}

func TestParseRelayEndpointOverride(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"", ""},
		{"   ", ""},
		{"https://sc.example.com:8443", "https://sc.example.com:8443"},
		{"https://sc.example.com", "https://sc.example.com"},
		{"http://sc.example.com:8443", ""}, // plaintext is never allowed
		{"sc.example.com:8443", ""},        // no scheme
		{"https://", ""},                   // no host
		{"https://host/path", ""},          // path not allowed
		{"https://user@host:8443", ""},     // userinfo not allowed
	} {
		assert.Equal(t, tc.want, parseRelayEndpointOverride(tc.in), "input %q", tc.in)
	}
}
