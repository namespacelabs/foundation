// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestClusterSummaryPreservesImageRef(t *testing.T) {
	for _, container := range []string{
		`{"id":"containerd-id","image_ref":"registry.example/runner@sha256:5d9157c53577dd269717a37290f505046439d047e9b88f2306fe690e6891b78b"}`,
		`{"id":"containerd-id"}`,
	} {
		t.Run(container, func(t *testing.T) {
			summary := `[{"resource":"nsc/containers","per_resource":{"managed-id":{"container":[` + container + `]}}}]`
			var response GetKubernetesClusterSummaryResponse
			if !assert.NoError(t, json.Unmarshal([]byte(`{"summary":`+summary+`}`), &response)) {
				return
			}

			data, err := json.Marshal(response.Summary)
			if assert.NoError(t, err) {
				assert.JSONEq(t, summary, string(data))
			}
		})
	}
}

func TestFetchLogsRequestTimestampRangeUsesRFC3339(t *testing.T) {
	after := time.Date(2026, time.April, 3, 3, 0, 34, 0, time.UTC)
	before := time.Date(2026, time.April, 3, 3, 0, 35, 0, time.UTC)

	req := FetchLogsRequest{
		TimestampRange: &TimestampRange{
			After:  &after,
			Before: &before,
		},
	}

	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	jsonBody := string(data)
	if !strings.Contains(jsonBody, `"after":"2026-04-03T03:00:34Z"`) {
		t.Fatalf("json.Marshal() = %s, want RFC3339 after timestamp", jsonBody)
	}

	if !strings.Contains(jsonBody, `"before":"2026-04-03T03:00:35Z"`) {
		t.Fatalf("json.Marshal() = %s, want RFC3339 before timestamp", jsonBody)
	}

	if strings.Contains(jsonBody, `"seconds"`) || strings.Contains(jsonBody, `"nanos"`) {
		t.Fatalf("json.Marshal() = %s, want protojson-style timestamp strings", jsonBody)
	}
}

func TestGetImageRegistryResponseDecoding(t *testing.T) {
	t.Run("camelCase protojson", func(t *testing.T) {
		var resp GetImageRegistryResponse
		err := json.Unmarshal([]byte(`{
			"nscr": {"endpointAddress": "nscr.io", "repository": "tenant1"},
			"extraRegistry": [{"endpointAddress": "extra.nscr.io", "repository": "tenant1/extra"}]
		}`), &resp)
		if assert.NoError(t, err) {
			if assert.NotNil(t, resp.NSCR) {
				assert.Equal(t, "nscr.io", resp.NSCR.EndpointAddress)
				assert.Equal(t, "tenant1", resp.NSCR.Repository)
			}
			if assert.Len(t, resp.ExtraRegistry, 1) {
				assert.Equal(t, "extra.nscr.io", resp.ExtraRegistry[0].EndpointAddress)
				assert.Equal(t, "tenant1/extra", resp.ExtraRegistry[0].Repository)
			}
		}
	})

	t.Run("snake_case json", func(t *testing.T) {
		var resp GetImageRegistryResponse
		err := json.Unmarshal([]byte(`{
			"nscr": {"endpoint_address": "nscr.io", "repository": "tenant1"},
			"extra_registry": [{"endpoint_address": "extra.nscr.io", "repository": "tenant1/extra"}]
		}`), &resp)
		if assert.NoError(t, err) {
			if assert.NotNil(t, resp.NSCR) {
				assert.Equal(t, "nscr.io", resp.NSCR.EndpointAddress)
				assert.Equal(t, "tenant1", resp.NSCR.Repository)
			}
			if assert.Len(t, resp.ExtraRegistry, 1) {
				assert.Equal(t, "extra.nscr.io", resp.ExtraRegistry[0].EndpointAddress)
				assert.Equal(t, "tenant1/extra", resp.ExtraRegistry[0].Repository)
			}
		}
	})

	t.Run("cluster response snake_case registry", func(t *testing.T) {
		var resp GetKubernetesClusterResponse
		err := json.Unmarshal([]byte(`{
			"registry": {"endpoint_address": "nscr.io", "repository": "tenant1"}
		}`), &resp)
		if assert.NoError(t, err) && assert.NotNil(t, resp.Registry) {
			assert.Equal(t, "nscr.io", resp.Registry.EndpointAddress)
			assert.Equal(t, "tenant1", resp.Registry.Repository)
		}
	})
}

func TestGetProfileResponseDecoding(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want []string
	}{
		{
			name: "camelCase protojson",
			body: `{"clusterPlatform":["amd64","arm64"],"enabledPlatforms":["linux/amd64","linux/arm64"]}`,
			want: []string{"amd64", "arm64"},
		},
		{
			name: "snake_case json",
			body: `{"cluster_platform":["amd64"]}`,
			want: []string{"amd64"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resp GetProfileResponse
			if assert.NoError(t, json.Unmarshal([]byte(tc.body), &resp)) {
				assert.Equal(t, tc.want, resp.ClusterPlatform)
			}
		})
	}
}

