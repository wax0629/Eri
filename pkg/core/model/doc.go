// Package model provides the leaf LLM protocol adapters (OpenAI, Anthropic, Gemini),
// canonical message IR, cross-provider message transformation, 5-bucket Usage/Cost
// accounting, pre-first-token retry, ReplayProvider, and credential storage.
//
// Dependency boundary: Layer 1 leaf package; MUST NOT import any other package in this repository.
package model
