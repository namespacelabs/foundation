// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package servercore

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/gorilla/mux"
	grpc_prometheus "github.com/grpc-ecosystem/go-grpc-prometheus"
	"github.com/rs/zerolog/hlog"
	"github.com/soheilhy/cmux"
	"go.uber.org/automaxprocs/maxprocs"
	"golang.org/x/net/http2"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/local"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"
	"namespacelabs.dev/foundation/framework/runtime"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/schema"
	srt "namespacelabs.dev/foundation/schema/runtime"
	"namespacelabs.dev/foundation/std/go/core"
	gogrpc "namespacelabs.dev/foundation/std/go/grpc"
	"namespacelabs.dev/foundation/std/go/http/middleware"
	"namespacelabs.dev/foundation/std/grpc/requestid"
)

type HTTPOptions struct {
	HTTP1ReadTimeout       time.Duration `json:"http_read_timeout"`
	HTTP1ReadHeaderTimeout time.Duration `json:"http_read_header_timeout"`
	HTTP1WriteTimeout      time.Duration `json:"http_write_timeout"`
	HTTP1IdleTimeout       time.Duration `json:"http_idle_timeout"`
	HTTP1MaxHeaderBytes    int           `json:"http_max_header_bytes"`

	HTTP2MaxConcurrentStreams         uint32        `json:"http2_max_concurrent_streams"`
	HTTP2MaxReadFrameSize             uint32        `json:"http2_max_read_frame_size"`
	HTTP2IdleTimeout                  time.Duration `json:"http2_idle_timeout"`
	HTTP2MaxUploadBufferPerConnection int32         `json:"http2_max_upload_buffer_per_connection"`
	HTTP2MaxUploadBufferPerStream     int32         `json:"http2_max_upload_buffer_per_stream"`
}

type ListenOpts struct {
	// UnixSocket replaces the default and plaintext TCP listeners with local gRPC.
	UnixSocket string

	CreateListener             func(context.Context) (net.Listener, error)
	CreateNamedListener        func(context.Context, string) (net.Listener, error)
	CreatePlaintextListener    func(context.Context) (net.Listener, error)
	CreateHttpListener         func(context.Context) (net.Listener, HTTPOptions, error)
	CreateInternalHTTPListener func(context.Context) (net.Listener, error)

	DontHandleSigTerm bool
}

func MakeTCPListener(address string, port int) func(context.Context) (net.Listener, error) {
	return func(ctx context.Context) (net.Listener, error) {
		return net.Listen("tcp", fmt.Sprintf("%s:%d", address, port))
	}
}

func NewHTTPMux(middleware ...mux.MiddlewareFunc) *mux.Router {
	return WithHTTPMux(mux.NewRouter(), middleware...)
}

func WithHTTPMux(httpMux *mux.Router, middleware ...mux.MiddlewareFunc) *mux.Router {
	httpMux.Use(proxyHeaders)
	httpMux.Use(middleware...)

	httpMux.Use(func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, rdata := requestid.AllocateRequestID(r.Context())

			log := core.ZLog.With().Str("ns.rid", string(rdata.RequestID))
			logger := log.Logger()

			h.ServeHTTP(w, r.WithContext(logger.WithContext(ctx)))
		})
	})

	httpMux.Use(hlog.AccessHandler(func(r *http.Request, status, size int, duration time.Duration) {
		ev := hlog.FromRequest(r).Info().
			Str("method", r.Method).
			Str("host", r.Host).
			Str("remote_addr", r.RemoteAddr).
			Str("url", r.URL.EscapedPath()).
			Int("status", status).
			Int("size", size).
			Dur("duration", duration)
		if r.ContentLength >= 0 {
			ev = ev.Int64("content_length", r.ContentLength)
		}
		ev.Send()
	}))

	return httpMux
}

