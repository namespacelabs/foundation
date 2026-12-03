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
