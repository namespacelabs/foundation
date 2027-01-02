// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package compute

import (
	"context"
	"io"
	"math"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"namespacelabs.dev/foundation/schema"
	"namespacelabs.dev/foundation/std/tasks"
	"namespacelabs.dev/foundation/std/tasks/simplelog"
)

func TestSharedStickyDependency(t *testing.T) {
	ctx, sink := tasks.WithStatefulSink(t.Context())
	inner := Inline(tasks.Action("inner"), func(context.Context) (int, error) { return 42, nil })
	shared := Sticky(tasks.Action("sticky"), inner)
	err := Do(ctx, func(ctx context.Context) error {
		_, err := GetValue(ctx, Collect(tasks.Action("collect"), shared, shared))
		return err
	})
	assert.NoError(t, err)
	var names []string
	for _, task := range sink.History(math.MaxInt, nil) {
		if task.Name == "sticky" || task.Name == "inner" {
			names = append(names, task.Name)
		}
	}
	assert.ElementsMatch(t, []string{"sticky", "sticky", "inner"}, names)
}

func TestSharedEventUsesPromiseIDs(t *testing.T) {
	ctx, sink := tasks.WithStatefulSink(t.Context())
	event := tasks.Action("shared").ID("configured")
	left := Inline(event, func(context.Context) (int, error) { return 1, nil })
	right := Inline(event, func(context.Context) (int, error) { return 2, nil })
	var ids []string
	err := Do(ctx, func(ctx context.Context) error {
		results, err := GetValue(ctx, Collect(tasks.Action("collect"), left, right))
		for _, result := range results {
			ids = append(ids, result.ActionID.String())
		}
		return err
	})
	assert.NoError(t, err)
	var recorded []string
	for _, task := range sink.History(math.MaxInt, nil) {
		if task.Name == "shared" {
			recorded = append(recorded, task.Id)
		}
	}
	assert.Len(t, recorded, 2)
	assert.ElementsMatch(t, ids, recorded)
	_, next := event.Start(ctx, nil)
	assert.Equal(t, tasks.ActionID("configured"), next.ID())
	assert.NoError(t, next.Done(nil))
}

func TestDoRemovesTemporaryArtifactStore(t *testing.T) {
	ctx := tasks.WithSink(context.Background(), simplelog.NewSink(io.Discard, 0))
	var path string
	if err := Do(ctx, func(ctx context.Context) error {
		store := ArtifactStore(ctx)
		digest := schema.Digest{Algorithm: "sha256", Hex: "artifact"}
		if err := store.WriteBytes(ctx, digest, []byte("contents")); err != nil {
			return err
		}
		blob, err := store.Blob(digest)
		if err != nil {
			return err
		}
		path = blob.(*os.File).Name()
		blob.Close()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temporary artifact remained: %v", err)
	}
}
