package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/cuebo/cuebo-server/internal/agents/store"
	"net/http"
)

const contextExtension = "https://cuebo.app/extensions/context/v1"

type contextRequest struct {
	Scope      string `json:"scope"`
	Generation int64  `json:"generation"`
	ContextID  string `json:"contextId"`
	Reset      bool   `json:"reset"`
}

func contextHandler(s *Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in contextRequest
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&in) != nil || in.Scope == "" || len(in.Scope) > 512 || in.Generation < 0 || len(in.ContextID) > 512 {
			http.Error(w, "invalid context", 400)
			return
		}
		out, err := s.syncContext(r.Context(), in)
		if err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
}
func (s *Service) syncContext(ctx context.Context, in contextRequest) (*store.ClientContext, error) {
	s.contextMu.Lock()
	defer s.contextMu.Unlock()
	s.mu.Lock()
	c, err := s.store.ClientContext(s.id, in.Scope)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if c == nil { // Migration can adopt an existing cursor only at generation zero.
		id := a2a.NewContextID()
		if in.Generation == 0 && in.ContextID != "" {
			id = in.ContextID
		}
		c = &store.ClientContext{Scope: in.Scope, ContextID: id, Generation: in.Generation}
		if in.Reset && in.ContextID != "" {
			c.ContextID = in.ContextID
			c.Resetting = true
		}
		if err = s.store.SaveClientContext(s.id, c); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	if in.Generation < c.Generation || (!in.Reset && (in.Generation != c.Generation || c.Resetting || in.ContextID != "" && in.ContextID != c.ContextID)) {
		s.mu.Unlock()
		return nil, errors.New("remote conversation is out of sync; synchronize before sending")
	}
	if !in.Reset || in.Generation == c.Generation && !c.Resetting {
		s.mu.Unlock()
		return c, nil
	}
	// Persist the barrier before canceling. A failed reset remains blocked after restart.
	old := c.ContextID
	c.Resetting = true
	c.Generation = in.Generation
	if err = s.store.SaveClientContext(s.id, c); err == nil {
		err = s.store.RetireContext(s.id, old)
	}
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	var done []<-chan struct{}
	for _, r := range s.runs {
		if r.contextID == old {
			r.cancel()
			done = append(done, r.done)
		}
	}
	s.mu.Unlock()
	for _, ch := range done {
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	native, err := s.store.Session(s.id, old)
	if err != nil {
		return nil, err
	}
	if native != "" {
		if d, ok := s.backend.(interface {
			DeleteSession(context.Context, string) error
		}); ok {
			if err = d.DeleteSession(ctx, native); err != nil {
				return nil, err
			}
		}
	}
	if s.appTools != nil {
		if closer, ok := s.backend.(interface{ DeleteAppToolSession(string) error }); ok {
			for _, id := range s.appTools.OwnerSessions(s.id + ":" + old) {
				if err = closer.DeleteAppToolSession(id); err != nil {
					return nil, err
				}
			}
		}
		if err = s.appTools.DeleteOwner(s.id + ":" + old); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = s.store.PurgeContext(s.id, old); err != nil {
		return nil, err
	}
	c.ContextID = a2a.NewContextID()
	c.Resetting = false
	if err = s.store.SaveClientContext(s.id, c); err != nil {
		return nil, err
	}
	return c, nil
}
func (s *Service) validateContext(m *a2a.Message) error {
	retired, err := s.store.ContextRetired(s.id, m.ContextID)
	if err != nil {
		return err
	}
	if retired {
		return fmt.Errorf("retired conversation: %w", a2a.ErrInvalidParams)
	}
	raw, exists := m.Metadata[contextExtension]
	if !exists {
		managed, err := s.store.ContextManaged(s.id, m.ContextID)
		if err != nil {
			return err
		}
		if managed {
			return fmt.Errorf("managed conversation requires generation metadata: %w", a2a.ErrInvalidParams)
		}
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return a2a.ErrInvalidParams
	}
	var in contextRequest
	if json.Unmarshal(data, &in) != nil || in.Scope == "" {
		return a2a.ErrInvalidParams
	}
	c, err := s.store.ClientContext(s.id, in.Scope)
	if err != nil {
		return err
	}
	if c == nil || c.Resetting || c.Generation != in.Generation || c.ContextID != m.ContextID {
		return fmt.Errorf("conversation generation mismatch: %w", a2a.ErrInvalidParams)
	}
	return nil
}
