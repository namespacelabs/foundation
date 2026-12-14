// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package public

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"namespacelabs.dev/integrations/api"
)

func SetGrpcBearer(ctx context.Context, bearer string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", fmt.Sprintf("Bearer %s", bearer))
}

func WithBearerPerRPC(bearer string) grpc.DialOption {
	return grpc.WithPerRPCCredentials(staticToken{bearer})
}

func WithTokenSourcePerRPC(src api.TokenSource) grpc.DialOption {
	return grpc.WithPerRPCCredentials(tokenSourceCreds{src: src})
}

type staticToken struct {
	token string
}

func (t staticToken) GetRequestMetadata(ctx context.Context, uri ...string) (map[string]string, error) {
	return map[string]string{
		"authorization": "Bearer " + t.token,
	}, nil
}

func (staticToken) RequireTransportSecurity() bool {
	return true
}

type tokenSourceCreds struct {
	src api.TokenSource
}

func (t tokenSourceCreds) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	method := ""
	if ri, ok := credentials.RequestInfoFromContext(ctx); ok {
		method = ri.Method
	}

	hdrs, err := api.AuthenticateRequest(ctx, t.src, 5*time.Minute, false, api.RequestAuthBinding{
		Method: "GRPC",
		Target: method,
	})
	if err != nil {
		return nil, err
	}

	md := map[string]string{
		"authorization": hdrs.Authorization,
	}
	if hdrs.DPoP != "" {
		md["dpop"] = hdrs.DPoP
	}

	return md, nil
}

func (tokenSourceCreds) RequireTransportSecurity() bool {
	return true
}
