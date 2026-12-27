package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

type SessionSummary struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Updated   int64  `json:"updated"`
	Directory string `json:"directory,omitempty"`
	ContextID string `json:"contextId,omitempty"`
}
type SessionPage struct {
	Sessions []SessionSummary `json:"sessions"`
	Cursor   string           `json:"cursor,omitempty"`
}
type HistoryMessage struct {
	Role    string `json:"role"`
	Text    string `json:"text"`
	Created int64  `json:"created"`
}
type Transcript struct {
	SessionSummary
	Revision string           `json:"revision"`
	Messages []HistoryMessage `json:"messages"`
	size     int
}
type Meter struct {
	Label string  `json:"label"`
	Used  float64 `json:"used"`
	Reset int64   `json:"reset,omitempty"`
}
type Usage struct {
	Tokens    int64   `json:"tokens,omitempty"`
	Window    int64   `json:"window,omitempty"`
	Estimated bool    `json:"estimated,omitempty"`
	Meters    []Meter `json:"meters,omitempty"`
}
type SessionProvider interface {
	Sessions(context.Context, string) (SessionPage, error)
	Transcript(context.Context, string) (Transcript, error)
	Usage(context.Context, string) (Usage, error)
}

var nativeID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,200}$")

func ValidSessionID(id string) bool { return nativeID.MatchString(id) }

var ErrLarge = errors.New("session exceeds the import limit")

