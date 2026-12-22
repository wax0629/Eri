package context

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

const (
	// DefaultSoftWindowCap is the default 272K effective context window soft cap (#5 §2.3 M3).
	DefaultSoftWindowCap int64 = model.DefaultContextWindow
	// DefaultOutputReserve is the fallback output reservation when ModelSpec.MaxOutput is unset.
	DefaultOutputReserve int64 = 8192
	// DefaultMaxOutputReserveCap bounds R_out so huge MaxOutput values never collapse context headroom.
	DefaultMaxOutputReserveCap int64 = 32768
	// DefaultSafetyBufferCap caps the default adaptive safety margin B_safe = min(20000, W_eff/8).
	DefaultSafetyBufferCap int64 = 20000
	// DefaultTier1TriggerRatio is the default unified trigger ratio (T1 = T2).
	DefaultTier1TriggerRatio = 1.0
	// DefaultMinReclaimFloor bounds early-trigger debounce from below when Tier1TriggerRatio < 1.0.
	DefaultMinReclaimFloor int64 = 1000
	// DefaultMinReclaimCap bounds early-trigger debounce from above when Tier1TriggerRatio < 1.0.
	DefaultMinReclaimCap int64 = 10000
	// DefaultTier1ProtectedTailCap caps the Tier 1 Layer 3 token-protected tail: min(40000, 0.25*T2).
	DefaultTier1ProtectedTailCap int64 = 40000
	// DefaultTier2ProtectedTailCap caps the Tier 2 Layer 3 token-protected tail: min(20000, 0.20*T2).
	DefaultTier2ProtectedTailCap int64 = 20000
	// DefaultMaskMinBytes is the default minimum tool_result payload size eligible for Tier 1 masking (> 2 KiB).
	DefaultMaskMinBytes = 2048
	// DefaultSummarySoftBudget caps the Tier 2 6-section anchored summary soft budget: min(0.10*T2, 4096).
	DefaultSummarySoftBudget int64 = 4096

	messageFramingTokens = 4
	blockFramingTokens   = 4
	toolFramingTokens    = 8
	mediaTokenFloor      = 1024
)

// WindowOverride configures per-model effective window or soft-cap overrides.
type WindowOverride struct {
	EffectiveWindow int64
	DisableSoftCap  bool
}

// Config configures thresholds, input estimation, Tier 1 masking, Tier 2 compaction, and persistence for Engine.
type Config struct {
	Store                                              *store.Store
	SoftWindowCap, SafetyBuffer, MinReclaimTokens      int64
	Tier1ProtectedTailTokens, Tier2ProtectedTailTokens int64
	SummarySoftBudgetTokens, MaxCompactionChunkTokens  int64
	DisableSoftCap                                     bool
	ModelWindowOverrides                               map[string]WindowOverride
	Tier1TriggerRatio                                  float64
	MaskMinBytes                                       int
	Clock                                              func() time.Time
}

func (c Config) validate() error {
	if c.SoftWindowCap < 0 || c.SafetyBuffer < 0 || c.MinReclaimTokens < 0 ||
		c.Tier1ProtectedTailTokens < 0 || c.Tier2ProtectedTailTokens < 0 ||
		c.SummarySoftBudgetTokens < 0 || c.MaxCompactionChunkTokens < 0 || c.MaskMinBytes < 0 ||
		math.IsNaN(c.Tier1TriggerRatio) || math.IsInf(c.Tier1TriggerRatio, 0) ||
		c.Tier1TriggerRatio < 0 || c.Tier1TriggerRatio > 1 {
		return fmt.Errorf("%w: negative threshold/mask setting or tier1 trigger ratio outside [0, 1]", ErrInvalidConfig)
	}
	for k, ov := range c.ModelWindowOverrides {
		if ov.EffectiveWindow < 0 {
			return fmt.Errorf("%w: model override %q effective_window must be >= 0", ErrInvalidConfig, k)
		}
	}
	return nil
}

