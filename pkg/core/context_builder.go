package core

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
	"github.com/wax0629/eri/pkg/core/tool"
)

const contextSectionSeparator = "\n\n"

// ContextBuilderConfig configures a 4-layer ContextBuilder.
// Store is required; Tools, FilterOpts, SystemPrompt, and Hooks are optional.
type ContextBuilderConfig struct {
	Store        *store.Store
	Tools        *tool.Registry
	FilterOpts   []tool.FilterOption
	SystemPrompt string
	Hooks        []ContextHook
}

// BuildRequestInput supplies per-step state used to assemble a provider-safe
// model.GenerateRequest across Layers 1 through 4.
type BuildRequestInput struct {
	Session         store.Session
	Run             store.Run
	StepNo          int
	ModelSpec       model.ModelSpec
	DesiredThinking model.ThinkingLevel
	Layer4Prompts   []string
}

// ContextBuilder assembles a 4-layer model.GenerateRequest before each inference step
// while preserving Issue #5 §3.2 Invariant #5:
//   - Layer 1 (System + Tools) stays byte-stable and strictly free of dynamic per-step values;
//   - Layer 2 (anchored compaction summary) is injected ahead of history without altering Layer 1;
//   - Layer 3 (session history) is deep-copied, hook-transformed read-only, and cleaned via
//     model.TransformMessages without mutating persisted database rows;
//   - Layer 4 (dynamic environment entries and per-step prompts) is isolated at the message tail.
//
// ContextBuilder is immutable after construction and safe for concurrent use.
type ContextBuilder struct {
	store        *store.Store
	tools        *tool.Registry
	filterOpts   []tool.FilterOption
	systemPrompt string
	hooks        []ContextHook
}

// NewContextBuilder validates and defensively copies cfg into an immutable ContextBuilder.
func NewContextBuilder(cfg ContextBuilderConfig) (*ContextBuilder, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("%w: store is nil", ErrInvalidConfig)
	}

	var filterOpts []tool.FilterOption
	for _, opt := range cfg.FilterOpts {
		if opt != nil {
			filterOpts = append(filterOpts, opt)
		}
	}

	var hooks []ContextHook
	for _, h := range cfg.Hooks {
		if !isNilValue(h) {
			hooks = append(hooks, h)
		}
	}

	return &ContextBuilder{
		store:        cfg.Store,
		tools:        cfg.Tools,
		filterOpts:   filterOpts,
		systemPrompt: cfg.SystemPrompt,
		hooks:        hooks,
	}, nil
}

