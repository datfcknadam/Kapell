package providers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"kapell/internal/domain"
)

func TestCodexApprovalBindsDecisionsToCurrentTurn(t *testing.T) {
	dir := t.TempDir()
	var seen domain.ApprovalRequest
	calls := 0
	req := domain.Request{Write: true, Directory: dir, Approve: func(_ context.Context, request domain.ApprovalRequest) domain.ApprovalDecision {
		calls++
		seen = request
		return domain.ApproveOnce
	}}
	message := codexRPCMessage{Method: "item/commandExecution/requestApproval",
		Params: json.RawMessage(`{"threadId":"thread","turnId":"turn","itemId":"command","command":"go test ./...","cwd":"/work","reason":"cache access"}`)}
	result, handled := codexApproval(t.Context(), req, message, "thread", "turn", true, nil, nil)
	if !handled || result.(map[string]any)["decision"] != domain.ApproveOnce || calls != 1 ||
		!strings.Contains(seen.Details, "go test ./...") || !seen.Allows(domain.ApproveSession) {
		t.Fatal(result, seen)
	}
	req.Approve = func(context.Context, domain.ApprovalRequest) domain.ApprovalDecision { return domain.ApproveSession }
	result, _ = codexApproval(t.Context(), req, message, "thread", "turn", true, nil, nil)
	if result.(map[string]any)["decision"] != domain.ApproveSession {
		t.Fatal("session-scoped decision was not requested", result)
	}
	result, handled = codexApproval(t.Context(), req, message, "thread", "wrong-turn", true, nil, nil)
	if !handled || result.(map[string]any)["decision"] != domain.Decline || calls != 1 {
		t.Fatal("stale request reached user", result, calls)
	}
	ctx, cancel := context.WithCancel(t.Context())
	req.Approve = func(context.Context, domain.ApprovalRequest) domain.ApprovalDecision {
		cancel()
		return domain.ApproveOnce
	}
	result, _ = codexApproval(ctx, req, message, "thread", "turn", true, nil, nil)
	if result.(map[string]any)["decision"] != domain.CancelApproval {
		t.Fatal("expired approval granted", result)
	}
}

func TestCodexRejectsAutomaticApprovalReviewer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires /bin/sh")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "codex-fixture")
	script := `#!/bin/sh
set -eu
IFS= read -r message
echo '{"id":1,"result":{}}'
IFS= read -r message
IFS= read -r message
echo '{"id":2,"result":{"model":"gpt-6-luna","approvalPolicy":"on-request","approvalsReviewer":"auto_review","thread":{"id":"fixture-thread"}}}'
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	a := adapter{config: domain.ProviderConfig{Command: path}}
	req := domain.Request{Directory: dir, Write: true, Model: domain.GPT6Luna,
		Approve: func(context.Context, domain.ApprovalRequest) domain.ApprovalDecision {
			t.Error("unverified approval reviewer reached user")
			return domain.Decline
		}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rpc, err := a.openCodexAppServer(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.close()
	_, err = rpc.runTurn(ctx, req, func(domain.ProviderEvent) {})
	if err == nil || !strings.Contains(err.Error(), "did not confirm user-controlled approval policy") {
		t.Fatal(err)
	}
}

func TestCodexPermissionProfileUsesExactTurnScope(t *testing.T) {
	profile := `{"fileSystem":{"write":["/tmp/specific-cache"]},"network":{"enabled":false}}`
	msg := codexRPCMessage{Method: "item/permissions/requestApproval",
		Params: json.RawMessage(`{"threadId":"thread","turnId":"turn","itemId":"permissions","cwd":"/work","permissions":` + profile + `}`)}
	req := domain.Request{Write: true, Directory: t.TempDir(), Approve: func(_ context.Context, request domain.ApprovalRequest) domain.ApprovalDecision {
		if !request.Allows(domain.ApproveOnce) || request.Allows(domain.ApproveSession) || !strings.Contains(request.Details, "/tmp/specific-cache") {
			t.Fatal(request)
		}
		return domain.ApproveOnce
	}}
	result, _ := codexApproval(t.Context(), req, msg, "thread", "turn", true, nil, nil)
	got := result.(map[string]any)
	if string(got["permissions"].(json.RawMessage)) != profile || got["scope"] != "turn" {
		t.Fatal("permission grant did not match request", got)
	}
	req.Approve = func(context.Context, domain.ApprovalRequest) domain.ApprovalDecision { return domain.ApproveSession }
	result, _ = codexApproval(t.Context(), req, msg, "thread", "turn", true, nil, nil)
	if len(result.(map[string]any)["permissions"].(map[string]any)) != 0 {
		t.Fatal("unsupported decision granted permissions")
	}
}

func TestCodexFileApprovalCannotEscapeTaskWorktree(t *testing.T) {
	root := t.TempDir()
	if !approvalFileInWorktree(root, "new/file.go") || approvalFileInWorktree(root, "../other.go") ||
		approvalFileInWorktree(root, ".git/config") {
		t.Fatal("file approval escaped worktree boundaries")
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(t.TempDir(), filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		if approvalFileInWorktree(root, "link/outside.go") {
			t.Fatal("symlink escaped worktree boundaries")
		}
	}
	var item codexItem
	if err := json.Unmarshal([]byte(`{"id":"patch","type":"fileChange","changes":[{"path":"file.go","diff":"+new","kind":{"type":"update","move_path":"../out.go"}}]}`), &item); err != nil {
		t.Fatal(err)
	}
	req := domain.Request{Write: true, Directory: root, Approve: func(_ context.Context, request domain.ApprovalRequest) domain.ApprovalDecision {
		if !slices.Equal(request.Choices, []domain.ApprovalDecision{domain.Decline, domain.CancelApproval}) {
			t.Fatal("unsafe file move was offered for approval", request)
		}
		return domain.ApproveOnce
	}}
	msg := codexRPCMessage{Method: "item/fileChange/requestApproval", Params: json.RawMessage(`{"threadId":"thread","turnId":"turn","itemId":"patch"}`)}
	result, _ := codexApproval(t.Context(), req, msg, "thread", "turn", true, map[string]codexItem{"patch": item}, nil)
	if result.(map[string]any)["decision"] != domain.Decline {
		t.Fatal(result)
	}
}

func TestCodexAppServerApprovalRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires /bin/sh")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "codex-fixture")
	script := `#!/bin/sh
