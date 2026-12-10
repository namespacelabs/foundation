// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package buildkite

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"namespacelabs.dev/foundation/std/tasks"
	buildkitepb "namespacelabs.dev/integrations/proto/namespace/cloud/buildkite"
	"namespacelabs.dev/integrations/proto/namespace/cloud/buildkite/buildkiteconnect"
	iamv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/iam/v1beta"
	"namespacelabs.dev/integrations/proto/namespace/stdlib"
)

type fakeQueueServiceClient struct {
	listed          bool
	getQueueID      string
	currentSettings *buildkitepb.QueueSettings
	updateRequest   *buildkitepb.UpdateQueueRequest
	calls           []string
}

func (f *fakeQueueServiceClient) ListQueues(context.Context, *connect.Request[buildkitepb.ListQueuesRequest]) (*connect.Response[buildkitepb.ListQueuesResponse], error) {
	f.listed = true
	return connect.NewResponse(&buildkitepb.ListQueuesResponse{
		Queues: []*buildkitepb.BuildkiteQueue{{Id: "queue-1", QueueName: "default"}},
	}), nil
}

func (f *fakeQueueServiceClient) GetQueue(_ context.Context, request *connect.Request[buildkitepb.GetQueueRequest]) (*connect.Response[buildkitepb.QueueResponse], error) {
	f.calls = append(f.calls, "get")
	f.getQueueID = request.Msg.GetQueueId()
	return connect.NewResponse(&buildkitepb.QueueResponse{
		Queue: &buildkitepb.BuildkiteQueue{Id: "queue-1", QueueName: "default", Settings: f.currentSettings},
	}), nil
}

func (f *fakeQueueServiceClient) UpdateQueue(_ context.Context, request *connect.Request[buildkitepb.UpdateQueueRequest]) (*connect.Response[buildkitepb.QueueResponse], error) {
	f.calls = append(f.calls, "update")
	f.updateRequest = request.Msg
	return connect.NewResponse(&buildkitepb.QueueResponse{
		Queue: &buildkitepb.BuildkiteQueue{
			Id:       "queue-1",
			Settings: &buildkitepb.QueueSettings{Permissions: &buildkitepb.Permissions{PermissionsType: buildkitepb.PermissionsType_CUSTOM}},
		},
	}), nil
}

func TestQueuesList(t *testing.T) {
	for _, name := range []string{"queue", "queues"} {
		t.Run(name, func(t *testing.T) {
			fake := installFakeClient(t)
			stdout, err := runBuildkiteCommand(t, name, "list", "-o", "json")
			if err != nil {
				t.Fatalf("command failed: %v", err)
			}
			output := &buildkitepb.ListQueuesResponse{}
			if err := protojson.Unmarshal(stdout, output); err != nil {
				t.Fatalf("decode output: %v", err)
			}
			if !fake.listed || len(output.GetQueues()) != 1 || output.GetQueues()[0].GetQueueName() != "default" {
				t.Fatalf("listed = %v, output = %#v", fake.listed, output)
			}
		})
	}
}

func TestQueuesAliasHidden(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"queue", "--help"}, {"__complete", "queue"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := NewBuildkiteCmd()
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("command failed: %v", err)
			}
			if !strings.Contains(output.String(), "queue") {
				t.Fatalf("output missing queue command: %s", &output)
			}
			for _, line := range strings.Split(output.String(), "\n") {
				fields := strings.Fields(line)
				if len(fields) > 0 && fields[0] == "queues" {
					t.Fatalf("output advertises hidden alias: %s", &output)
				}
			}
		})
	}
}

func TestQueuesGetAliasHidden(t *testing.T) {
	cmd := NewBuildkiteCmd()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"queue", "--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("command failed: %v", err)
	}
	if !strings.Contains(output.String(), "describe") {
		t.Fatalf("output missing describe command: %s", &output)
	}
	for _, line := range strings.Split(output.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "get" {
			t.Fatalf("output advertises hidden get alias: %s", &output)
		}
	}
}