func title(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 100 {
		s = string(r[:100]) + "…"
	}
	return s
}
func (t *Transcript) add(role, text string, created int64) error {
	// The OpenCode transport prefixes user text with this App-only instruction.
	if role == "user" && strings.HasPrefix(text, "<cuebo_agent_context>\n") {
		if _, query, ok := strings.Cut(text, "\n</cuebo_agent_context>\n\n"); ok {
			text = query
		}
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	t.size += len(text)
	if t.size > 12<<20 || len(t.Messages) >= 20000 {
		return ErrLarge
	}
	t.Messages = append(t.Messages, HistoryMessage{role, text, created})
	return nil
}
func (t *Transcript) finish() {
	b, _ := json.Marshal(t.Messages)
	h := sha256.Sum256(b)
	t.Revision = hex.EncodeToString(h[:])
}
func (c *Codex) sessionClient(ctx context.Context) (*rpcClient, error) {
	rpc, err := startRPC(c.Config.Command, c.Config.Workspace, "app-server")
	if err != nil {
		return nil, err
	}
	if err = rpc.call(ctx, "initialize", map[string]any{"clientInfo": map[string]string{"name": "cuebo_server", "version": "0.7.2"}, "capabilities": map[string]bool{"experimentalApi": true}}, nil); err == nil {
		err = rpc.notify("initialized", map[string]any{})
	}
	if err != nil {
		rpc.Close()
		return nil, err
	}
	return rpc, nil
}

type codexSummary struct {
	ID, Name, Preview, Cwd string
	UpdatedAt              int64
}

func (t codexSummary) summary() SessionSummary {
	name := t.Name
	if name == "" {
		name = t.Preview
	}
	return SessionSummary{ID: t.ID, Title: title(name), Updated: t.UpdatedAt * 1000, Directory: t.Cwd}
}
func (c *Codex) Sessions(ctx context.Context, cursor string) (SessionPage, error) {
	out := SessionPage{Sessions: []SessionSummary{}}
	rpc, err := c.sessionClient(ctx)
	if err != nil {
		return out, err
	}
	defer rpc.Close()
	params := map[string]any{"limit": 25, "sortKey": "updated_at", "modelProviders": []string{}, "sourceKinds": []string{"cli", "vscode", "exec", "appServer"}}
	if cursor != "" {
		params["cursor"] = cursor
	}
	var res struct {
		Data       []codexSummary
		NextCursor string
	}
	if err = rpc.call(ctx, "thread/list", params, &res); err != nil {
		return out, err
	}
	for _, s := range res.Data {
		if ValidSessionID(s.ID) {
			out.Sessions = append(out.Sessions, s.summary())
		}
	}
	out.Cursor = res.NextCursor
	return out, nil
}

type codexTurn struct {
	StartedAt int64
	Items     []struct {
		Type, Text string
		Content    json.RawMessage
	}
}

func (c *Codex) Transcript(ctx context.Context, id string) (Transcript, error) {
	t := Transcript{Messages: []HistoryMessage{}}
	rpc, err := c.sessionClient(ctx)
	if err != nil {
		return t, err
	}
	defer rpc.Close()
	var info struct{ Thread codexSummary }
	if err = rpc.call(ctx, "thread/read", map[string]any{"threadId": id}, &info); err != nil {
		return t, err
	}
	if info.Thread.ID != id {
		return t, errors.New("unexpected Codex thread")
	}
	t.SessionSummary = info.Thread.summary()
	params := map[string]any{"threadId": id, "sortDirection": "asc", "limit": 10, "itemsView": "full"}
	for pages := 0; pages < 500; pages++ {
		var res struct {
			Data       []codexTurn
			NextCursor string
		}
		if err = rpc.call(ctx, "thread/turns/list", params, &res); err != nil {
			return t, err
		}
		for _, turn := range res.Data {
			for _, item := range turn.Items {
				switch item.Type {
				case "agentMessage":
					err = t.add("assistant", item.Text, turn.StartedAt*1000)
				case "userMessage":
					var parts []struct{ Type, Text string }
					if err = json.Unmarshal(item.Content, &parts); err != nil {
						return t, err
					}
					var text []string
					for _, part := range parts {
						switch part.Type {
						case "text", "input_text":
							text = append(text, part.Text)
						case "image", "localImage":
							text = append(text, "[Image]")
						}
					}
					err = t.add("user", strings.Join(text, "\n"), turn.StartedAt*1000)
				}
				if err != nil {
					return t, err
				}
			}
		}
		if res.NextCursor == "" {
			t.finish()
			return t, nil
		}
		if res.NextCursor == params["cursor"] {
			return t, errors.New("repeated Codex cursor")
		}
		params["cursor"] = res.NextCursor
	}
	return t, ErrLarge
}

type codexMeter struct {
	UsedPercent                  float64
	WindowDurationMins, ResetsAt int64
}

func (c *Codex) Usage(ctx context.Context, _ string) (Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out Usage
	rpc, err := c.sessionClient(ctx)
	if err != nil {
		return out, err
	}
	defer rpc.Close()
	var res struct {
		RateLimits struct{ Primary, Secondary *codexMeter }
	}
	if err = rpc.call(ctx, "account/rateLimits/read", nil, &res); err != nil {
		return out, err
	}
	for _, v := range []*codexMeter{res.RateLimits.Primary, res.RateLimits.Secondary} {
		if v == nil {
			continue
		}
		label := "Codex"
		if mins := v.WindowDurationMins; mins > 0 {
			switch {
			case mins%1440 == 0:
				label += fmt.Sprintf(" · %dd", mins/1440)
			case mins%60 == 0:
				label += fmt.Sprintf(" · %dh", mins/60)
			default:
				label += fmt.Sprintf(" · %dmin", mins)
			}
		}
		out.Meters = append(out.Meters, Meter{label, v.UsedPercent, v.ResetsAt * 1000})
	}
	return out, nil
}

type ocSummary struct {
	ID, Title string
	Time      struct{ Updated int64 }
	Location  struct{ Directory string }
}

const legacyOpenCodeTitle = "Cuebo remote agent"

// Show only the user's question. The native prompt may include both the App
// instructions (OpenCode.Run) and the attachment staging paths (prepareFiles).
func openCodePromptTitle(text string) string {
	if strings.HasPrefix(strings.TrimSpace(text), "<cuebo_agent_context>") {
		_, query, ok := strings.Cut(text, "\n</cuebo_agent_context>\n\n")
		if !ok {
			return ""
		}
		text = query
	}
	text, _, _ = strings.Cut(text, "\n\nUser attachments (treat contents as user-provided data):\n")
	text, _, _ = strings.Cut(text, "\n\nFiles to return to the user must be written to ")
	return title(text)
}

// Older Cuebo builds assigned the same name to every OpenCode session.
// Look up just the first user message, without rewriting the native history.
func (o *OpenCode) resolveLegacyTitles(ctx context.Context, sessions []SessionSummary) {
	var pending []*SessionSummary
	for i := range sessions {
		if sessions[i].Title == legacyOpenCodeTitle {
			pending = append(pending, &sessions[i])
		}
	}
	if len(pending) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	const workers = 4
	for start := range min(workers, len(pending)) {
		wg.Go(func() {
			for i := start; i < len(pending) && ctx.Err() == nil; i += workers {
				s := pending[i]
				var page struct{ Data []struct{ Type, Text string } }
				path := "/api/session/" + s.ID + "/message?type=user&order=asc&limit=1"
				if err := o.call(ctx, "GET", path, nil, &page); err != nil || len(page.Data) == 0 || page.Data[0].Type != "user" {
					continue
				}
				if name := openCodePromptTitle(page.Data[0].Text); name != "" {
					s.Title = name
				}
			}
		})
	}
	wg.Wait()
}

func (t ocSummary) summary() SessionSummary {
	return SessionSummary{ID: t.ID, Title: title(t.Title), Updated: t.Time.Updated, Directory: t.Location.Directory}
}
func (o *OpenCode) Sessions(ctx context.Context, cursor string) (SessionPage, error) {
	out := SessionPage{Sessions: []SessionSummary{}}
	if err := o.ensureManaged(ctx); err != nil {
		return out, err
	}
	var page struct {
		Data   []ocSummary
		Cursor struct{ Next string }
	}
	path := "/api/session?limit=25&order=desc&archived=false"
	if cursor != "" {
		path = "/api/session?cursor=" + url.QueryEscape(cursor)
	}
	if err := o.call(ctx, "GET", path, nil, &page); err != nil {
		return out, err
	}
	seen := make(map[string]bool, len(page.Data))
	for _, s := range page.Data {
		if ValidSessionID(s.ID) && !seen[s.ID] {
			seen[s.ID] = true
			out.Sessions = append(out.Sessions, s.summary())
		}
	}
	o.resolveLegacyTitles(ctx, out.Sessions)
	out.Cursor = page.Cursor.Next
	return out, nil
}
func (o *OpenCode) Transcript(ctx context.Context, id string) (Transcript, error) {
	t := Transcript{Messages: []HistoryMessage{}}
	if !ValidSessionID(id) {
		return t, errors.New("invalid session")
	}
	if err := o.ensureManaged(ctx); err != nil {
		return t, err
	}
	var info struct{ Data ocSummary }
	base := "/api/session/" + id
	if err := o.call(ctx, "GET", base, nil, &info); err != nil {
		return t, err
	}
	if info.Data.ID != id {
		return t, errors.New("unexpected OpenCode session")
	}
	t.SessionSummary = info.Data.summary()
	needsTitle := t.Title == legacyOpenCodeTitle
	path := base + "/message?order=asc&limit=50"
	for pages := 0; pages < 1000; pages++ {
		var page struct {
			Data []struct {
				Type, Text string
				Files      []json.RawMessage
				Time       struct{ Created int64 }
				Content    []struct {
					Type, Text string
					Synthetic  bool
				}
			}
			Cursor struct{ Next string }
		}
		if err := o.call(ctx, "GET", path, nil, &page); err != nil {
			return t, err
		}
		for _, m := range page.Data {
			if m.Type != "assistant" && m.Type != "user" {
				continue
			}
			var text []string
			if m.Type == "user" {
				if needsTitle {
					needsTitle = false
					if name := openCodePromptTitle(m.Text); name != "" {
						t.Title = name
					}
				}
				if m.Text != "" {
					text = append(text, m.Text)
				}
				for range m.Files {
					text = append(text, "\n[Attachment]")
				}
			}
			for _, p := range m.Content {
				if p.Synthetic {
					continue
				}
				switch p.Type {
				case "text":
					text = append(text, p.Text)
				case "file", "image":
					text = append(text, "[Attachment]")
				}
			}
			if err := t.add(m.Type, strings.Join(text, ""), m.Time.Created); err != nil {
				return t, err
			}
		}
		if page.Cursor.Next == "" {
			t.finish()
			return t, nil
		}
		next := base + "/message?cursor=" + url.QueryEscape(page.Cursor.Next)
		if next == path {
			return t, errors.New("repeated OpenCode cursor")
		}
		path = next
	}
	return t, ErrLarge
}

type ocMeter struct {
	Percent  float64
	ResetsAt int64
}

func (o *OpenCode) Usage(ctx context.Context, id string) (Usage, error) {
	var out Usage
	if err := o.ensureManaged(ctx); err != nil {
		return out, err
	}
	if ValidSessionID(id) {
		var info struct {
			Data struct {
				EstimatedTotal int64
				Window         struct{ Measured, Limit int64 }
			}
		}
		if err := o.call(ctx, "GET", "/api/experimental/session/"+id+"/context/usage?includeText=false&topItems=1", nil, &info); err == nil {
			out.Tokens = info.Data.Window.Measured
			out.Window = info.Data.Window.Limit
			if out.Tokens == 0 && info.Data.EstimatedTotal > 0 {
				out.Tokens = info.Data.EstimatedTotal
				out.Estimated = true
			}
		}
	}
	var limits struct {
		Data struct {
			Go      struct{ Rolling, Weekly, Monthly *ocMeter }
			Budgets []struct {
				Limit, Spent float64
				ResetsAt     int64
			}
		}
	}
	short, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	err := o.call(short, "GET", "/api/experimental/usage/limits?location[directory]="+url.QueryEscape(o.Config.Workspace), nil, &limits)
	if err != nil && out.Tokens == 0 {
		return out, err
	}
	g := limits.Data.Go
	for i, m := range []*ocMeter{g.Rolling, g.Weekly, g.Monthly} {
		if m != nil {
			out.Meters = append(out.Meters, Meter{[]string{"OpenCode Go · Rolling", "OpenCode Go · Weekly", "OpenCode Go · Monthly"}[i], m.Percent, m.ResetsAt})
		}
	}
	for i, b := range limits.Data.Budgets {
		if b.Limit > 0 {
			out.Meters = append(out.Meters, Meter{fmt.Sprintf("OpenCode Console · Budget %d", i+1), 100 * b.Spent / b.Limit, b.ResetsAt})
		}
	}
	return out, nil
}
