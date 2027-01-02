package hosts

import "slices"

// ReviewSnapshotRef rechecks the existing synthetic host selection and returns
// only its opaque digest. It does not expose targets or create batch records.
func (p OfflineHostBatchPlan) ReviewSnapshotRef(access OfflineHostAccess) (string, error) {
	if !offlineHostCanPlan(access) || access.Environment != p.environment || access.ScopeRevision != p.scopeRevision || access.Principal.UserID != p.plannerID || p.BatchCount() == 0 {
		return "", errOfflineHostScope
	}
	ids := make([]int64, len(p.targets))
	for i, target := range p.targets {
		ids[i] = target.HostID
	}
	current, err := snapshotOfflineHostTargets(access, ids)
	if err != nil || !slices.Equal(current, p.targets) {
		return "", errOfflineHostScope
	}
	ledger, err := NewOfflineHostBatchLedger(p)
	if err != nil {
		return "", err
	}
	return ledger.Snapshot(), nil
}
