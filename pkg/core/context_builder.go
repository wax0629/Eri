package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const contextSectionSeparator = "\n\n"

// ContextBuilderConfig configures a 4-layer ContextBuilder.
// Store is required; Tools, FilterOpts, SystemPrompt, and Hooks are optional.
type ContextBuilderConfig struct {
	Store        *store.Store
	Attachments  AttachmentReader
	Tools        *Registry
	FilterOpts   []FilterOption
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
	Provider        model.Provider
	DesiredThinking model.ThinkingLevel
	Layer4Prompts   []string
}

// BuildRequestResult holds the assembled model.GenerateRequest together with any auxiliary
// model.UsageRecord items (such as purpose="compaction" summary calls) returned by ContextHooks
// and ordered MessageLayers describing the Layer 2/3/4 origin of each message in Request.Messages.
type BuildRequestResult struct {
	Request           model.GenerateRequest
	ExtraUsageRecords []model.UsageRecord
	MessageLayers     []model.MessageLayerSpan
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
	attachments  AttachmentReader
	tools        *Registry
	filterOpts   []FilterOption
	systemPrompt string
	hooks        []ContextHook
}

// NewContextBuilder validates and defensively copies cfg into an immutable ContextBuilder.
func NewContextBuilder(cfg ContextBuilderConfig) (*ContextBuilder, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("%w: store is nil", ErrInvalidConfig)
	}

	var filterOpts []FilterOption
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

	var attachments AttachmentReader
	if !isNilValue(cfg.Attachments) {
		attachments = cfg.Attachments
	}

	return &ContextBuilder{
		store:        cfg.Store,
		attachments:  attachments,
		tools:        cfg.Tools,
		filterOpts:   filterOpts,
		systemPrompt: cfg.SystemPrompt,
		hooks:        hooks,
	}, nil
}

// Build assembles a provider-safe model.GenerateRequest for the current step.
// Callers that also need auxiliary ContextHook usage records (such as compaction calls)
// should use BuildWithResult.
func (b *ContextBuilder) Build(ctx context.Context, in BuildRequestInput) (model.GenerateRequest, error) {
	res, err := b.BuildWithResult(ctx, in)
	return res.Request, err
}