func Listen(ctx context.Context, opts ListenOpts, registerServices func(Server)) error {
	unixSocket := opts.UnixSocket != ""
	if unixSocket {
		opts.CreateListener = MakeUnixListener(opts.UnixSocket)
		opts.CreatePlaintextListener = nil
	}
	lis, err := opts.CreateListener(ctx)
	if err != nil {
		return err
	}

	defer lis.Close()

	tlsConfig, err := getMtlsConfig()
	if err != nil {
		return err
	}

	tlsOnly := gogrpc.ServerCreds != nil || grpcServerTLSOnly() && tlsConfig != nil
	var m cmux.CMux
	var tlsL, httpL, anyL net.Listener
	if unixSocket {
		anyL = lis
	} else {
		m = cmux.New(lis)
		tlsL, httpL, anyL = matchDefaultListeners(m, tlsConfig != nil || gogrpc.ServerCreds != nil, tlsOnly, opts.CreateInternalHTTPListener == nil)
	}
	keepaliveOpts := []grpc.ServerOption{grpc.KeepaliveParams(keepalive.ServerParameters{
		Time:              5 * time.Second,
		Timeout:           20 * time.Second,
		MaxConnectionIdle: 60 * time.Second, // If a connection is idle, close it, so that clients re-establish TCP connections.
	}), grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
		MinTime:             10 * time.Second,
		PermitWithoutStream: true,
	})}
	plaintextServerOpts := append(OrderedServerInterceptors(), keepaliveOpts...)
	plaintextServerOpts = append(plaintextServerOpts, grpc.WaitForHandlers(true))
	grpcopts := slices.Clone(plaintextServerOpts)
	defaultServerOpts := slices.Clone(plaintextServerOpts)
	if !unixSocket && !tlsOnly && tlsConfig != nil {
		defaultServerOpts = append(orderedServerInterceptors(true), keepaliveOpts...)
		defaultServerOpts = append(defaultServerOpts, grpc.WaitForHandlers(true))
	}

	if gogrpc.ServerCreds != nil {
		grpcopts = append(grpcopts, grpc.Creds(gogrpc.ServerCreds))
	}

	if unixSocket {
		defaultServerOpts = append(defaultServerOpts, grpc.Creds(local.NewCredentials()))
	} else if tlsOnly && tlsConfig != nil {
		defaultServerOpts = append(defaultServerOpts, grpc.Creds(credentials.NewTLS(tlsConfig)))
	} else if gogrpc.ServerCreds != nil {
		defaultServerOpts = append(defaultServerOpts, grpc.Creds(gogrpc.ServerCreds))
	}

	defaultServer := grpc.NewServer(defaultServerOpts...)
	serversByConfiguration := map[string][]*grpc.Server{
		"": {defaultServer},
	}
	var plaintextServer *grpc.Server
	if opts.CreatePlaintextListener != nil && gogrpc.ServerCreds == nil {
		plaintextServer = grpc.NewServer(plaintextServerOpts...)
		serversByConfiguration[""] = append(serversByConfiguration[""], plaintextServer)
	}

	var mtlsServer *grpc.Server
	if !unixSocket && !tlsOnly && tlsConfig != nil {
		mtlsServer = grpc.NewServer(append(slices.Clone(grpcopts), grpc.Creds(credentials.NewTLS(tlsConfig)))...)
		serversByConfiguration[""] = append(serversByConfiguration[""], mtlsServer)
	}

	rt, err := runtime.LoadRuntimeConfig()
	if err != nil {
		return err
	}

	for _, cfg := range rt.ListenerConfiguration {
		if cfg.Protocol == "grpc" {
			c := listenerConfiguration(cfg.Name)
			if c == nil {
				return fnerrors.Newf("missing listener configuration for %q", cfg.Name)
			}

			if cgrp, ok := c.(GrpcListenerConfiguration); ok {
				x := append(slices.Clone(grpcopts), cgrp.ServerOpts(cfg.Name)...)
				if creds := cgrp.TransportCredentials(cfg.Name); creds != nil {
					x = append(x, grpc.Creds(creds))
				}

				serversByConfiguration[cfg.Name] = append(serversByConfiguration[cfg.Name], grpc.NewServer(x...))
			} else if cgrp, ok := c.(SharedMtlsGrpcListenerConfiguration); ok {
				x := append(slices.Clone(grpcopts), cgrp.ServerOpts(cfg.Name)...)
				if tlsConfig != nil {
					x = append(x, grpc.Creds(credentials.NewTLS(tlsConfig)))
				}

				serversByConfiguration[cfg.Name] = append(serversByConfiguration[cfg.Name], grpc.NewServer(x...))
			} else {
				return fnerrors.Newf("listener configuration for %q does not support grpc", cfg.Name)
			}
		} else if cfg.Protocol != "" {
			return fnerrors.Newf("unsupported service protocol %q", cfg.Protocol)
		}
	}

	if core.EnvPurpose() != schema.Environment_PRODUCTION {
		// Enable tooling to query which gRPC services, etc are exported by this server.
		reflection.Register(defaultServer)
	}

	httpMux := NewHTTPMux(middleware.Registered()...)

	s := &ServerImpl{srv: serversByConfiguration, httpMux: httpMux}
	registerHTTPServices(s, registerServices)

	grpc_prometheus.EnableHandlingTimeHistogram()

	// Export standard metrics.
	for _, srvs := range serversByConfiguration {
		for _, srv := range srvs {
			grpc_prometheus.Register(srv)
			grpc_health_v1.RegisterHealthServer(srv, health.NewServer())
		}
	}

	// XXX keep track of per-service health.

	// XXX configurable logging.
	core.ZLog.Info().Msgf("Starting to listen on %v", lis.Addr())

	// Set runtime.GOMAXPROCS to respect container limits if the env var GOMAXPROCS is not set or is invalid, preventing CPU throttling.
	if _, err := maxprocs.Set(maxprocs.Logger(core.ZLog.Printf)); err != nil {
		core.ZLog.Debug().Msgf("Failed to reset GOMAXPROCS: %v", err)
	}

	debugMux := mux.NewRouter()
	core.RegisterDebugEndpoints(debugMux)

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	eg, egCtx := errgroup.WithContext(cancelCtx)

	var httpServer *http.Server
	if opts.CreateInternalHTTPListener != nil {
		adminLis, err := opts.CreateInternalHTTPListener(ctx)
		if err != nil {
			return err
		}

		adminServer := &http.Server{Handler: debugMux}
		core.ZLog.Info().Msgf("Starting internal admin HTTP listen on %v", adminLis.Addr())
		eg.Go(func() error { return ListenAndGracefullyShutdownHTTP(egCtx, "http/admin", adminServer, adminLis) })
	}

	if opts.CreateHttpListener != nil {
		gwLis, opts, err := opts.CreateHttpListener(ctx)
		if err != nil {
			return err
		}

		httpServer = NewHttp2CapableServer(httpMux, opts)

		core.ZLog.Info().Msgf("Starting HTTP listen on %v", gwLis.Addr())

		// Register a lameduck hook so SIGTERM triggers HTTP/2 GOAWAY on
		// open h2c connections (wired up via http2.ConfigureServer in
		// NewHttp2CapableServer). Calling Shutdown here also closes the
		// listener. The lameduck phase begins only after the readiness
		// propagation delay, so proxies have time to remove this backend before
		// it starts refusing new TCP connections.
		gogrpc.SetNamedLameduckFunc("servercore.http", func() {
			// Shutdown blocks until tracked HTTP/1 connections idle out,
			// so run it asynchronously to keep the lameduck phase short.
			go func() {
				if err := httpServer.Shutdown(context.Background()); err != nil && !errors.Is(err, http.ErrServerClosed) {
					core.ZLog.Error().Err(err).Msg("http server lameduck shutdown failed")
				}
			}()
		})

		eg.Go(func() error { return ListenAndGracefullyShutdownHTTP(egCtx, "http", httpServer, gwLis) })
	}

	if plaintextServer != nil {
		plaintextLis, err := opts.CreatePlaintextListener(ctx)
		if err != nil {
			return err
		}

		core.ZLog.Info().Msgf("Starting plaintext gRPC listen on %v", plaintextLis.Addr())
		eg.Go(func() error {
			return ListenAndGracefullyShutdownGRPC(egCtx, "grpc/plaintext", plaintextServer, plaintextLis)
		})
	}

	if httpL != nil {
		debugHTTP := &http.Server{Handler: debugMux}
		eg.Go(func() error { return ListenAndGracefullyShutdownHTTP(egCtx, "http/debug", debugHTTP, httpL) })
	}

	if anyL != nil {
		eg.Go(func() error { return ListenAndGracefullyShutdownGRPC(egCtx, "grpc", defaultServer, anyL) })
	}
	if mtlsServer != nil {
		eg.Go(func() error { return ListenAndGracefullyShutdownGRPC(egCtx, "grpc/tls", mtlsServer, tlsL) })
	} else if tlsL != nil {
		eg.Go(func() error { return ListenAndGracefullyShutdownGRPC(egCtx, "grpc/tls", defaultServer, tlsL) })
	}

	for k, srvs := range serversByConfiguration {
		k := k // Close k.

		for _, srv := range srvs {
			srv := srv // Close srv.

			if k != "" {
				grpcLis, err := listenerConfiguration(k).CreateListener(ctx, k, opts)
				if err != nil {
					return err
				}

				core.ZLog.Info().Msgf("Starting configuration %q listen on %v", k, grpcLis.Addr())

				eg.Go(func() error { return ListenAndGracefullyShutdownGRPC(egCtx, "grpc-"+k, srv, grpcLis) })
			}
		}
	}

	if m != nil {
		eg.Go(func() error { return ignoreClosure("grpc", m.Serve()) })
	}

	for _, reg := range s.listeners {
		ndx := slices.IndexFunc(rt.ListenerConfiguration, func(r *srt.RuntimeConfig_ListenerConfiguration) bool {
			return r.Name == reg.ConfigurationName
		})
		if ndx < 0 {
			return fnerrors.Newf("missing listener configuration for %q", reg.ConfigurationName)
		}

		c := rt.ListenerConfiguration[ndx]
		if c.Protocol != "" {
			return fnerrors.Newf("listener can't have a bound protocol (saw %q)", c.Protocol)
		}

		x := listenerConfiguration(c.Name)
		if x == nil {
			return fnerrors.Newf("missing listener registration for %q", reg.ConfigurationName)
		}

		lst, err := x.CreateListener(ctx, reg.ConfigurationName, opts)
		if err != nil {
			return err
		}

		reg := reg // Close reg.
		eg.Go(func() error { return reg.Handler(egCtx, lst) })
	}

	// In development, we skip graceful shutdowns for faster iteration cycles.
	if !opts.DontHandleSigTerm && !core.EnvIs(schema.Environment_DEVELOPMENT) {
		eg.Go(func() error {
			handleGracefulShutdown(egCtx, cancel)
			return nil
		})
	}

	err = eg.Wait()
	core.ZLog.Info().Err(err).Msg("stopped listening")
	return err
}

