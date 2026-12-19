package providers

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

type codexRPCClient struct {
	ctx                          context.Context
	cancel                       context.CancelFunc
	cmd                          *exec.Cmd
	input                        io.WriteCloser
	output                       io.ReadCloser
	scanner                      *bufio.Scanner
	encoder                      *json.Encoder
	stderr                       *tail
	nextID                       int
	activeSession, model, effort string
	approvalPolicy               string
	totals                       appTokenCount
	rolloutPath, sessionsDir     string
	cleanup                      func()
	serverRequest                func(codexRPCMessage) (any, bool)
}

type codexRPCMessage struct {
	ID             json.RawMessage
	Method         string
	Params, Result json.RawMessage
	Error          *struct{ Message string }
}

func startCodexRPC(ctx context.Context, executable, dir, home string, args []string) (*codexRPCClient, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := workspace.Command(ctx, executable, append(args, "app-server", "--listen", "stdio://")...)
	cmd.Dir, cmd.Env = dir, workspace.Env(true)
	if home != "" {
		cmd.Env = append(cmd.Env, "CODEX_HOME="+home)
	}
	codexHome := home
	if codexHome == "" {
		codexHome = os.Getenv("CODEX_HOME")
		if codexHome == "" {
			if userHome, err := os.UserHomeDir(); err == nil {
				codexHome = filepath.Join(userHome, ".codex")
			}
		}
	}
	var sessionsDir string
	if codexHome != "" {
		sessionsDir = filepath.Join(codexHome, "sessions")
	}
	stderr := &tail{}
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		_ = in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		_ = in.Close()
		_ = out.Close()
		return nil, err
	}
	context.AfterFunc(ctx, func() {
		_ = in.Close()
		_ = out.Close()
	})
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	return &codexRPCClient{ctx: ctx, cancel: cancel, cmd: cmd, input: in, output: out,
		scanner: scanner, sessionsDir: sessionsDir, encoder: json.NewEncoder(in), stderr: stderr}, nil
}

func (c *codexRPCClient) close() {
	c.cancel()
	_ = c.input.Close()
	_ = c.output.Close()
	_ = c.cmd.Wait()
	if c.cleanup != nil {
		c.cleanup()
	}
}

func (c *codexRPCClient) initialize() error {
	params := map[string]any{"clientInfo": map[string]string{"name": "kapell", "title": "Kapell", "version": "0.1.0"}}
	if err := c.call("initialize", params, nil, nil); err != nil {
		return err
	}
	return c.encoder.Encode(map[string]any{"method": "initialized"})
}

func (c *codexRPCClient) read() (codexRPCMessage, error) {
	var msg codexRPCMessage
	if !c.scanner.Scan() {
		if c.ctx.Err() != nil {
			return msg, c.ctx.Err()
		}
		if err := c.scanner.Err(); err != nil {
			return msg, err
		}
		if codexPermissionDenied(c.stderr.text()) {
			return msg, domain.UnavailableError{Reason: "Codex app-server startup denied (EPERM)"}
		}
		return msg, io.ErrUnexpectedEOF
	}
	if json.Unmarshal(c.scanner.Bytes(), &msg) != nil {
		return msg, domain.RuntimeError{Kind: "protocol", Reason: "invalid Codex app-server message"}
	}
	if msg.Method != "" && len(msg.ID) != 0 {
		if c.serverRequest != nil {
			if result, handled := c.serverRequest(msg); handled {
				if c.ctx.Err() != nil {
					return codexRPCMessage{}, c.ctx.Err()
				}
				return codexRPCMessage{}, c.encoder.Encode(map[string]any{"id": msg.ID, "result": result})
			}
		}
		err := c.encoder.Encode(map[string]any{"id": msg.ID, "error": map[string]any{"code": -32601, "message": "Request unsupported by Kapell"}})
		return codexRPCMessage{}, err
	}
	return msg, nil
}

func (c *codexRPCClient) call(method string, params, target any, notify func(codexRPCMessage)) error {
	c.nextID++
	id := c.nextID
	if err := c.encoder.Encode(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return err
	}
	for {
		msg, err := c.read()
		if err != nil {
			return err
		}
		if string(msg.ID) == strconv.Itoa(id) {
			if msg.Error != nil {
				if codexFilesystemHelperDenied(msg.Error.Message) {
					return domain.UnavailableError{Reason: "Codex sandbox could not start its filesystem helper (EPERM)"}
				}
				if limitMessage(msg.Error.Message) {
					return domain.LimitError{}
				}
				return fmt.Errorf("Codex app-server rejected %s", method)
			}
			if target == nil {
				return nil
			}
			return json.Unmarshal(msg.Result, target)
		}
		if notify != nil && msg.Method != "" {
			notify(msg)
		}
	}
}