set -eu
case " $* " in *" -a on-request "*'approvals_reviewer="user"'*) ;; *) exit 2;; esac
IFS= read -r message
echo '{"id":1,"result":{}}'
IFS= read -r message
IFS= read -r message
case "$message" in *'"approvalPolicy":"on-request"'*'"approvalsReviewer":"user"'*) ;; *) exit 3;; esac
echo '{"id":2,"result":{"model":"gpt-6-luna","approvalPolicy":"on-request","approvalsReviewer":"user","thread":{"id":"fixture-thread"}}}'
IFS= read -r message
case "$message" in *'"approvalPolicy":"on-request"'*'"approvalsReviewer":"user"'*) ;; *) exit 4;; esac
echo '{"id":3,"result":{"turn":{"id":"fixture-turn"}}}'
echo '{"method":"turn/started","params":{"threadId":"fixture-thread","turn":{"id":"fixture-turn"}}}'
echo '{"id":"approval-42","method":"item/commandExecution/requestApproval","params":{"threadId":"fixture-thread","turnId":"fixture-turn","itemId":"cmd","command":"go test ./..."}}'
IFS= read -r message
case "$message" in *'"id":"approval-42"'*'"decision":"accept"'*) ;; *) exit 5;; esac
echo '{"method":"item/completed","params":{"threadId":"fixture-thread","turnId":"fixture-turn","item":{"type":"agentMessage","phase":"final_answer","text":"Approved by fixture"}}}'
echo '{"method":"turn/completed","params":{"threadId":"fixture-thread","turn":{"id":"fixture-turn","status":"completed"}}}'
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	a := adapter{config: domain.ProviderConfig{Command: path}}
	calls := 0
	req := domain.Request{Directory: dir, Write: true, Model: domain.GPT6Luna, Approve: func(_ context.Context, request domain.ApprovalRequest) domain.ApprovalDecision {
		calls++
		return domain.ApproveOnce
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rpc, err := a.openCodexAppServer(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.close()
	response, err := rpc.runTurn(ctx, req, func(domain.ProviderEvent) {})
	if err != nil || calls != 1 || response.Text != "Approved by fixture" {
		t.Fatal(response, calls, err)
	}
}
