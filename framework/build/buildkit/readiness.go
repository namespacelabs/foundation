// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package buildkit

import (
	"context"
	"errors"
	"time"

	buildkit "github.com/moby/buildkit/client"
	"github.com/rs/zerolog"
	"namespacelabs.dev/foundation/internal/fnerrors"
)

const retryDelay = 200 * time.Millisecond

func WaitReadiness(ctx context.Context, maxWait time.Duration, connect func(ctx context.Context) (*buildkit.Client, error)) error {
	ctx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()

	var lastErr error
	for ctx.Err() == nil {
		probeCtx, cancelProbe := context.WithTimeout(ctx, 10*time.Second)
		c, err := connect(probeCtx)
		if err != nil {
			cancelProbe()
			if ctx.Err() != nil {
				lastErr = err
				break
			}
			return err
		}

		_, lastErr = c.ListWorkers(probeCtx)
		cancelProbe()
		if err := c.Close(); err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("failed to close buildkit readiness client")
		}
		if lastErr == nil {
			return nil
		}

		select {
		case <-ctx.Done():
		case <-time.After(retryDelay):
		}
	}

	return fnerrors.Newf("buildkit never became ready, last error: %w", errors.Join(ctx.Err(), lastErr))
}
