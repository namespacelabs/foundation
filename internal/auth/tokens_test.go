// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gotest.tools/assert"
	"namespacelabs.dev/foundation/internal/workspace/dirs"
	"namespacelabs.dev/integrations/api"
	"namespacelabs.dev/integrations/auth/workloadidentity"
	workloadpb "namespacelabs.dev/integrations/proto/namespace/workload"
)

// useTempConfigDir redirects dirs.Config() at a temporary directory for the
// duration of the test, working across both the darwin and XDG resolutions of
// os.UserConfigDir().
func useTempConfigDir(t *testing.T) string {
	t.Helper()

	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", tmp)

	// Reset selectors that influence the token file location.
	Workspace = ""
	Keychain = ""

	dir, err := dirs.Config()
	if err != nil {
		t.Fatalf("dirs.Config(): %v", err)
	}

	return dir
}

func TestStoreTokenInvalidatesCache(t *testing.T) {
	configDir := useTempConfigDir(t)

	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	cachePath := filepath.Join(configDir, tokenCacheLoc)
	if err := os.WriteFile(cachePath, []byte("stale-derived-tenant-token"), 0o600); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	// Simulate `nsc login` storing a fresh session token.
	if err := StoreToken(StoredToken{SessionToken: "nss_new-session"}); err != nil {
		t.Fatalf("StoreToken: %v", err)
	}

	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("expected token.cache to be removed after StoreToken, stat err = %v", err)
	}

	if _, err := os.Stat(filepath.Join(configDir, defaultTokenLoc)); err != nil {
		t.Fatalf("expected token.json to be written: %v", err)
	}
}

func TestDeleteStoredTokenInvalidatesCache(t *testing.T) {
	configDir := useTempConfigDir(t)

	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	tokenPath := filepath.Join(configDir, defaultTokenLoc)
	cachePath := filepath.Join(configDir, tokenCacheLoc)
	if err := os.WriteFile(tokenPath, []byte(`{"session_token":"nss_x"}`), 0o600); err != nil {
		t.Fatalf("seed token: %v", err)
	}
	if err := os.WriteFile(cachePath, []byte("stale-derived-tenant-token"), 0o600); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	// Simulate `nsc logout`.
	if err := DeleteStoredToken(); err != nil {
		t.Fatalf("DeleteStoredToken: %v", err)
	}

	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("expected token.cache to be removed after logout, stat err = %v", err)
	}
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("expected token.json to be removed after logout, stat err = %v", err)
	}
}

// DeleteStoredToken must drop a stale cache even when the token file is already
// gone, so a derived token can't outlive logout.
func TestDeleteStoredTokenInvalidatesCacheWithoutTokenFile(t *testing.T) {
	configDir := useTempConfigDir(t)

	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	cachePath := filepath.Join(configDir, tokenCacheLoc)
	if err := os.WriteFile(cachePath, []byte("stale-derived-tenant-token"), 0o600); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	if err := DeleteStoredToken(); err != nil {
		t.Fatalf("DeleteStoredToken: %v", err)
	}

	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("expected token.cache to be removed, stat err = %v", err)
	}
}

func TestIssueTokenReplacesInvalidCache(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, defaultTokenLoc)
	cachePath := filepath.Join(dir, tokenCacheLoc)
	if err := os.WriteFile(cachePath, []byte("invalid"), 0o600); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	token := &Token{
		path: tokenPath,
		ReIssue: func(context.Context, *Token, time.Duration) (string, error) {
			return "fresh-token", nil
		},
	}

	got, err := token.IssueToken(context.Background(), time.Minute, false)
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	if got != "fresh-token" {
		t.Fatalf("IssueToken returned %q, want fresh-token", got)
	}

	contents, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("read cache: %v", err)
	}
	if string(contents) != "fresh-token" {
		t.Fatalf("cache contains %q, want fresh-token", contents)
	}
}

type testWorkloadHost struct {
	workloadpb.UnimplementedInstanceKeysServer
	workloadpb.UnimplementedWorkloadIdentityServer

	pubKey []byte
	keyID  string
	region string
}

