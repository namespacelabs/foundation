// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	executionv2 "buf.build/gen/go/namespace/bazel/protocolbuffers/go/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/assert"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"namespacelabs.dev/foundation/internal/providers/nscloud/api"
)

func TestNewBazelWorkerInspectCmd(t *testing.T) {
	t.Parallel()

	cmd := NewBazelCmd()
	inspectCmd, _, err := cmd.Find([]string{"worker", "inspect"})
	if assert.NoError(t, err) {
		assert.Equal(t, "inspect", inspectCmd.Name())
		for name, wantDefault := range map[string]string{
			"output":          "plain",
			"cluster_name":    "",
			"site":            "",
			"resolve_actions": "true",
		} {
			flag := inspectCmd.Flags().Lookup(name)
			if assert.NotNilf(t, flag, "missing --%s", name) {
				assert.Equal(t, wantDefault, flag.DefValue)
			}
		}
	}
}

func TestCollectWorkerOperations(t *testing.T) {
	t.Parallel()

	worker := bazelClusterWorker{
		Key:     "vm-1",
		Cluster: "main",
		Site:    "iad2",
		Worker: schedulerWorkerStatus{
			Name:                 "worker-new",
			InstanceID:           "vm-1",
			ActiveOperationNames: []string{"op-2", "op-unlisted"},
		},
		Registrations: []bazelWorkerRegistration{
			{
				Scheduler: api.KubernetesClusterMetadata{ClusterId: "sched-2"},
				Worker: schedulerWorkerStatus{
					Name:                 "worker-new",
					InstanceID:           "vm-1",
					ActiveOperationNames: []string{"op-2", "op-unlisted"},
				},
				OngoingOperations: []schedulerOperationStatus{
					{
						Name:             "op-2",
						Stage:            "EXECUTING",
						Worker:           "worker-new",
						ActionDigestHash: "hash-2",
						ActionDigestSize: 200,
						WorkerStartedAt:  "2026-07-17T12:00:10Z",
					},
					{
						Name:   "op-other",
						Stage:  "EXECUTING",
						Worker: "worker-other",
					},
				},
			},
			{
				Scheduler: api.KubernetesClusterMetadata{ClusterId: "sched-1"},
				Worker: schedulerWorkerStatus{
					Name:          "worker-old",
					InstanceID:    "vm-1",
					OperationName: "op-1",
				},
				OngoingOperations: []schedulerOperationStatus{
					{
						Name:             "op-1",
						Stage:            "EXECUTING",
						Worker:           "worker-old",
						ActionDigestHash: "hash-1",
						ActionDigestSize: 100,
						WorkerStartedAt:  "2026-07-17T12:00:01Z",
					},
					// Older duplicate of op-2 should not overwrite newer registration.
					{
						Name:             "op-2",
						Stage:            "QUEUED",
						Worker:           "worker-old",
						ActionDigestHash: "stale-hash",
					},
				},
			},
		},
	}

	ops := collectWorkerOperations(worker)
	if assert.Len(t, ops, 3) {
		assert.Equal(t, "op-1", ops[0].Name)
		assert.Equal(t, "op-2", ops[1].Name)
		assert.Equal(t, "hash-2", ops[1].ActionDigestHash)
		assert.Equal(t, "EXECUTING", ops[1].Stage)
		assert.Equal(t, "op-unlisted", ops[2].Name)
		assert.Equal(t, "EXECUTING", ops[2].Stage)
	}
}

