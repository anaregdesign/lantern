// Package envdoc renders the generated operator-facing reference of every
// live LANTERN_* environment variable the server parses (docs/env.md). The live
// variable set comes from the envconfig registry — populated as a side effect of
// provider.LoadConfig(reader). The reference checks that the resulting keys match the schema:
// a variable added without a description here, or a description left behind
// after a variable is removed, fails Render (and with it `go generate` and the
// generated-code CI check). Retired authentication and peer settings have separate
// documentation-only metadata; they are rejected by presence, never parsed.
// See #847.
package envdoc

import (
	"fmt"
	"sort"
	"strings"

	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

// retiredAuthDescriptions is documentation-only metadata, separate from the
// live parsed registry. Never register these keys as runtime settings or defaults.
var retiredAuthDescriptions = map[string]string{
	"LANTERN_AUTH_TOKENS":            "Static token lists are unsupported. Use current OIDC API or named machine credentials.",
	"LANTERN_AUTH_EXEMPT_REFLECTION": "The static-token reflection exemption is unsupported. OIDC reflection requires current schema.read authority.",
}

// Render produces the docs/env.md markdown for the given registry specs. It
// returns an error when the live description table and the registry disagree
// in either direction. Retired settings are rendered separately without adding
// them to or relaxing the exact live-registry drift check.
func Render(specs []envconfig.Spec) (string, error) {
	descriptions := envconfig.Descriptions()
	var missing, extra []string
	seen := map[string]bool{}
	for _, s := range specs {
		seen[s.Key] = true
		if _, ok := descriptions[s.Key]; !ok {
			missing = append(missing, s.Key)
		}
	}
	for k := range descriptions {
		if !seen[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		return "", fmt.Errorf("envdoc: description table out of sync with envconfig registry: missing descriptions %v, stale descriptions %v", missing, extra)
	}

	sorted := append([]envconfig.Spec(nil), specs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Key < sorted[j].Key })

	var b strings.Builder
	b.WriteString("# Lantern server environment variables\n\n")
	b.WriteString("<!-- GENERATED FILE - do not edit. Regenerate with `make envdoc` (or `go generate ./...`). -->\n\n")
	b.WriteString("Live `LANTERN_*` settings are generated from the envconfig\n")
	b.WriteString("registry (#847). A set-but-malformed value logs a startup warning and falls\n")
	b.WriteString("back to its default; an unknown `LANTERN_*` name logs a typo warning; with\n")
	b.WriteString("`LANTERN_STRICT_CONFIG=true` either condition fails boot. An explicitly empty\n")
	b.WriteString("value is treated as unset for the non-string kinds. The MCP server's\n")
	b.WriteString("`LANTERN_MCP_*` namespace belongs to that process and is not listed here.\n")
	b.WriteString("Search projection, membership, error, TTL, cursor, and HA semantics are\n")
	b.WriteString("canonical in the [SearchVertices contract](search.md).\n\n")
	b.WriteString("The public and replication handlers share the message-size limits. Before a\n")
	b.WriteString("local or relayed mutation is published, Lantern verifies that its exact binary\n")
	b.WriteString("full-mutation `SubscribeResponse` and the largest receiver-local relay of any\n")
	b.WriteString("receipt envelope fit `LANTERN_MAX_SEND_MSG_BYTES`; an oversize frame is rejected\n")
	b.WriteString("with `ResourceExhausted` before committing graph, receipt, relay or origin state.\n")
	b.WriteString("Startup also fails if a retained frame or its maximal relay exceeds a newly\n")
	b.WriteString("lowered send cap. `LANTERN_MAX_RECV_MSG_BYTES` remains an independent\n")
	b.WriteString("request cap, so a request that fits it may still be rejected after response\n")
	b.WriteString("projection. Receipt bodies and receipt wire frames each have an 8 MiB ceiling.\n")
	b.WriteString("The configured send cap also applies. Every\n")
	b.WriteString("full-mutation Subscribe consumer must accept its sender's admitted maximum;\n")
	b.WriteString("use compatible peer read limits. Full-mutation Subscribe requires binary\n")
	b.WriteString("protobuf (not gRPC-Web text); identity-only ProtoJSON remains supported.\n")
	b.WriteString("Snapshot keeps its independent bounded transport contract.\n")
	b.WriteString("In OFF mode, public API and browser Data requests reserve decoding credit\n")
	b.WriteString("before reading the body. They share 2 GiB of capacity for input buffers,\n")
	b.WriteString("decoding, response encoding and compression. Uncompressed requests with\n")
	b.WriteString("a known length and unary Connect or native gRPC bodies reserve for their own bytes.\n")
	b.WriteString("Public API and browser \x60WatchChanges\x60 streams borrow bytes from the same pool\n")
	b.WriteString("for request decoding, live relay queues and frame encoding.\n")
	b.WriteString("VALUE streams also reserve before fetching each stored Vertex attachment.\n")
	b.WriteString("Their existing 28-second limit also bounds stalled native reads and writes.\n")
	b.WriteString("Stored \x60GetVertex\x60, \x60GetVertices\x60 and \x60ScanVertices\x60 also reserve from this pool before\n")
	b.WriteString("fetching Vertex attachments. Point reads also reserve before making\n")
	b.WriteString("duplicate result copies. In both OFF and OIDC, these point and scan reads return\n")
	b.WriteString("their fetch and decode workspace after the winning cut closes and response\n")
	b.WriteString("assembly finishes. Detached results and cursors retain their credit through HTTP\n")
	b.WriteString("handler return. On stored full-Vertex Search, the request reserves\n")
	b.WriteString("before loading ranked attachments and cloning a retained cursor page.\n")
	b.WriteString("Stored Illuminate reserves during Vertex loads and before constructing its\n")
	b.WriteString("reduced Graph response.\n")
	b.WriteString("Each response reserves credit based on its uncompressed encoding size before\n")
	b.WriteString("encoding starts. The request retains its largest encoding reservation through HTTP\n")
	b.WriteString("handler return. If Connect compresses a message, the configured send limit\n")
	b.WriteString("applies to the compressed bytes. A full reservation pool returns\n")
	b.WriteString("\x60ResourceExhausted\x60. Compression, payload bytes and decoded structures have\n")
	b.WriteString("independent limits. Health and control routes do not use this Data pool.\n")
	b.WriteString("In OIDC mode, stored Vertex reads and VALUE changes reserve materialization\n")
	b.WriteString("from the protected listener's existing request and connection pool. It reserves\n")
	b.WriteString("the configured encoding allowance at request entry and\n")
	b.WriteString("checks authority at final output.\n\n")
	b.WriteString("Authentication and peer trust settings are validated strictly even when general strict mode is off.\n")
	b.WriteString("An explicitly empty authentication setting is configured, not absent. Retired bearer options fail startup.\n")
	b.WriteString("HA uses a separate TLS 1.3 mTLS listener, signed membership and pinned workload identities in both OFF and OIDC.\n")
	b.WriteString("Public tokens and browser cookies never admit a peer. OIDC also requires current short policy authority;\n")
	b.WriteString("namespace isolation alone does not prove asynchronous policy freshness. See [ADR 0012](decisions/0012-oidc-prefix-rbac.md).\n\n")
	b.WriteString("| Variable | Type | Default | Description |\n")
	b.WriteString("|---|---|---|---|\n")
	for _, s := range sorted {
		def := s.Default
		if def == "" {
			def = "(empty)"
		} else {
			def = "`" + def + "`"
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", s.Key, s.Kind, def, descriptions[s.Key])
	}
	b.WriteString("\n## Retired authentication settings\n\n")
	b.WriteString("These names are documentation-only metadata, not live parsed settings or defaults.\n")
	b.WriteString("Any explicit retired authentication key, including an empty value, is rejected\n")
	b.WriteString("before configuration is published in both OFF and OIDC, even when general strict mode is off.\n")
	b.WriteString("Unknown or case-variant `LANTERN_AUTH_*` keys are also rejected. Remove these settings.\n\n")
	b.WriteString("| Retired variable | Guidance |\n")
	b.WriteString("|---|---|\n")
	retiredKeys := make([]string, 0, len(retiredAuthDescriptions))
	for key := range retiredAuthDescriptions {
		retiredKeys = append(retiredKeys, key)
	}
	sort.Strings(retiredKeys)
	for _, key := range retiredKeys {
		fmt.Fprintf(&b, "| `%s` | %s |\n", key, retiredAuthDescriptions[key])
	}
	b.WriteString("\n## Retired peer settings\n\n")
	b.WriteString("Explicit presence of any of these keys fails startup, including an empty\n")
	b.WriteString("value or a case variant. Use the private workload listener, signed membership\n")
	b.WriteString("and its workload TLS settings for HA.\n\n")
	for _, key := range envconfig.RetiredPeerSettingNames() {
		fmt.Fprintf(&b, "- `%s`\n", key)
	}
	return b.String(), nil
}