func registerHTTPServices(s *ServerImpl, registerServices func(Server)) {
	// Administrative endpoints are served by the internal admin listener.
	// Keep the application listener safe to expose through path-based ingress.
	registerServices(s)
}

func matchDefaultListeners(m cmux.CMux, hasTLS, tlsOnly, serveAdminHTTP bool) (net.Listener, net.Listener, net.Listener) {
	if tlsOnly {
		return m.Match(cmux.TLS()), nil, nil
	}

	var tlsListener net.Listener
	if hasTLS {
		tlsListener = m.Match(cmux.TLS())
	}

	if serveAdminHTTP {
		return tlsListener, m.Match(cmux.HTTP1()), m.Match(cmux.Any())
	}

	return tlsListener, nil, m.Match(cmux.Any())
}

func NewHttp2CapableServer(mux http.Handler, opts HTTPOptions) *http.Server {
	h2srv := &http2.Server{
		MaxConcurrentStreams:         opts.HTTP2MaxConcurrentStreams,
		MaxReadFrameSize:             opts.HTTP2MaxReadFrameSize,
		IdleTimeout:                  opts.HTTP2IdleTimeout,
		MaxUploadBufferPerConnection: opts.HTTP2MaxUploadBufferPerConnection,
		MaxUploadBufferPerStream:     opts.HTTP2MaxUploadBufferPerStream,
	}

	srv := &http.Server{
		Handler:           mux,
		ReadTimeout:       opts.HTTP1ReadTimeout,
		ReadHeaderTimeout: opts.HTTP1ReadHeaderTimeout,
		WriteTimeout:      opts.HTTP1WriteTimeout,
		IdleTimeout:       opts.HTTP1IdleTimeout,
		MaxHeaderBytes:    opts.HTTP1MaxHeaderBytes,
	}

	// Native HTTP/2 keeps cleartext connections owned by srv for graceful
	// shutdown, without supporting the obsolete HTTP/1.1 h2c upgrade.
	srv.Protocols = new(http.Protocols)
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetHTTP2(true)
	srv.Protocols.SetUnencryptedHTTP2(true)

	if err := http2.ConfigureServer(srv, h2srv); err != nil {
		// ConfigureServer only returns errors when the http.Server has an
		// invalid TLS configuration, which our h2c plaintext server never
		// has. Treat it as a programmer error.
		panic(fmt.Errorf("http2.ConfigureServer: %w", err))
	}

	return srv
}

