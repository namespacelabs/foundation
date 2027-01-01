// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package servercore

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/soheilhy/cmux"
	"github.com/stretchr/testify/assert"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"namespacelabs.dev/foundation/std/go/core"
	nsgrpc "namespacelabs.dev/foundation/std/go/grpc"
)

func TestUnixListenerRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run", "grpc.sock")
	listen := MakeUnixListener(path)
	lis, err := listen(t.Context())
	if !assert.NoError(t, err) {
		return
	}
	defer lis.Close()
	info, err := os.Stat(path)
	if assert.NoError(t, err) {
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
	_, err = listen(t.Context())
	assert.Error(t, err)
	conn, err := net.DialTimeout("unix", path, time.Second)
	if assert.NoError(t, err) {
		conn.Close()
	}

	// Leave the socket behind as if the process exited without cleanup.
	lis.(*net.UnixListener).SetUnlinkOnClose(false)
	assert.NoError(t, lis.Close())
	assert.FileExists(t, path)
	restarted, err := listen(t.Context())
	if assert.NoError(t, err) {
		assert.NoError(t, restarted.Close())
		assert.NoFileExists(t, path)
	}

	assert.NoError(t, os.WriteFile(path, []byte("keep"), 0600))
	_, err = listen(t.Context())
	assert.Error(t, err)
	data, err := os.ReadFile(path)
	assert.NoError(t, err)
	assert.Equal(t, "keep", string(data))
}

func TestMatchDefaultListeners(t *testing.T) {
	for _, tc := range []struct {
		name          string
		hasTLS        bool
		tlsOnly       bool
		separateAdmin bool
		wantTLS       bool
		wantHTTP      bool
		wantGRPC      bool
	}{
		{name: "plaintext", wantHTTP: true, wantGRPC: true},
		{name: "mTLS compatibility", hasTLS: true, wantTLS: true, wantHTTP: true, wantGRPC: true},
		{name: "mTLS only", hasTLS: true, tlsOnly: true, wantTLS: true},
		{name: "separate admin listener", hasTLS: true, separateAdmin: true, wantTLS: true, wantGRPC: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			defer listener.Close()

			tlsListener, httpListener, grpcListener := matchDefaultListeners(cmux.New(listener), tc.hasTLS, tc.tlsOnly, !tc.separateAdmin)
			if (tlsListener != nil) != tc.wantTLS || (httpListener != nil) != tc.wantHTTP || (grpcListener != nil) != tc.wantGRPC {
				t.Fatalf("unexpected listeners: tls=%t http=%t grpc=%t", tlsListener != nil, httpListener != nil, grpcListener != nil)
			}
		})
	}
}

func TestSecureDefaultListenerRejectsPlaintextHTTP(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	m := cmux.New(listener)
	matchDefaultListeners(m, true, true, false)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- m.Serve()
	}()

	conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	if _, err := io.WriteString(conn, "GET /metrics HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}

	buffer := make([]byte, 1)
	if _, err := conn.Read(buffer); err == nil {
		t.Fatal("plaintext connection was not closed")
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatal("plaintext connection remained open")
	}

	if err := listener.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	select {
	case <-serveDone:
	case <-time.After(time.Second):
		t.Fatal("cmux did not stop")
	}
}

func TestGrpcServerTLSOnly(t *testing.T) {
	t.Setenv(grpcServerTLSOnlyEnv, "true")
	if !grpcServerTLSOnly() {
		t.Fatal("TLS-only mode is disabled")
	}

	t.Setenv(grpcServerTLSOnlyEnv, "false")
	if grpcServerTLSOnly() {
		t.Fatal("TLS-only mode is enabled")
	}
}