func TestResolveClusterStorageHost(t *testing.T) {
	t.Parallel()

	worker := bazelClusterWorker{
		Cluster: "main",
		Site:    "iad2",
		Registrations: []bazelWorkerRegistration{{
			Scheduler: api.KubernetesClusterMetadata{ClusterId: "sched-1"},
		}},
	}

	t.Run("prefers read-only storage port 8084 over 8082", func(t *testing.T) {
		endpoint, err := resolveClusterStorageEndpoint(context.Background(), worker, []api.KubernetesClusterMetadata{
			{
				ClusterId: "stor-other",
				Status:    "RUNNING",
				Site:      "ord",
				UserLabel: map[string]string{"bazel.purpose": "storage", "bazel.cluster": "main"},
				InitialContainers: []*api.Container{{
					ExportedPort: []*api.Container_ExportedContainerPort{
						{ContainerPort: 8084, IngressFqdn: "storagerh-other.example"},
					},
				}},
			},
			{
				ClusterId: "stor-1",
				Status:    "RUNNING",
				Site:      "iad2",
				UserLabel: map[string]string{"bazel.purpose": "storage", "bazel.cluster": "main"},
				InitialContainers: []*api.Container{{
					ExportedPort: []*api.Container_ExportedContainerPort{
						{ContainerPort: 8082, IngressFqdn: "storageh-1.example"},
						{ContainerPort: 8084, IngressFqdn: "storagerh-1.example"},
					},
				}},
			},
		}, nil, nil)
		assert.NoError(t, err)
		assert.Equal(t, "grpcs://storagerh-1.example:443", endpoint)
	})

	t.Run("falls back to ListIngresses and port 8082", func(t *testing.T) {
		endpoint, err := resolveClusterStorageEndpoint(context.Background(), worker, []api.KubernetesClusterMetadata{
			{
				ClusterId: "stor-2",
				Status:    "RUNNING",
				Site:      "iad2",
				UserLabel: map[string]string{"bazel.purpose": "storage", "bazel.cluster": "main"},
			},
		}, func(_ context.Context, md api.KubernetesClusterMetadata) (*api.ListIngressesResponse, error) {
			assert.Equal(t, "stor-2", md.ClusterId)
			return &api.ListIngressesResponse{
				ExportedInstancePort: []*api.ExportedInstancePort{
					{Port: 8082, IngressFqdn: "storageh-2.example"},
				},
			}, nil
		}, nil)
		assert.NoError(t, err)
		assert.Equal(t, "grpcs://storageh-2.example:443", endpoint)
	})

	t.Run("falls back to storage endpoint lookup for standalone storage", func(t *testing.T) {
		endpoint, err := resolveClusterStorageEndpoint(
			context.Background(),
			worker,
			nil,
			nil,
			func(_ context.Context, clusterName string) (string, error) {
				assert.Equal(t, "main", clusterName)
				return "grpcs://abc-main.iad2.bazel.namespaceapis.com:443", nil
			},
		)
		assert.NoError(t, err)
		assert.Equal(t, "grpcs://abc-main.iad2.bazel.namespaceapis.com:443", endpoint)
	})
}

func TestResolveActionsFromCAS(t *testing.T) {
	t.Parallel()

	commandBytes, err := proto.Marshal(&executionv2.Command{
		Arguments:        []string{"clang++", "-c", "src/foo.cc", "-o", "bazel-out/k8-opt/bin/foo.o"},
		OutputPaths:      []string{"bazel-out/k8-opt/bin/foo.o"},
		WorkingDirectory: "src",
	})
	if !assert.NoError(t, err) {
		return
	}
	cmdDigest := &executionv2.Digest{Hash: "cmd-hash-1", SizeBytes: int64(len(commandBytes))}

	actionBytes, err := proto.Marshal(&executionv2.Action{
		CommandDigest: cmdDigest,
		Timeout:       durationpb.New(5 * time.Minute),
		DoNotCache:    true,
		Platform: &executionv2.Platform{
			Properties: []*executionv2.Platform_Property{
				{Name: "OSFamily", Value: "Linux"},
				{Name: "container-image", Value: "docker://example/worker:latest"},
			},
		},
	})
	if !assert.NoError(t, err) {
		return
	}

	blobs := map[string][]byte{
		"act-hash-1": actionBytes,
		"cmd-hash-1": commandBytes,
	}

	var calls int
	resolved, err := resolveActionsFromCAS(context.Background(), []schedulerOperationStatus{
		{
			Name:             "op-1",
			ActionDigestHash: "act-hash-1",
			ActionDigestSize: protoInt64(len(actionBytes)),
			DigestFunction:   "SHA256",
		},
		{
			Name:             "op-missing",
			ActionDigestHash: "act-missing",
			ActionDigestSize: 12,
			DigestFunction:   "SHA256",
		},
	}, func(_ context.Context, req *executionv2.BatchReadBlobsRequest) (*executionv2.BatchReadBlobsResponse, error) {
		calls++
		assert.Equal(t, executionv2.DigestFunction_SHA256, req.GetDigestFunction())
		resp := &executionv2.BatchReadBlobsResponse{}
		for _, d := range req.GetDigests() {
			data, ok := blobs[d.GetHash()]
			if !ok {
				resp.Responses = append(resp.Responses, &executionv2.BatchReadBlobsResponse_Response{
					Digest: d,
					Status: &rpcstatus.Status{Code: int32(codes.NotFound), Message: "not found"},
				})
				continue
			}
			resp.Responses = append(resp.Responses, &executionv2.BatchReadBlobsResponse_Response{
				Digest: d,
				Data:   data,
				Status: &rpcstatus.Status{Code: int32(codes.OK)},
			})
		}
		return resp, nil
	})
	if assert.NoError(t, err) {
		assert.Equal(t, 2, calls)
		key := casDigestKey{fn: executionv2.DigestFunction_SHA256, hash: "act-hash-1", size: int64(len(actionBytes))}
		act := resolved[key]
		if assert.NotNil(t, act) {
			assert.Equal(t, []string{"clang++", "-c", "src/foo.cc", "-o", "bazel-out/k8-opt/bin/foo.o"}, act.Arguments)
			assert.Equal(t, []string{"bazel-out/k8-opt/bin/foo.o"}, act.Outputs)
			assert.Equal(t, "src", act.WorkingDirectory)
			assert.Equal(t, 300.0, act.TimeoutSeconds)
			assert.True(t, act.DoNotCache)
			assert.Equal(t, "Linux", act.PlatformProperties["OSFamily"])
		}
		assert.Nil(t, resolved[casDigestKey{fn: executionv2.DigestFunction_SHA256, hash: "act-missing", size: 12}])
	}
}

