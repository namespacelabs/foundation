// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"namespacelabs.dev/foundation/internal/providers/nscloud/api"
)

func TestNewBazelWorkerCmd(t *testing.T) {
	t.Parallel()

	cmd := NewBazelCmd()

	listCmd, _, err := cmd.Find([]string{"worker", "list"})
	if assert.NoError(t, err) {
		for name, wantDefault := range map[string]string{
			"output":       "plain",
			"cluster_name": "",
			"site":         "",
		} {
			flag := listCmd.Flags().Lookup(name)
			if assert.NotNilf(t, flag, "missing --%s", name) {
				assert.Equal(t, wantDefault, flag.DefValue)
			}
		}
	}

	aliasCmd, _, err := cmd.Find([]string{"workers", "list"})
	if assert.NoError(t, err) {
		assert.Equal(t, listCmd, aliasCmd)
	}

	drainCmd, _, err := cmd.Find([]string{"worker", "drain"})
	if assert.NoError(t, err) {
		for name, wantDefault := range map[string]string{
			"output":       "plain",
			"cluster_name": "",
			"site":         "",
			"all":          "false",
		} {
			flag := drainCmd.Flags().Lookup(name)
			if assert.NotNilf(t, flag, "missing --%s", name) {
				assert.Equal(t, wantDefault, flag.DefValue)
			}
		}
		clusterFlag := drainCmd.Flags().Lookup("cluster_name")
		if assert.NotNil(t, clusterFlag) {
			assert.Contains(t, clusterFlag.Annotations, "cobra_annotation_bash_completion_one_required_flag")
		}
	}
}

func TestGroupBazelSchedulers(t *testing.T) {
	t.Parallel()

	instances := []api.KubernetesClusterMetadata{
		{
			ClusterId:     "sched-b",
			Status:        "RUNNING",
			Site:          "iad",
			IngressDomain: "us-east.namespaced.app",
			UserLabel:     map[string]string{"bazel.purpose": "scheduler", "bazel.cluster": "default"},
		},
		{
			ClusterId:     "sched-a",
			Status:        "RUNNING",
			Site:          "iad",
			IngressDomain: "us-east.namespaced.app",
			Label: []*api.LabelEntry{
				{Name: "bazel.purpose", Value: "scheduler"},
				{Name: "bazel.cluster", Value: "default"},
			},
		},
		// Duplicate ID should be ignored.
		{
			ClusterId: "sched-a",
			Status:    "RUNNING",
			Site:      "iad",
			UserLabel: map[string]string{"bazel.purpose": "scheduler", "bazel.cluster": "default"},
		},
		// Legacy scheduler without bazel.cluster label.
		{
			ClusterId:     "sched-legacy",
			Status:        "RUNNING",
			UniqueTag:     "bazel-exec-static-apply-scheduler-ci-team-abc1234567890",
			IngressDomain: "eu-west.namespaced.app",
			UserLabel:     map[string]string{"bazel.purpose": "scheduler"},
		},
		// Non-running scheduler must be skipped.
		{
			ClusterId: "sched-destroyed",
			Status:    "DESTROYED",
			Site:      "iad",
			UserLabel: map[string]string{"bazel.purpose": "scheduler", "bazel.cluster": "default"},
		},
		// Non-scheduler instance must be skipped.
		{
			ClusterId: "storage-1",
			Status:    "RUNNING",
			Site:      "iad",
			UserLabel: map[string]string{"bazel.purpose": "storage", "bazel.cluster": "default"},
		},
	}

	clusters := groupBazelSchedulers(instances)
	if assert.Len(t, clusters, 2) {
		assert.Equal(t, "ci-team", clusters[0].Name)
		assert.Equal(t, "eu-west.namespaced.app", clusters[0].Site)
		assert.Len(t, clusters[0].Schedulers, 1)

		assert.Equal(t, "default", clusters[1].Name)
		assert.Equal(t, "iad", clusters[1].Site)
		if assert.Len(t, clusters[1].Schedulers, 2) {
			assert.Equal(t, "sched-a", clusters[1].Schedulers[0].ClusterId)
			assert.Equal(t, "sched-b", clusters[1].Schedulers[1].ClusterId)
		}
	}

	filtered := filterBazelSchedulerClusters(clusters, "default", "iad")
	if assert.Len(t, filtered, 1) {
		assert.Equal(t, "default", filtered[0].Name)
	}
	assert.Empty(t, filterBazelSchedulerClusters(clusters, "default", "ord"))
}

