package agents

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/cuebo/cuebo-server/internal/agents/backend"
)

const sessionsURI = "https://cuebo.app/extensions/sessions/v1"

func (w *sink) ContextUsage(tokens, window int64) {
	if tokens > 0 {
		_ = w.s.store.SaveUsage(w.s.id, w.r.contextID, tokens, window)
	}
}

func sessionsHandler(s *Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provider, ok := s.backend.(backend.SessionProvider)
		if !ok {
			http.Error(w, "unsupported backend", 501)
			return
		}
		var q struct{ Action, Cursor, SessionID, ContextID string }
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&q) != nil || (q.SessionID != "" && !backend.ValidSessionID(q.SessionID)) || len(q.ContextID) > 512 {
			http.Error(w, "invalid request", 400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		var result any
		var err error
		switch q.Action {
		case "list":
			var page backend.SessionPage
			page, err = provider.Sessions(ctx, q.Cursor)
			if err == nil {
				for i, session := range page.Sessions {
					page.Sessions[i].ContextID, _ = s.store.ContextForSession(s.id, session.ID)
				}
			}
			result = page
		case "read":
			if q.SessionID == "" {
				http.Error(w, "missing session", 400)
				return
			}
			result, err = provider.Transcript(ctx, q.SessionID)
		case "usage":
			id := q.SessionID
			if q.ContextID != "" {
				native, e := s.store.Session(s.id, q.ContextID)
				if e != nil {
					http.Error(w, "session unavailable", 500)
					return
				}
				if native != "" {
					id = native
				}
			}
			if q.ContextID == "" && id != "" {
				q.ContextID, _ = s.store.ContextForSession(s.id, id)
			}
			usage, e := provider.Usage(ctx, id)
			if tokens, window := s.store.Usage(s.id, q.ContextID); tokens > 0 {
				usage.Tokens = tokens
				usage.Window = window
			}
			if e != nil && usage.Tokens == 0 {
				err = e
			}
			result = usage
		default:
			http.Error(w, "unknown action", 400)
			return
		}
		if errors.Is(err, backend.ErrLarge) {
			http.Error(w, "session too large", 413)
			return
		}
		if err != nil {
			http.Error(w, "native session request failed", 502)
			return
		}
		b, err := json.Marshal(result)
		if err != nil || len(b) > 16<<20 {
			http.Error(w, "session too large", 413)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})
}
