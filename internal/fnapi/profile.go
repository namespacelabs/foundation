// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package fnapi

import (
	"context"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	"namespacelabs.dev/integrations/api"
	"namespacelabs.dev/integrations/proto/namespace/cloud/github/v1beta/githubv1betaconnect"
)

type namespaceHeadersInterceptor struct{}

func setRPCRequestAuth(ctx context.Context, header http.Header, procedure string, src api.TokenSource, minDuration time.Duration) error {
	if !strings.HasPrefix(procedure, "/") {
		procedure = "/" + procedure
	}
	// ConnectRPC endpoints verify DPoP through gRPC-style procedure bindings ("GRPC" + "/service/Method").
	hdrs, err := api.AuthenticateRequest(ctx, src, minDuration, false, api.RequestAuthBinding{
		Method: "GRPC",
		Target: procedure,
	})
	if err != nil {
		return err
	}
	hdrs.ApplyToHTTPHeader(header)
	return nil
}

type rpcAuthRoundTripper struct {
	src         api.TokenSource
	minDuration time.Duration
	base        http.RoundTripper
}

func (rt rpcAuthRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	if err := setRPCRequestAuth(req.Context(), cloned.Header, req.URL.Path, rt.src, rt.minDuration); err != nil {
		return nil, err
	}
	return rt.base.RoundTrip(cloned)
}

func newAuthenticatedHTTPClient(tokenSource api.TokenSource) *http.Client {
	return &http.Client{
		Transport: rpcAuthRoundTripper{
			src:         tokenSource,
			minDuration: 15 * time.Minute,
			base:        http.DefaultTransport,
		},
	}
}

func newNamespaceHeadersInterceptor() connect.Interceptor {
	return namespaceHeadersInterceptor{}
}

func (namespaceHeadersInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		AddNamespaceHeaders(req.Header())
		return next(ctx, req)
	}
}

func (namespaceHeadersInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		AddNamespaceHeaders(conn.RequestHeader())
		return conn
	}
}

func (namespaceHeadersInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

func NewProfileServiceClient(ctx context.Context) (githubv1betaconnect.ProfileServiceClient, error) {
	tok, err := FetchToken(ctx)
	if err != nil {
		return nil, err
	}

	client := githubv1betaconnect.NewProfileServiceClient(
		newAuthenticatedHTTPClient(tok),
		GlobalEndpoint(),
		connect.WithInterceptors(newNamespaceHeadersInterceptor()),
	)

	return client, nil
}

func NewJobsServiceClient(ctx context.Context) (githubv1betaconnect.JobsServiceClient, error) {
	tok, err := FetchToken(ctx)
	if err != nil {
		return nil, err
	}

	client := githubv1betaconnect.NewJobsServiceClient(
		newAuthenticatedHTTPClient(tok),
		GlobalEndpoint(),
		connect.WithInterceptors(newNamespaceHeadersInterceptor()),
	)

	return client, nil
}

func NewImageServiceClient(ctx context.Context) (githubv1betaconnect.ImageServiceClient, error) {
	tok, err := FetchToken(ctx)
	if err != nil {
		return nil, err
	}

	client := githubv1betaconnect.NewImageServiceClient(
		newAuthenticatedHTTPClient(tok),
		GlobalEndpoint(),
		connect.WithInterceptors(newNamespaceHeadersInterceptor()),
	)

	return client, nil
}