func (c Config) normalized() Config {
	out := c
	out.SoftWindowCap = cmp.Or(out.SoftWindowCap, DefaultSoftWindowCap)
	out.Tier1TriggerRatio = cmp.Or(out.Tier1TriggerRatio, DefaultTier1TriggerRatio)
	out.MaskMinBytes = cmp.Or(out.MaskMinBytes, DefaultMaskMinBytes)
	if out.Clock == nil {
		out.Clock = func() time.Time { return time.Now().UTC() }
	}
	if len(c.ModelWindowOverrides) > 0 {
		out.ModelWindowOverrides = maps.Clone(c.ModelWindowOverrides)
	}
	return out
}

// Thresholds holds the computed physical compaction, Tier 1 masking, summary budget, and protected tail budgets.
type Thresholds struct {
	RawWindow, EffectiveWindow, OutputReserve, SafetyBuffer int64
	HardInputLimit, T1Mask, T2Compact, MinReclaimTokens     int64
	Tier1ProtectedTailTokens, Tier2ProtectedTailTokens      int64
	SummarySoftBudgetTokens                                 int64
}

// ComputeThresholds calculates W_eff, R_out, B_safe = min(20000, W_eff/8),
// T2 = W_eff - R_out - B_safe, T1 = T2 (or Tier1TriggerRatio * T2 with MinReclaimTokens debounce),
// and the Layer 3 token-protected tail budgets for spec under cfg.
func ComputeThresholds(spec model.ModelSpec, cfg Config) Thresholds {
	ncfg := cfg.normalized()
	rawW := int64(spec.ContextWindow)
	if rawW <= 0 {
		rawW = model.DefaultContextWindow
	}
	effW := resolveEffectiveWindow(spec, rawW, ncfg)
	rOut := int64(spec.MaxOutput)
	if rOut <= 0 {
		rOut = DefaultOutputReserve
	}
	rOut = min(rOut, DefaultMaxOutputReserveCap, effW/4)

	bSafe := ncfg.SafetyBuffer
	if bSafe == 0 {
		bSafe = min(DefaultSafetyBufferCap, effW/8)
	}
	if bSafe >= effW-rOut && effW > rOut {
		bSafe = (effW - rOut) / 2
	}

	t2 := max(int64(1), effW-rOut-bSafe)
	t1 := t2
	if ncfg.Tier1TriggerRatio < 1.0 {
		t1 = max(int64(1), min(int64(float64(t2)*ncfg.Tier1TriggerRatio), t2))
	}
	var minReclaim int64
	if t1 < t2 {
		minReclaim = ncfg.MinReclaimTokens
		if minReclaim == 0 {
			minReclaim = min(DefaultMinReclaimCap, max(DefaultMinReclaimFloor, int64(float64(t1)*0.08)))
		}
	}
	tier1Tail := cmp.Or(ncfg.Tier1ProtectedTailTokens, min(DefaultTier1ProtectedTailCap, t2/4))
	tier2Tail := cmp.Or(ncfg.Tier2ProtectedTailTokens, min(DefaultTier2ProtectedTailCap, t2/5))
	summaryBudget := ncfg.SummarySoftBudgetTokens
	if summaryBudget == 0 {
		summaryBudget = max(int64(1), min(DefaultSummarySoftBudget, t2/10))
	}

	return Thresholds{
		RawWindow: rawW, EffectiveWindow: effW, OutputReserve: rOut, SafetyBuffer: bSafe,
		HardInputLimit: max(int64(1), rawW-rOut), T1Mask: t1, T2Compact: t2, MinReclaimTokens: minReclaim,
		Tier1ProtectedTailTokens: tier1Tail, Tier2ProtectedTailTokens: tier2Tail,
		SummarySoftBudgetTokens: summaryBudget,
	}
}

func resolveEffectiveWindow(spec model.ModelSpec, rawW int64, cfg Config) int64 {
	if len(cfg.ModelWindowOverrides) > 0 {
		var (
			ov WindowOverride
			ok bool
		)
		if spec.Provider != "" && spec.Model != "" {
			ov, ok = cfg.ModelWindowOverrides[spec.Provider+"/"+spec.Model]
		}
		if !ok && spec.Model != "" {
			ov, ok = cfg.ModelWindowOverrides[spec.Model]
		}
		if ok {
			if ov.EffectiveWindow > 0 {
				return min(rawW, ov.EffectiveWindow)
			}
			if ov.DisableSoftCap {
				return rawW
			}
		}
	}
	if cfg.DisableSoftCap || cfg.SoftWindowCap <= 0 {
		return rawW
	}
	return min(rawW, cfg.SoftWindowCap)
}

