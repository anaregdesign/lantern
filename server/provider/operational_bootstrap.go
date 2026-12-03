package provider

import (
	"strconv"
	"strings"

	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/operationalpolicy"
)

// OperationalBootstrapSource describes how the loaded effective input arose.
// Its zero value is unknown, never an invented default for hand-built Configs.
type OperationalBootstrapSource string

const (
	OperationalBootstrapDefault     OperationalBootstrapSource = "default"
	OperationalBootstrapEnvironment OperationalBootstrapSource = "environment"
	OperationalBootstrapDerived     OperationalBootstrapSource = "derived"
)

type OperationalBootstrapField struct {
	Key    string
	Source OperationalBootstrapSource
}

// OperationalBootstrapConfig retains only bounded provenance from the same
// configuration load. It contains no Reader, raw environment values, findings,
// secrets or mutable maps. Actual runtime owners separately report effective
// values/errors and may mark a constructor-normalized field derived.
type OperationalBootstrapConfig struct {
	captured bool
	sources  [43]OperationalBootstrapSource
}

var operationalBootstrapFields = [43]struct {
	key   string
	group operationalpolicy.Group
}{
	{envconfig.SlowRPCThresholdMS.Key(), operationalpolicy.GroupSlowRPC},
	{envconfig.RateLimitRPS.Key(), operationalpolicy.GroupRate},
	{envconfig.RateLimitBurstKey, operationalpolicy.GroupRate},
	{envconfig.DeleteByPrefixDefaultLimit.Key(), operationalpolicy.GroupRequest},
	{envconfig.DeleteByPrefixMaxLimit.Key(), operationalpolicy.GroupRequest},
	{envconfig.IlluminateMaxK.Key(), operationalpolicy.GroupRequest},
	{envconfig.IlluminateMaxStep.Key(), operationalpolicy.GroupRequest},
	{envconfig.MaxBatchSize.Key(), operationalpolicy.GroupRequest},
	{envconfig.MaxKeyLen.Key(), operationalpolicy.GroupRequest},
	{envconfig.ScanDefaultLimit.Key(), operationalpolicy.GroupRequest},
	{envconfig.ScanMaxLimit.Key(), operationalpolicy.GroupRequest},
	{envconfig.TraversalMaxPushes.Key(), operationalpolicy.GroupRequest},
	{envconfig.TraversalMaxResults.Key(), operationalpolicy.GroupRequest},
	{envconfig.TraversalMaxTouchedEdges.Key(), operationalpolicy.GroupRequest},
	{envconfig.TraversalTimeoutMS.Key(), operationalpolicy.GroupRequest},
	{envconfig.BackupEnabled.Key(), operationalpolicy.GroupBackup},
	{envconfig.BackupInterval.Key(), operationalpolicy.GroupBackup},
	{envconfig.BackupRetain.Key(), operationalpolicy.GroupBackup},
	{envconfig.GCEdgeBudget.Key(), operationalpolicy.GroupCapacity},
	{envconfig.GCIntervalSeconds.Key(), operationalpolicy.GroupCapacity},
	{envconfig.MaxEdges.Key(), operationalpolicy.GroupCapacity},
	{envconfig.MaxEdgeCausalEntries.Key(), operationalpolicy.GroupCapacity},
	{envconfig.MaxVertexCausalEntries.Key(), operationalpolicy.GroupCapacity},
	{envconfig.MaxVertices.Key(), operationalpolicy.GroupCapacity},
	{envconfig.DrainDelaySeconds.Key(), operationalpolicy.GroupLifecycle},
	{envconfig.MaxReplicationLag.Key(), operationalpolicy.GroupLifecycle},
	{envconfig.ShutdownTimeoutSeconds.Key(), operationalpolicy.GroupLifecycle},
	{envconfig.SearchDefaultLimit.Key(), operationalpolicy.GroupSearch},
	{envconfig.SearchMaxLimit.Key(), operationalpolicy.GroupSearch},
	{envconfig.SearchDefaultMode.Key(), operationalpolicy.GroupSearch},
	{envconfig.SearchDefaultMinShould.Key(), operationalpolicy.GroupSearch},
	{envconfig.SearchTimeoutMS.Key(), operationalpolicy.GroupSearch},
	{envconfig.SearchMaxQueryBytes.Key(), operationalpolicy.GroupSearch},
	{envconfig.SearchMaxQueryTerms.Key(), operationalpolicy.GroupSearch},
	{envconfig.SearchMaxDictionaryVisits.Key(), operationalpolicy.GroupSearch},
	{envconfig.SearchMaxPostingVisits.Key(), operationalpolicy.GroupSearch},
	{envconfig.SearchMaxPositionVisits.Key(), operationalpolicy.GroupSearch},
	{envconfig.SearchMaxExpirationVisits.Key(), operationalpolicy.GroupSearch},
	{envconfig.AntiEntropyGapWarnThreshold.Key(), operationalpolicy.GroupReplication},
	{envconfig.AntiEntropyIntervalMS.Key(), operationalpolicy.GroupReplication},
	{envconfig.AntiEntropySubscribeTimeoutMS.Key(), operationalpolicy.GroupReplication},
	{envconfig.PumpBackoffMaxMS.Key(), operationalpolicy.GroupReplication},
	{envconfig.PumpBackoffMinMS.Key(), operationalpolicy.GroupReplication},
}