func (a *adapter) codexAppServer(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	rpc, err := a.openCodexAppServer(ctx, r)
	if err != nil {
		return domain.Response{}, err
	}
	defer rpc.close()
	return rpc.runTurn(ctx, r, emit)
}

func (a *adapter) openCodexAppServer(ctx context.Context, r domain.Request) (*codexRPCClient, error) {
	policy := codexApprovalPolicy(r)
	executable, sandbox, err := codexSandbox(a.config.Command, r.Write, policy)
	if err != nil {
		return nil, err
	}
	args := append(sandbox, codexPolicy()...)
	tempPolicy, cleanup, err := codexTempPolicy(r)
	if err != nil {
		return nil, err
	}
	args = append(args, tempPolicy...)
	args = append(args, codexRolePolicy(r.Role)...)
	args = append(args, "-c", "approval_policy="+strconv.Quote(policy))
	if policy == "on-request" {
		args = append(args, "-c", "approvals_reviewer=\"user\"")
	}
	if r.Effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(r.Effort))
	}
	rpc, err := startCodexRPC(ctx, executable, r.Directory, "", args)
	if err != nil {
		cleanup()
		return nil, err
	}
	rpc.cleanup = cleanup
	return rpc, nil
}

type appTokenCount struct {
	InputTokens, OutputTokens, CachedInputTokens, ReasoningOutputTokens *int64
}

func (current appTokenCount) minus(previous appTokenCount) domain.Usage {
	delta := func(value, before *int64) *int64 {
		if value == nil || before == nil || *value < *before {
			return nil
		}
		n := *value - *before
		return &n
	}
	return codexUsage(delta(current.InputTokens, previous.InputTokens),
		delta(current.OutputTokens, previous.OutputTokens),
		delta(current.CachedInputTokens, previous.CachedInputTokens),
		delta(current.ReasoningOutputTokens, previous.ReasoningOutputTokens))
}