func TestQueuesDescribeJSON(t *testing.T) {
	for _, name := range []string{"describe", "get"} {
		t.Run(name, func(t *testing.T) {
			fake := installFakeClient(t)
			fake.currentSettings.EgressPolicyTag = "restricted"
			fake.currentSettings.ProtectedEnvironmentVariables = []string{"BASH_ENV", "GIT_CONFIG_*"}
			stdout, err := runBuildkiteCommand(t, "queue", name, "queue-1", "--output", "json")
			if err != nil {
				t.Fatalf("command failed: %v", err)
			}
			output := &buildkitepb.QueueResponse{}
			if err := protojson.Unmarshal(stdout, output); err != nil {
				t.Fatalf("decode output: %v", err)
			}
			if fake.getQueueID != "queue-1" || output.GetQueue().GetId() != "queue-1" || output.GetQueue().GetSettings().GetEgressPolicyTag() != "restricted" {
				t.Fatalf("queue ID = %q, output = %#v", fake.getQueueID, output)
			}
			assert.Equal(t, []string{"BASH_ENV", "GIT_CONFIG_*"}, output.GetQueue().GetSettings().GetProtectedEnvironmentVariables())
		})
	}
}

func TestQueuesDescribePlain(t *testing.T) {
	fake := installFakeClient(t)
	fake.currentSettings.EgressPolicyTag = "restricted"
	fake.currentSettings.ProtectedEnvironmentVariables = []string{"BASH_ENV", "GIT_CONFIG_*"}
	fake.currentSettings.Permissions = &buildkitepb.Permissions{
		PermissionsType: buildkitepb.PermissionsType_CUSTOM,
		WorkloadPermissions: []*iamv1beta.Permission{
			{ResourceType: "vault/object", ResourceId: "secret-1", Actions: []string{"read", "list"}},
		},
	}
	fake.currentSettings.OpenTelemetrySettings = testOpenTelemetrySettings()
	stdout, err := runBuildkiteCommand(t, "queue", "describe", "queue-1")
	if err != nil {
		t.Fatalf("command failed: %v", err)
	}
	for _, want := range []string{
		"Queue ID:      queue-1",
		"Name:          default",
		"Permissions:   CUSTOM",
		"Egress Policy: restricted",
		"Protected Environment Variables: BASH_ENV, GIT_CONFIG_*",
		"Resource: vault/object secret-1",
		"Actions:  read, list",
		"OpenTelemetry:",
		"Endpoint:    https://otel.example.com:4318",
		"Protocol:    HTTP_PROTOBUF",
		"- Authorization: from secret sec_abcdefg",
		"- X-Tenant: (static value)",
		"Resource Attributes:\n    - deployment.environment=prod\n    - service.name=ci",
	} {
		if !strings.Contains(string(stdout), want) {
			t.Errorf("output missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(string(stdout), "static-token") {
		t.Errorf("output contains static header value:\n%s", stdout)
	}
}

func TestQueuesDescribePlainOmitsUnsetSettings(t *testing.T) {
	fake := installFakeClient(t)
	fake.currentSettings = nil
	stdout, err := runBuildkiteCommand(t, "queue", "describe", "queue-1")
	if err != nil {
		t.Fatalf("command failed: %v", err)
	}
	for _, unwanted := range []string{"Settings:", "Permissions:", "Egress Policy:", "Cache Volume Commit:", "Protected Environment Variables:", "OpenTelemetry:"} {
		if strings.Contains(string(stdout), unwanted) {
			t.Errorf("output contains %q:\n%s", unwanted, stdout)
		}
	}
}

func TestQueuesDescribePlainCacheVolumeCommit(t *testing.T) {
	for _, tc := range []struct {
		commit buildkitepb.CacheVolumeSettings_CacheVolumeCommit
		want   string
	}{
		{buildkitepb.CacheVolumeSettings_CACHE_VOLUME_COMMIT_NEVER, "NEVER"},
		{buildkitepb.CacheVolumeSettings_CACHE_VOLUME_COMMIT_DEFAULT, "DEFAULT"},
		{buildkitepb.CacheVolumeSettings_CACHE_VOLUME_COMMIT_UNSPECIFIED, ""},
	} {
		t.Run(tc.commit.String(), func(t *testing.T) {
			fake := installFakeClient(t)
			fake.currentSettings = &buildkitepb.QueueSettings{
				CacheVolumeSettings: &buildkitepb.CacheVolumeSettings{Commit: tc.commit},
			}
			stdout, err := runBuildkiteCommand(t, "queue", "describe", "queue-1")
			if err != nil {
				t.Fatalf("command failed: %v", err)
			}
			if tc.want == "" {
				if strings.Contains(string(stdout), "Cache Volume Commit:") {
					t.Errorf("output contains unset cache volume commit setting:\n%s", stdout)
				}
			} else if !strings.Contains(string(stdout), "Cache Volume Commit: "+tc.want+"\n") {
				t.Errorf("output missing cache volume commit setting %s:\n%s", tc.want, stdout)
			}
		})
	}
}

func TestQueuesDescribeSpecRoundTripsThroughUpdate(t *testing.T) {
	fake := installFakeClient(t)
	fake.currentSettings.EgressPolicyTag = "restricted"
	fake.currentSettings.ProtectedEnvironmentVariables = []string{"BASH_ENV", "GIT_CONFIG_*"}
	fake.currentSettings.Permissions = &buildkitepb.Permissions{
		PermissionsType: buildkitepb.PermissionsType_CUSTOM,
		WorkloadPermissions: []*iamv1beta.Permission{
			{ResourceType: "vault/object", ResourceId: "secret-1", Actions: []string{"read"}},
		},
	}
	fake.currentSettings.CacheVolumeSettings = &buildkitepb.CacheVolumeSettings{Commit: buildkitepb.CacheVolumeSettings_CACHE_VOLUME_COMMIT_NEVER}
	fake.currentSettings.OpenTelemetrySettings = testOpenTelemetrySettings()
	stdout, err := runBuildkiteCommand(t, "queue", "describe", "queue-1", "-o", "spec")
	if err != nil {
		t.Fatalf("command failed: %v", err)
	}
	if strings.Contains(string(stdout), "queue-1") || !strings.Contains(string(stdout), "egress_policy_tag") || !strings.Contains(string(stdout), "open_telemetry_settings") {
		t.Fatalf("spec output = %s, want only settings with proto field names", stdout)
	}
	assert.Contains(t, string(stdout), "protected_environment_variables")

	specPath := filepath.Join(t.TempDir(), "spec.json")
	if err := os.WriteFile(specPath, stdout, 0o600); err != nil {
		t.Fatalf("write spec file: %v", err)
	}
	if _, err := runBuildkiteCommand(t, "queue", "update", "queue-1", "--spec_file", specPath); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if !proto.Equal(fake.updateRequest.GetSettings(), fake.currentSettings) {
		t.Fatalf("updated settings = %v, want %v", fake.updateRequest.GetSettings(), fake.currentSettings)
	}
}

func TestQueuesDescribeSpecEmptySettings(t *testing.T) {
	fake := installFakeClient(t)
	for _, settings := range []*buildkitepb.QueueSettings{
		nil,
		{Permissions: &buildkitepb.Permissions{}},
	} {
		fake.currentSettings = settings
		stdout, err := runBuildkiteCommand(t, "queue", "describe", "queue-1", "-o", "spec")
		if err != nil {
			t.Fatalf("command failed: %v", err)
		}
		if got := strings.TrimSpace(string(stdout)); got != "{}" {
			t.Fatalf("spec output = %q, want {}", got)
		}
	}
}

func TestQueuesInvalidOutput(t *testing.T) {
	installFakeClient(t)
	for _, args := range [][]string{{"list", "-o", "spec"}, {"describe", "queue-1", "-o", "yaml"}, {"update", "queue-1", "--reset", "-o", "spec"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			_, err := runBuildkiteCommand(t, append([]string{"queue"}, args...)...)
			if err == nil || !strings.Contains(err.Error(), "invalid --output") {
				t.Fatalf("error = %v, want invalid output error", err)
			}
		})
	}
}

func TestQueuesUpdateCustomPermissions(t *testing.T) {
	fake := installFakeClient(t)
	fake.currentSettings.EgressPolicyTag = "existing-policy"
	unknownSetting := protowire.AppendString(protowire.AppendTag(nil, 100, protowire.BytesType), "future-setting")
	existingSettings := append([]byte(nil), fake.currentSettings.ProtoReflect().GetUnknown()...)
	existingSettings = append(existingSettings, unknownSetting...)
	fake.currentSettings.ProtoReflect().SetUnknown(existingSettings)
	stdout, err := runBuildkiteCommand(t,
		"queue", "update", "queue-1",
		"--workload_permissions", `{"resource_type":"vault/object","resource_id":"secret-1","actions":["read"]}`,
		"-o", "json",
	)
	if err != nil {
		t.Fatalf("command failed: %v", err)
	}

	req := fake.updateRequest
	if req == nil || req.GetQueueId() != "queue-1" {
		t.Fatalf("request = %#v, want queue-1", req)
	}
	if got := strings.Join(fake.calls, ","); got != "get,update" {
		t.Fatalf("calls = %q, want get before update", got)
	}
	if got := string(req.GetSettings().ProtoReflect().GetUnknown()); got != string(existingSettings) {
		t.Fatalf("unknown settings = %q, want fetched settings preserved", got)
	}
	if got := req.GetSettings().GetEgressPolicyTag(); got != "existing-policy" {
		t.Fatalf("egress policy = %q, want fetched egress policy preserved", got)
	}
	permissions := req.GetSettings().GetPermissions()
	if permissions.GetPermissionsType() != buildkitepb.PermissionsType_CUSTOM || len(permissions.GetWorkloadPermissions()) != 1 {
		t.Fatalf("permissions = %#v, want one custom grant", permissions)
	}
	grant := permissions.GetWorkloadPermissions()[0]
	if grant.GetResourceType() != "vault/object" || grant.GetResourceId() != "secret-1" || len(grant.GetActions()) != 1 || grant.GetActions()[0] != "read" {
		t.Fatalf("grant = %#v, want parsed grant", grant)
	}
	output := &buildkitepb.QueueResponse{}
	if err := protojson.Unmarshal(stdout, output); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if output.GetQueue().GetSettings().GetPermissions().GetPermissionsType() != buildkitepb.PermissionsType_CUSTOM {
		t.Fatalf("output = %#v, want updated settings", output)
	}
}

func TestQueuesUpdatePlainOutput(t *testing.T) {
	installFakeClient(t)
	stdout, err := runBuildkiteCommand(t, "queue", "update", "queue-1", "--egress_policy", "restricted")
	if err != nil {
		t.Fatalf("command failed: %v", err)
	}
	for _, want := range []string{"Queue updated successfully:", "Queue ID:      queue-1", "Permissions:   CUSTOM"} {
		if !strings.Contains(string(stdout), want) {
			t.Errorf("output missing %q:\n%s", want, stdout)
		}
	}
}

func TestQueuesUpdateReset(t *testing.T) {
	fake := installFakeClient(t)
	fake.currentSettings.CacheVolumeSettings = &buildkitepb.CacheVolumeSettings{Commit: buildkitepb.CacheVolumeSettings_CACHE_VOLUME_COMMIT_NEVER}
	fake.currentSettings.ProtectedEnvironmentVariables = []string{"BASH_ENV"}
	if _, err := runBuildkiteCommand(t, "queues", "update", "queue-1", "--reset"); err != nil {
		t.Fatalf("command failed: %v", err)
	}
	if got := strings.Join(fake.calls, ","); got != "get,update" {
		t.Fatalf("calls = %q, want get before update", got)
	}
	if fake.updateRequest == nil || !proto.Equal(fake.updateRequest.GetSettings(), &buildkitepb.QueueSettings{}) {
		t.Fatalf("request = %#v, want explicit empty settings", fake.updateRequest)
	}
}

func TestQueuesUpdateSpecFileReplacesSettingsWithoutFetch(t *testing.T) {
	fake := installFakeClient(t)
	fake.currentSettings.EgressPolicyTag = "old-policy"
	fake.currentSettings.ProtoReflect().SetUnknown(append(
		fake.currentSettings.ProtoReflect().GetUnknown(),
		protowire.AppendString(protowire.AppendTag(nil, 100, protowire.BytesType), "future-setting")...,
	))
	specPath := filepath.Join(t.TempDir(), "queue-settings.json")
	spec := `{
  "permissions": {
    "permissions_type": "CUSTOM",
    "workload_permissions": [{"resource_type":"vault/object","resource_id":"secret-1","actions":["read"]}]
  },
  "egress_policy_tag": "restricted",
  "protected_environment_variables": ["BASH_ENV", "GIT_CONFIG_*"],
  "cache_volume_settings": {"commit": "CACHE_VOLUME_COMMIT_NEVER"},
  "open_telemetry_settings": {
    "otlp_endpoint": "https://otel.example.com:4318",
    "otlp_protocol": "OTLP_PROTOCOL_HTTP_PROTOBUF",
    "headers": [
      {"name": "Authorization", "value_from": {"from_secret_id": "sec_abcdefg"}},
      {"name": "X-Tenant", "value": "static-token"}
    ],
    "resource_attributes": {"service.name": "ci", "deployment.environment": "prod"}
  }
}`
	if err := os.WriteFile(specPath, []byte(spec), 0o600); err != nil {
		t.Fatalf("write spec file: %v", err)
	}

	if _, err := runBuildkiteCommand(t, "queues", "update", "queue-1", "--spec_file", specPath); err != nil {
		t.Fatalf("command failed: %v", err)
	}
	if got := strings.Join(fake.calls, ","); got != "update" {
		t.Fatalf("calls = %q, want update without get", got)
	}
	settings := fake.updateRequest.GetSettings()
	if settings.GetPermissions().GetPermissionsType() != buildkitepb.PermissionsType_CUSTOM || len(settings.GetPermissions().GetWorkloadPermissions()) != 1 {
		t.Fatalf("permissions = %#v, want complete spec permissions", settings.GetPermissions())
	}
	if got := settings.GetEgressPolicyTag(); got != "restricted" {
		t.Fatalf("egress policy = %q, want restricted", got)
	}
	if got := settings.GetOpenTelemetrySettings(); !proto.Equal(got, testOpenTelemetrySettings()) {
		t.Fatalf("open telemetry settings = %v, want %v", got, testOpenTelemetrySettings())
	}
	if got := settings.GetCacheVolumeSettings().GetCommit(); got != buildkitepb.CacheVolumeSettings_CACHE_VOLUME_COMMIT_NEVER {
		t.Fatalf("cache volume commit = %v, want NEVER", got)
	}
	assert.Equal(t, []string{"BASH_ENV", "GIT_CONFIG_*"}, settings.GetProtectedEnvironmentVariables())
	unknown := settings.ProtoReflect().GetUnknown()
	if strings.Contains(string(unknown), "future-setting") {
		t.Fatalf("settings preserved fetched field during complete replacement: %q", unknown)
	}
}

func TestQueuesUpdateEgressPolicyPreservesPermissions(t *testing.T) {
	fake := installFakeClient(t)
	fake.currentSettings.EgressPolicyTag = "old-policy"
	fake.currentSettings.CacheVolumeSettings = &buildkitepb.CacheVolumeSettings{Commit: buildkitepb.CacheVolumeSettings_CACHE_VOLUME_COMMIT_NEVER}

	if _, err := runBuildkiteCommand(t, "queues", "update", "queue-1", "--egress_policy", "restricted"); err != nil {
		t.Fatalf("command failed: %v", err)
	}
	settings := fake.updateRequest.GetSettings()
	if got := strings.Join(fake.calls, ","); got != "get,update" {
		t.Fatalf("calls = %q, want get before update", got)
	}
	if settings.GetPermissions().GetPermissionsType() != buildkitepb.PermissionsType_DEFAULT {
		t.Fatalf("permissions = %#v, want fetched permissions preserved", settings.GetPermissions())
	}
	if got := settings.GetEgressPolicyTag(); got != "restricted" {
		t.Fatalf("egress policy = %q, want restricted", got)
	}
	if !proto.Equal(settings.GetCacheVolumeSettings(), fake.currentSettings.GetCacheVolumeSettings()) {
		t.Fatalf("cache volume settings = %v, want fetched settings preserved", settings.GetCacheVolumeSettings())
	}
}

func TestQueuesRemoveEgressPolicyPreservesPermissions(t *testing.T) {
	fake := installFakeClient(t)
	fake.currentSettings.EgressPolicyTag = "restricted"

	if _, err := runBuildkiteCommand(t, "queues", "update", "queue-1", "--remove_egress_policy"); err != nil {
		t.Fatalf("command failed: %v", err)
	}
	settings := fake.updateRequest.GetSettings()
	if settings.GetPermissions().GetPermissionsType() != buildkitepb.PermissionsType_DEFAULT {
		t.Fatalf("permissions = %#v, want fetched permissions preserved", settings.GetPermissions())
	}
	if got := settings.GetEgressPolicyTag(); got != "" {
		t.Fatalf("egress policy = %q, want removed", got)
	}
}

func TestQueuesResetPermissionsPreservesEgressPolicy(t *testing.T) {
	fake := installFakeClient(t)
	fake.currentSettings.Permissions = &buildkitepb.Permissions{PermissionsType: buildkitepb.PermissionsType_CUSTOM}
	fake.currentSettings.EgressPolicyTag = "restricted"

	if _, err := runBuildkiteCommand(t, "queues", "update", "queue-1", "--reset_permissions"); err != nil {
		t.Fatalf("command failed: %v", err)
	}
	settings := fake.updateRequest.GetSettings()
	if settings.GetPermissions().GetPermissionsType() != buildkitepb.PermissionsType_DEFAULT {
		t.Fatalf("permissions = %#v, want default permissions", settings.GetPermissions())
	}
	if got := settings.GetEgressPolicyTag(); got != "restricted" {
		t.Fatalf("egress policy = %q, want fetched egress policy preserved", got)
	}
}

func TestQueuesUpdateRequiresMode(t *testing.T) {
	installFakeClient(t)
	_, err := runBuildkiteCommand(t, "queues", "update", "queue-1")
	if err == nil || !strings.Contains(err.Error(), "--workload_permissions, --reset_permissions, --cache_volume_commit, --reset_cache_volume_commit, --egress_policy, --remove_egress_policy, --protected_environment_variables, --no_protected_environment_variables, or --reset is required") {
		t.Fatalf("error = %v, want required mode error", err)
	}
}

func TestQueuesUpdateCacheVolumeCommit(t *testing.T) {
	never := &buildkitepb.CacheVolumeSettings{Commit: buildkitepb.CacheVolumeSettings_CACHE_VOLUME_COMMIT_NEVER}
	defaultCommit := &buildkitepb.CacheVolumeSettings{Commit: buildkitepb.CacheVolumeSettings_CACHE_VOLUME_COMMIT_DEFAULT}
	for _, tc := range []struct {
		name    string
		args    []string
		current *buildkitepb.CacheVolumeSettings
		want    *buildkitepb.CacheVolumeSettings
	}{
		{name: "never", args: []string{"--cache_volume_commit", "NEVER"}, current: defaultCommit, want: never},
		{name: "default", args: []string{"--cache_volume_commit", "DEFAULT"}, current: never, want: defaultCommit},
		{name: "set from unspecified", args: []string{"--cache_volume_commit", "NEVER"}, want: never},
		{name: "reset", args: []string{"--reset_cache_volume_commit"}, current: never},
		{name: "reset unspecified", args: []string{"--reset_cache_volume_commit"}},
		{name: "reset false", args: []string{"--reset_cache_volume_commit=false", "--egress_policy", "restricted"}, current: never, want: never},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := installFakeClient(t)
			fake.currentSettings.CacheVolumeSettings = tc.current
			fake.currentSettings.EgressPolicyTag = "restricted"
			fake.currentSettings.OpenTelemetrySettings = testOpenTelemetrySettings()
			fake.currentSettings.ProtoReflect().SetUnknown(protowire.AppendString(protowire.AppendTag(nil, 100, protowire.BytesType), "future-setting"))
			want := proto.Clone(fake.currentSettings).(*buildkitepb.QueueSettings)
			want.CacheVolumeSettings = tc.want
			if _, err := runBuildkiteCommand(t, append([]string{"queue", "update", "queue-1"}, tc.args...)...); err != nil {
				t.Fatalf("command failed: %v", err)
			}
			if fake.updateRequest.GetQueueId() != "queue-1" || !proto.Equal(fake.updateRequest.GetSettings(), want) {
				t.Fatalf("request = %v, want queue-1 with settings %v", fake.updateRequest, want)
			}
		})
	}
}

