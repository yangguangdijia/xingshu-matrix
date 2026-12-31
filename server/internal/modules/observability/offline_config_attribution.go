package observability

import "github.com/google/uuid"

type configEvidenceIndex struct {
	complete map[ConfigDriftKey]bool
	changes  map[ConfigDriftKey][]ConfigDriftChange
}

func indexConfigEvidence(x ConfigDriftProjection, allowed map[ConfigDriftKey]bool) (configEvidenceIndex, error) {
	if len(x.Ledger.Changes) > 4*configDriftLimit || len(x.Ledger.Coverage) > len(allowed) {
		return configEvidenceIndex{}, ErrConfigDriftInvalid
	}
	idx := configEvidenceIndex{complete: map[ConfigDriftKey]bool{}, changes: map[ConfigDriftKey][]ConfigDriftChange{}}
	for _, k := range x.Ledger.Coverage {
		if !allowed[k] {
			return configEvidenceIndex{}, ErrConfigDriftDenied
		}
		if idx.complete[k] {
			return configEvidenceIndex{}, ErrConfigDriftInvalid
		}
		idx.complete[k] = true
	}
	type entryKey struct {
		id  uuid.UUID
		key ConfigDriftKey
	}
	seen := map[entryKey]bool{}
	for _, c := range x.Ledger.Changes {
		if !allowed[c.Key] {
			return configEvidenceIndex{}, ErrConfigDriftDenied
		}
		key := entryKey{c.ID, c.Key}
		if c.ID == uuid.Nil || seen[key] || c.Baseline == uuid.Nil || c.Observed == uuid.Nil || c.Baseline == c.Observed ||
			!validConfigDriftValue(c.Key, c.Before) || !validConfigDriftValue(c.Key, c.After) {
			return configEvidenceIndex{}, ErrConfigDriftInvalid
		}
		seen[key] = true
		if c.Baseline != x.Baseline.ID || c.Observed != x.Observed.ID {
			continue
		}
		c.Before, c.After = copyConfigDriftValue(c.Before), copyConfigDriftValue(c.After)
		idx.changes[c.Key] = append(idx.changes[c.Key], c)
	}
	return idx, nil
}

func compareConfigDrift(x ConfigDriftProjection) (ConfigDriftResult, error) {
	keys, allowed, err := configDriftRoster(x.Expected)
	if err != nil {
		return ConfigDriftResult{}, err
	}
	baseline, err := configDriftSnapshotIndex(x.Baseline, allowed)
	if err != nil {
		return ConfigDriftResult{}, err
	}
	observed, err := configDriftSnapshotIndex(x.Observed, allowed)
	if err != nil {
		return ConfigDriftResult{}, err
	}
	ledger, err := indexConfigEvidence(x, allowed)
	if err != nil {
		return ConfigDriftResult{}, err
	}
	complete := x.Baseline.Complete && x.Observed.Complete && len(baseline) == len(keys) && len(observed) == len(keys)
	r := ConfigDriftResult{Baseline: x.Baseline.ID, Observed: x.Observed.ID, BaselineGeneration: x.Baseline.Generation,
		ObservedGeneration: x.Observed.Generation, RuleVersion: configDriftRuleVersion, Findings: make([]ConfigDriftFinding, 0)}
	for _, k := range keys {
		before, hasBefore := baseline[k]
		after, hasAfter := observed[k]
		f := ConfigDriftFinding{Key: k}
		if hasBefore {
			f.Before = &before
		}
		if hasAfter {
			f.After = &after
		}
		switch {
		case !hasBefore || !hasAfter:
			f.Classification, f.Reason = "evidence_missing", "missing_snapshot_operand"
		default:
			r.Compared++
			if sameConfigDriftValue(before, after) {
				r.Unchanged++
				continue
			}
			if !complete {
				f.Classification, f.Reason = "evidence_missing", "snapshot_coverage_incomplete"
			} else {
				f.Classification, f.Reason, f.ChangeID = attributeConfigChange(ledger, k, before, after)
			}
		}
		switch f.Classification {
		case "registered_change":
			r.Registered++
		case "unregistered_drift":
			r.Unregistered++
		case "evidence_missing":
			r.Missing++
		}
		r.Findings = append(r.Findings, f)
	}
	return r, nil
}

func attributeConfigChange(ledger configEvidenceIndex, k ConfigDriftKey, before, after ConfigDriftValue) (string, string, *uuid.UUID) {
	if !ledger.complete[k] {
		return "evidence_missing", "ledger_coverage_unconfirmed", nil
	}
	var exact *uuid.UUID
	uncertain := false
	for _, c := range ledger.changes[k] {
		if !c.Verified || !sameConfigDriftValue(c.Before, before) || !sameConfigDriftValue(c.After, after) {
			uncertain = true
			continue
		}
		if exact != nil {
			return "evidence_missing", "ambiguous_verified_evidence", nil
		}
		id := c.ID
		exact = &id
	}
	if uncertain {
		return "evidence_missing", "unverified_or_mismatched_ledger_evidence", nil
	}
	if exact != nil {
		return "registered_change", "unique_verified_exact_edge", exact
	}
	return "unregistered_drift", "complete_ledger_without_exact_edge", nil
}