func TestHTTPAccessLogOmitsQuery(t *testing.T) {
	var logs bytes.Buffer
	previous := core.ZLog
	core.ZLog = previous.Output(&logs)
	t.Cleanup(func() { core.ZLog = previous })

	m := NewHTTPMux()
	m.PathPrefix("/").HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "test-value", r.URL.Query().Get("token"))
		w.WriteHeader(http.StatusForbidden)
	})
	m.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/a%2Fb?token=test-value", nil))

	var entry struct {
		URL string `json:"url"`
	}
	assert.NoError(t, json.Unmarshal(logs.Bytes(), &entry))
	assert.Equal(t, "/a%2Fb", entry.URL)
	assert.NotContains(t, logs.String(), "test-value")
}

func TestRegisterHTTPServicesDoesNotExposeAdministrativeRoutes(t *testing.T) {
	httpMux := NewHTTPMux()
	s := &ServerImpl{httpMux: httpMux}

	registerHTTPServices(s, func(server Server) {
		server.Scope(&core.Package{}).PathPrefix("/").Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Application-Catch-All", "true")
			w.WriteHeader(http.StatusTeapot)
		}))
	})

	for _, path := range []string{"/metrics", "/livez", "/readyz"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		response := httptest.NewRecorder()
		httpMux.ServeHTTP(response, req)
		if response.Header().Get("X-Application-Catch-All") != "true" {
			t.Errorf("%s was not handled by the application catch-all", path)
		}
	}
}

// TestNewHttp2CapableServer_GoawayOnShutdown verifies that
// NewHttp2CapableServer wires up HTTP/2 graceful shutdown for h2c
// connections (via http2.ConfigureServer): an in-flight request
// completes successfully, and a new request on the same pooled
// connection observes the GOAWAY and is forced to dial a fresh
// connection.
func TestNewHttp2CapableServer_GoawayOnShutdown(t *testing.T) {
	started := make(chan struct{})
	finish := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-finish
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/quick", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	srv := NewHttp2CapableServer(mux, HTTPOptions{})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(lis) }()

	// Build an HTTP/2-only client that talks h2c (cleartext) to our
	// server. AllowHTTP=true plus a plain net.Dial in DialTLSContext
	// is the standard recipe for h2c on the client side.
	transport := &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(_ context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			return net.Dial(network, addr)
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	base := "http://" + lis.Addr().String()

	// Prime the connection: a quick request so the http2 client has an
	// open conn to reuse for the slow request.
	if resp, err := client.Get(base + "/quick"); err != nil {
		t.Fatalf("priming request: %v", err)
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	// Kick off a long-running request. It will block in the handler
	// until we close `finish`.
	var inflightWG sync.WaitGroup
	inflightWG.Add(1)
	var slowResp *http.Response
	var slowErr error
	go func() {
		defer inflightWG.Done()
		slowResp, slowErr = client.Get(base + "/slow")
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("slow handler never started")
	}

	// Trigger graceful shutdown. With http2.ConfigureServer wired in
	// NewHttp2CapableServer, this fires GOAWAY on the active h2c
	// connection.
	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- srv.Shutdown(context.Background()) }()

	// Give Shutdown a moment to fire OnShutdown handlers (which run
	// in goroutines from inside http.Server.Shutdown) and for the
	// GOAWAY frame to propagate to the client.
	time.Sleep(200 * time.Millisecond)

	// Issue a follow-up request. The client received GOAWAY on the
	// pooled conn, so http2.Transport will refuse to open a new stream
	// on it and try to dial a fresh conn instead. Dial must fail because
	// Shutdown has closed our listener.
	postShutdownReq, _ := http.NewRequest(http.MethodGet, base+"/quick", nil)
	if resp, err := client.Do(postShutdownReq); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		t.Errorf("post-shutdown request unexpectedly succeeded with status %d; expected dial failure after GOAWAY", resp.StatusCode)
	}

	// Release the in-flight handler and verify the original request
	// completes successfully — Shutdown should not have RST'd it.
	close(finish)
	inflightWG.Wait()

	if slowErr != nil {
		t.Fatalf("in-flight request failed during shutdown: %v", slowErr)
	}
	if slowResp.StatusCode != http.StatusOK {
		t.Fatalf("expected in-flight request to return 200, got %d", slowResp.StatusCode)
	}
	body, _ := io.ReadAll(slowResp.Body)
	slowResp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("unexpected body: %q", body)
	}

	select {
	case err := <-shutdownErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Shutdown returned: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return")
	}

	// Drain the Serve goroutine.
	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve returned: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
}

