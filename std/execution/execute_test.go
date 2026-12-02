// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package execution_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/wrapperspb"
	"namespacelabs.dev/foundation/schema"
	"namespacelabs.dev/foundation/std/execution"
	"namespacelabs.dev/foundation/std/execution/defs"
	"namespacelabs.dev/foundation/std/tasks"
)

func TestExecuteRepeatedSchedulingCategories(t *testing.T) {
	var received map[string]string
	execution.RegisterHandlerFunc(func(ctx context.Context, _ *schema.SerializedInvocation, value *wrapperspb.StringValue) (*execution.HandleResult, error) {
		return &execution.HandleResult{
			Outputs: []execution.Output{{InstanceID: "pg1", Message: value}},
		}, nil
	})
	execution.RegisterHandlerFunc(func(ctx context.Context, _ *schema.SerializedInvocation, name *wrapperspb.BytesValue) (*execution.HandleResult, error) {
		inputs, err := execution.Get(ctx, execution.InputsInjection)
		if err != nil {
			return nil, err
		}
		received[string(name.Value)] = inputs["pg1"].Message.(*wrapperspb.StringValue).Value
		return nil, nil
	})

	for _, tt := range []struct {
		name          string
		categories    []string
		after         []string
		producerAfter []string
		wantError     string
	}{
		{
			name:       "repeated membership",
			categories: []string{"cluster", "ready", "cluster"},
			after:      []string{"cluster", "ready"},
		},
		{
			name:       "repeated dependency",
			categories: []string{"cluster", "ready"},
			after:      []string{"cluster", "ready", "cluster"},
		},
		{
			name:          "cycle",
			categories:    []string{"cluster", "cluster"},
			after:         []string{"cluster"},
			producerAfter: []string{"cluster", "cluster"},
			wantError:     "ops dependencies are not solvable",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			received = map[string]string{}
			var program defs.DefList
			for _, name := range []string{"replica", "primary"} {
				program.AddExt(name, wrapperspb.Bytes([]byte(name)),
					defs.DependsOn(tt.after...), defs.Consumes("pg1"))
			}
			program.AddExt("cluster", wrapperspb.String("postgres://pg1:5432"),
				defs.Category(tt.categories...), defs.DependsOn(tt.producerAfter...))
			invocations, err := program.Serialize()
			if !assert.NoError(t, err) {
				return
			}

			ctx := tasks.WithSink(context.Background(), tasks.NullSink())
			err = execution.Execute(ctx, "test.execute", execution.NewPlan(invocations...), nil)
			if tt.wantError != "" {
				assert.ErrorContains(t, err, tt.wantError)
				assert.Empty(t, received)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, map[string]string{
				"primary": "postgres://pg1:5432",
				"replica": "postgres://pg1:5432",
			}, received)
		})
	}
}