// BuildWithResult assembles a provider-safe model.GenerateRequest for the current step
// and collects any ExtraUsageRecords emitted by ContextHooks. Even if a hook returns an
// error (such as ErrContextExhausted after a compaction call), any ExtraUsageRecords
// produced before or alongside the failure are preserved in the returned result.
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
func (b *ContextBuilder) BuildWithResult(ctx context.Context, in BuildRequestInput) (BuildRequestResult, error) {
	if b == nil || b.store == nil {
		return BuildRequestResult{}, fmt.Errorf("%w: context builder is nil", ErrInvalidConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return BuildRequestResult{}, err
	}
	if err := validateBuildInput(in); err != nil {
		return BuildRequestResult{}, err
	}

	tools, err := b.filterTools(ToolProfile(in.Run.ToolProfile))
	if err != nil {
		return BuildRequestResult{}, err
	}

	storedMsgs, err := b.store.ListMessages(ctx, in.Session.ID)
	if err != nil {
		return BuildRequestResult{}, fmt.Errorf("list session messages: %w", err)
	}
	layer3 := make([]model.Message, len(storedMsgs))
	for i := range storedMsgs {
		layer3[i] = storedMsgs[i].ToModelMessage()
	}

	layer1 := appendNonEmpty(nil, b.systemPrompt)
	var layer2 []string
	var layer4 []string
	var extraUsage []model.UsageRecord
	targetSpec := in.ModelSpec.Clone()

	for i, hook := range b.hooks {
		if err := ctx.Err(); err != nil {
			return BuildRequestResult{ExtraUsageRecords: extraUsage}, err
		}
		hookLayer4 := appendNonEmpty(slices.Clone(layer4), in.Layer4Prompts...)
		contrib, err := hook.BuildContext(ctx, ContextHookInput{
			Session:        cloneSession(in.Session),
			Run:            cloneRun(in.Run),
			StepNo:         in.StepNo,
			ModelSpec:      targetSpec.Clone(),
			Provider:       in.Provider,
			Messages:       model.CloneMessages(layer3),
			StoredMessages: cloneStoredMessages(storedMsgs),
			Layer1System:   strings.Join(layer1, contextSectionSeparator),
			Tools:          cloneToolDefinitions(tools),
			Layer4Prompts:  hookLayer4,
		})
		for _, rec := range contrib.ExtraUsageRecords {
			extraUsage = append(extraUsage, rec.Clone())
		}
		if err != nil {
			return BuildRequestResult{ExtraUsageRecords: extraUsage}, fmt.Errorf("context hook[%d]: %w", i, err)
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
	if err := b.hydrateAttachments(ctx, transformed); err != nil {
		return BuildRequestResult{ExtraUsageRecords: extraUsage}, err
	}
	messages := make([]model.Message, 0, len(transformed)+2)
	messageLayers := make([]model.MessageLayerSpan, 0, len(transformed)+2)
	if len(layer2) > 0 {
		msg := textUserMessage(strings.Join(layer2, contextSectionSeparator))
		messageLayers = append(messageLayers, model.MessageLayerSpan{
			Index: len(messages), Layer: 2, Role: msg.Role, BlockCount: len(msg.Content),
		})
		messages = append(messages, msg)
	}
	for _, msg := range transformed {
		messageLayers = append(messageLayers, model.MessageLayerSpan{
			Index: len(messages), Layer: 3, Role: msg.Role, BlockCount: len(msg.Content),
		})
		messages = append(messages, msg)
	}
	if len(layer4) > 0 {
		msg := textUserMessage(strings.Join(layer4, contextSectionSeparator))
		messageLayers = append(messageLayers, model.MessageLayerSpan{
			Index: len(messages), Layer: 4, Role: msg.Role, BlockCount: len(msg.Content),
		})
		messages = append(messages, msg)
	}

	meta := map[string]string{
		model.MetadataKeyPurpose: string(model.UsagePurposeMain),
	}
	if in.Session.ID != "" {
		meta[model.MetadataKeySessionID] = in.Session.ID
	}
	if in.Run.ID != "" {
		meta[model.MetadataKeyRunID] = in.Run.ID
	}
	if in.StepNo > 0 {
		meta[model.MetadataKeyStepNo] = strconv.Itoa(in.StepNo)
	}
	if rawLayerMap := encodeMessageLayerMap(messageLayers); rawLayerMap != "" {
		meta[model.MetadataKeyLayerMap] = rawLayerMap
	}

	return BuildRequestResult{
		Request: model.GenerateRequest{
			Model:         targetSpec,
			System:        strings.Join(layer1, contextSectionSeparator),
			Messages:      messages,
			Tools:         tools,
			ThinkingLevel: model.ClampThinkingLevel(targetSpec, in.DesiredThinking),
			Metadata:      meta,
		},
		ExtraUsageRecords: extraUsage,
		MessageLayers:     messageLayers,
	}, nil
}

func encodeMessageLayerMap(spans []model.MessageLayerSpan) string {
	if len(spans) == 0 {
		return ""
	}
	raw, err := json.Marshal(spans)
	if err != nil {
		return ""
	}
	return string(raw)
}

func appendLayer4PromptsToRequest(req *model.GenerateRequest, spans []model.MessageLayerSpan, prompts []string) {
	cleaned := appendNonEmpty(nil, prompts...)
	if req == nil || len(cleaned) == 0 {
		return
	}

	// Preserve the single trailing Layer 4 user message invariant and deduplicate repeated
	// notices (such as WatchdogUnknownCostWarn emitted in both BeforeStep and AfterContextBuild).
	if len(spans) > 0 && spans[len(spans)-1].Layer == 4 && len(req.Messages) == len(spans) {
		lastIdx := len(req.Messages) - 1
		if req.Messages[lastIdx].Role == model.RoleUser &&
			len(req.Messages[lastIdx].Content) > 0 &&
			req.Messages[lastIdx].Content[0].Type == model.BlockTypeText {
			existingText := req.Messages[lastIdx].Content[0].Text
			seen := make(map[string]struct{})
			for _, part := range strings.Split(existingText, contextSectionSeparator) {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					seen[trimmed] = struct{}{}
				}
			}
			var additions []string
			for _, p := range cleaned {
				if _, dup := seen[p]; dup {
					continue
				}
				seen[p] = struct{}{}
				additions = append(additions, p)
			}
			if len(additions) == 0 {
				return
			}
			req.Messages[lastIdx].Content[0].Text = existingText + contextSectionSeparator + strings.Join(additions, contextSectionSeparator)
			return
		}
	}

	seen := make(map[string]struct{}, len(cleaned))
	unique := make([]string, 0, len(cleaned))
	for _, p := range cleaned {
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		unique = append(unique, p)
	}
	msg := textUserMessage(strings.Join(unique, contextSectionSeparator))
	updatedSpans := slices.Clone(spans)
	updatedSpans = append(updatedSpans, model.MessageLayerSpan{
		Index: len(req.Messages), Layer: 4, Role: msg.Role, BlockCount: len(msg.Content),
	})
	req.Messages = append(req.Messages, msg)
	if req.Metadata == nil {
		req.Metadata = make(map[string]string)
	}
	if rawLayerMap := encodeMessageLayerMap(updatedSpans); rawLayerMap != "" {
		req.Metadata[model.MetadataKeyLayerMap] = rawLayerMap
	}
}

func (b *ContextBuilder) hydrateAttachments(ctx context.Context, msgs []model.Message) error {
	type cachedAttachment struct {
		data []byte
		mime string
	}
	var cache map[string]cachedAttachment
	for i := range msgs {
		for j := range msgs[i].Content {
			blk := &msgs[i].Content[j]
			if blk.Type != model.BlockTypeMedia || blk.Media == nil || !isAttachmentURI(blk.Media.URL) {
				continue
			}
			id, err := ParseAttachmentURI(blk.Media.URL)
			if err != nil {
				return err
			}
			if cached, ok := cache[id]; ok {
				blk.Media.Data = bytes.Clone(cached.data)
				blk.Media.MIME = cached.mime
				blk.Media.URL = ""
				continue
			}
			if b.attachments == nil {
				return fmt.Errorf("%w: attachment reader is required to hydrate %s", ErrInvalidConfig, blk.Media.URL)
			}
			data, meta, err := b.attachments.Read(ctx, id)
			if err != nil {
				return fmt.Errorf("hydrate attachment %s: %w", id, err)
			}
			if cache == nil {
				cache = make(map[string]cachedAttachment)
			}
			cache[id] = cachedAttachment{data: data, mime: meta.MIME}
			blk.Media.Data = bytes.Clone(data)
			blk.Media.MIME = meta.MIME
			blk.Media.URL = ""
		}
	}
	return nil
}

func (b *ContextBuilder) filterTools(profile ToolProfile) ([]model.ToolDefinition, error) {
	if b.tools == nil {
		if profile != "" && !profile.IsValid() {
			return nil, fmt.Errorf("filter tool definitions: %w: %q", ErrInvalidProfile, profile)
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

func cloneStoredMessages(src []store.StoredMessage) []store.StoredMessage {
	if len(src) == 0 {
		return nil
	}
	dst := make([]store.StoredMessage, len(src))
	for i := range src {
		cp := src[i]
		if src[i].Content != nil {
			cp.Content = make([]model.ContentBlock, len(src[i].Content))
			for j := range src[i].Content {
				cp.Content[j] = src[i].Content[j].Clone()
			}
		}
		cp.Usage = src[i].Usage.Clone()
		cp.Cost = src[i].Cost.Clone()
		cp.Metadata = bytes.Clone(src[i].Metadata)
		dst[i] = cp
	}
	return dst
}

func cloneToolDefinitions(src []model.ToolDefinition) []model.ToolDefinition {
	if len(src) == 0 {
		return nil
	}
	dst := make([]model.ToolDefinition, len(src))
	for i := range src {
		dst[i] = src[i].Clone()
	}
	return dst
}