// Build assembles a provider-safe model.GenerateRequest for the current step.
//
// Assembly order:
//   - Layer 1: base SystemPrompt + non-empty ContextHook.Layer1Segments joined by "\n\n"
//     into GenerateRequest.System, plus lexicographically sorted compact tool definitions
//     filtered by Run.ToolProfile into GenerateRequest.Tools.
//   - Layer 2: non-empty ContextHook.Layer2Summary segments joined by "\n\n" and prepended
//     as a single user message immediately before Layer 3 history.
//   - Layer 3: persisted session messages deep-copied via ToModelMessage, passed read-only
//     through ContextHooks (allowing read-only view replacement via non-nil Layer3Messages),
//     and sanitized for in.ModelSpec via model.TransformMessages.
//   - Layer 4: non-empty ContextHook.Layer4Entries (in hook registration order) followed by
//     non-empty in.Layer4Prompts (in input order), joined by "\n\n" and appended as a single
//     user message at the tail of GenerateRequest.Messages.
func (b *ContextBuilder) Build(ctx context.Context, in BuildRequestInput) (model.GenerateRequest, error) {
	if b == nil || b.store == nil {
		return model.GenerateRequest{}, fmt.Errorf("%w: context builder is nil", ErrInvalidConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return model.GenerateRequest{}, err
	}
	if err := validateBuildInput(in); err != nil {
		return model.GenerateRequest{}, err
	}

	tools, err := b.filterTools(tool.ToolProfile(in.Run.ToolProfile))
	if err != nil {
		return model.GenerateRequest{}, err
	}

	storedMsgs, err := b.store.ListMessages(ctx, in.Session.ID)
	if err != nil {
		return model.GenerateRequest{}, fmt.Errorf("list session messages: %w", err)
	}
	layer3 := make([]model.Message, len(storedMsgs))
	for i := range storedMsgs {
		layer3[i] = storedMsgs[i].ToModelMessage()
	}

	layer1 := appendNonEmpty(nil, b.systemPrompt)
	var layer2 []string
	var layer4 []string
	targetSpec := in.ModelSpec.Clone()

	for i, hook := range b.hooks {
		if err := ctx.Err(); err != nil {
			return model.GenerateRequest{}, err
		}
		contrib, err := hook.BuildContext(ctx, ContextHookInput{
			Session:   cloneSession(in.Session),
			Run:       cloneRun(in.Run),
			StepNo:    in.StepNo,
			ModelSpec: targetSpec.Clone(),
			Messages:  model.CloneMessages(layer3),
		})
		if err != nil {
			return model.GenerateRequest{}, fmt.Errorf("context hook[%d]: %w", i, err)
		}
		layer1 = appendNonEmpty(layer1, contrib.Layer1Segments...)
		layer2 = appendNonEmpty(layer2, contrib.Layer2Summary)
		if contrib.Layer3Messages != nil {
			layer3 = model.CloneMessages(contrib.Layer3Messages)
		}
		layer4 = appendNonEmpty(layer4, contrib.Layer4Entries...)
	}
	layer4 = appendNonEmpty(layer4, in.Layer4Prompts...)

	transformed := model.TransformMessages(layer3, targetSpec)
	messages := make([]model.Message, 0, len(transformed)+2)
	if len(layer2) > 0 {
		messages = append(messages, textUserMessage(strings.Join(layer2, contextSectionSeparator)))
	}
	messages = append(messages, transformed...)
	if len(layer4) > 0 {
		messages = append(messages, textUserMessage(strings.Join(layer4, contextSectionSeparator)))
	}

	return model.GenerateRequest{
		Model:         targetSpec,
		System:        strings.Join(layer1, contextSectionSeparator),
		Messages:      messages,
		Tools:         tools,
		ThinkingLevel: model.ClampThinkingLevel(targetSpec, in.DesiredThinking),
		Metadata: map[string]string{
			model.MetadataKeyPurpose: string(model.UsagePurposeMain),
		},
	}, nil
}

func (b *ContextBuilder) filterTools(profile tool.ToolProfile) ([]model.ToolDefinition, error) {
	if b.tools == nil {
		if profile != "" && !profile.IsValid() {
			return nil, fmt.Errorf("filter tool definitions: %w: %q", tool.ErrInvalidProfile, profile)
		}
		return nil, nil
	}
	defs, err := b.tools.FilterModelDefinitions(profile, b.filterOpts...)
	if err != nil {
		return nil, fmt.Errorf("filter tool definitions: %w", err)
	}
	if len(defs) == 0 {
		return nil, nil
	}
	return defs, nil
}

func validateBuildInput(in BuildRequestInput) error {
	if strings.TrimSpace(in.Session.ID) == "" {
		return fmt.Errorf("%w: session id is required", store.ErrInvalidInput)
	}
	if in.StepNo < 0 {
		return fmt.Errorf("%w: step_no must be >= 0, got %d", store.ErrInvalidInput, in.StepNo)
	}
	if in.Run.SessionID != "" && in.Run.SessionID != in.Session.ID {
		return fmt.Errorf("%w: run session_id %q does not match session %q", store.ErrInvalidInput, in.Run.SessionID, in.Session.ID)
	}
	return nil
}

func appendNonEmpty(dst []string, items ...string) []string {
	for _, s := range items {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			dst = append(dst, trimmed)
		}
	}
	return dst
}

func textUserMessage(text string) model.Message {
	return model.Message{
		Role: model.RoleUser,
		Content: []model.ContentBlock{
			{Type: model.BlockTypeText, Text: text},
		},
	}
}

func cloneSession(s store.Session) store.Session {
	cp := s
	cp.Metadata = bytes.Clone(s.Metadata)
	cp.ArchivedAt = cloneTimePtr(s.ArchivedAt)
	return cp
}

func cloneRun(r store.Run) store.Run {
	cp := r
	cp.UsageTotal = r.UsageTotal.Clone()
	cp.Metadata = bytes.Clone(r.Metadata)
	cp.StartedAt = cloneTimePtr(r.StartedAt)
	cp.FinishedAt = cloneTimePtr(r.FinishedAt)
	return cp
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}