func TestQueuesUpdateRejectsInvalidCacheVolumeCommit(t *testing.T) {
	for _, value := range []string{"", "READ_ONLY", "READ_WRITE", "never", "UNSPECIFIED", "1"} {
		t.Run(value, func(t *testing.T) {
			fake := installFakeClient(t)
			_, err := runBuildkiteCommand(t, "queue", "update", "queue-1", "--cache_volume_commit", value)
			if err == nil || !strings.Contains(err.Error(), "must be DEFAULT or NEVER") {
				t.Fatalf("error = %v, want invalid cache volume commit setting error", err)
			}
			if fake.updateRequest != nil {
				t.Fatal("invalid commit setting updated the queue")
			}
		})
	}
}

func TestQueuesUpdateRejectsConflictingFlags(t *testing.T) {
	for _, flags := range [][]string{
		{"--cache_volume_commit", "NEVER", "--reset_cache_volume_commit"},
		{"--cache_volume_commit", "DEFAULT", "--reset"},
		{"--reset_cache_volume_commit", "--reset"},
		{"--protected_environment_variables", "BASH_ENV", "--no_protected_environment_variables"},
		{"--protected_environment_variables", "BASH_ENV", "--reset"},
		{"--no_protected_environment_variables", "--reset"},
	} {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			fake := installFakeClient(t)
			_, err := runBuildkiteCommand(t, append([]string{"queue", "update", "queue-1"}, flags...)...)
			if err == nil || !strings.Contains(err.Error(), "none of the others can be") {
				t.Fatalf("error = %v, want mutually exclusive flags error", err)
			}
			if fake.updateRequest != nil {
				t.Fatal("conflicting flags updated the queue")
			}
		})
	}
}