func TestResolveSchedulerDiagnosticHost(t *testing.T) {
	t.Parallel()

	t.Run("prefers initial container exported port 8081", func(t *testing.T) {
		called := false
		host, err := resolveSchedulerDiagnosticHost(context.Background(), api.KubernetesClusterMetadata{
			ClusterId: "sched-1",
			InitialContainers: []*api.Container{{
				ExportedPort: []*api.Container_ExportedContainerPort{
					{ContainerPort: 9092, IngressFqdn: "reapi-sched-1.example"},
					{ContainerPort: 8081, IngressFqdn: "ui-sched-1.example"},
				},
			}},
		}, func(context.Context, api.KubernetesClusterMetadata) (*api.ListIngressesResponse, error) {
			called = true
			return nil, nil
		})
		assert.NoError(t, err)
		assert.Equal(t, "ui-sched-1.example", host)
		assert.False(t, called)
	})

	t.Run("falls back to ListIngresses", func(t *testing.T) {
		host, err := resolveSchedulerDiagnosticHost(context.Background(), api.KubernetesClusterMetadata{
			ClusterId: "sched-2",
		}, func(_ context.Context, md api.KubernetesClusterMetadata) (*api.ListIngressesResponse, error) {
			assert.Equal(t, "sched-2", md.ClusterId)
			return &api.ListIngressesResponse{
				ExportedInstancePort: []*api.ExportedInstancePort{
					{Port: 8081, IngressFqdn: "ui-sched-2.example"},
				},
			}, nil
		})
		assert.NoError(t, err)
		assert.Equal(t, "ui-sched-2.example", host)
	})

	t.Run("errors when port 8081 is absent", func(t *testing.T) {
		_, err := resolveSchedulerDiagnosticHost(context.Background(), api.KubernetesClusterMetadata{
			ClusterId: "sched-3",
		}, func(context.Context, api.KubernetesClusterMetadata) (*api.ListIngressesResponse, error) {
			return &api.ListIngressesResponse{}, nil
		})
		assert.ErrorContains(t, err, "diagnostics are not enabled")
	})
}

func TestDeduplicateClusterWorkers(t *testing.T) {
	t.Parallel()

	cluster := bazelSchedulerCluster{Name: "default", Site: "iad"}
	older := time.Date(2026, time.July, 17, 12, 0, 0, 0, time.UTC)
	newer := older.Add(30 * time.Second)

	workers := deduplicateClusterWorkers(cluster, []bazelSchedulerReport{
		{
			Cluster:     cluster,
			Scheduler:   api.KubernetesClusterMetadata{ClusterId: "sched-1"},
			BaseURL:     "https://ui-sched-1.example",
			GeneratedAt: older,
			Workers: []schedulerWorkerStatus{
				{Name: "worker-old", InstanceID: "vm-1", Eligible: true, Draining: false, SlotCount: 4},
				{Name: "worker-local", Eligible: true, SlotCount: 2},
			},
		},
		{
			Cluster:     cluster,
			Scheduler:   api.KubernetesClusterMetadata{ClusterId: "sched-2"},
			BaseURL:     "https://ui-sched-2.example",
			GeneratedAt: newer,
			Workers: []schedulerWorkerStatus{
				{Name: "worker-new", InstanceID: "vm-1", Eligible: false, Draining: true, SlotCount: 4},
				{Name: "worker-local", Eligible: true, SlotCount: 2},
			},
		},
	})

	// Expect 3 distinct workers: vm-1 (deduped), sched-1:worker-local, sched-2:worker-local.
	if assert.Len(t, workers, 3) {
		assert.Equal(t, "sched-1:worker-local", workers[0].Key)
		assert.Equal(t, "sched-2:worker-local", workers[1].Key)
		assert.Equal(t, "vm-1", workers[2].Key)
		// Newer report wins for vm-1 state while preserving both registrations.
		assert.True(t, workers[2].Worker.Draining)
		assert.Equal(t, "worker-new", workers[2].Worker.Name)
		assert.Len(t, workers[2].Registrations, 2)
	}
}

