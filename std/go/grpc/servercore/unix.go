// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package servercore

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// MakeUnixListener binds an owner-only socket in a trusted directory.
func MakeUnixListener(path string) func(context.Context) (net.Listener, error) {
	return func(ctx context.Context) (net.Listener, error) {
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("expected absolute Unix socket path, got %q", path)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}

		// Only reclaim sockets left behind by a crashed server.
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
			dialer := net.Dialer{Timeout: time.Second}
			conn, err := dialer.DialContext(ctx, "unix", path)
			if err == nil {
				conn.Close()
				return nil, fmt.Errorf("Unix socket %q is already in use", path)
			}
			if !errors.Is(err, syscall.ECONNREFUSED) {
				return nil, err
			}
			if err := os.Remove(path); err != nil {
				return nil, err
			}
		}

		lis, err := net.Listen("unix", path)
		if err != nil {
			return nil, err
		}
		if err := os.Chmod(path, 0600); err != nil {
			lis.Close()
			return nil, err
		}
		return lis, nil
	}
}
