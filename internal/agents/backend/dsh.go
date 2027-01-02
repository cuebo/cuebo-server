package backend

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/cuebo/cuebo-server/internal/config"
)

type DSH struct{ Config config.Agent }

const dshDefaultModel = "deepseek-flash"

func (d *DSH) model() string {
	if d.Config.Model != "" {
		return d.Config.Model
	}
	return dshDefaultModel
}

// The SDK exposes model selection at initialize, but has no catalog RPC.
func (d *DSH) Models(context.Context) (ModelCatalog, error) {
	catalog := ModelCatalog{DefaultModel: d.model(), Models: []Model{
		{ID: dshDefaultModel, Name: "DeepSeek-V4.1-Flash", Provider: "deepseek-official"},
		{ID: "deepseek-v4-pro", Name: "DeepSeek-V4-Pro", Provider: "deepseek-official"},
	}}
	for i := range catalog.Models {
		if catalog.Models[i].ID == catalog.DefaultModel {
			catalog.Models[i].IsDefault = true
			return catalog, nil
		}
	}
	catalog.Models = append(catalog.Models, Model{ID: catalog.DefaultModel, Name: catalog.DefaultModel, Provider: "deepseek-official", IsDefault: true})
	return catalog, nil
}

func (*DSH) Close() error { return nil }

type dshBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	Data      string `json:"data,omitempty"`
	MediaType string `json:"mimeType,omitempty"`
	Name      string `json:"name,omitempty"`
}

func dshPrompt(req Request) ([]dshBlock, error) {
	text := req.Text
	if req.Instruction != "" {
		text = "<cuebo_agent_context>\n" + req.Instruction + "\n</cuebo_agent_context>\n\n" + text
	}
	blocks := []dshBlock{{Type: "text", Text: text}}
	for _, file := range req.Files {
		switch file.MediaType {
		case "image/png", "image/jpeg", "image/webp", "image/gif":
			raw, err := os.ReadFile(file.Path)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, dshBlock{Type: "image", Data: base64.StdEncoding.EncodeToString(raw), MediaType: file.MediaType, Name: file.Name})
		}
	}
	return blocks, nil
}