func TestSelectDrainTargets(t *testing.T) {
	t.Parallel()

	workers := []bazelClusterWorker{
		{
			Key:     "vm-1",
			Cluster: "default",
			Site:    "iad",
			Worker:  schedulerWorkerStatus{Name: "w-new", InstanceID: "vm-1", Eligible: true},
			Registrations: []bazelWorkerRegistration{
				{
					Scheduler: api.KubernetesClusterMetadata{ClusterId: "sched-2"},
					BaseURL:   "https://ui-sched-2.example",
					Worker:    schedulerWorkerStatus{Name: "w-new", InstanceID: "vm-1", Eligible: true},
				},
				{
					Scheduler: api.KubernetesClusterMetadata{ClusterId: "sched-1"},
					BaseURL:   "https://ui-sched-1.example",
					Worker:    schedulerWorkerStatus{Name: "w-old", InstanceID: "vm-1", Eligible: true},
				},
			},
		},
		{
			Key:     "vm-2",
			Cluster: "default",
			Site:    "iad",
			Worker:  schedulerWorkerStatus{Name: "shared-name", InstanceID: "vm-2", Eligible: false, Draining: true},
			Registrations: []bazelWorkerRegistration{{
				Scheduler: api.KubernetesClusterMetadata{ClusterId: "sched-1"},
				BaseURL:   "https://ui-sched-1.example",
				Worker:    schedulerWorkerStatus{Name: "shared-name", InstanceID: "vm-2", Eligible: false, Draining: true},
			}},
		},
		{
			Key:     "vm-3",
			Cluster: "ci",
			Site:    "ord",
			Worker:  schedulerWorkerStatus{Name: "shared-name", InstanceID: "vm-3", Eligible: true},
			Registrations: []bazelWorkerRegistration{{
				Scheduler: api.KubernetesClusterMetadata{ClusterId: "sched-3"},
				BaseURL:   "https://ui-sched-3.example",
				Worker:    schedulerWorkerStatus{Name: "shared-name", InstanceID: "vm-3", Eligible: true},
			}},
		},
	}

	t.Run("drains every scheduler registration of a VM matched by instance ID", func(t *testing.T) {
		targets, err := selectDrainTargets(workers, []string{"vm-1"}, false, 0)
		if assert.NoError(t, err) && assert.Len(t, targets, 2) {
			assert.Equal(t, "sched-2", targets[0].SchedulerID)
			assert.Equal(t, "w-new", targets[0].WorkerName)
			assert.Equal(t, "sched-1", targets[1].SchedulerID)
			assert.Equal(t, "w-old", targets[1].WorkerName)
		}
	})

	t.Run("drains every scheduler registration when matched by scheduler-local name", func(t *testing.T) {
		targets, err := selectDrainTargets(workers, []string{"w-old"}, false, 0)
		if assert.NoError(t, err) {
			assert.Len(t, targets, 2)
		}
	})

	t.Run("rejects ambiguous scheduler-local name across distinct workers", func(t *testing.T) {
		_, err := selectDrainTargets(workers, []string{"shared-name"}, false, 0)
		assert.ErrorContains(t, err, "matches multiple workers")
	})

	t.Run("reports missing worker with unreachable scheduler hint", func(t *testing.T) {
		_, err := selectDrainTargets(workers, []string{"vm-missing"}, false, 1)
		assert.ErrorContains(t, err, "1 scheduler(s) unreachable")
	})

	t.Run("all selects only eligible non-draining workers", func(t *testing.T) {
		targets, err := selectDrainTargets(workers, nil, true, 0)
		if assert.NoError(t, err) {
			// vm-1 (2 registrations) + vm-3 (1 registration); vm-2 is already draining.
			assert.Len(t, targets, 3)
			for _, target := range targets {
				assert.NotEqual(t, "vm-2", target.InstanceID)
			}
		}
	})
}

