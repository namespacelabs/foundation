// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package auth

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gotest.tools/assert"
	"namespacelabs.dev/foundation/internal/fnapi"
)

func TestExchangeOIDCTokenGrants(t *testing.T) {
	requests := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, r.Method, http.MethodPost)
		assert.Equal(t, r.URL.Path, "/nsl.tenants.TenantsService/ExchangeOIDCToken")
		body, err := io.ReadAll(r.Body)
		assert.NilError(t, err)
		requests <- body
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"code":7,"message":"exchange rejected"}`)
	}))
	defer server.Close()

	cmd := NewExchangeOIDCTokenCmd()
	fnapi.SetupFlags(cmd.Flags())
	t.Cleanup(func() { assert.NilError(t, cmd.Flags().Set("fnapi_endpoint", "")) })
	args := []string{
		"--tenant_id=tenant_test", "--token=external", "--fnapi_endpoint=" + server.URL,
		"--duration=2h0.5s",
		`--grant={"resource_type":"ingress","resource_id":"inst_a","actions":["access"]}`,
		`--grant={"resource_type":"instance","resource_id":"inst_b","actions":["get","ssh"]}`,
	}
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	assert.ErrorContains(t, cmd.ExecuteContext(t.Context()), "exchange rejected")
	assert.Equal(t, len(requests), 1)
	var got, want map[string]any
	assert.NilError(t, json.Unmarshal(<-requests, &got))
	assert.NilError(t, json.Unmarshal([]byte(`{"tenant_id":"tenant_test","oidc_token":"external","duration":"7200.5s","permission":[{"resource_type":"ingress","resource_id":"inst_a","actions":["access"]},{"resource_type":"instance","resource_id":"inst_b","actions":["get","ssh"]}]}`), &want))
	assert.DeepEqual(t, got, want)

	cmd.SetArgs(append(args, "--grant="))
	assert.ErrorContains(t, cmd.ExecuteContext(t.Context()), "failed to parse grant JSON")
	assert.Equal(t, len(requests), 0)
}

func TestExchangeOIDCTokenDurationFlag(t *testing.T) {
	cmd := NewExchangeOIDCTokenCmd()
	if err := cmd.Flags().Set("duration", "2h"); err != nil {
		t.Fatal(err)
	}

	flag := cmd.Flags().Lookup("duration")
	if flag == nil {
		t.Fatal("missing --duration")
	}
	if got := flag.Value.String(); got != (2 * time.Hour).String() {
		t.Fatalf("duration = %q, want %q", got, 2*time.Hour)
	}
}