func TestMakeAPIUsesCanonicalMethods(t *testing.T) {
	m := MakeAPI()
	methods := []string{
		m.CreateInstance.Method,
		m.GetKubernetesCluster.Method,
		m.EnsureKubernetesCluster.Method,
		m.ListKubernetesClusters.Method,
		m.DestroyKubernetesCluster.Method,
		m.ReleaseKubernetesCluster.Method,
		m.GetKubernetesClusterSummary.Method,
		m.GetKubernetesConfig.Method,
		m.GetImageRegistry.Method,
		m.FetchClusterLogs.Method,
		m.GetProfile.Method,
		m.RegisterIngress.Method,
		m.ListIngresses.Method,
		m.DeleteIngress.Method,
		m.ListVolumes.Method,
		m.DestroyVolume.Method,
		m.DestroyVolumeByTag.Method,
	}

	for _, method := range methods {
		assert.False(t, strings.HasPrefix(method, "nsl.vm."), "legacy method path %q", method)
	}

	assert.Equal(t, "namespace.private.vm.VMService/GetImageRegistry", m.GetImageRegistry.Method)
	assert.Equal(t, "namespace.private.vm.VMService/GetProfile", m.GetProfile.Method)
	assert.Equal(t, "namespace.private.vm.GlobalVMService/RegisterIngress", m.RegisterIngress.Method)
	assert.Equal(t, "namespace.private.vm.GlobalVMService/ListIngresses", m.ListIngresses.Method)
	assert.Equal(t, "namespace.private.vm.GlobalVMService/DeleteIngress", m.DeleteIngress.Method)
}

func TestLogsSelectorMatching(t *testing.T) {
	k8sLabels := map[string]string{
		"kubernetes_pod_namespace":  "default",
		"kubernetes_pod_name":       "web-1",
		"kubernetes_container_name": "app",
	}
	ctrLabels := map[string]string{
		"container_namespace": "default",
		"container_id":        "abc123",
	}

	assert.True(t, matchesLogsSelectors(k8sLabels, []*LogsSelector{{Source: "kubernetes", Namespace: "default", PodName: "web-1", ContainerName: "app"}}, nil))
	assert.False(t, matchesLogsSelectors(k8sLabels, []*LogsSelector{{Source: "kubernetes", Namespace: "other"}}, nil))
	assert.False(t, matchesLogsSelectors(k8sLabels, nil, []*LogsSelector{{Source: "kubernetes", ContainerName: "app"}}))

	assert.True(t, matchesLogsSelectors(ctrLabels, []*LogsSelector{{Source: "containerd", Namespace: "default", ContainerID: "abc123"}}, nil))
	assert.False(t, matchesLogsSelectors(ctrLabels, []*LogsSelector{{Source: "containerd", ContainerID: "other"}}, nil))
	assert.False(t, matchesLogsSelectors(k8sLabels, []*LogsSelector{{Source: "containerd", ContainerID: "abc123"}}, nil))

	matcher := extractMatchContainerNames([]*LogsSelector{{Source: "kubernetes", ContainerName: "app"}})
	if assert.NotNil(t, matcher) {
		assert.Equal(t, []string{"app"}, matcher.Values)
	}
	assert.Nil(t, extractMatchContainerNames([]*LogsSelector{{Source: "containerd", ContainerID: "abc123"}}))
	assert.Nil(t, extractMatchContainerNames([]*LogsSelector{{Source: "kubernetes", PodName: "web-1"}}))
}

func TestKubernetesClusterMetadataDecoding(t *testing.T) {
	var resp ListKubernetesClustersResponse
	err := json.Unmarshal([]byte(`{
		"cluster": [{
			"cluster_id": "sched-1",
			"status": "RUNNING",
			"site": "iad",
			"unique_tag": "bazel-exec-scheduler-default-abc1234567890",
			"ingress_domain": "us-east.namespaced.app",
			"user_label": {"bazel.purpose": "scheduler", "bazel.cluster": "default"},
			"initial_containers": [{
				"name": "bazel-remote-scheduler",
				"exported_port": [{
					"container_port": 8081,
					"ingress_fqdn": "ui-sched-1.us-east.namespaced.app"
				}]
			}]
		}]
	}`), &resp)
	if assert.NoError(t, err) && assert.Len(t, resp.Clusters, 1) {
		cl := resp.Clusters[0]
		assert.Equal(t, "sched-1", cl.ClusterId)
		assert.Equal(t, "RUNNING", cl.Status)
		assert.Equal(t, "iad", cl.Site)
		assert.Equal(t, "bazel-exec-scheduler-default-abc1234567890", cl.UniqueTag)
		if assert.Len(t, cl.InitialContainers, 1) && assert.Len(t, cl.InitialContainers[0].ExportedPort, 1) {
			assert.Equal(t, int32(8081), cl.InitialContainers[0].ExportedPort[0].ContainerPort)
			assert.Equal(t, "ui-sched-1.us-east.namespaced.app", cl.InitialContainers[0].ExportedPort[0].IngressFqdn)
		}
	}
}