func TestCallSchedulerControlAndDrain(t *testing.T) {
	t.Parallel()

	var drained []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "1", r.Header.Get("Connect-Protocol-Version"))
		assert.Equal(t, "Bearer test-token", r.Header.Get("x-nsc-ingress-auth"))

		switch r.URL.Path {
		case bazelSchedulerGetStatusPath:
			var req schedulerGetStatusRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, uint32(1), req.CompletedOperationsLimit)
			assert.Equal(t, uint32(1), req.RecentInvocationsLimit)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"generatedAt": "2026-07-17T12:00:00Z",
				"workers": [{
					"name": "worker-1",
					"instanceId": "vm-abc",
					"platform": "linux/amd64",
					"servedPool": "xcode",
					"eligible": true,
					"draining": false,
					"slotCount": 4,
					"cpuCount": 8,
					"activeOperationNames": ["op-1", "op-2"],
					"localCacheSizeBytes": "1073741824",
					"localCacheMaxSizeBytes": "8589934592",
					"completedOperations": "42",
					"schedulingMode": "WORKER_SCHEDULING_MODE_SLOTS"
				}]
			}`))

		case bazelSchedulerDrainWorkerPath:
			var req schedulerDrainWorkerRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.Worker == "missing" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"code":"not_found","message":"worker \"missing\" is not connected"}`))
				return
			}
			drained = append(drained, req.Worker)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"worker":"` + req.Worker + `","eligible":false}`))

		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	statusResp, err := callSchedulerControl[schedulerGetStatusRequest, schedulerGetStatusResponse](
		context.Background(),
		server.Client(),
		server.URL,
		"test-token",
		bazelSchedulerGetStatusPath,
		schedulerGetStatusRequest{CompletedOperationsLimit: 1, RecentInvocationsLimit: 1},
	)
	if assert.NoError(t, err) && assert.Len(t, statusResp.Workers, 1) {
		w := statusResp.Workers[0]
		assert.Equal(t, "worker-1", w.Name)
		assert.Equal(t, "vm-abc", w.InstanceID)
		assert.Equal(t, protoInt64(1073741824), w.LocalCacheSizeBytes)
		assert.Equal(t, protoInt64(8589934592), w.LocalCacheMaxSizeBytes)
		assert.Equal(t, protoUint64(42), w.CompletedOperations)
		assert.Equal(t, "busy", bazelWorkerState(w))
		assert.Equal(t, 2, bazelWorkerActiveSlots(w))
	}

	results, err := drainBazelWorkerTargets(context.Background(), server.Client(), "test-token", []bazelWorkerDrainTarget{{
		Cluster:     "default",
		Site:        "iad",
		InstanceID:  "vm-abc",
		WorkerName:  "worker-1",
		SchedulerID: "sched-1",
		BaseURL:     server.URL,
	}})
	if assert.NoError(t, err) && assert.Len(t, results, 1) {
		assert.Equal(t, []string{"worker-1"}, drained)
		assert.Equal(t, "vm-abc", results[0].InstanceID)
		assert.False(t, results[0].Eligible)
	}

	_, err = drainBazelWorkerTargets(context.Background(), server.Client(), "test-token", []bazelWorkerDrainTarget{{
		Cluster:     "default",
		Site:        "iad",
		WorkerName:  "missing",
		SchedulerID: "sched-1",
		BaseURL:     server.URL,
	}})
	assert.ErrorContains(t, err, `worker "missing" is not connected`)
}

func TestWriteBazelWorkerList(t *testing.T) {
	t.Parallel()

	workers := []bazelClusterWorker{
		{
			Key:     "vm-1",
			Cluster: "default",
			Site:    "iad",
			Worker: schedulerWorkerStatus{
				Name:                   "worker-1",
				InstanceID:             "vm-1",
				Platform:               "linux/amd64",
				Eligible:               true,
				SlotCount:              4,
				CPUCount:               8,
				ActiveOperationNames:   []string{"op-1"},
				LocalCacheSizeBytes:    1024 * 1024 * 1024,
				LocalCacheMaxSizeBytes: 8 * 1024 * 1024 * 1024,
			},
			Registrations: []bazelWorkerRegistration{{
				Scheduler: api.KubernetesClusterMetadata{ClusterId: "sched-1"},
			}},
		},
		{
			Key:     "sched-1:worker-2",
			Cluster: "default",
			Site:    "iad",
			Worker: schedulerWorkerStatus{
				Name:     "worker-2",
				Draining: true,
			},
			Registrations: []bazelWorkerRegistration{{
				Scheduler: api.KubernetesClusterMetadata{ClusterId: "sched-1"},
			}},
		},
	}

	rows := bazelWorkerRows(workers)
	if assert.Len(t, rows, 2) {
		assert.Equal(t, "vm-1", rows[0]["worker"])
		assert.Equal(t, "busy", rows[0]["state"])
		assert.Equal(t, "default", rows[0]["pool"])
		assert.Equal(t, "1/4", rows[0]["slots"])
		assert.Equal(t, "8", rows[0]["cpus"])
		assert.Equal(t, "1.0 GiB / 8.0 GiB", rows[0]["cache"])

		assert.Equal(t, "worker-2", rows[1]["worker"])
		assert.Equal(t, "draining", rows[1]["state"])
		assert.Equal(t, "0/1", rows[1]["slots"])
		assert.Equal(t, "-", rows[1]["cpus"])
		assert.Equal(t, "-", rows[1]["cache"])
	}

	var jsonOut bytes.Buffer
	if assert.NoError(t, writeBazelWorkerListJSON(&jsonOut, workers)) {
		var parsed []map[string]any
		if assert.NoError(t, json.Unmarshal(jsonOut.Bytes(), &parsed)) && assert.Len(t, parsed, 2) {
			assert.Equal(t, "vm-1", parsed[0]["instance_id"])
			assert.Equal(t, "busy", parsed[0]["state"])
			assert.Equal(t, float64(1), parsed[0]["active_slots"])
			assert.Equal(t, float64(4), parsed[0]["slot_count"])
			assert.Equal(t, "draining", parsed[1]["state"])
		}
	}

	var emptyOut bytes.Buffer
	if assert.NoError(t, writeBazelWorkerListJSON(&emptyOut, nil)) {
		assert.Equal(t, "[]\n", emptyOut.String())
	}
}
