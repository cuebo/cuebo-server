package agents

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
)

const progressURI = "https://github.com/cuebo/cuebo-server/extensions/progress/v1"

func (w *sink) Progress(progress backend.Progress) error {
	body, err := json.Marshal(progress)
	if err != nil {
		return err
	}
	seq, err := w.s.store.AppendProgress(w.r.id, body)
	if err != nil {
		return err
	}
	progress.Seq = seq
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	copy := progress
	w.r.progress = &copy
	w.s.notifyLocked(w.r.id)
	return nil
}
func (s *Service) latestProgress(id a2a.TaskID) *backend.Progress {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.runs[id]; r != nil && r.progress != nil {
		copy := *r.progress
		return &copy
	}
	return nil
}
func progressHandler(service *Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := a2a.TaskID(r.PathValue("task"))
		if _, err := service.Get(id); err != nil {
			http.Error(w, "task not found", 404)
			return
		}
		after := int64(0)
		if value := r.URL.Query().Get("after"); value != "" {
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil || parsed < 0 {
				http.Error(w, "invalid event cursor", 400)
				return
			}
			after = parsed
		}
		rows, more, err := service.store.Progress(id, after, 64)
		if err != nil {
			http.Error(w, "read task events failed", 500)
			return
		}
		events := []backend.Progress{}
		for _, row := range rows {
			var event backend.Progress
			if json.Unmarshal(row.Event, &event) != nil {
				http.Error(w, "stored task event is invalid", 500)
				return
			}
			event.Seq = row.Seq
			events = append(events, event)
			after = row.Seq
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"events": events, "after": after, "hasMore": more})
	})
}
