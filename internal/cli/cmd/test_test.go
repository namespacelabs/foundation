// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cmd

import (
	"context"
	"testing"
	"testing/synctest"

	"gotest.tools/assert"
	"namespacelabs.dev/foundation/std/tasks"
)

func TestParallelTestsQueueBazelBuilds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := prepareContext(tasks.WithSink(t.Context(), tasks.NullSink()), false, 2)
		builds := make(chan struct{}, 2)
		tests := make(chan struct{}, 2)
		release := make(chan struct{})
		run := func(action string, started chan struct{}) {
			err := tasks.Action(action).Run(ctx, func(context.Context) error {
				started <- struct{}{}
				<-release
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}
		for range 2 {
			go run("bazel.build", builds)
			go run("test.run", tests)
		}
		synctest.Wait()
		active := len(builds)
		parallel := len(tests)
		close(release)
		synctest.Wait()
		assert.Equal(t, active, 1)
		assert.Equal(t, parallel, 2)
		assert.Equal(t, len(builds), 2)
	})
}
