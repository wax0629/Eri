package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMergeMessageMetadataInt64PreservesExistingKeys(t *testing.T) {
	t.Parallel()

	existing := json.RawMessage(`{"origin":"loop","big_id":9007199254740993}`)
	merged := mergeMessageMetadataInt64(existing, MessageMetadataKeyTTFTMs, 128)
	raw := string(merged)
	if !strings.Contains(raw, `"origin":"loop"`) || !strings.Contains(raw, `"big_id":9007199254740993`) || !strings.Contains(raw, `"ttft_ms":128`) {
		t.Fatalf("mergeMessageMetadataInt64 = %s, want existing keys preserved alongside ttft_ms", raw)
	}
}
