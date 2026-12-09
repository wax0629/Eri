package testkit

import (
	"encoding/json"
	"reflect"
	"testing"
)

// Ptr returns a pointer to v for compact test literal construction.
func Ptr[T any](v T) *T {
	return &v
}

// AssertJSONRoundtrip marshals input to JSON, unmarshals it back into a fresh T,
// and fails tb if the round-tripped value differs via reflect.DeepEqual.
func AssertJSONRoundtrip[T any](tb testing.TB, input T) {
	tb.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		tb.Fatalf("json.Marshal(%T) error: %v", input, err)
	}
	var decoded T
	if err := json.Unmarshal(raw, &decoded); err != nil {
		tb.Fatalf("json.Unmarshal(%T) error: %v (raw=%s)", input, err, string(raw))
	}
	if !reflect.DeepEqual(decoded, input) {
		tb.Fatalf("roundtrip mismatch for %T:\n got: %#v\nwant: %#v\njson: %s", input, decoded, input, string(raw))
	}
}
