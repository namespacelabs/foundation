// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cluster

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gorilla/websocket"
	"github.com/jpillora/chisel/share/cnet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/structpb"
	"namespacelabs.dev/foundation/internal/auth"
	"namespacelabs.dev/foundation/internal/fnapi"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/internal/providers/nscloud/api"
	"namespacelabs.dev/foundation/std/tasks"
)

func TestSSHSidecarRejectsAmbiguousTargets(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--sidecar="}, "--sidecar requires a name"},
		{[]string{"--sidecar", "router", "--container_name", "app"}, "container_name"},
		{[]string{"--sidecar", "router", "--user", "alice"}, "user"},
		{[]string{"--sidecar", "router", "--oneshot"}, "oneshot"},
		{[]string{"--sidecar", "router", "--unique_tag", "test"}, "unique_tag"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cmd := NewSshCmd()
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs(append(tc.args, "instance"))
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			assert.ErrorContains(t, cmd.ExecuteContext(ctx), tc.want)
		})
	}
}

func sshTestContext(t *testing.T) context.Context {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token.json")
	if !assert.NoError(t, os.WriteFile(path, []byte(`{"bearer_token":"nsrt_test"}`), 0600)) {
		t.FailNow()
	}
	token, err := auth.LoadTokenFromPath(t.Context(), nil, path, time.Now())
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	return fnapi.WithToken(t.Context(), token)
}

