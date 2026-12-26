package agents

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
	"github.com/cuebo/cuebo-server/internal/agents/store"
	"github.com/cuebo/cuebo-server/internal/apptools"
	"github.com/cuebo/cuebo-server/internal/config"
	"github.com/cuebo/cuebo-server/internal/host"
)

type Module struct {
	services []*Service
	routes   []host.Route
	cards    []string
}

var _ host.Module = (*Module)(nil)

func NewModule(ctx context.Context, cfg []config.Agent, db *store.Store, appTools ...*apptools.Broker) (*Module, error) {
	m := &Module{}
	for _, cfg := range cfg {
		var b backend.Backend
		if cfg.Backend == "codex" {
			b = &backend.Codex{Config: cfg}
		} else {
			b = &backend.OpenCode{Config: cfg}
		}
		s, err := New(ctx, cfg.ID, b, db)
		if err != nil {
			return nil, err
		}
		if len(appTools) > 0 {
			s.appTools = appTools[0]
		}
		s.workspace = cfg.Workspace
		m.add(cfg.ID, cfg.Backend, s)
	}
	return m, nil
}

func (m *Module) add(id, backendName string, s *Service) {
	m.services = append(m.services, s)
	p := &Protocol{Service: s}
	prefix := "/agents/" + id
	m.routes = append(m.routes, host.Route{Pattern: "POST " + prefix + "/contexts/sync", Handler: contextHandler(s)})
	m.routes = append(m.routes, host.Route{Pattern: "GET " + prefix + "/tasks/{task}/events", Handler: progressHandler(s)})
	m.routes = append(m.routes, host.Route{Pattern: "POST " + prefix + "/sessions", Handler: sessionsHandler(s)})
	cardPath := prefix + a2asrv.WellKnownAgentCardPath
	m.cards = append(m.cards, cardPath)
	m.routes = append(m.routes, host.Route{Pattern: "GET " + prefix + "/models", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provider, ok := s.backend.(backend.ModelProvider)
		if !ok {
			http.Error(w, "model selection is not supported", http.StatusNotImplemented)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
		defer cancel()
		models, err := provider.Models(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models)
	})})
	m.routes = append(m.routes,
		host.Route{Pattern: prefix + "/a2a", Handler: a2asrv.NewJSONRPCHandler(p)},
		host.Route{Pattern: prefix + "/rest/", Handler: http.StripPrefix(prefix+"/rest", a2asrv.NewRESTHandler(p))},
		host.Route{Pattern: "GET " + cardPath, Public: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin, err := host.Origin(r)
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			card := &a2a.AgentCard{Name: id, Description: "Remote " + backendName + " agent", Version: host.Version,
				SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface(origin+prefix+"/a2a", a2a.TransportProtocolJSONRPC), a2a.NewAgentInterface(origin+prefix+"/rest", a2a.TransportProtocolHTTPJSON)},
				Capabilities:        a2a.AgentCapabilities{Streaming: true, Extensions: []a2a.AgentExtension{{URI: contextExtension, Description: "Durable conversation reset and query consistency", Params: map[string]any{"syncUrl": origin + prefix + "/contexts/sync"}}, {URI: structuredInputURI, Description: "Native agent questions as JSON Schema input"}, {URI: progressURI, Description: "Durable native progress and replay", Params: map[string]any{"eventsBase": origin + prefix + "/tasks"}}, {URI: modelSelectionURI, Description: "Select a native model for each message", Params: map[string]any{"modelsUrl": origin + prefix + "/models"}}}}, DefaultInputModes: []string{"*/*"}, DefaultOutputModes: []string{"*/*"},
				SecuritySchemes: a2a.NamedSecuritySchemes{"bearer": a2a.HTTPAuthSecurityScheme{Scheme: "bearer"}}, SecurityRequirements: a2a.SecurityRequirementsOptions{{"bearer": {}}},
				Skills: []a2a.AgentSkill{{ID: "coding", Name: "Coding", Description: "Run coding tasks in the configured server workspace", Tags: []string{"coding", backendName}}}}
			card.Capabilities.Extensions = append(card.Capabilities.Extensions, a2a.AgentExtension{URI: sessionsURI, Description: "Manual native session import and resource usage", Params: map[string]any{"url": origin + prefix + "/sessions"}})
			if s.appTools != nil {
				card.Capabilities.Extensions = append(card.Capabilities.Extensions, a2a.AgentExtension{URI: apptools.Extension, Description: "Scoped App tools over the shared host bridge"})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(card)
		})},
	)
}
func (m *Module) Capability() host.Capability {
	return host.Capability{ID: "agents", Version: host.Version, Endpoints: m.cards}
}
func (m *Module) Routes() []host.Route { return m.routes }
func (m *Module) ActiveOperations() int {
	n := 0
	for _, s := range m.services {
		s.mu.Lock()
		n += len(s.runs)
		s.mu.Unlock()
	}
	return n
}
func (m *Module) Close(ctx context.Context) error {
	var first error
	for _, s := range m.services {
		if err := s.Close(ctx); err != nil && first == nil {
			first = err
		}
	}
	return first
}
