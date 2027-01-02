// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package tasks

import (
	"context"
	"io"
	"slices"
	"sync"

	"google.golang.org/protobuf/proto"
	"namespacelabs.dev/foundation/std/tasks/idtypes"
	"namespacelabs.dev/foundation/std/tasks/protocol"
)

// Keeps track of which actions are running, and have run in the past.
type statefulState struct {
	parent      ActionSink
	keepHistory bool

	mu        sync.Mutex
	running   []trackedAction
	observers []Observer

	allTasks       []*protocol.Task
	protoIndex     map[ActionID]int
	allAttachments map[ActionID]*EventAttachments
}

type trackedAction struct {
	action *RunningAction
	// Completion mutates the live action outside the sink lock.
	snapshot       *protocol.Task
	parent, anchor ActionID
}

type Observer interface {
	OnStart(*RunningAction)
	OnUpdate(*RunningAction)
	OnDone(*RunningAction)
}

type StatefulSink struct{ state *statefulState }

var _ ActionSink = &statefulState{}

func NewStatefulSink(parent ActionSink, keepHistory bool) *StatefulSink {
	return &StatefulSink{&statefulState{
		parent:         parent,
		protoIndex:     map[ActionID]int{},
		allAttachments: map[ActionID]*EventAttachments{},
		keepHistory:    keepHistory,
	}}
}

func WithStatefulSink(ctx context.Context) (context.Context, *StatefulSink) {
	state := NewStatefulSink(SinkFrom(ctx), true)
	return WithSink(ctx, state.Sink()), state
}

func (s *StatefulSink) Sink() ActionSink { return s.state }

func (s *StatefulSink) HistoricReaderByName(id ActionID, name string) io.ReadCloser {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	if attachments, ok := s.state.allAttachments[id]; ok {
		return attachments.ReaderByName(name)
	}

	return nil
}

func (s *StatefulSink) History(max int, filter func(*protocol.Task) bool) []*protocol.Task {
	s.state.mu.Lock()
	tasks := slices.Clone(s.state.allTasks)
	s.state.mu.Unlock()

	// Filters may call Trace, and history entries can also be live trace snapshots.
	var filtered []*protocol.Task
	for _, task := range tasks {
		t := proto.CloneOf(task)
		if filter == nil || filter(t) {
			filtered = append(filtered, t)
		}
	}

	start := 0
	if len(filtered) > max {
		start = len(filtered) - max
	}

	history := filtered[start:]
	return history
}

// Recursively returns the action and all of its callers (leaf action first).
func (s *StatefulSink) Trace(id ActionID) (trace []*protocol.Task) {
	s.state.mu.Lock()

	next := s.state.runningAction(id)
	// A cycle in caller-supplied IDs must not hold the sink lock forever.
	for next != nil && len(trace) < len(s.state.running) {
		trace = append(trace, next.snapshot)
		if next.parent != "" {
			next = s.state.runningAction(next.parent)
		} else {
			next = s.state.waitingAction(ActionID(next.snapshot.Id))
		}
	}
	s.state.mu.Unlock()

	for i, task := range trace {
		trace[i] = proto.CloneOf(task)
		trace[i].Output = nil
	}
	return
}

func (s *StatefulSink) Observe(obs Observer) func() {
	s.state.mu.Lock()
	s.state.observers = append(s.state.observers, obs)
	s.state.mu.Unlock()

	return func() {
		s.state.mu.Lock()
		defer s.state.mu.Unlock()
		for k, was := range s.state.observers {
			if was == obs {
				s.state.observers = append(s.state.observers[0:k], s.state.observers[k+1:]...)
				return
			}
		}
	}
}

func (s *statefulState) runningAction(id ActionID) *trackedAction {
	for i := range s.running {
		if s.running[i].snapshot.Id == id.String() {
			return &s.running[i]
		}
	}
	return nil
}

func (s *statefulState) waitingAction(id ActionID) *trackedAction {
	for i := range s.running {
		if s.running[i].anchor == id {
			return &s.running[i]
		}
	}
	return nil
}

func (s *statefulState) addToRunning(ra *RunningAction) []Observer {
	p := ra.Proto()

	s.mu.Lock()
	if _, ok := s.protoIndex[ra.Data.ActionID]; ok {
		if running := s.runningAction(ra.ID()); running != nil {
			running.snapshot = p
		}
	} else {
		s.running = append(s.running, trackedAction{
			action: ra, snapshot: p, parent: ra.Data.ParentID, anchor: ra.Data.AnchorID,
		})

		if s.keepHistory {
			s.allAttachments[ra.Data.ActionID] = ra.attachments
			index := len(s.allTasks)
			s.allTasks = append(s.allTasks, p)
			s.protoIndex[ra.Data.ActionID] = index
		}
	}
	observers := s.observers
	s.mu.Unlock()

	return observers
}

func (s *statefulState) Waiting(ra *RunningAction) {
	if s.parent != nil {
		s.parent.Waiting(ra)
	}
	s.addToRunning(ra)
}

func (s *statefulState) Started(ra *RunningAction) {
	if s.parent != nil {
		s.parent.Started(ra)
	}

	observers := s.addToRunning(ra)
	for _, obs := range observers {
		obs.OnStart(ra)
	}
}

func (s *statefulState) removeFromRunning(ra *RunningAction) {
	p := ra.Proto()

	s.mu.Lock()
	observers := s.observers
	for k, running := range s.running {
		if running.snapshot.Id == ra.ID().String() {
			s.running = slices.Delete(s.running, k, k+1)
			break
		}
	}

	if index, ok := s.protoIndex[ra.Data.ActionID]; ok {
		s.allTasks[index] = p // Update with completed, etc.
	}

	s.mu.Unlock()

	for _, obs := range observers {
		obs.OnDone(ra)
	}
}

func (s *statefulState) Done(ra *RunningAction) {
	if s.parent != nil {
		s.parent.Done(ra)
	}
	s.removeFromRunning(ra)
}

func (s *statefulState) Instant(ev *EventData) {
	if s.parent != nil {
		s.parent.Instant(ev)
	}
}

func (s *statefulState) AttachmentsUpdated(actionID ActionID, data *ResultData) {
	if s.parent != nil {
		s.parent.AttachmentsUpdated(actionID, data)
	}

	s.mu.Lock()
	observers := s.observers
	var r *RunningAction
	if running := s.runningAction(actionID); running != nil {
		r = running.action
		p := r.Proto()
		if index, ok := s.protoIndex[actionID]; ok {
			s.allTasks[index] = p
		}
	}
	s.mu.Unlock()

	if r != nil {
		for _, obs := range observers {
			obs.OnUpdate(r)
		}
	}
}

func (s *statefulState) Output(name, contentType string, outputType idtypes.CatOutputType) io.Writer {
	return nil
}

func (s *statefulState) Unwrap() ActionSink {
	return s.parent
}
