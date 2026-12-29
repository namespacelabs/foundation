// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package server

import (
	"context"
	"encoding/json"
	"flag"
	"net"
	"time"

	"google.golang.org/grpc/codes"
	"namespacelabs.dev/foundation/framework/rpcerrors"
	"namespacelabs.dev/foundation/framework/runtime"
	"namespacelabs.dev/foundation/std/go/core"
	"namespacelabs.dev/foundation/std/go/grpc/servercore"
)

var (
	listenHostname   = flag.String("listen_hostname", "localhost", "Hostname to listen on.")
	port             = flag.Int("grpcserver_port", 0, "Port to listen on.")
	unixSocket       = flag.String("grpcserver_unix_socket", "", "Absolute socket path replacing both default gRPC TCP listeners. Use a private directory.")
	plaintextPort    = flag.Int("grpcserver_plaintext_port", 0, "Port to listen for plaintext gRPC on.")
	httpPort         = flag.Int("grpcserver_http_port", 0, "Port to listen HTTP on.")
	internalHTTPPort = flag.Int("grpcserver_internal_http_port", 0, "Port to listen for internal HTTP health and metrics on.")
	httpOptions      = flag.String("grpc_http_options", "{}", "Options to pass to the HTTP server.")
)

const drainTimeout = 30 * time.Second

func ListenPort() int     { return *port }
func UnixSocket() string  { return *unixSocket }
func HTTPListenPort() int { return *httpPort }

func InitializationDone() {
	core.InitializationDone()
}

type Server = servercore.Server
type Registrar = servercore.Registrar
type RunOpts = servercore.RunOpts

func Listen(ctx context.Context, registerServices func(Server)) error {
	return servercore.Listen(ctx, makeListenerOpts(), registerServices)
}

func Run(ctx context.Context, opts RunOpts) {
	servercore.Run(ctx, opts, makeListenerOpts())
}

func makeListenerOpts() servercore.ListenOpts {
	opts := servercore.ListenOpts{
		UnixSocket:     *unixSocket,
		CreateListener: servercore.MakeTCPListener(*listenHostname, *port),
		CreateNamedListener: func(ctx context.Context, name string) (net.Listener, error) {
			rt, err := runtime.LoadRuntimeConfig()
			if err != nil {
				return nil, err
			}

			for _, port := range rt.ListenerConfiguration {
				if port.Name == name {
					return servercore.MakeTCPListener(*listenHostname, int(port.ContainerPort))(ctx)
				}
			}

			return nil, rpcerrors.Errorf(codes.InvalidArgument, "no such server port %q", name)
		},
	}

	if *plaintextPort != 0 {
		opts.CreatePlaintextListener = servercore.MakeTCPListener(*listenHostname, *plaintextPort)
	}

	if *httpPort != 0 {
		opts.CreateHttpListener = func(ctx context.Context) (net.Listener, servercore.HTTPOptions, error) {
			var parsed servercore.HTTPOptions
			if err := json.Unmarshal([]byte(*httpOptions), &parsed); err != nil {
				return nil, servercore.HTTPOptions{}, rpcerrors.Errorf(codes.Internal, "failed to parse http options: %w", err)
			}

			lst, err := servercore.MakeTCPListener(*listenHostname, *httpPort)(ctx)
			return lst, parsed, err
		}
	}

	if *internalHTTPPort != 0 {
		opts.CreateInternalHTTPListener = servercore.MakeTCPListener(*listenHostname, *internalHTTPPort)
	}

	return opts
}