func TestQueuesUpdateProtectedEnvironmentVariables(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "replace", args: []string{"--protected_environment_variables", "BASH_ENV,GIT_CONFIG_*", "--protected_environment_variables", "TOKEN_*"}, want: []string{"BASH_ENV", "GIT_CONFIG_*", "TOKEN_*"}},
		{name: "wildcard", args: []string{"--protected_environment_variables", "*"}, want: []string{"*"}},
		{name: "clear", args: []string{"--no_protected_environment_variables"}},
		{name: "unrelated update", args: []string{"--cache_volume_commit", "NEVER"}, want: []string{"OLD_SECRET"}},
		{name: "clear false", args: []string{"--no_protected_environment_variables=false", "--cache_volume_commit", "NEVER"}, want: []string{"OLD_SECRET"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := installFakeClient(t)
			fake.currentSettings.EgressPolicyTag = "restricted"
			fake.currentSettings.OpenTelemetrySettings = testOpenTelemetrySettings()
			fake.currentSettings.ProtectedEnvironmentVariables = []string{"OLD_SECRET"}
			fake.currentSettings.ProtoReflect().SetUnknown(protowire.AppendString(protowire.AppendTag(nil, 100, protowire.BytesType), "future-setting"))
			_, err := runBuildkiteCommand(t, append([]string{"queue", "update", "queue-1"}, tc.args...)...)
			if !assert.NoError(t, err) || !assert.NotNil(t, fake.updateRequest) {
				return
			}
			want := proto.Clone(fake.currentSettings).(*buildkitepb.QueueSettings)
			want.ProtectedEnvironmentVariables = tc.want
			if tc.name == "unrelated update" || tc.name == "clear false" {
				want.CacheVolumeSettings = &buildkitepb.CacheVolumeSettings{Commit: buildkitepb.CacheVolumeSettings_CACHE_VOLUME_COMMIT_NEVER}
			}
			assert.Equal(t, "queue-1", fake.updateRequest.GetQueueId())
			assert.True(t, proto.Equal(want, fake.updateRequest.GetSettings()), "settings = %v, want %v", fake.updateRequest.GetSettings(), want)
		})
	}

	t.Run("empty flag requires explicit clear", func(t *testing.T) {
		fake := installFakeClient(t)
		_, err := runBuildkiteCommand(t, "queue", "update", "queue-1", "--protected_environment_variables", "")
		assert.ErrorContains(t, err, "use --no_protected_environment_variables")
		assert.Nil(t, fake.updateRequest)
	})
}