func startTestWorkloadHost(t *testing.T, region string) string {
	t.Helper()

	pubKey := make([]byte, workloadidentity.MLDSA44PublicKeySize)
	pubKey[0] = 0x42
	host := &testWorkloadHost{
		pubKey: pubKey,
		keyID:  workloadidentity.KeyID(pubKey),
		region: region,
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NilError(t, err)

	srv := grpc.NewServer()
	workloadpb.RegisterInstanceKeysServer(srv, host)
	workloadpb.RegisterWorkloadIdentityServer(srv, host)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	return lis.Addr().String()
}

func (h *testWorkloadHost) GetPublicKey(context.Context, *workloadpb.GetPublicKeyRequest) (*workloadpb.InstanceKey, error) {
	return &workloadpb.InstanceKey{
		KeyId:     h.keyID,
		Algorithm: workloadpb.KeyAlgorithm_KEY_ALGORITHM_ML_DSA_44,
		PublicKey: h.pubKey,
		CreatedAt: timestamppb.New(time.Now().UTC()),
	}, nil
}

func (h *testWorkloadHost) Sign(_ context.Context, req *workloadpb.SignRequest) (*workloadpb.SignResponse, error) {
	sig := make([]byte, workloadidentity.MLDSA44SignatureSize)
	copy(sig, []byte(req.GetContext()))
	return &workloadpb.SignResponse{
		Signature: sig,
	}, nil
}

func (h *testWorkloadHost) FetchCredential(_ context.Context, req *workloadpb.FetchCredentialRequest) (*workloadpb.FetchCredentialResponse, error) {
	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	payload, err := json.Marshal(workloadidentity.GrantClaims{
		TokenID:        "tok_123",
		Issuer:         "https://compute.zrh2.namespaceapis.com",
		Audience:       req.GetAudience(),
		IssuedAt:       now.Unix(),
		NotBefore:      now.Unix(),
		ExpiresAt:      exp.Unix(),
		TenantID:       "tenant_test",
		InstanceID:     "inst_test",
		WorkloadRegion: h.region,
		KeyCustody:     workloadidentity.KeyCustodyHostHeld,
		Confirmation: workloadidentity.HolderKey{
			Algorithm: workloadidentity.AlgorithmMLDSA44,
			KeyID:     req.GetKeyId(),
			PublicKey: h.pubKey,
		},
	})
	if err != nil {
		return nil, err
	}

	envBytes, err := json.Marshal(workloadidentity.GrantEnvelope{
		Version:   workloadidentity.EnvelopeVersion,
		Algorithm: workloadidentity.AlgorithmMLDSA65,
		KeyID:     "issuer-kid",
		Payload:   payload,
		Signature: []byte("sig"),
	})
	if err != nil {
		return nil, err
	}

	return &workloadpb.FetchCredentialResponse{
		Credential: workloadidentity.GrantPrefix + base64.RawURLEncoding.EncodeToString(envBytes),
		ExpiresAt:  timestamppb.New(exp),
	}, nil
}

func TestLoadWorkloadTokenModes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NSC_METADATA_DIR", dir)
	t.Setenv(workloadidentity.MetadataFileEnvVar, "")
	t.Setenv(workloadidentity.EndpointEnvVar, "")

	// Missing metadata.json falls back to static token paths.
	tok, ok, err := LoadWorkloadToken(context.Background(), "")
	assert.NilError(t, err)
	assert.Assert(t, !ok)
	assert.Assert(t, tok == nil)

	// Static mode falls back to static token paths.
	mdPath := filepath.Join(dir, "metadata.json")
	assert.NilError(t, os.WriteFile(mdPath, []byte(`{"workload_auth_mode":"static"}`), 0o600))
	tok, ok, err = LoadWorkloadToken(context.Background(), "")
	assert.NilError(t, err)
	assert.Assert(t, !ok)
	assert.Assert(t, tok == nil)

	// Unsupported mode surfaces an error.
	assert.NilError(t, os.WriteFile(mdPath, []byte(`{"workload_auth_mode":"bogus"}`), 0o600))
	_, _, err = LoadWorkloadToken(context.Background(), "")
	assert.Assert(t, err != nil)

	// DPoP mode dials host_control_endpoint and returns a RequestAuthenticator-capable Token.
	endpoint := startTestWorkloadHost(t, "eu.namespaceapis.com")
	assert.NilError(t, os.WriteFile(mdPath, []byte(`{"host_control_endpoint":"`+endpoint+`","workload_auth_mode":"dpop"}`), 0o600))

	tok, ok, err = LoadWorkloadToken(context.Background(), "")
	assert.NilError(t, err)
	assert.Assert(t, ok)
	assert.Assert(t, tok != nil)
	assert.Assert(t, !tok.IsSessionToken())

	_, hasExpiry, err := tok.ExpiresAt(context.Background())
	assert.NilError(t, err)
	assert.Assert(t, !hasExpiry)

	claims, err := tok.Claims(context.Background())
	assert.NilError(t, err)
	assert.Equal(t, claims.TenantID, "tenant_test")
	assert.Equal(t, claims.InstanceID, "inst_test")

	region, err := tok.PreferredRegion(context.Background())
	assert.NilError(t, err)
	assert.Equal(t, region, "eu.namespaceapis.com")

	hdrs, err := tok.AuthenticateRequest(context.Background(), 5*time.Minute, false, api.RequestAuthBinding{
		Method: "POST",
		Target: "https://api.eu.namespaceapis.com/nsl.vm.api.VMService/GetProfile",
	})
	assert.NilError(t, err)
	assert.Assert(t, strings.HasPrefix(hdrs.Authorization, workloadidentity.AuthScheme+" "+workloadidentity.GrantPrefix))
	assert.Assert(t, hdrs.DPoP != "")
}
