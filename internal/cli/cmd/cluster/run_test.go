// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cluster

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"namespacelabs.dev/foundation/internal/providers/nscloud/api"
	computev1beta "namespacelabs.dev/integrations/proto/namespace/cloud/compute/v1beta"
)

func TestRunCmdRejectsDocumentedPurposeWithOn(t *testing.T) {
	cmd := NewRunCmd()
	cmd.SetArgs([]string{
		"--image", "busybox:latest",
		"--on", "existing-instance",
		"--documented_purpose", "testing-purpose",
	})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	err := cmd.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("ExecuteContext() error = nil, want validation error")
	}

	if !strings.Contains(err.Error(), "--documented_purpose can only be set when creating an environment") {
		t.Fatalf("ExecuteContext() error = %q, want documented_purpose validation error", err)
	}
}

func TestRunCmdRejectsUserWithOn(t *testing.T) {
	cmd := NewRunCmd()
	cmd.SetArgs([]string{
		"--image", "busybox:latest",
		"--on", "existing-instance",
		"--user", "1000:1000",
	})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	err := cmd.ExecuteContext(context.Background())
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "--user can only be set when creating an environment")
	}
}

func TestToPublicContainerRequest(t *testing.T) {
	ctr, err := toPublicContainerRequest(CreateContainerOpts{
		Name:            "web",
		Image:           "nginx:latest",
		Args:            []string{"-g", "daemon off;"},
		Env:             map[string]string{"FOO": "bar"},
		EnableDocker:    true,
		ForwardNscState: true,
		ExposeNscBins:   true,
		Network:         "host",
		ExportedPorts: []exportContainerPort{
			{
				ContainerPort: 8080,
				HttpIngressRules: []*api.ContainerPort_HttpMatchRule{
					{
						Match:              &api.ContainerPort_HttpMatch{Method: []string{"GET"}, Path: "/health"},
						DoesNotRequireAuth: true,
					},
				},
			},
		},
		Experimental: map[string]any{
			"host_mount": []api.ContainerBindMount{
				{HostPath: "/volumes/volume0", ContainerPath: "/data"},
			},
		},
	})
	if !assert.NoError(t, err) {
		return
	}

	assert.Equal(t, "web", ctr.Name)
	assert.Equal(t, "nginx:latest", ctr.ImageRef)
	assert.Equal(t, []string{"-g", "daemon off;"}, ctr.Args)
	assert.Equal(t, map[string]string{"FOO": "bar"}, ctr.Environment)
	assert.Equal(t, "/var/run/docker.sock", ctr.DockerSockPath)
	assert.Equal(t, "/var/run/nsc", ctr.NscStatePath)
	assert.Equal(t, "/nsc/bin", ctr.NscBinsPath)
	assert.Equal(t, computev1beta.ContainerRequest_HOST, ctr.Network)
	assert.Equal(t, computev1beta.ContainerRequest_JOB, ctr.WorkloadType)
	if assert.Len(t, ctr.ExportPorts, 1) {
		assert.Equal(t, int32(8080), ctr.ExportPorts[0].ContainerPort)
		assert.Equal(t, computev1beta.ContainerPort_HTTP, ctr.ExportPorts[0].Proto)
		if assert.Len(t, ctr.ExportPorts[0].HttpMatchRule, 1) {
			assert.True(t, ctr.ExportPorts[0].HttpMatchRule[0].DoesNotRequireAuth)
			assert.Equal(t, "/health", ctr.ExportPorts[0].HttpMatchRule[0].Match.Path)
			assert.Equal(t, []string{"GET"}, ctr.ExportPorts[0].HttpMatchRule[0].Match.Method)
		}
	}
	if assert.NotNil(t, ctr.Experimental) && assert.Len(t, ctr.Experimental.HostMount, 1) {
		assert.Equal(t, "/volumes/volume0", ctr.Experimental.HostMount[0].HostPath)
		assert.Equal(t, "/data", ctr.Experimental.HostMount[0].ContainerPath)
	}

	_, err = toPublicContainerRequest(CreateContainerOpts{Name: "bad", Image: "busybox", Network: "invalid"})
	assert.Error(t, err)

	_, err = toPublicContainerRequest(CreateContainerOpts{Name: "bad", Image: "busybox", User: "root"})
	assert.Error(t, err)
}