func TestWriteBazelWorkerInspect(t *testing.T) {
	t.Parallel()

	priority := int32(-10)
	now := time.Date(2026, time.July, 17, 12, 1, 0, 0, time.UTC)
	worker := bazelClusterWorker{
		Key:     "urpt90k8cntg8",
		Cluster: "main",
		Site:    "iad2",
		Worker: schedulerWorkerStatus{
			Name:                   "worker-7",
			InstanceID:             "urpt90k8cntg8",
			Platform:               "linux/amd64",
			Eligible:               true,
			SlotCount:              8,
			CPUCount:               16,
			CompletedOperations:    42,
			ActiveOperationNames:   []string{"operations/op-1"},
			LocalCacheSizeBytes:    46 * 1024 * 1024 * 1024,
			LocalCacheMaxSizeBytes: 50 * 1024 * 1024 * 1024,
			WorkerImage:            "nscr.io/namespace/bazel-worker:v1",
		},
		Registrations: []bazelWorkerRegistration{{
			Scheduler: api.KubernetesClusterMetadata{ClusterId: "sched-1"},
		}},
	}
	ops := []schedulerOperationStatus{{
		Name:              "operations/op-1",
		Stage:             "EXECUTING",
		ActionDigestHash:  "a81d4e9c0f12",
		ActionDigestSize:  318,
		DigestFunction:    "SHA256",
		QueuedAt:          "2026-07-17T12:00:15Z",
		WorkerStartedAt:   "2026-07-17T12:00:16.2Z",
		ExecutionPriority: &priority,
	}}
	resolved := map[casDigestKey]*bazelResolvedActionView{
		{fn: executionv2.DigestFunction_SHA256, hash: "a81d4e9c0f12", size: 318}: {
			Arguments:      []string{"clang++", "-c", "vm/host/server.cc", "-o", "bazel-out/server.o"},
			Outputs:        []string{"bazel-out/server.o"},
			TimeoutSeconds: 300,
		},
	}

	view := buildBazelWorkerInspectView(worker, ops, resolved)

	var plain bytes.Buffer
	if assert.NoError(t, writeBazelWorkerInspectPlain(&plain, view, now)) {
		got := plain.String()
		assert.Contains(t, got, "Worker:       urpt90k8cntg8 (worker-7)")
		assert.Contains(t, got, "Cluster:      main (iad2)")
		assert.Contains(t, got, "State:        busy (1/8 slots, 42 completed)")
		assert.Contains(t, got, "Local Cache:  46 GiB / 50 GiB")
		assert.Contains(t, got, "1. operations/op-1  EXECUTING  running 43.8s, queued 1.2s, priority -10, timeout 5m0s")
		assert.Contains(t, got, "Digest:   a81d4e9c0f12/318 (SHA256)")
		assert.Contains(t, got, "Outputs:  bazel-out/server.o")
		assert.Contains(t, got, "Command:  clang++ -c vm/host/server.cc -o bazel-out/server.o")
	}

	var jsonBuf bytes.Buffer
	enc := json.NewEncoder(&jsonBuf)
	if assert.NoError(t, enc.Encode(view)) {
		var parsed map[string]any
		if assert.NoError(t, json.Unmarshal(jsonBuf.Bytes(), &parsed)) {
			assert.Equal(t, "urpt90k8cntg8", parsed["instance_id"])
			activeOps := parsed["active_operations"].([]any)
			if assert.Len(t, activeOps, 1) {
				opMap := activeOps[0].(map[string]any)
				assert.Equal(t, "operations/op-1", opMap["name"])
				actMap := opMap["action"].(map[string]any)
				assert.Equal(t, []any{"bazel-out/server.o"}, actMap["outputs"])
			}
		}
	}
}