func ListenAndGracefullyShutdownGRPC(ctx context.Context, label string, srv *grpc.Server, lis net.Listener) error {
	gracefulStop := newGRPCGracefulStop(srv)

	gogrpc.SetNamedLameduckFunc("servercore.grpc."+label, func() {
		gracefulStop.start()
	})

	return listenAndGracefullyShutdown(ctx, label, func() error {
		return srv.Serve(lis)
	}, func() error {
		gracefulStop.wait(label, serverDrainTimeout())
		return nil
	})
}

type grpcGracefulStop struct {
	srv       *grpc.Server
	startOnce sync.Once
	done      chan struct{}
}

func newGRPCGracefulStop(srv *grpc.Server) *grpcGracefulStop {
	return &grpcGracefulStop{srv: srv, done: make(chan struct{})}
}

func (s *grpcGracefulStop) start() {
	// GracefulStop closes the listener and sends GOAWAY to active transports,
	// but blocks until in-flight RPCs finish. Run it in the background so other
	// lameduck and drain functions are not blocked.
	s.startOnce.Do(func() {
		go func() {
			s.srv.GracefulStop()
			close(s.done)
		}()
	})
}

func (s *grpcGracefulStop) wait(label string, timeout time.Duration) {
	s.start()
	if timeout <= 0 {
		<-s.done
		return
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-s.done:
	case <-timer.C:
		core.ZLog.Warn().Str("what", label).Dur("timeout", timeout).Msg("gRPC graceful drain timed out; forcing stop")
		s.srv.Stop()
		<-s.done
	}
}

