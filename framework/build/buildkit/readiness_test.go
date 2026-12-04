// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package buildkit_test

import (
	"context"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"namespacelabs.dev/foundation/framework/build/buildkit"
)

func TestWaitReadinessContext(t *testing.T) {
	for _, name := range []string{"readiness deadline", "connection deadline", "parent deadline", "parent cancellation"} {
		t.Run(name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if !assert.NoError(t, err) {
				return
			}
			started := make(chan struct{})
			disconnected := make(chan struct{})
			go func() {
				defer close(disconnected)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				go func() {
					<-t.Context().Done()
					conn.Close()
				}()
				var preface [24]byte
				if _, err := io.ReadFull(conn, preface[:]); err == nil {
					close(started)
				}
				_, _ = io.Copy(io.Discard, conn)
			}()
			t.Cleanup(func() {
				listener.Close()
				<-disconnected
			})

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			budget := 100 * time.Millisecond
			wantErr := context.DeadlineExceeded
			switch name {
			case "parent deadline":
				ctx, cancel = context.WithTimeout(ctx, budget)
				defer cancel()
				budget = time.Second
			case "parent cancellation":
				budget = time.Second
				wantErr = context.Canceled
				go func() {
					select {
					case <-started:
						cancel()
					case <-ctx.Done():
					}
				}()
			}

			before := time.Now()
			err = buildkit.WaitReadiness(ctx, budget, func(ctx context.Context) (*client.Client, error) {
				opts := []client.ClientOpt{}
				if name == "connection deadline" {
					opts = append(opts, client.WithGRPCDialOption(grpc.WithBlock()))
				}
				c, err := client.New(ctx, "tcp://"+listener.Addr().String(), opts...)
				if err == nil {
					t.Cleanup(func() { c.Close() })
				}
				return c, err
			})
			elapsed := time.Since(before)
			assert.ErrorIs(t, err, wantErr)
			assert.Less(t, elapsed, 750*time.Millisecond)
			select {
			case <-disconnected:
			case <-time.After(time.Second):
				t.Error("readiness probe left its connection open")
			}
		})
	}
}

func TestWaitReadinessRetryContext(t *testing.T) {
	for _, name := range []string{"deadline", "cancellation"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				listener := bufconn.Listen(1024 * 1024)
				server := grpc.NewServer()
				t.Cleanup(server.Stop)
				go server.Serve(listener)

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				wantErr := context.Canceled
				if name == "deadline" {
					ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
					defer cancel()
					wantErr = context.DeadlineExceeded
				} else {
					time.AfterFunc(100*time.Millisecond, cancel)
				}

				before := time.Now()
				err := buildkit.WaitReadiness(ctx, time.Second, func(ctx context.Context) (*client.Client, error) {
					c, err := client.New(ctx, "tcp://buildkit", client.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
						return listener.DialContext(ctx)
					}))
					if err == nil {
						t.Cleanup(func() { c.Close() })
					}
					return c, err
				})
				assert.ErrorIs(t, err, wantErr)
				assert.Equal(t, codes.Unimplemented, status.Code(err))
				assert.Equal(t, 100*time.Millisecond, time.Since(before))
			})
		})
	}
}
