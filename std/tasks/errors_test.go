// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package tasks

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"namespacelabs.dev/foundation/framework/rpcerrors/multierr"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/schema/tasks"
)

func TestErrorTraceDuringParentCompletion(t *testing.T) {
	ctx, sink := WithStatefulSink(t.Context())
	_, parent := Action("parent").Start(ctx, nil)
	_, child := Action("child").Parent(parent.ID()).Start(ctx, nil)
	_, waiter := Action("waiter").Anchor(parent.ID()).Start(ctx, nil)
	defer waiter.Done(nil)

	var names []string
	for _, task := range sink.Trace(child.ID()) {
		names = append(names, task.Name)
	}
	assert.Equal(t, []string{"child", "parent", "waiter"}, names)

	var wg sync.WaitGroup
	wg.Go(func() { assert.NoError(t, parent.Done(nil)) })
	err := child.Done(errors.New("failed"))
	wg.Wait()
	var actionErr *fnerrors.ActionError
	if assert.ErrorAs(t, err, &actionErr) {
		var trace []string
		for _, task := range actionErr.Trace() {
			trace = append(trace, task.Name)
		}
		// The parent may have finished before the child captured its trace.
		assert.Contains(t, [][]string{{"child"}, {"child", "parent", "waiter"}}, trace)
	}
}

func TestMultipleError(t *testing.T) {
	ctx := WithSink(context.Background(), nullSink{})
	_, af := Action("foobar").Start(ctx, nil)
	_ = af.Done(multierr.New(errors.New("foobar0"), errors.New("foobar1")))

	stored := MakeStoreProto(&af.Data, nil)

	var messages []string
	var actionIDs []string
	for _, detail := range stored.ErrorDetails {
		actionID := &tasks.ErrorDetail_ActionID{}
		multi := &tasks.ErrorDetail_OriginalErrors{}
		if detail.MessageIs(multi) {
			if err := detail.UnmarshalTo(multi); err != nil {
				t.Fatal(err)
			}

			for _, e := range multi.Status {
				messages = append(messages, e.Message)
			}
		} else if detail.MessageIs(actionID) {
			if err := detail.UnmarshalTo(actionID); err != nil {
				t.Error(err)
			} else {
				actionIDs = append(actionIDs, actionID.ActionId)
			}
		} else {
			t.Errorf("unexpected detail: %v", detail.TypeUrl)
		}
	}

	if d := cmp.Diff([]string{
		"foobar0",
		"foobar1",
	}, messages); d != "" {
		t.Errorf("mismatch (-want +got):\n%s", d)
	}

	if d := cmp.Diff([]string{
		af.ID().String(),
	}, actionIDs); d != "" {
		t.Errorf("mismatch (-want +got):\n%s", d)
	}

}
