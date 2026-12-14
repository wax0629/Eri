package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wax0629/eri/pkg/core"
	"github.com/wax0629/eri/pkg/core/store"
)

const policyHookName = "workspace"

// NewPolicyHook returns a concurrency-safe core.PolicyHook that enforces workspace binding,
// one-time trust / immediate revocation, dedicated-directory non-fallback (#5 §3.2 #3),
// and path-escape guards for any tool call whose ResolvedTarget carries the "workspace:" prefix.
//
// Non-workspace targets (such as "blob:", "web:", "memory:", "skill:", or empty targets) are
// passed through with PolicyAllow so pure chat and non-workspace tools remain unaffected.
func NewPolicyHook(mgr *Manager) core.PolicyHook {
	return core.PolicyHookFunc(func(ctx context.Context, req core.PolicyRequest) (core.PolicyDecision, error) {
		c := ctxOrBG(ctx)
		if err := c.Err(); err != nil {
			return core.PolicyDecision{}, err
		}

		rawRel, isWorkspaceTarget := strings.CutPrefix(req.ResolvedTarget, TargetPrefix)
		if !isWorkspaceTarget {
			return core.PolicyDecision{Verdict: core.PolicyAllow, Hook: policyHookName}, nil
		}
		if mgr == nil || mgr.store == nil {
			return core.PolicyDecision{}, fmt.Errorf("%w: workspace manager is nil", ErrInvalidConfig)
		}
		if rawRel == "" {
			return workspaceDeny("workspace target path is empty", ReasonInvalidPath), nil
		}

		normRel, err := normalizeRelPath(rawRel, true)
		if err != nil {
			code := ReasonInvalidPath
			if errors.Is(err, ErrPathEscape) {
				code = ReasonPathEscape
			}
			return workspaceDeny(fmt.Sprintf("workspace target %q is not allowed: %v", req.ResolvedTarget, err), code), nil
		}

		sessionID := strings.TrimSpace(req.Call.SessionID)
		if sessionID == "" {
			return workspaceDeny("workspace access denied: missing session_id", ReasonWorkspaceUnbound), nil
		}

		resolved, err := mgr.ResolveSessionWorkspace(c, sessionID)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return core.PolicyDecision{}, err
			}
			return mapResolveErrorToPolicyDecision(err)
		}

		if err := verifyTargetWithinRoot(resolved, normRel); err != nil {
			if errors.Is(err, ErrPathEscape) {
				return workspaceDeny(fmt.Sprintf("workspace target %q escapes trusted root: %v", req.ResolvedTarget, err), ReasonPathEscape), nil
			}
			return mapResolveErrorToPolicyDecision(err)
		}

		return core.PolicyDecision{
			Verdict: core.PolicyAllow,
			Hook:    policyHookName,
			Metadata: map[string]string{
				"workspace_scope": string(resolved.Source),
				"workspace_path":  normRel,
			},
		}, nil
	})
}

func mapResolveErrorToPolicyDecision(err error) (core.PolicyDecision, error) {
	switch {
	case errors.Is(err, ErrDedicatedWorkspaceMissing):
		return workspaceDeny("dedicated session workspace directory is missing or inaccessible; fallback is forbidden", ReasonDedicatedWorkspaceMissing), nil
	case errors.Is(err, ErrWorkspaceUntrusted):
		return workspaceDeny("workspace directory is not trusted or trust has been revoked", ReasonWorkspaceUntrusted), nil
	case errors.Is(err, ErrWorkspaceUnbound), errors.Is(err, store.ErrNotFound):
		return workspaceDeny("no local workspace directory is bound to this session or project", ReasonWorkspaceUnbound), nil
	case errors.Is(err, ErrWorkspaceMissing):
		return workspaceDeny("bound workspace directory is missing or inaccessible", ReasonWorkspaceMissing), nil
	case errors.Is(err, ErrInvalidInput):
		return workspaceDeny(fmt.Sprintf("invalid workspace access request: %v", err), ReasonInvalidPath), nil
	default:
		return core.PolicyDecision{}, err
	}
}

func verifyTargetWithinRoot(resolved ResolvedWorkspace, normRel string) error {
	root, err := os.OpenRoot(resolved.RootPath)
	if err != nil {
		if resolved.Dedicated {
			return fmt.Errorf("%w: open dedicated root: %w", ErrDedicatedWorkspaceMissing, err)
		}
		return fmt.Errorf("%w: open root: %w", ErrWorkspaceMissing, err)
	}
	defer func() { _ = root.Close() }()

	realRoot, err := filepath.EvalSymlinks(resolved.RootPath)
	if err != nil {
		if resolved.Dedicated {
			return fmt.Errorf("%w: resolve dedicated root: %w", ErrDedicatedWorkspaceMissing, err)
		}
		return fmt.Errorf("%w: resolve root: %w", ErrWorkspaceMissing, err)
	}
	_, err = resolveRelPathInRoot(root, filepath.Clean(realRoot), normRel, true)
	if err != nil {
		if errors.Is(err, ErrPathEscape) {
			return err
		}
		// Non-escape errors (such as ErrNotDirectory on a non-existent child beneath a file)
		// are left to the actual file operation rather than misclassified as workspace missing.
		return nil
	}
	return nil
}

func workspaceDeny(reason, code string) core.PolicyDecision {
	dec := core.DenyDecision(reason)
	dec.Hook = policyHookName
	dec.Metadata = map[string]string{"reason_code": code}
	return dec
}