func ListenAndGracefullyShutdownHTTP(ctx context.Context, label string, srv *http.Server, lis net.Listener) error {
	return listenAndGracefullyShutdown(ctx, label, func() error {
		return srv.Serve(lis)
	}, func() error {
		// We get here once ctx is already cancelled.
		// So continue shutting down in the background.
		timeout := serverDrainTimeout()
		if timeout <= 0 {
			return srv.Shutdown(context.Background())
		}

		drainCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		err := srv.Shutdown(drainCtx)
		if errors.Is(err, context.DeadlineExceeded) {
			core.ZLog.Warn().Str("what", label).Dur("timeout", timeout).Msg("HTTP graceful drain timed out; forcing close")
			return srv.Close()
		}
		return err
	})
}

// Starts listenSync(). Once ctx is canceled runs shutdownSync() and waits for it to finish.
func listenAndGracefullyShutdown(ctx context.Context, label string, listenSync func() error, shutdownSync func() error) error {
	eg, egCtx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		err := ignoreClosure(label, listenSync())
		if err != nil {
			core.ZLog.Error().Err(err).Str("what", label).Msg("serving failed")
		}
		return err
	})
	eg.Go(func() error {
		// When Shutdown is called, Serve, ListenAndServe, and ListenAndServeTLS
		// immediately return ErrServerClosed. Make sure the program doesn't exit
		// and waits instead for Shutdown to return.
		// (https://pkg.go.dev/net/http#Server.Shutdown)
		<-egCtx.Done()
		err := ignoreClosure(label, shutdownSync())
		if err != nil {
			core.ZLog.Error().Str("what", label).Err(err).Msg("failed to stop server")
		} else {
			core.ZLog.Info().Str("what", label).Msg("stopped server")
		}
		return err
	})
	return eg.Wait()
}

func ignoreClosure(what string, err error) error {
	if err == nil ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, http.ErrServerClosed) ||
		errors.Is(err, cmux.ErrServerClosed) ||
		errors.Is(err, cmux.ErrListenerClosed) {
		// normal closure
		return nil
	}
	return fmt.Errorf("%s: %w", what, err)
}
