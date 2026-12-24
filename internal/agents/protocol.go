package agents

import (
	"context"
	"encoding/base64"
	"fmt"
	"iter"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// Protocol adapts the agent service to the official A2A server transport contract.
type Protocol struct{ Service *Service }

func (p *Protocol) GetTask(ctx context.Context, r *a2a.GetTaskRequest) (*a2a.Task, error) {
	if r == nil || r.Tenant != "" || (r.HistoryLength != nil && *r.HistoryLength < 0) {
		return nil, a2a.ErrInvalidParams
	}
	t, err := p.Service.Get(r.ID)
	if err != nil {
		return nil, err
	}
	return trimHistory(t, r.HistoryLength), nil
}
func (p *Protocol) ListTasks(ctx context.Context, r *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	if r == nil || r.Tenant != "" || r.PageSize < 0 || r.PageSize > 100 || (r.HistoryLength != nil && *r.HistoryLength < 0) {
		return nil, a2a.ErrInvalidParams
	}
	all, err := p.Service.All()
	if err != nil {
		return nil, err
	}
	tasks := []*a2a.Task{}
	for _, t := range all {
		if r.ContextID != "" && r.ContextID != t.ContextID {
			continue
		}
		if r.Status != "" && r.Status != t.Status.State {
			continue
		}
		if r.StatusTimestampAfter != nil && (t.Status.Timestamp == nil || !t.Status.Timestamp.After(*r.StatusTimestampAfter)) {
			continue
		}
		tasks = append(tasks, t)
	}
	total := len(tasks)
	offset := 0
	if r.PageToken != "" {
		b, e := base64.RawURLEncoding.DecodeString(r.PageToken)
		if e != nil {
			return nil, a2a.ErrInvalidParams
		}
		found := false
		for i, t := range tasks {
			if string(t.ID) == string(b) {
				offset = i + 1
				found = true
				break
			}
		}
		if !found {
			return nil, a2a.ErrInvalidParams
		}
	}
	size := r.PageSize
	if size == 0 {
		size = 50
	}
	end := offset + size
	if end > len(tasks) {
		end = len(tasks)
	}
	next := ""
	if end < len(tasks) {
		next = base64.RawURLEncoding.EncodeToString([]byte(tasks[end-1].ID))
	}
	tasks = tasks[offset:end]
	for _, t := range tasks {
		trimHistory(t, r.HistoryLength)
		if !r.IncludeArtifacts {
			t.Artifacts = nil
		}
	}
	return &a2a.ListTasksResponse{Tasks: tasks, TotalSize: total, PageSize: size, NextPageToken: next}, nil
}
func (p *Protocol) CancelTask(ctx context.Context, r *a2a.CancelTaskRequest) (*a2a.Task, error) {
	if r == nil || r.Tenant != "" {
		return nil, a2a.ErrInvalidParams
	}
	return p.Service.Cancel(ctx, r.ID)
}
func (p *Protocol) SendMessage(ctx context.Context, r *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	t, err := p.Service.Submit(r)
	if err != nil {
		return nil, err
	}
	if r.Config != nil && r.Config.ReturnImmediately {
		return trimHistory(t, r.Config.HistoryLength), nil
	}
	t, err = p.Service.Wait(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	if r.Config != nil {
		trimHistory(t, r.Config.HistoryLength)
	}
	return t, nil
}
func (p *Protocol) SendStreamingMessage(ctx context.Context, r *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		t, err := p.Service.Submit(r)
		if err != nil {
			yield(nil, err)
			return
		}
		p.stream(ctx, t.ID, false)(func(ev a2a.Event, err error) bool {
			if task, ok := ev.(*a2a.Task); ok && r.Config != nil {
				trimHistory(task, r.Config.HistoryLength)
			}
			return yield(ev, err)
		})
	}
}
func (p *Protocol) SubscribeToTask(ctx context.Context, r *a2a.SubscribeToTaskRequest) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if r == nil || r.Tenant != "" {
			yield(nil, a2a.ErrInvalidParams)
			return
		}
		p.stream(ctx, r.ID, true)(yield)
	}
}
func (p *Protocol) stream(ctx context.Context, id a2a.TaskID, subscribe bool) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		t, ch, detach, err := p.Service.Observe(id)
		if err != nil {
			yield(nil, err)
			return
		}
		defer detach()
		if subscribe && t.Status.State.Terminal() {
			yield(nil, a2a.ErrUnsupportedOperation)
			return
		}
		if !yield(t, nil) || Quiescent(t) {
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
			}
			t, err = p.Service.Get(id)
			if err != nil {
				yield(nil, err)
				return
			}
			for _, a := range t.Artifacts {
				if !yield(&a2a.TaskArtifactUpdateEvent{TaskID: t.ID, ContextID: t.ContextID, Artifact: a, LastChunk: t.Status.State.Terminal()}, nil) {
					return
				}
			}
			status := t.Status
			if progress := p.Service.latestProgress(t.ID); progress != nil && t.Status.State == a2a.TaskStateWorking {
				part := a2a.NewDataPart(progress)
				part.Metadata = map[string]any{progressURI: map[string]any{"type": "progress"}}
				status.Message = a2a.NewMessageForTask(a2a.MessageRoleAgent, t, part)
			}
			if !yield(&a2a.TaskStatusUpdateEvent{TaskID: t.ID, ContextID: t.ContextID, Status: status}, nil) || Quiescent(t) {
				return
			}
		}
	}
}
func (*Protocol) GetTaskPushConfig(context.Context, *a2a.GetTaskPushConfigRequest) (*a2a.PushConfig, error) {
	return nil, a2a.ErrPushNotificationNotSupported
}
func (*Protocol) ListTaskPushConfigs(context.Context, *a2a.ListTaskPushConfigRequest) (*a2a.ListTaskPushConfigResponse, error) {
	return nil, a2a.ErrPushNotificationNotSupported
}
func (*Protocol) CreateTaskPushConfig(context.Context, *a2a.PushConfig) (*a2a.PushConfig, error) {
	return nil, a2a.ErrPushNotificationNotSupported
}
func (*Protocol) DeleteTaskPushConfig(context.Context, *a2a.DeleteTaskPushConfigRequest) error {
	return a2a.ErrPushNotificationNotSupported
}
func (*Protocol) GetExtendedAgentCard(context.Context, *a2a.GetExtendedAgentCardRequest) (*a2a.AgentCard, error) {
	return nil, fmt.Errorf("no extended card is configured: %w", a2a.ErrUnsupportedOperation)
}