// EstimateSource identifies whether input token estimation was anchored to upstream usage or cold-started.
type EstimateSource string

const (
	// EstimateSourceAnchored indicates estimation started from a prior same-model upstream Usage.TotalInput().
	EstimateSourceAnchored EstimateSource = "anchored"
	// EstimateSourceColdStart indicates conservative full Layer 1-4 estimation without a matching model anchor.
	EstimateSourceColdStart EstimateSource = "cold_start"
)

// EstimateInput supplies the current prompt layers, active messages, and metadata for input estimation.
type EstimateInput struct {
	ModelSpec                                                   model.ModelSpec
	Layer1System, Layer2Summary                                 string
	Tools                                                       []model.ToolDefinition
	StoredMessages                                              []store.StoredMessage
	Messages                                                    []model.Message
	Layer4Prompts                                               []string
	CompactedUpTo, CompactedAtSeq, MaskedUpTo, AnchorMaskedUpTo int64
	Layer1Delta                                                 int64
	CompactedAt                                                 time.Time
	AnchorMaskedKnown, ForceColdStart                           bool
}

// InputEstimate reports estimated input tokens and whether a same-model upstream anchor was used.
type InputEstimate struct {
	Tokens, AnchorSeq, AnchorBase, Delta int64
	Source                               EstimateSource
}

// EstimateInputTokens estimates the upcoming prompt's input tokens by anchoring on the latest
// valid same-model (provider + wire_api + model) upstream Usage.TotalInput() when available,
// falling back to conservative full Layer 1-4 estimation otherwise.
func EstimateInputTokens(in EstimateInput) InputEstimate {
	msgs := in.Messages
	aligned := true
	if msgs == nil {
		msgs = storedToModelMessages(in.StoredMessages)
	} else if len(msgs) != len(in.StoredMessages) {
		aligned = false
	}

	if aligned && !in.ForceColdStart {
		if anchorIdx, ok := findSameModelAnchor(in.StoredMessages, in.ModelSpec, in.CompactedUpTo, in.CompactedAtSeq, in.CompactedAt); ok {
			anchor := in.StoredMessages[anchorIdx]
			base := anchor.Usage.TotalInput()
			var delta, preAnchorSavings int64
			for i := anchorIdx; i < len(msgs); i++ {
				delta = addSatNonNeg(delta, estimateBlocksTokens(msgs[i].Content))
			}
			delta = addSatNonNeg(delta, estimateLayer4Tokens(in.Layer4Prompts))
			// Only subtract savings strictly newer than the watermark already reflected in anchor.Usage.
			if in.AnchorMaskedKnown && in.MaskedUpTo > in.AnchorMaskedUpTo {
				for i := 0; i < anchorIdx; i++ {
					if seq := in.StoredMessages[i].Seq; seq > in.AnchorMaskedUpTo && seq <= in.MaskedUpTo {
						if saved := estimateBlocksTokens(in.StoredMessages[i].Content) - estimateBlocksTokens(msgs[i].Content); saved > 0 {
							preAnchorSavings = addSatNonNeg(preAnchorSavings, saved)
						}
					}
				}
			}
			netDelta := addSatDelta(delta-preAnchorSavings, in.Layer1Delta)
			return InputEstimate{
				Tokens: addSatSigned(base, netDelta), Source: EstimateSourceAnchored,
				AnchorSeq: anchor.Seq, AnchorBase: base, Delta: netDelta,
			}
		}
	}

	total := addSatNonNeg(estimateLayer1Tokens(in.Layer1System, in.Tools), estimateLayer4Tokens(in.Layer4Prompts))
	if trimmed := strings.TrimSpace(in.Layer2Summary); trimmed != "" {
		total = addSatNonNeg(total, addSatNonNeg(messageFramingTokens, estimateStringTokens(trimmed)))
	}
	total = addSatNonNeg(total, EstimateLayer3Tokens(msgs))
	return InputEstimate{Tokens: total, Source: EstimateSourceColdStart}
}

func estimateLayer1Tokens(system string, tools []model.ToolDefinition) int64 {
	total := estimateStringTokens(system)
	for i := range tools {
		t := addSatNonNeg(toolFramingTokens, estimateStringTokens(tools[i].Name))
		t = addSatNonNeg(t, estimateStringTokens(tools[i].Description))
		t = addSatNonNeg(t, estimateStringTokens(string(tools[i].Parameters)))
		total = addSatNonNeg(total, t)
	}
	return total
}

