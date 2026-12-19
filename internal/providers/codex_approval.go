package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"kapell/internal/domain"
	"kapell/internal/workspace"
)

func codexApprovalPolicy(r domain.Request) string {
	if r.Write && r.Approve != nil {
		return "on-request"
	}
	return "never"
}

type codexApprovalParams struct {
	ThreadID, TurnID, ItemID, Kind, Command, Cwd, Reason, GrantRoot string
	EnvironmentID                                                   string
	Permissions, AdditionalPermissions, NetworkApprovalContext      json.RawMessage
	AvailableDecisions                                              []json.RawMessage
}

func approvalObject(raw json.RawMessage) string {
	var b bytes.Buffer
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || json.Indent(&b, raw, "", "  ") != nil {
		return ""
	}
	return b.String()
}

func approvalFileInWorktree(root, path string) bool {
	if root == "" || path == "" {
		return false
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || workspace.Sensitive(rel) {
		return false
	}
	current := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return true
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

func codexApproval(ctx context.Context, r domain.Request, msg codexRPCMessage, thread, turn string, started bool, items map[string]codexItem, emit func(domain.ProviderEvent)) (any, bool) {
	var kind string
	switch msg.Method {
	case "item/commandExecution/requestApproval":
		kind = "Command"
	case "item/fileChange/requestApproval":
		kind = "File changes"
	case "item/permissions/requestApproval":
		kind = "Additional permissions"
	default:
		return nil, false
	}
	denied := func(decision domain.ApprovalDecision) any {
		if kind == "Additional permissions" {
			return map[string]any{"permissions": map[string]any{}, "scope": "turn"}
		}
		return map[string]any{"decision": decision}
	}
	var p codexApprovalParams
	if !started || thread == "" || turn == "" || r.Approve == nil || !r.Write || ctx.Err() != nil ||
		json.Unmarshal(msg.Params, &p) != nil || p.ThreadID != thread || p.TurnID != turn || p.ItemID == "" {
		return denied(domain.Decline), true
	}

	var details strings.Builder
	var patchPaths []string
	allow, session := true, false
	switch kind {
	case "Command":
		fmt.Fprintln(&details, "Command")
		fmt.Fprintln(&details, strconv.QuoteToGraphic(p.Command))
		fmt.Fprintln(&details, "Approval may allow execution outside the sandbox.")
		network := approvalObject(p.NetworkApprovalContext)
		extra := approvalObject(p.AdditionalPermissions)
		if network != "" {
			fmt.Fprintln(&details, "Network request\n"+network)
		}
		if extra != "" {
			fmt.Fprintln(&details, "Additional permissions\n"+extra)
		}
		allow = (p.Command != "" || network != "") && (p.Kind == "" || p.Kind == "command" || p.Kind == "humanCommand")
		session = p.Command != "" && network == "" && extra == "" && (p.Kind == "" || p.Kind == "command")
	case "File changes":
		item := items[p.ItemID]
		allow = len(item.Changes) > 0 && p.GrantRoot == ""
		for _, change := range item.Changes {
			patchPaths = append(patchPaths, change.Path)
			if !approvalFileInWorktree(r.Directory, change.Path) ||
				(change.Kind.Type != "add" && change.Kind.Type != "delete" && change.Kind.Type != "update") ||
				(change.Kind.MovePath != "" && change.Kind.Type != "update") {
				allow = false
			}
			fmt.Fprintln(&details, "File "+strconv.QuoteToGraphic(change.Path)+" · "+change.Kind.Type)
			if change.Kind.MovePath != "" {
				patchPaths = append(patchPaths, change.Kind.MovePath)
				fmt.Fprintln(&details, "Move to "+strconv.QuoteToGraphic(change.Kind.MovePath))
				if !approvalFileInWorktree(r.Directory, change.Kind.MovePath) {
					allow = false
				}
			}
			for _, line := range strings.Split(change.Diff, "\n") {
				if strings.IndexFunc(line, func(r rune) bool { return !unicode.IsGraphic(r) }) >= 0 {
					line = strconv.QuoteToGraphic(line)
				}
				fmt.Fprintln(&details, line)
			}
		}
		if p.GrantRoot != "" {
			fmt.Fprintln(&details, "Requested session root "+strconv.QuoteToGraphic(p.GrantRoot))
		}
	case "Additional permissions":
		var profile map[string]json.RawMessage
		allow = json.Unmarshal(p.Permissions, &profile) == nil && len(profile) > 0
		for key := range profile {
			if key != "fileSystem" && key != "network" {
				allow = false
			}
		}
		fmt.Fprintln(&details, "Requested permission profile")
		fmt.Fprintln(&details, approvalObject(p.Permissions))
		fmt.Fprintln(&details, "If granted, these additional rights last for this turn.")
	}
	if p.Reason != "" {
		fmt.Fprintln(&details, "Reason")
		fmt.Fprintln(&details, strconv.QuoteToGraphic(p.Reason))
	}
	if p.Cwd != "" {
		fmt.Fprintln(&details, "Working directory")
		fmt.Fprintln(&details, strconv.QuoteToGraphic(p.Cwd))
	} else {
		fmt.Fprintln(&details, "Task worktree (working directory not reported)")
		fmt.Fprintln(&details, strconv.QuoteToGraphic(r.Directory))
	}
	if p.EnvironmentID != "" {
		fmt.Fprintln(&details, "Environment "+strconv.QuoteToGraphic(p.EnvironmentID))
	}
	preview := details.String()
	clean := workspace.Clean(preview)
	if !allow || clean != preview || len(clean) > 65536 {
		allow, session = false, false
		clean = workspace.Limit(clean, 64500) + "\nApproval unavailable: the full request cannot be safely reviewed within the task policy."
	}
	choices := make([]domain.ApprovalDecision, 0, 4)
	available := func(decision domain.ApprovalDecision) bool {
		if p.AvailableDecisions == nil {
			return true
		}
		for _, value := range p.AvailableDecisions {
			var offered string
			if json.Unmarshal(value, &offered) == nil && offered == string(decision) {
				return true
			}
		}
		return false
	}
	if allow && available(domain.ApproveOnce) {
		choices = append(choices, domain.ApproveOnce)
	}
	if session && available(domain.ApproveSession) {
		choices = append(choices, domain.ApproveSession)
	}
	choices = append(choices, domain.Decline, domain.CancelApproval)
	request := domain.ApprovalRequest{Kind: kind, Details: clean, Choices: choices}
	decision := r.Approve(ctx, request)
	if ctx.Err() != nil {
		decision = domain.CancelApproval
	} else if !request.Allows(decision) {
		decision = domain.Decline
	}
	if decision == domain.ApproveOnce {
		for _, path := range patchPaths {
			if !approvalFileInWorktree(r.Directory, path) {
				decision = domain.Decline
				if emit != nil {
					emit(domain.ProviderEvent{Kind: "approval.denied", Text: "File paths changed during review. The requested grant was withheld."})
				}
				break
			}
		}
	}
	if kind == "Additional permissions" {
		if decision == domain.ApproveOnce {
			return map[string]any{"permissions": p.Permissions, "scope": "turn"}, true
		}
		return denied(decision), true
	}
	return map[string]any{"decision": decision}, true
}
