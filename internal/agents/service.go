// Package agents owns native agent execution, independent of HTTP connections.
package agents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
	"github.com/cuebo/cuebo-server/internal/agents/store"
	"github.com/cuebo/cuebo-server/internal/apptools"
)

type Service struct {
	id        string
	appTools  *apptools.Broker
	workspace string
	backend   backend.Backend
	store     *store.Store
	ctx       context.Context
	mu        sync.Mutex
	contextMu sync.Mutex
	runs      map[a2a.TaskID]*run
	watchers  map[a2a.TaskID]map[chan struct{}]struct{}
	closed    bool
}

type run struct {
	id        a2a.TaskID
	contextID string
	task      *a2a.Task
	cancel    context.CancelFunc
	done      chan struct{}
	answer    chan string
	question  *backend.Question
	canceling bool
	progress  *backend.Progress
}

func New(ctx context.Context, id string, b backend.Backend, db *store.Store) (*Service, error) {
	if err := db.MarkInterrupted(id); err != nil {
		return nil, err
	}
	return &Service{id: id, backend: b, store: db, ctx: ctx, runs: map[a2a.TaskID]*run{}, watchers: map[a2a.TaskID]map[chan struct{}]struct{}{}}, nil
}

// Submit durably accepts input; request cancellation only detaches its observer.
func (s *Service) Submit(req *a2a.SendMessageRequest) (*a2a.Task, error) {
	if req == nil {
		return nil, a2a.ErrInvalidParams
	}
	if req.Tenant != "" {
		return nil, a2a.ErrUnsupportedOperation
	}
	if req.Config != nil {
		if req.Config.HistoryLength != nil && *req.Config.HistoryLength < 0 {
			return nil, a2a.ErrInvalidParams
		}
		if req.Config.PushConfig != nil {
			return nil, a2a.ErrPushNotificationNotSupported
		}
		if len(req.Config.AcceptedOutputModes) > 0 {
			ok := false
			for _, m := range req.Config.AcceptedOutputModes {
				if m == "text/plain" || m == "text/*" || m == "*/*" {
					ok = true
				}
			}
			if !ok {
				return nil, a2a.ErrUnsupportedContentType
			}
		}
	}
	text, files, err := messageInput(req.Message)
	if err != nil {
		return nil, err
	}
	model, err := messageModel(req.Message)
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(req.Message)
	h := sha256.Sum256(b)
	hash := hex.EncodeToString(h[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, fmt.Errorf("service is shutting down: %w", a2a.ErrServerError)
	}
	if err := s.validateContext(req.Message); err != nil {
		return nil, err
	}
	old, err := s.store.Duplicate(s.id, req.Message.ID, hash)
	if err != nil || old != nil {
		return old, err
	}
	if req.Message.TaskID != "" {
		if len(files) > 0 {
			return nil, fmt.Errorf("attachments cannot answer a pending approval: %w", a2a.ErrUnsupportedContentType)
		}
		r := s.runs[req.Message.TaskID]
		if r == nil || r.question == nil || r.canceling || r.task.Status.State != a2a.TaskStateInputRequired {
			return nil, fmt.Errorf("task is not awaiting input: %w", a2a.ErrInvalidParams)
		}
		if req.Message.ContextID != "" && req.Message.ContextID != r.task.ContextID {
			return nil, a2a.ErrInvalidParams
		}
		if r.question.Approval && text != "approve" && text != "approve-session" && text != "deny" {
			return nil, fmt.Errorf("reply approve, approve-session, or deny: %w", a2a.ErrInvalidParams)
		}
		if r.question.Schema != nil {
			var answer map[string]any
			if json.Unmarshal([]byte(text), &answer) != nil || answer == nil {
				return nil, fmt.Errorf("reply with a JSON object: %w", a2a.ErrInvalidParams)
			}
			for _, part := range req.Message.Parts {
				if meta, ok := part.Metadata[structuredInputURI].(map[string]any); ok && meta["id"] != nil && meta["id"] != r.question.InputID {
					return nil, fmt.Errorf("reply is for a different form: %w", a2a.ErrInvalidParams)
				}
			}
		}
		t := clone(r.task)
		t.History = append(t.History, req.Message)
		t.Status = a2a.NewStatusUpdateEvent(t, a2a.TaskStateWorking, nil).Status
		if err = s.store.Accept(s.id, req.Message.ID, hash, t); err != nil {
			return nil, err
		}
		r.task = t
		r.question = nil
		r.answer <- text
		s.notifyLocked(t.ID)
		return clone(t), nil
	}
	contextID := req.Message.ContextID
	if contextID == "" {
		contextID = a2a.NewContextID()
	}
	if len(s.runs) >= 8 {
		return nil, fmt.Errorf("agent concurrency limit reached: %w", a2a.ErrServerError)
	}
	for _, r := range s.runs {
		if r.task.ContextID == contextID {
			return nil, fmt.Errorf("context already has an active task: %w", a2a.ErrInvalidParams)
		}
	}
	session, err := s.store.Session(s.id, contextID)
	if err != nil {
		return nil, err
	}
	var forkFrom, revision string
	if raw, ok := req.Message.Metadata[sessionsURI]; ok && session == "" {
		meta, _ := raw.(map[string]any)
		forkFrom, _ = meta["forkFrom"].(string)
		revision, _ = meta["revision"].(string)
		if !backend.ValidSessionID(forkFrom) || len(revision) != 64 {
			return nil, a2a.ErrInvalidParams
		}
	}
	var appSession, appInstruction string
	if meta, ok := req.Message.Metadata[apptools.Extension].(map[string]any); ok {
		appSession, _ = meta["sessionId"].(string)
		appInstruction, _ = meta["instruction"].(string)
		if appSession == "" || s.appTools == nil {
			return nil, a2a.ErrInvalidParams
		}
		if err := s.appTools.Bind(appSession, s.id+":"+contextID); err != nil {
			return nil, fmt.Errorf("%s: %w", err, a2a.ErrInvalidParams)
		}
	}
	t := &a2a.Task{ID: a2a.NewTaskID(), ContextID: contextID, History: []*a2a.Message{req.Message}, Artifacts: []*a2a.Artifact{}}
	t.Status = a2a.NewStatusUpdateEvent(t, a2a.TaskStateSubmitted, nil).Status
	if err = s.store.Accept(s.id, req.Message.ID, hash, t); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	r := &run{id: t.ID, contextID: t.ContextID, task: t, cancel: cancel, done: make(chan struct{}), answer: make(chan string, 1)}
	s.runs[t.ID] = r
	go s.execute(ctx, r, backend.Request{SessionID: session, ForkFrom: forkFrom, Revision: revision, MessageID: req.Message.ID, Text: text, Model: model, AppTools: s.appTools, AppToolSession: appSession, Instruction: appInstruction}, files)
	return clone(t), nil
}

func clone(t *a2a.Task) *a2a.Task {
	b, _ := json.Marshal(t)
	var v a2a.Task
	_ = json.Unmarshal(b, &v)
	return &v
}
func (s *Service) notifyLocked(id a2a.TaskID) {
	for ch := range s.watchers[id] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *Service) mutate(r *run, f func(*a2a.Task) a2a.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := clone(r.task)
	ev := f(t)
	if ev == nil {
		return nil
	}
	if err := s.store.Save(s.id, t, ev); err != nil {
		return err
	}
	r.task = t
	s.notifyLocked(t.ID)
	return nil
}

func (s *Service) execute(ctx context.Context, r *run, req backend.Request, files []inputFile) {
	defer func() {
		r.cancel()
		s.mu.Lock()
		delete(s.runs, r.id)
		close(r.done)
		s.notifyLocked(r.id)
		s.mu.Unlock()
	}()
	sink := &sink{s, r}
	err := s.prepareFiles(r.id, &req, files)
	if err == nil {
		err = sink.Status("Running")
	}
	if err == nil {
		if req.ForkFrom != "" {
			if provider, ok := s.backend.(backend.SessionProvider); ok {
				check, cancel := context.WithTimeout(ctx, 45*time.Second)
				transcript, e := provider.Transcript(check, req.ForkFrom)
				cancel()
				if e != nil || transcript.Revision != req.Revision {
					err = errors.New("远程原会话已变化或无法读取，请重新同步后再继续")
				}
			} else {
				err = errors.New("remote session import unavailable")
			}
		}
		if err == nil {
			err = s.backend.Run(ctx, req, sink)
		}
	}
	if err == nil {
		err = s.collectFiles(r, req.OutputDir)
	}
	state := a2a.TaskStateCompleted
	var msg *a2a.Message
	if err != nil {
		state = a2a.TaskStateFailed
		if errors.Is(err, context.Canceled) {
			state = a2a.TaskStateCanceled
		}
		msg = a2a.NewMessageForTask(a2a.MessageRoleAgent, a2a.TaskInfo{TaskID: r.id, ContextID: r.contextID}, a2a.NewTextPart(err.Error()))
	}
	if saveErr := s.mutate(r, func(t *a2a.Task) a2a.Event {
		ev := a2a.NewStatusUpdateEvent(t, state, msg)
		t.Status = ev.Status
		if state == a2a.TaskStateCompleted {
			for _, a := range t.Artifacts {
				t.History = append(t.History, a2a.NewMessageForTask(a2a.MessageRoleAgent, t, a.Parts...))
			}
		}
		return ev
	}); saveErr != nil {
		slog.Error("persist task completion", "task", r.id, "error", saveErr)
	}
}

type sink struct {
	s *Service
	r *run
}

func (w *sink) Session(id string) error { return w.s.store.SaveSession(w.s.id, w.r.contextID, id) }
func (w *sink) ReplaceText(text string) error {
	return w.s.mutate(w.r, func(t *a2a.Task) a2a.Event {
		t.Artifacts = []*a2a.Artifact{{ID: "answer", Name: "Agent response", Parts: []*a2a.Part{a2a.NewTextPart(text)}}}
		return &a2a.TaskArtifactUpdateEvent{TaskID: t.ID, ContextID: t.ContextID, Artifact: t.Artifacts[0]}
	})
}
func (w *sink) Text(delta string) error {
	if delta == "" {
		return nil
	}
	return w.s.mutate(w.r, func(t *a2a.Task) a2a.Event {
		appendText := len(t.Artifacts) > 0
		if len(t.Artifacts) == 0 {
			t.Artifacts = []*a2a.Artifact{{ID: "answer", Name: "Agent response", Parts: []*a2a.Part{a2a.NewTextPart(delta)}}}
		} else {
			old := t.Artifacts[0].Parts[0].Text()
			t.Artifacts[0].Parts = []*a2a.Part{a2a.NewTextPart(old + delta)}
		}
		return &a2a.TaskArtifactUpdateEvent{TaskID: t.ID, ContextID: t.ContextID, Artifact: &a2a.Artifact{ID: "answer", Name: "Agent response", Parts: []*a2a.Part{a2a.NewTextPart(delta)}}, Append: appendText}
	})
}
func (w *sink) Status(text string) error {
	return w.s.mutate(w.r, func(t *a2a.Task) a2a.Event {
		if w.r.question != nil || t.Status.State.Terminal() {
			return nil
		}
		ev := a2a.NewStatusUpdateEvent(t, a2a.TaskStateWorking, a2a.NewMessageForTask(a2a.MessageRoleAgent, t, a2a.NewTextPart(text)))
		t.Status = ev.Status
		return ev
	})
}
func (w *sink) Ask(ctx context.Context, q backend.Question) (string, error) {
	w.s.mu.Lock()
	if err := ctx.Err(); err != nil {
		w.s.mu.Unlock()
		return "", err
	}
	if w.r.canceling || w.r.task.Status.State.Terminal() {
		w.s.mu.Unlock()
		return "", fmt.Errorf("task is no longer accepting questions")
	}
	if w.r.question != nil {
		w.s.mu.Unlock()
		return "", fmt.Errorf("another input request is pending")
	}
	t := clone(w.r.task)
	prompt := q.Prompt
	if q.Approval {
		prompt += "\nReply approve, approve-session, or deny."
	}
	parts := []*a2a.Part{a2a.NewTextPart(prompt)}
	if q.AuthorizationURL != "" {
		parts = append(parts, a2a.NewDataPart(map[string]any{"authorization_url": q.AuthorizationURL}))
	}
	if q.Schema != nil {
		part := a2a.NewDataPart(q.Schema)
		part.MediaType = "application/json"
		part.Metadata = map[string]any{structuredInputURI: map[string]any{"type": "input_schema", "id": q.InputID}}
		parts = append(parts, part)
	}
	ev := a2a.NewStatusUpdateEvent(t, a2a.TaskStateInputRequired, a2a.NewMessageForTask(a2a.MessageRoleAgent, t, parts...))
	t.Status = ev.Status
	if err := w.s.store.Save(w.s.id, t, ev); err != nil {
		w.s.mu.Unlock()
		return "", err
	}
	w.r.task = t
	w.r.question = &q
	w.s.notifyLocked(t.ID)
	w.s.mu.Unlock()
	select {
	case a := <-w.r.answer:
		return a, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (s *Service) Get(id a2a.TaskID) (*a2a.Task, error) { return s.store.Get(s.id, id) }
func (s *Service) All() ([]*a2a.Task, error)            { return s.store.All(s.id) }

func (s *Service) Cancel(ctx context.Context, id a2a.TaskID) (*a2a.Task, error) {
	s.mu.Lock()
	r := s.runs[id]
	if r == nil {
		s.mu.Unlock()
		t, err := s.Get(id)
		if err != nil {
			return nil, err
		}
		if t.Status.State == a2a.TaskStateCanceled {
			return t, nil
		}
		return nil, a2a.ErrTaskNotCancelable
	}
	r.canceling = true
	r.cancel()
	s.mu.Unlock()
	select {
	case <-r.done:
		return s.Get(id)
	case <-ctx.Done():
		return nil, fmt.Errorf("native cancellation is not confirmed: %w", ctx.Err())
	}
}

// Observe registers before reading the snapshot, closing the snapshot/live race.
func (s *Service) Observe(id a2a.TaskID) (*a2a.Task, <-chan struct{}, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.Get(id)
	if err != nil {
		return nil, nil, nil, err
	}
	ch := make(chan struct{}, 1)
	if s.watchers[id] == nil {
		s.watchers[id] = map[chan struct{}]struct{}{}
	}
	s.watchers[id][ch] = struct{}{}
	detach := func() {
		s.mu.Lock()
		delete(s.watchers[id], ch)
		if len(s.watchers[id]) == 0 {
			delete(s.watchers, id)
		}
		s.mu.Unlock()
	}
	return t, ch, detach, nil
}

func (s *Service) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	var done []chan struct{}
	for _, r := range s.runs {
		r.canceling = true
		r.cancel()
		done = append(done, r.done)
	}
	s.mu.Unlock()
	for _, d := range done {
		select {
		case <-d:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.backend.Close()
}

// Quiescent means a send/stream can return while a native approval remains pending.
func Quiescent(t *a2a.Task) bool {
	return t.Status.State.Terminal() || t.Status.State == a2a.TaskStateInputRequired || t.Status.State == a2a.TaskStateAuthRequired
}

func trimHistory(t *a2a.Task, n *int) *a2a.Task {
	if n != nil && *n >= 0 && *n < len(t.History) {
		t.History = t.History[len(t.History)-*n:]
	}
	return t
}

func (s *Service) Wait(ctx context.Context, id a2a.TaskID) (*a2a.Task, error) {
	t, ch, detach, err := s.Observe(id)
	if err != nil {
		return nil, err
	}
	defer detach()
	for !Quiescent(t) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ch:
		}
		t, err = s.Get(id)
		if err != nil {
			return nil, err
		}
	}
	return t, nil
}