// dsh reads a YAML overlay at boot. JSON is valid YAML and avoids quoting user data.
func dshPatch(req Request) (string, error) {
	if req.AppTools == nil {
		return "", errors.New("DeepSeek Harness App tools are unavailable")
	}
	endpoint, token, err := req.AppTools.MCP(req.AppToolSession)
	if err != nil {
		return "", err
	}
	server := map[string]any{
		"transport": "streamable-http", "url": endpoint, "headers": map[string]string{"Authorization": "Bearer " + token},
		"toolCallTimeoutMs": 86400000,
	}
	patch := []any{map[string]any{"id": "mcp-manager", "config": map[string]any{"servers": map[string]any{"cuebo_app": server}}}}
	f, err := os.CreateTemp("", "cuebo-dsh-*.yml")
	if err != nil {
		return "", err
	}
	err = json.NewEncoder(f).Encode(patch)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (d *DSH) Run(ctx context.Context, req Request, sink Sink) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if req.ForkFrom != "" {
		return errors.New("DeepSeek Harness does not support native session import")
	}
	sessionID := req.SessionID
	if sessionID == "" {
		sessionID = "session-" + strings.ToLower(rand.Text())
	} else if !ValidSessionID(sessionID) {
		return errors.New("invalid DeepSeek Harness session ID")
	}
	model := req.Model
	if model == "" {
		model = d.model()
	}
	blocks, err := dshPrompt(req)
	if err != nil {
		return err
	}
	args := []string{"--profile", "sdk"}
	if req.AppToolSession != "" {
		path, err := dshPatch(req)
		if err != nil {
			return err
		}
		defer os.Remove(path)
		args = append(args, "--patch", path)
	}
	command := d.Config.Command
	if command == "" {
		command = "dsh"
	}
	// The SDK otherwise inherits the host's permission preset, including on
	// a resumed session. Never silently enable unrestricted native tools.
	mode := "workspace-write"
	if d.Config.ApprovalPolicy == "untrusted" || os.Getenv("DSH_PERMISSION_MODE") == "read-only" {
		mode = "read-only"
	}
	node := d.Config.DSHNode
	if node != "" {
		args = append([]string{command}, args...)
		command = node
	}
	cmd := exec.Command(command, args...)
	cmd.Dir = d.Config.Workspace
	cmd.Env = append(cmd.Environ(), "DSH_PERMISSION_MODE="+mode)
	if node != "" {
		path := append([]string{filepath.Dir(node)}, filepath.SplitList(os.Getenv("PATH"))...)
		cmd.Env = append(cmd.Env, "PATH="+strings.Join(path, string(os.PathListSeparator)))
	}
	rpc, err := startRPCProcess(cmd, "2.0")
	if err != nil {
		return errors.New("无法启动 DeepSeek Harness。请检查服务端的 dsh、Node.js 安装路径和工作目录")
	}
	defer rpc.Close()
	kill := func() { _ = rpc.cmd.Process.Kill() }
	stop := context.AfterFunc(ctx, kill)
	defer stop()
	setup, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	stopSetup := context.AfterFunc(setup, kill)
	defer stopSetup()
	// Consume history replay while the SDK is still handling the resume RPC.
	ignoreHistory := func(frame rpcFrame) error {
		if len(frame.ID) != 0 {
			return rpc.reject(frame.ID)
		}
		return nil
	}
	var init struct{ ServerInfo struct{ Name string } }
	params := map[string]any{
		"cwd": d.Config.Workspace, "provider": "deepseek-official", "model": model,
		"approvalRequests": true, "capabilities": map[string]bool{"userQuestions": true},
	}
	if err := rpc.callWithEvents(setup, "initialize", params, &init, ignoreHistory); err != nil {
		return dshRPCError(setup, "initialize", err)
	}
	if init.ServerInfo.Name != "deepseek-harness-sdk-runtime" {
		return errors.New("DeepSeek Harness 返回了未知的 SDK 标识。请在服务端检查 dsh --profile sdk")
	}
	defer func() {
		if ctx.Err() == nil {
			shutdown, done := context.WithTimeout(ctx, 3*time.Second)
			defer done()
			stopShutdown := context.AfterFunc(shutdown, kill)
			defer stopShutdown()
			_ = rpc.callWithEvents(shutdown, "shutdown", nil, nil, ignoreHistory)
		}
	}()
	if req.SessionID != "" {
		if err := rpc.callWithEvents(setup, "session/resume", map[string]string{"sessionId": sessionID, "permissionMode": mode}, nil, ignoreHistory); err != nil {
			return dshRPCError(setup, "session/resume", err)
		}
	}
	var receipt struct{ MessageID string }
	var early []rpcFrame
	var earlyBytes int
	buffer := func(frame rpcFrame) error {
		earlyBytes += len(frame.Params)
		if earlyBytes > 32<<20 || len(early) >= 4096 {
			return errors.New("too many DeepSeek Harness events before prompt acknowledgement")
		}
		early = append(early, frame)
		return nil
	}
	if err := rpc.callWithEvents(setup, "session/prompt", map[string]any{"sessionId": sessionID, "contentBlocks": blocks}, &receipt, buffer); err != nil {
		return dshRPCError(setup, "session/prompt", err)
	}
	stopSetup()
	cancel()
	if receipt.MessageID == "" {
		return errors.New("DeepSeek Harness did not acknowledge the prompt")
	}
	if err := sink.Session(sessionID); err != nil {
		return err
	}
	turn := dshTurn{session: sessionID, receipt: receipt.MessageID, sink: sink, approvalPolicy: d.Config.ApprovalPolicy,
		tools: map[string]Progress{}, children: map[string]bool{}}
	for _, frame := range early {
		if err := turn.handle(ctx, rpc, frame); err != nil {
			return err
		}
	}
	return turn.run(ctx, rpc)
}

// Native errors can include the provider's response or environment settings. Do not
// forward those to A2A clients, including credentials from the scoped MCP overlay.
func dshRPCError(ctx context.Context, method string, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	if method == "initialize" {
		return errors.New("DeepSeek Harness 初始化失败。请在服务端检查 dsh --profile sdk 和 Node.js 版本")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var native *rpcError
	if errors.As(err, &native) {
		return fmt.Errorf("DeepSeek Harness %s failed (RPC %d)", method, native.Code)
	}
	return fmt.Errorf("DeepSeek Harness %s failed", method)
}