// EstimateLayer3Tokens estimates total conversation tokens across Layer 3 messages
// (excluding Layer 1 system prompts, tool schemas, Layer 2 summaries, and Layer 4 prompts).
func EstimateLayer3Tokens(msgs []model.Message) int64 {
	var total int64
	for i := range msgs {
		total = addSatNonNeg(total, estimateBlocksTokens(msgs[i].Content))
	}
	return total
}

func findSameModelAnchor(stored []store.StoredMessage, spec model.ModelSpec, compactedUpTo, compactedAtSeq int64, compactedAt time.Time) (int, bool) {
	if strings.TrimSpace(spec.Model) == "" {
		return -1, false
	}
	cutoffSeq := max(compactedUpTo, compactedAtSeq)
	for i := len(stored) - 1; i >= 0; i-- {
		m := stored[i]
		if m.Role != model.RoleAssistant || m.Provider != spec.Provider || m.WireAPI != spec.WireAPI || m.Model != spec.Model ||
			!m.Usage.IsValid() || m.Usage.TotalInput() <= 0 {
			continue
		}
		if (cutoffSeq > 0 && m.Seq <= cutoffSeq) ||
			(!compactedAt.IsZero() && !m.CreatedAt.IsZero() && compactedAt.After(m.CreatedAt)) {
			return -1, false
		}
		return i, true
	}
	return -1, false
}

func hashLayer1(system string, tools []model.ToolDefinition) string {
	h := sha256.New()
	writeLP := func(b []byte) {
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], uint64(len(b)))
		_, _ = h.Write(buf[:])
		_, _ = h.Write(b)
	}
	writeLP([]byte(system))
	var cnt [8]byte
	binary.BigEndian.PutUint64(cnt[:], uint64(len(tools)))
	_, _ = h.Write(cnt[:])
	for i := range tools {
		writeLP([]byte(tools[i].Name))
		writeLP([]byte(tools[i].Description))
		writeLP(tools[i].Parameters)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func addSatNonNeg(a, b int64) int64 {
	if a <= 0 {
		return max(int64(0), b)
	}
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func addSatSigned(base, delta int64) int64 {
	if delta >= 0 {
		return addSatNonNeg(base, delta)
	}
	if base <= 0 || delta == math.MinInt64 || base <= -delta {
		return 0
	}
	return base + delta
}

func addSatDelta(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

func storedToModelMessages(stored []store.StoredMessage) []model.Message {
	out := make([]model.Message, len(stored))
	for i := range stored {
		out[i] = stored[i].ToModelMessage()
	}
	return out
}

func estimateLayer4Tokens(prompts []string) int64 {
	var total int64
	for _, p := range prompts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			total = addSatNonNeg(total, estimateStringTokens(trimmed))
		}
	}
	if total > 0 {
		total = addSatNonNeg(total, messageFramingTokens)
	}
	return total
}

func estimateBlocksTokens(blocks []model.ContentBlock) int64 {
	total := int64(messageFramingTokens)
	for i := range blocks {
		b := blocks[i]
		total = addSatNonNeg(total, blockFramingTokens+
			estimateStringTokens(b.Text)+estimateStringTokens(b.Signature)+
			estimateStringTokens(b.RedactedData)+estimateStringTokens(b.ToolUseID)+
			estimateStringTokens(b.ToolName)+estimateStringTokens(string(b.ToolInput))+
			estimateStringTokens(b.ThoughtSignature)+estimateStringTokens(b.ToolOutput))
		if b.Media != nil {
			total = addSatNonNeg(total, max(int64(mediaTokenFloor), addSatNonNeg(estimateStringTokens(b.Media.URL), int64(len(b.Media.Data)+749)/750)))
		}
	}
	return total
}

func estimateStringTokens(s string) int64 {
	if s == "" {
		return 0
	}
	var asciiBytes, nonASCIIRunes int64
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			asciiBytes++
			i++
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		nonASCIIRunes++
		i += size
	}
	return max(int64(1), (asciiBytes+3)/4+nonASCIIRunes)
}