func (c *codexRPCClient) runTurn(ctx context.Context, r domain.Request, emit func(domain.ProviderEvent)) (domain.Response, error) {
	var turn codexTurn
	var usageUpdates, lastTotal int64
	var turnID string
	toolItems := map[string]bool{}
	countTool := func(item struct{ ID, Type string }) {
		switch item.Type {
		case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "webSearch", "collabAgentToolCall":
			if item.ID != "" {
				toolItems[item.ID] = true
			}
		}
	}
	finish := func(err error) (domain.Response, error) {
		if usageUpdates > 0 {
			turn.Usage.UsageUpdates = &usageUpdates
		}
		if turnID != "" {
			count := int64(len(toolItems))
			turn.Usage.ToolCalls = &count
		}
		turn.Usage.ModelResponses = codexModelResponses(c.sessionsDir, c.rolloutPath, turn.Session, turnID)
		var limit domain.LimitError
		turn.quota = turn.quota || errors.As(err, &limit)
		var unavailable domain.UnavailableError
		if ctx.Err() == nil && errors.As(err, &unavailable) {
			return turn.Response, err
		}
		return turn.result(ctx, err, c.stderr.text())
	}
	if c.nextID == 0 {
		if err := c.initialize(); err != nil {
			return finish(err)
		}
	}

	var baseline, totals appTokenCount
	var started, haveBaseline bool
	items := make(map[string]codexItem)
	policy := codexApprovalPolicy(r)
	if policy == "on-request" {
		c.serverRequest = func(msg codexRPCMessage) (any, bool) {
			return codexApproval(ctx, r, msg, turn.Session, turnID, started, items, emit)
		}
		defer func() { c.serverRequest = nil }()
	}
	if r.Session != "" && r.Session == c.activeSession {
		baseline, haveBaseline = c.totals, c.totals.InputTokens != nil
	}
	notify := func(msg codexRPCMessage) {
		var event struct {
			ThreadID, TurnID string
			ToModel, Delta   string
			Item             codexItem
			Turn             struct {
				ID, Status string
				Error      *struct{ Message string }
				Items      []codexItem
			}
			TokenUsage struct {
				Total              appTokenCount
				Last               struct{ TotalTokens *int64 }
				ModelContextWindow *int64
			}
			Error struct{ Message string }
		}
		if json.Unmarshal(msg.Params, &event) != nil || event.ThreadID != turn.Session {
			return
		}
		kind := ""
		switch msg.Method {
		case "turn/started":
			turnID, started, kind = event.Turn.ID, true, "turn.started"
		case "thread/tokenUsage/updated":
			if !started {
				baseline, haveBaseline = event.TokenUsage.Total, true
			} else if event.TurnID == turnID {
				totals = event.TokenUsage.Total
				var total int64
				if totals.InputTokens != nil {
					total += *totals.InputTokens
				}
				if totals.OutputTokens != nil {
					total += *totals.OutputTokens
				}
				ev := domain.ProviderEvent{Kind: "usage.updated", Session: turn.Session}
				if window, used := event.TokenUsage.ModelContextWindow, event.TokenUsage.Last.TotalTokens; window != nil && *window > 0 && used != nil {
					ev.Context = &domain.ContextUsage{Used: *used, Window: *window}
				}
				if r.Session == "" {
					turn.Usage = codexUsage(totals.InputTokens, totals.OutputTokens, totals.CachedInputTokens, totals.ReasoningOutputTokens)
					ev.Usage = &turn.Usage
				} else if haveBaseline {
					turn.Usage = totals.minus(baseline)
					ev.Usage = &turn.Usage
				}
				if ev.Usage != nil {
					sample := *ev.Usage
					ev.Usage = &sample
				}
				emit(ev)
				if total > lastTotal {
					usageUpdates++
					lastTotal = total
				}
			}
		case "model/rerouted":
			if event.TurnID == turnID && started && event.ToModel != "" {
				turn.Model = event.ToModel
				if domain.IsAstra(turn.Model) && !domain.IsAstra(r.Model) {
					turn.failed = true
				}
			}
		case "item/agentMessage/delta":
			if started && event.TurnID == turnID && event.Delta != "" {
				emit(domain.ProviderEvent{TextDelta: event.Delta})
			}
		case "item/started", "item/completed":
			if !started || event.TurnID != turnID {
				return
			}
			kind = "item.started"
			if event.Item.ID != "" && event.Item.Type == "fileChange" {
				items[event.Item.ID] = event.Item
			}
			countTool(struct{ ID, Type string }{event.Item.ID, event.Item.Type})
			if msg.Method == "item/completed" {
				turn.item(event.Item)
				kind = "item.completed"
			}
		case "error":
			turn.reportError(event.Error.Message)
			kind = "error"
		case "turn/completed":
			if !started || event.Turn.ID != turnID {
				return
			}
			for _, item := range event.Turn.Items {
				countTool(struct{ ID, Type string }{item.ID, item.Type})
				turn.item(item)
			}
			if r.Session == "" {
				turn.Usage = codexUsage(totals.InputTokens, totals.OutputTokens, totals.CachedInputTokens, totals.ReasoningOutputTokens)
			} else if haveBaseline {
				turn.Usage = totals.minus(baseline)
			}
			turn.completed = event.Turn.Status == "completed"
			turn.failed = !turn.completed
			kind = "turn.completed"
			if turn.failed {
				kind = "turn.failed"
				if event.Turn.Error != nil {
					turn.reportError(event.Turn.Error.Message)
				}
			}
		}
		if kind != "" {
			emit(codexActivity(kind, turn.Session, event.Item))
		}
	}
	if r.Session == "" || r.Session != c.activeSession || policy != c.approvalPolicy {
		params := map[string]any{"cwd": r.Directory, "approvalPolicy": policy}
		if policy == "on-request" {
			params["approvalsReviewer"] = "user"
		}
		if r.Model != "" && r.Model != "default" {
			params["model"] = r.Model
		}
		method := "thread/start"
		if r.Session != "" {
			method = "thread/resume"
			params["threadId"], params["excludeTurns"] = r.Session, true
		}
		var thread struct {
			Model, ReasoningEffort string
			ApprovalPolicy         json.RawMessage
			ApprovalsReviewer      string
			Thread                 struct{ ID, Path string }
		}
		if err := c.call(method, params, &thread, nil); err != nil {
			return finish(err)
		}
		if policy == "on-request" && (string(thread.ApprovalPolicy) != strconv.Quote(policy) || thread.ApprovalsReviewer != "user") {
			return finish(domain.UnavailableError{Reason: "Codex did not confirm user-controlled approval policy"})
		}
		if policy == "never" && len(thread.ApprovalPolicy) > 0 && string(thread.ApprovalPolicy) != strconv.Quote(policy) {
			return finish(domain.UnavailableError{Reason: "Codex did not confirm the no-approval policy"})
		}
		turn.Session, c.rolloutPath = thread.Thread.ID, thread.Thread.Path
		turn.Model, turn.Effort = thread.Model, thread.ReasoningEffort
		if turn.Session == "" || (r.Session != "" && r.Session != turn.Session) {
			return finish(domain.RuntimeError{Kind: "protocol", Reason: "invalid Codex app-server thread"})
		}
		c.activeSession, c.model, c.effort = turn.Session, turn.Model, turn.Effort
		c.approvalPolicy = policy
	} else {
		turn.Session, turn.Model, turn.Effort = c.activeSession, c.model, c.effort
	}
	if domain.NamedModel(r.Model) && domain.IsAstra(turn.Model) && !domain.IsAstra(r.Model) {
		return finish(errors.New("Codex app-server substituted an Astra model"))
	}
	params := map[string]any{"threadId": turn.Session, "input": []map[string]any{{"type": "text", "text": r.Prompt, "text_elements": []any{}}}}
	params["approvalPolicy"] = policy
	if policy == "on-request" {
		params["approvalsReviewer"] = "user"
	}
	if domain.NamedModel(r.Model) {
		params["model"] = r.Model
	}
	if r.Effort != "" {
		params["effort"] = r.Effort
		if turn.Effort != r.Effort {
			// turn/start does not report the effective effort for an override.
			turn.Effort, c.effort = "", ""
		}
	}
	emit(domain.ProviderEvent{Kind: "thread.started", Session: turn.Session, Model: turn.Model, Effort: turn.Effort})
	if err := c.call("turn/start", params, nil, notify); err != nil {
		return finish(err)
	}
	for !turn.completed && !turn.failed {
		msg, err := c.read()
		if err != nil {
			return finish(err)
		}
		notify(msg)
	}
	c.totals = totals
	return finish(nil)
}