func TestNewHttp2CapableServer_HTTP1(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	server.Config = NewHttp2CapableServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}), HTTPOptions{})
	server.Start()
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second

	for _, tc := range []struct {
		name       string
		upgrade    string
		connection string
		settings   string
	}{
		{name: "ordinary HTTP1"},
		{name: "h2c offer ignored", upgrade: "h2c", connection: "Upgrade, HTTP2-Settings", settings: "AAQAAAAB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Upgrade", tc.upgrade)
			req.Header.Set("Connection", tc.connection)
			req.Header.Set("HTTP2-Settings", tc.settings)
			response, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if !assert.Equal(t, http.StatusOK, response.StatusCode) {
				return
			}
			body, err := io.ReadAll(response.Body)
			assert.NoError(t, err)
			assert.Equal(t, "HTTP/1.1", string(body))
		})
	}
}

type blockingHealthServer struct {
	grpc_health_v1.UnimplementedHealthServer

	started chan struct{}
	finish  chan struct{}
	calls   atomic.Int32
}

var grpcLameduckTestID atomic.Uint64

func (s *blockingHealthServer) Check(ctx context.Context, _ *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	if s.calls.Add(1) == 1 {
		close(s.started)
	}

	select {
	case <-s.finish:
		return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestListenAndGracefullyShutdownGRPC_LameduckThenShutdown(t *testing.T) {
	srv := grpc.NewServer()
	health := &blockingHealthServer{
		started: make(chan struct{}),
		finish:  make(chan struct{}),
	}
	grpc_health_v1.RegisterHealthServer(srv, health)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		select {
		case <-health.finish:
		default:
			close(health.finish)
		}
	}()

	label := "test-" + strconv.FormatUint(grpcLameduckTestID.Add(1), 10)
	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- ListenAndGracefullyShutdownGRPC(ctx, label, srv, lis) }()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	defer conn.Close()
	client := grpc_health_v1.NewHealthClient(conn)

	inflightErr := make(chan error, 1)
	go func() {
		_, err := client.Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
		inflightErr <- err
	}()

	select {
	case <-health.started:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight RPC did not start")
	}

	lameduckName := "servercore.grpc." + label
	lameduck, ok := nsgrpc.LameduckFuncsByName[lameduckName]
	if !ok {
		t.Fatalf("lameduck function %q was not registered", lameduckName)
	}

	lameduckReturned := make(chan struct{})
	go func() {
		runShutdownPhases(nil, func() {}, func() map[string]func() {
			return map[string]func(){lameduckName: lameduck}
		}, nil, nil)
		close(lameduckReturned)
	}()
	select {
	case <-lameduckReturned:
	case <-time.After(time.Second):
		t.Fatal("lameduck blocked on the in-flight RPC")
	}

	// Give GOAWAY time to reach the client, then verify that it does not
	// dispatch another RPC on the draining transport.
	time.Sleep(200 * time.Millisecond)
	retryCtx, cancelRetry := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelRetry()
	if _, err := client.Check(retryCtx, &grpc_health_v1.HealthCheckRequest{}); err == nil {
		t.Fatal("RPC unexpectedly succeeded after lameduck")
	}
	if got := health.calls.Load(); got != 1 {
		t.Fatalf("expected only the in-flight RPC to reach the server, got %d calls", got)
	}

	// Final shutdown should wait on the GracefulStop invocation that lameduck
	// already started, rather than starting a second shutdown lifecycle.
	cancel()
	select {
	case err := <-shutdownErr:
		t.Fatalf("shutdown returned before the in-flight RPC finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(health.finish)
	select {
	case err := <-inflightErr:
		if err != nil {
			t.Fatalf("in-flight RPC failed during lameduck: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight RPC did not finish")
	}
	select {
	case err := <-shutdownErr:
		if err != nil {
			t.Fatalf("ListenAndGracefullyShutdownGRPC returned: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not return")
	}
}

func TestListenAndGracefullyShutdownGRPC_DrainTimeoutForcesStop(t *testing.T) {
	t.Setenv(drainTimeoutEnv, "50ms")

	srv := grpc.NewServer()
	health := &blockingHealthServer{
		started: make(chan struct{}),
		finish:  make(chan struct{}),
	}
	grpc_health_v1.RegisterHealthServer(srv, health)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		select {
		case <-health.finish:
		default:
			close(health.finish)
		}
	}()

	label := "test-timeout-" + strconv.FormatUint(grpcLameduckTestID.Add(1), 10)
	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- ListenAndGracefullyShutdownGRPC(ctx, label, srv, lis) }()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	defer conn.Close()

	inflightErr := make(chan error, 1)
	go func() {
		_, err := grpc_health_v1.NewHealthClient(conn).Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
		inflightErr <- err
	}()

	select {
	case <-health.started:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight RPC did not start")
	}

	cancel()

	select {
	case err := <-shutdownErr:
		if err != nil {
			t.Fatalf("ListenAndGracefullyShutdownGRPC returned: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not return after drain timeout")
	}

	select {
	case err := <-inflightErr:
		if err == nil {
			t.Fatal("expected in-flight RPC to fail after forced stop")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight RPC did not return after forced stop")
	}
}

func TestListenAndGracefullyShutdownHTTP_DrainTimeoutForcesClose(t *testing.T) {
	for _, h2c := range []bool{false, true} {
		name := "http1"
		if h2c {
			name = "h2c"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(drainTimeoutEnv, "50ms")

			started := make(chan struct{})
			release := make(chan struct{})
			defer close(release)

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
				}
			})

			var srv *http.Server
			if h2c {
				srv = NewHttp2CapableServer(handler, HTTPOptions{})
			} else {
				srv = &http.Server{Handler: handler}
			}

			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			defer lis.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			shutdownErr := make(chan error, 1)
			go func() { shutdownErr <- ListenAndGracefullyShutdownHTTP(ctx, "http-"+name, srv, lis) }()

			var client *http.Client
			if h2c {
				tr := &http2.Transport{
					AllowHTTP: true,
					DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
						return (&net.Dialer{}).DialContext(ctx, network, addr)
					},
				}
				defer tr.CloseIdleConnections()
				client = &http.Client{Transport: tr}
			} else {
				client = &http.Client{}
			}

			reqErr := make(chan error, 1)
			go func() {
				resp, err := client.Get("http://" + lis.Addr().String())
				if err == nil {
					_ = resp.Body.Close()
				}
				reqErr <- err
			}()

			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("in-flight HTTP request did not start")
			}

			lameduckDone := make(chan error, 1)
			if h2c {
				go func() {
					lameduckDone <- srv.Shutdown(context.Background())
				}()
			}

			cancel()

			select {
			case err := <-shutdownErr:
				if err != nil {
					t.Fatalf("ListenAndGracefullyShutdownHTTP returned: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("HTTP shutdown did not return after drain timeout")
			}

			if h2c {
				select {
				case err := <-lameduckDone:
					if err != nil && !errors.Is(err, http.ErrServerClosed) {
						t.Fatalf("lameduck Shutdown returned: %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("lameduck Shutdown did not return after forced close")
				}
			}

			select {
			case err := <-reqErr:
				if err == nil {
					t.Fatal("expected in-flight HTTP request to fail after forced close")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("in-flight HTTP request did not return after forced close")
			}
		})
	}
}
