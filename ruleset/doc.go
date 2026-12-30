// Package ruleset compiles immutable host and IP membership sets. It imports
// canonical JSON, Clash line-oriented sets, and a subset of sing-box source JSON.
// Clash rules are read from one document: a flat list or its top-level payload sequence.
// Strict rejects unsupported mapping sections; non-strict skips their contents.
// It does not decode binary MRS/SRS or evaluate routing or authorization policy.
package ruleset
