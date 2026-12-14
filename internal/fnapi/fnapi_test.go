// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package fnapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gotest.tools/assert"
	"namespacelabs.dev/foundation/std/tasks"
	"namespacelabs.dev/integrations/auth/workloadidentity"
	workloadpb "namespacelabs.dev/integrations/proto/namespace/workload"
)

func TestCallNetworkTimeout(t *testing.T) {
	for _, test := range []struct {
		name      string
		retryable bool
		deadline  time.Duration
	}{
		{name: "retry enabled", retryable: true},
		{name: "retry disabled"},
		{name: "caller deadline", retryable: true, deadline: 10 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if requests.Add(1) == 1 {
					<-r.Context().Done()
					return
				}
				_, _ = io.WriteString(w, "ready")
			}))
			defer server.Close()

			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.ResponseHeaderTimeout = 50 * time.Millisecond
			previousTransport := http.DefaultTransport
			http.DefaultTransport = transport
			defer func() {
				http.DefaultTransport = previousTransport
				transport.CloseIdleConnections()
			}()

			ctx := context.Background()
			if test.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, test.deadline)
				defer cancel()
			}

			var body string
			err := (Call[struct{}]{Method: "lookup", Retryable: test.retryable}).Do(ctx, struct{}{},
				func(context.Context, ResolvedToken) (string, error) { return server.URL, nil },
				func(r io.Reader) error {
					data, err := io.ReadAll(r)
					body = string(data)
					return err
				})

			switch {
			case test.deadline > 0:
				assert.Assert(t, errors.Is(err, context.DeadlineExceeded))
			case !test.retryable:
				var netErr net.Error
				assert.Assert(t, errors.As(err, &netErr))
				assert.Assert(t, netErr.Timeout())
			default:
				assert.NilError(t, err)
				assert.Equal(t, body, "ready")
			}
		})
	}
}

type testFnapiWorkloadHost struct {
	workloadpb.UnimplementedInstanceKeysServer
	workloadpb.UnimplementedWorkloadIdentityServer

	pubKey []byte
	keyID  string
}

