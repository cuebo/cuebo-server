package backend

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/cuebo/cuebo-server/internal/config"
)

// Claude runs one print-mode process per turn. Claude owns the persisted
// session and the server owns the mapping from context to native session ID.
type Claude struct{ Config config.Agent }

func (*Claude) Close() error { return nil }

type claudeProcess struct {
	input      io.WriteCloser
	output     *bufio.Scanner
	cmd        *exec.Cmd
	configPath string
}

func (c *Claude) command(ctx context.Context, args ...string) *exec.Cmd {
	command := c.Config.Command
	if command == "" {
		command = "claude"
	}
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = c.Config.Workspace
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (c *Claude) start(ctx context.Context, req Request) (_ *claudeProcess, err error) {
	args := []string{"--print", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json",
		"--include-partial-messages", "--permission-prompt-tool", "stdio", "--strict-mcp-config"}
	if req.SessionID != "" {
		if !ValidSessionID(req.SessionID) || strings.HasPrefix(req.SessionID, "-") {
			return nil, errors.New("invalid Claude session ID")
		}
		args = append(args, "--resume", req.SessionID)
	} else if req.ForkFrom != "" {
		if !ValidSessionID(req.ForkFrom) || strings.HasPrefix(req.ForkFrom, "-") {
			return nil, errors.New("invalid Claude source session ID")
		}
		args = append(args, "--resume", req.ForkFrom, "--fork-session")
	}
	model := req.Model
	if model == "" {
		model = c.Config.Model
	}
	if model != "" {
		if strings.HasPrefix(model, "-") {
			return nil, errors.New("invalid Claude model")
		}
		args = append(args, "--model", model)
	}
	if c.Config.ApprovalPolicy == "never" {
		args = append(args, "--permission-mode", "dontAsk")
	} else {
		args = append(args, "--permission-mode", "default")
	}
	var configPath string
	if req.AppToolSession != "" {
		if req.AppTools == nil {
			return nil, errors.New("missing App tools broker")
		}
		endpoint, token, err := req.AppTools.MCP(req.AppToolSession)
		if err != nil {
			return nil, err
		}
		// The token belongs only to this turn. Never put it in argv or in the
		// conversation. Claude reads the private config on process startup.
		file, err := os.CreateTemp("", "cuebo-claude-mcp-*.json")
		if err != nil {
			return nil, err
		}
		configPath = file.Name()
		defer func() {
			if err != nil {
				_ = os.Remove(configPath)
			}
		}()
		cfg := map[string]any{"mcpServers": map[string]any{"cuebo_app": map[string]any{
			"type": "http", "url": endpoint, "headers": map[string]string{"Authorization": "Bearer " + token},
		}}}
		err = json.NewEncoder(file).Encode(cfg)
		if closeErr := file.Close(); err != nil || closeErr != nil {
			return nil, errors.New("cannot prepare Claude App tools")
		}
		args = append(args, "--mcp-config", configPath, "--allowedTools", "mcp__cuebo_app__*")
	}
	cmd := c.command(ctx, args...)
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	cmd.Cancel = func() error {
		// A forked shell may still hold the stdout pipe after the CLI exits.
		_ = output.Close()
		return cmd.Process.Kill()
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 4096), 32<<20)
	return &claudeProcess{input: input, output: scanner, cmd: cmd, configPath: configPath}, nil
}

func (p *claudeProcess) stop() {
	if p.configPath != "" {
		os.Remove(p.configPath)
	}
	p.input.Close()
	timer := time.AfterFunc(2*time.Second, func() { _ = p.cmd.Process.Kill() })
	defer timer.Stop()
	_ = p.cmd.Wait()
}

type claudeFrame struct {
	Type      string               `json:"type"`
	Subtype   string               `json:"subtype"`
	SessionID string               `json:"session_id"`
	Parent    string               `json:"parent_tool_use_id"`
	RequestID string               `json:"request_id"`
	Request   claudeControlRequest `json:"request"`
	Response  struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Response  struct {
			Models []struct {
				Value string `json:"value"`
				Name  string `json:"displayName"`
			} `json:"models"`
		} `json:"response"`
	} `json:"response"`
	Result  string        `json:"result"`
	IsError bool          `json:"is_error"`
	Error   string        `json:"error"`
	Message claudeMessage `json:"message"`
	Event   struct {
		Type    string        `json:"type"`
		Index   int           `json:"index"`
		Block   claudeBlock   `json:"content_block"`
		Message claudeMessage `json:"message"`
		Delta   claudeBlock   `json:"delta"`
	} `json:"event"`
	ModelUsage map[string]struct {
		Window int64 `json:"contextWindow"`
	} `json:"modelUsage"`
}