// NewOperationalBootstrapConfig projects the captured provenance. Runtime
// providers consume this focused value rather than the aggregate Config.
func NewOperationalBootstrapConfig(c *Config) OperationalBootstrapConfig {
	if c == nil {
		return OperationalBootstrapConfig{}
	}
	return c.operationalBootstrap
}

func (c OperationalBootstrapConfig) Source(key string) (OperationalBootstrapSource, bool) {
	if !c.captured {
		return "", false
	}
	for index, field := range operationalBootstrapFields {
		if field.key == key {
			return c.sources[index], c.sources[index] != ""
		}
	}
	return "", false
}

// Fields returns a detached closed group projection, never a mutable reference
// to metadata retained by the initial load.
func (c OperationalBootstrapConfig) Fields(group operationalpolicy.Group) ([]OperationalBootstrapField, bool) {
	if !c.captured || !group.Valid() {
		return nil, false
	}
	var fields []OperationalBootstrapField
	for index, field := range operationalBootstrapFields {
		if field.group == group {
			if c.sources[index] == "" {
				return nil, false
			}
			fields = append(fields, OperationalBootstrapField{Key: field.key, Source: c.sources[index]})
		}
	}
	return fields, true
}

func captureOperationalBootstrap(reader *envconfig.Reader, rate RateLimitConfig, production backup.Config) OperationalBootstrapConfig {
	diagnostics := reader.Diagnostics()
	kinds := make(map[string]string, len(diagnostics.Known))
	for _, spec := range diagnostics.Known {
		kinds[spec.Key] = spec.Kind
	}
	malformed := make(map[string]bool, len(diagnostics.Findings))
	for _, finding := range diagnostics.Findings {
		malformed[finding.Key] = true
	}
	result := OperationalBootstrapConfig{captured: true}
	for index, field := range operationalBootstrapFields {
		kind, registered := kinds[field.key]
		if !registered {
			result.captured = false
			return result
		}
		raw, present := reader.LookupEnv(field.key)
		source := OperationalBootstrapDefault
		if present && (kind == "string" || strings.TrimSpace(raw) != "") && !malformed[field.key] {
			source = OperationalBootstrapEnvironment
		}
		switch field.key {
		case envconfig.RateLimitBurstKey:
			// The primitive default is computed from RPS. Preserve the
			// dependency even for an invalid NaN/Inf input; the actual owner
			// reports that error instead of fabricating default values.
			if source == OperationalBootstrapDefault && rate.RPS != 0 {
				source = OperationalBootstrapDerived
			}
			if source == OperationalBootstrapEnvironment && rate.RPS > 0 {
				if explicit, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && explicit <= 0 {
					source = OperationalBootstrapDerived
				}
			}
		case envconfig.BackupEnabled.Key():
			if source == OperationalBootstrapEnvironment && !production.Enabled {
				switch strings.ToLower(strings.TrimSpace(raw)) {
				case "1", "true", "yes", "on":
					source = OperationalBootstrapDerived
				}
			}
		case envconfig.MaxVertices.Key(), envconfig.MaxEdges.Key():
			// The owner preserves legacy nonpositive aggregate admission as
			// unlimited, represented by canonical zero. Keep the original load
			// untouched and expose that constructor normalization as derived.
			if source == OperationalBootstrapEnvironment {
				if explicit, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && explicit < 0 {
					source = OperationalBootstrapDerived
				}
			}
		}
		result.sources[index] = source
	}
	return result
}