func startTestFnapiWorkloadHost(t *testing.T) string {
	t.Helper()

	pubKey := make([]byte, workloadidentity.MLDSA44PublicKeySize)
	pubKey[0] = 0x24
	host := &testFnapiWorkloadHost{
		pubKey: pubKey,
		keyID:  workloadidentity.KeyID(pubKey),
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

func (h *testFnapiWorkloadHost) GetPublicKey(context.Context, *workloadpb.GetPublicKeyRequest) (*workloadpb.InstanceKey, error) {
	return &workloadpb.InstanceKey{
		KeyId:     h.keyID,
		Algorithm: workloadpb.KeyAlgorithm_KEY_ALGORITHM_ML_DSA_44,
		PublicKey: h.pubKey,
		CreatedAt: timestamppb.New(time.Now().UTC()),
	}, nil
}

func (h *testFnapiWorkloadHost) Sign(_ context.Context, req *workloadpb.SignRequest) (*workloadpb.SignResponse, error) {
	sig := make([]byte, workloadidentity.MLDSA44SignatureSize)
	copy(sig, []byte(req.GetContext()))
	return &workloadpb.SignResponse{
		Signature: sig,
	}, nil
}

func (h *testFnapiWorkloadHost) FetchCredential(_ context.Context, req *workloadpb.FetchCredentialRequest) (*workloadpb.FetchCredentialResponse, error) {
	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	payload, err := json.Marshal(workloadidentity.GrantClaims{
		TokenID:        "tok_fnapi",
		Issuer:         "https://compute.zrh2.namespaceapis.com",
		Audience:       req.GetAudience(),
		IssuedAt:       now.Unix(),
		NotBefore:      now.Unix(),
		ExpiresAt:      exp.Unix(),
		TenantID:       "tenant_fnapi",
		InstanceID:     "inst_fnapi",
		WorkloadRegion: "eu.namespaceapis.com",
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

func decodeTestDPoPClaims(t *testing.T, raw string) workloadidentity.PoPClaims {
	t.Helper()

	b, err := base64.RawURLEncoding.DecodeString(raw)
	assert.NilError(t, err)

	var env workloadidentity.PoPEnvelope
	assert.NilError(t, json.Unmarshal(b, &env))

	var claims workloadidentity.PoPClaims
	assert.NilError(t, json.Unmarshal(env.Payload, &claims))
	return claims
}

func TestFetchTokenAndCallDPoPWithFreshRetryProof(t *testing.T) {
	endpoint := startTestFnapiWorkloadHost(t)
	dir := t.TempDir()
	assert.NilError(t, os.WriteFile(
		filepath.Join(dir, "metadata.json"),
		[]byte(`{"host_control_endpoint":"`+endpoint+`","workload_auth_mode":"dpop"}`),
		0o600,
	))

	t.Setenv("NSC_METADATA_DIR", dir)
	t.Setenv("NSC_TOKEN_FILE", "")
	t.Setenv("NSC_TOKEN_SPEC", "")
	t.Setenv("NSC_TOKEN_SPEC_FILE", "")
	t.Setenv("NSC_IMPERSONATE_TENANT_ID", "")
	t.Setenv(workloadidentity.MetadataFileEnvVar, "")
	t.Setenv(workloadidentity.EndpointEnvVar, "")

	var (
		mu       sync.Mutex
		authHdrs []string
		popHdrs  []string
		attempts atomic.Int32
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		authHdrs = append(authHdrs, r.Header.Get("Authorization"))
		popHdrs = append(popHdrs, r.Header.Get("DPoP"))
		mu.Unlock()

		if attempts.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 50 * time.Millisecond
	previousTransport := http.DefaultTransport
	http.DefaultTransport = transport
	defer func() {
		http.DefaultTransport = previousTransport
		transport.CloseIdleConnections()
	}()

	ctx := tasks.WithSink(context.Background(), tasks.NullSink())
	err := (Call[struct{}]{
		Method:           "nsl.vm.api.VMService/GetProfile",
		IssueBearerToken: IssueBearerToken,
		Retryable:        true,
	}).Do(ctx, struct{}{},
		func(_ context.Context, tok ResolvedToken) (string, error) {
			assert.Equal(t, tok.PreferredRegion, "eu.namespaceapis.com")
			return server.URL, nil
		},
		nil)
	assert.NilError(t, err)

	mu.Lock()
	assert.Equal(t, len(authHdrs), 2)
	assert.Equal(t, len(popHdrs), 2)
	assert.Assert(t, strings.HasPrefix(authHdrs[0], "DPoP nscy_"))
	assert.Equal(t, authHdrs[0], authHdrs[1])

	claims1 := decodeTestDPoPClaims(t, popHdrs[0])
	claims2 := decodeTestDPoPClaims(t, popHdrs[1])
	mu.Unlock()

	assert.Equal(t, claims1.Method, "GRPC")
	assert.Equal(t, claims1.Target, "/nsl.vm.api.VMService/GetProfile")
	assert.Assert(t, claims1.JTI != "")
	assert.Assert(t, claims2.JTI != "")
	assert.Assert(t, claims1.JTI != claims2.JTI)

	// ConnectRPC clients constructed via newAuthenticatedHTTPClient use the same GRPC procedure binding.
	tok, err := FetchToken(ctx)
	assert.NilError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/namespace.cloud.github.v1beta.ProfileService/ListProfiles", strings.NewReader(`{}`))
	assert.NilError(t, err)
	resp, err := newAuthenticatedHTTPClient(tok).Do(req)
	assert.NilError(t, err)
	resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, len(popHdrs), 3)
	claims3 := decodeTestDPoPClaims(t, popHdrs[2])
	assert.Equal(t, claims3.Method, "GRPC")
	assert.Equal(t, claims3.Target, "/namespace.cloud.github.v1beta.ProfileService/ListProfiles")
}
