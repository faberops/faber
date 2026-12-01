// Package memory implements Faber's slim FTS5/tsvector operational memory
// service with Gold/Silver/Bronze quarantine, PII and secret redaction,
// cascading forget, and the on-demand memory_search engine tool.
//
// Hard boundary invariant: operational memory never feeds trust promotion.
// Trust promotion reads only AutomationRun.status.verification.
package memory