type claudeMessage struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
	Usage   struct {
		Input         int64 `json:"input_tokens"`
		Output        int64 `json:"output_tokens"`
		CacheRead     int64 `json:"cache_read_input_tokens"`
		CacheCreation int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Name      string          `json:"name"`
	ID        string          `json:"id"`
	ToolUseID string          `json:"tool_use_id"`
	Input     json.RawMessage `json:"input"`
	Content   json.RawMessage `json:"content"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	IsError   bool            `json:"is_error"`
}

func (p *claudeProcess) next(ctx context.Context) (claudeFrame, error) {
	var frame claudeFrame
	if !p.output.Scan() {
		if err := ctx.Err(); err != nil {
			return frame, err
		}
		return frame, errors.New("Claude Code stream ended before completion")
	}
	if json.Unmarshal(p.output.Bytes(), &frame) != nil || frame.Type == "" {
		return frame, errors.New("invalid Claude Code stream frame")
	}
	return frame, nil
}

func (p *claudeProcess) send(value any) error {
	return json.NewEncoder(p.input).Encode(value)
}

func (p *claudeProcess) initialize(ctx context.Context, instruction string) (ModelCatalog, error) {
	result := ModelCatalog{Models: []Model{}}
	req := map[string]any{"subtype": "initialize"}
	if instruction != "" {
		req["appendSystemPrompt"] = instruction
	}
	if err := p.send(map[string]any{"type": "control_request", "request_id": "init", "request": req}); err != nil {
		return result, err
	}
	frame, err := p.next(ctx)
	if err != nil {
		return result, err
	}
	if frame.Type != "control_response" || frame.Response.RequestID != "init" || frame.Response.Subtype != "success" {
		return result, errors.New("Claude Code initialization failed")
	}
	for _, m := range frame.Response.Response.Models {
		if m.Value == "" {
			continue
		}
		if m.Name == "" {
			m.Name = m.Value
		}
		result.Models = append(result.Models, Model{ID: m.Value, Name: m.Name, Provider: "Claude", IsDefault: m.Value == "default"})
		if m.Value == "default" {
			result.DefaultModel = m.Value
		}
	}
	return result, nil
}

func (c *Claude) Models(ctx context.Context) (ModelCatalog, error) {
	p, err := c.start(ctx, Request{})
	if err != nil {
		return ModelCatalog{}, err
	}
	defer p.stop()
	catalog, err := p.initialize(ctx, "")
	if c.Config.Model != "" {
		catalog.DefaultModel = c.Config.Model
		for i := range catalog.Models {
			catalog.Models[i].IsDefault = catalog.Models[i].ID == c.Config.Model
		}
	}
	return catalog, err
}

func claudeContent(req Request) ([]any, error) {
	blocks := []any{map[string]string{"type": "text", "text": req.Text}}
	for _, f := range req.Files {
		switch f.MediaType {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
			data, err := os.ReadFile(f.Path)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": f.MediaType, "data": data}})
		}
	}
	return blocks, nil
}

func (c *Claude) Run(ctx context.Context, req Request, sink Sink) error {
	content, err := claudeContent(req)
	if err != nil {
		return err
	}
	p, err := c.start(ctx, req)
	if err != nil {
		return err
	}
	defer p.stop()
	if _, err = p.initialize(ctx, req.Instruction); err != nil {
		return err
	}
	if err = p.send(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}, "session_id": req.SessionID, "parent_tool_use_id": nil}); err != nil {
		return err
	}
	turn := claudeTurn{tools: map[string]string{}, sink: sink}
	var saved bool
	for {
		frame, err := p.next(ctx)
		if err != nil {
			return err
		}
		if frame.Type == "system" && frame.Subtype == "init" {
			if !ValidSessionID(frame.SessionID) || frame.SessionID == req.ForkFrom || (req.SessionID != "" && frame.SessionID != req.SessionID) {
				return errors.New("Claude Code returned an unexpected session ID")
			}
			turn.session = frame.SessionID
			continue
		}
		if frame.Error == "authentication_failed" {
			return errors.New("Claude Code requires sign-in on the server")
		}
		if frame.Error != "" || (frame.Type == "result" && (frame.IsError || frame.Subtype != "success")) {
			return errors.New("Claude Code turn failed")
		}
		if !saved && turn.session != "" && (frame.Type == "assistant" || frame.Type == "stream_event" || frame.Type == "result" || frame.Type == "control_request") {
			if err = sink.Session(turn.session); err != nil {
				return err
			}
			saved = true
		}
		switch frame.Type {
		case "control_request":
			if err = p.answer(ctx, frame, sink, c.Config.ApprovalPolicy); err != nil {
				return err
			}
		case "result":
			if turn.session == "" || frame.SessionID != turn.session {
				return errors.New("Claude Code returned no matching session")
			}
			if meter, ok := sink.(interface{ ContextUsage(int64, int64) }); ok && turn.tokens > 0 {
				meter.ContextUsage(turn.tokens, frame.ModelUsage[turn.model].Window)
			}
			if !turn.hasText && frame.Result != "" {
				return sink.Text(frame.Result)
			}
			return nil
		case "assistant", "user", "stream_event":
			if frame.Parent != "" {
				continue
			}
			if err = turn.handle(frame); err != nil {
				return err
			}
		}
	}
}