func testOpenTelemetrySettings() *buildkitepb.OpenTelemetrySettings {
	return &buildkitepb.OpenTelemetrySettings{
		OtlpEndpoint: "https://otel.example.com:4318",
		OtlpProtocol: buildkitepb.OpenTelemetrySettings_OTLP_PROTOCOL_HTTP_PROTOBUF,
		Headers: []*stdlib.HttpHeader{
			{Name: "Authorization", ValueFrom: &stdlib.ResolvableValue{FromSecretId: "sec_abcdefg"}},
			{Name: "X-Tenant", Value: "static-token"},
		},
		ResourceAttributes: map[string]string{"service.name": "ci", "deployment.environment": "prod"},
	}
}

func installFakeClient(t *testing.T) *fakeQueueServiceClient {
	t.Helper()
	fake := &fakeQueueServiceClient{
		currentSettings: &buildkitepb.QueueSettings{
			Permissions: &buildkitepb.Permissions{PermissionsType: buildkitepb.PermissionsType_DEFAULT},
		},
	}
	original := newQueueServiceClient
	newQueueServiceClient = func(context.Context) (buildkiteconnect.QueueServiceClient, error) { return fake, nil }
	t.Cleanup(func() { newQueueServiceClient = original })
	return fake
}

func runBuildkiteCommand(t *testing.T, args ...string) ([]byte, error) {
	t.Helper()
	ctx := tasks.WithSink(context.Background(), tasks.NullSink())
	cmd := NewBuildkiteCmd()
	cmd.SetArgs(args)

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = oldStdout }()

	runErr := tasks.Action("test.buildkite").Run(ctx, func(ctx context.Context) error {
		return cmd.ExecuteContext(ctx)
	})
	if err := w.Close(); err != nil {
		t.Fatalf("close stdout: %v", err)
	}
	stdout, readErr := io.ReadAll(r)
	if readErr != nil {
		t.Fatalf("read stdout: %v", readErr)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("close stdout reader: %v", err)
	}
	return stdout, runErr
}