func TestSidecarSSHCertificate(t *testing.T) {
	key, err := ssh.GenerateCompositeKey(ssh.KeyAlgoMLDSA44Ed25519)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	ca, err := ssh.NewSignerFromKey(key)
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	const procedure = "/namespace.cloud.compute.v1beta.ComputeService/SignSSHCertificate"
	mux := http.NewServeMux()
	mux.Handle(procedure, connect.NewUnaryHandler(procedure, func(ctx context.Context, req *connect.Request[structpb.Struct]) (*connect.Response[structpb.Struct], error) {
		assert.Equal(t, "Bearer nsrt_test", req.Header().Get("Authorization"))
		fields := req.Msg.Fields
		assert.Len(t, fields, 3)
		assert.Equal(t, "instance", fields["instance_id"].GetStringValue())
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(fields["public_key"].GetStringValue()))
		if err != nil {
			return nil, err
		}
		assert.Equal(t, ssh.KeyAlgoMLDSA44Ed25519, pub.Type())
		target := fields["sidecar"].GetStringValue()
		assert.NotEmpty(t, target)
		if target != "unsigned" {
			principal := "guest"
			if target == "router" {
				principal = "sidecar:router"
			}
			now := time.Now()
			cert := &ssh.Certificate{
				Key: pub, CertType: ssh.UserCert, ValidPrincipals: []string{principal},
				ValidAfter: uint64(now.Unix()), ValidBefore: uint64(now.Add(time.Minute).Unix()),
			}
			if err := cert.SignCert(rand.Reader, ca); err != nil {
				return nil, err
			}
			pub = cert
		}
		resp, err := structpb.NewStruct(map[string]any{"certificate": string(ssh.MarshalAuthorizedKey(pub))})
		return connect.NewResponse(resp), err
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	t.Setenv("NSC_ENDPOINT", server.URL)
	ctx := sshTestContext(t)
	instance := &api.KubernetesCluster{ClusterId: "instance"}
	var previous string
	for range 2 {
		signer, err := sidecarSigner(ctx, instance, "router")
		if !assert.NoError(t, err) || !assert.IsType(t, &ssh.Certificate{}, signer.PublicKey()) {
			return
		}
		cert := signer.PublicKey().(*ssh.Certificate)
		assert.NoError(t, (&ssh.CertChecker{}).CheckCert("sidecar:router", cert))
		assert.NotEqual(t, previous, ssh.FingerprintSHA256(cert.Key))
		previous = ssh.FingerprintSHA256(cert.Key)
		challenge := []byte("challenge")
		sig, err := signer.Sign(rand.Reader, challenge)
		if !assert.NoError(t, err) {
			return
		}
		assert.NoError(t, cert.Verify(challenge, sig))
	}

	// The issuer chooses the principal; only the destination checks it.
	_, err = sidecarSigner(ctx, instance, "other")
	assert.NoError(t, err)
	err = InlineSsh(ctx, instance, InlineSshOpts{Sidecar: "unsigned", DisablePty: true}, nil)
	assert.ErrorContains(t, err, "expected an SSH user certificate")
}

func TestInlineSshExitStatus(t *testing.T) {
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("ordinary SSH must not call %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer issuer.Close()
	t.Setenv("NSC_ENDPOINT", issuer.URL)
	base := sshTestContext(t)
	for _, tt := range []struct {
		name    string
		status  uint32
		signal  string
		shell   bool
		missing bool
		want    int
	}{
		{name: "success"},
		{name: "ordinary failure", status: 23, want: 23},
		{name: "SIGTERM status", status: 143, want: 143},
		{name: "SIGKILL status", status: 137, want: 137},
		{name: "SIGTERM signal", signal: "TERM", want: 143},
		{name: "SIGKILL signal", signal: "KILL", want: 137},
		{name: "shell SIGTERM status", shell: true, status: 143, want: 143},
		{name: "shell SIGTERM signal", shell: true, signal: "TERM", want: 143},
		{name: "missing status", missing: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, key, err := ed25519.GenerateKey(rand.Reader)
			require.NoError(t, err)
			signer, err := ssh.NewSignerFromKey(key)
			require.NoError(t, err)
			privateKey, err := ssh.MarshalPrivateKey(key, "")
			require.NoError(t, err)

			config := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
				assert.Equal(t, signer.PublicKey().Marshal(), key.Marshal())
				return nil, nil
			}}
			config.AddHostKey(signer)
			done := make(chan struct{})
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if !assert.NoError(t, err) {
					return
				}
				conn := cnet.NewWebSocketConn(ws)
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				server, channels, requests, err := ssh.NewServerConn(conn, config)
				if !assert.NoError(t, err) {
					return
				}
				defer server.Close()
				go ssh.DiscardRequests(requests)
				for ch := range channels {
					channel, requests, err := ch.Accept()
					if !assert.NoError(t, err) {
						return
					}
					defer channel.Close()
					for req := range requests {
						if req.Type != "exec" && req.Type != "shell" {
							req.Reply(false, nil)
							continue
						}
						req.Reply(true, nil)
						if tt.signal != "" {
							_, err = channel.SendRequest("exit-signal", false, ssh.Marshal(struct {
								Signal     string
								CoreDumped bool
								Error      string
								Lang       string
							}{Signal: tt.signal}))
						} else if !tt.missing {
							_, err = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{tt.status}))
						}
						assert.NoError(t, err)
						assert.NoError(t, channel.Close())
						// Keep the transport open until the client consumes the channel close.
						break
					}
				}
			}))
			defer gateway.Close()

			ctx, cancel := context.WithTimeout(base, 10*time.Second)
			defer cancel()
			ctx = tasks.WithSink(ctx, tasks.NullSink())
			instance := &api.KubernetesCluster{
				SshPrivateKey: pem.EncodeToMemory(privateKey),
				ServiceState: []*api.Cluster_ServiceState{{
					Name: "ssh", Status: "READY", Endpoint: "ws" + strings.TrimPrefix(gateway.URL, "http"),
				}},
			}
			args := []string{"test-command"}
			if tt.shell {
				args = nil
			}
			err = InlineSsh(ctx, instance, InlineSshOpts{DisablePty: true}, args)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatalf("SSH test server did not finish: %v", err)
			}
			if tt.missing {
				var missing *ssh.ExitMissingError
				require.ErrorAs(t, err, &missing)
				_, ok := err.(fnerrors.ExitError)
				require.False(t, ok, "protocol failures must not be treated as command exit statuses")
			} else if tt.want == 0 {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				exit, ok := err.(fnerrors.ExitError)
				require.True(t, ok, "CLI would turn %T (%v) into exit code 1", err, err)
				require.Equal(t, tt.want, exit.ExitCode())
			}
		})
	}
}