// The stable RPC may omit the local rollout path. When present, count only
// distinct response IDs with usage for this turn in the configured sessions root.
func codexModelResponses(sessionsDir, rolloutPath, threadID, turnID string) *int64 {
	if sessionsDir == "" || !filepath.IsAbs(rolloutPath) || threadID == "" || turnID == "" ||
		!strings.HasSuffix(filepath.Base(rolloutPath), "-"+threadID+".jsonl") {
		return nil
	}
	rootPath, err := filepath.EvalSymlinks(sessionsDir)
	if err != nil {
		return nil
	}
	path, err := filepath.EvalSymlinks(rolloutPath)
	if err != nil {
		return nil
	}
	rel, err := filepath.Rel(rootPath, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil
	}
	defer root.Close()
	info, err := root.Stat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	file, err := root.Open(rel)
	if err != nil {
		return nil
	}
	defer file.Close()
	const window = 4 << 20
	start := max(0, info.Size()-window)
	decoder := bufio.NewScanner(io.NewSectionReader(file, start, info.Size()-start))
	decoder.Buffer(make([]byte, 4096), window)
	if start != 0 {
		decoder.Scan()
	} // The tail window can start inside a JSON line.
	ids := make(map[string]bool)
	for decoder.Scan() {
		var event struct {
			Type    string
			Payload struct {
				Thread   string `json:"thread_id"`
				Turn     string `json:"turn_id"`
				Response string `json:"response_id"`
				Usage    json.RawMessage
			}
		}
		if json.Unmarshal(decoder.Bytes(), &event) == nil && event.Type == "token_usage_record" &&
			event.Payload.Thread == threadID && event.Payload.Turn == turnID && event.Payload.Response != "" &&
			len(event.Payload.Usage) > 0 && string(event.Payload.Usage) != "null" {
			ids[event.Payload.Response] = true
		}
	}
	if len(ids) == 0 {
		return nil
	}
	count := int64(len(ids))
	return &count
}
