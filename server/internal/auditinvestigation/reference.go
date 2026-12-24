package auditinvestigation

import "github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"

// HasScope matches an exact canonical scope, including mapped scopes with no
// admitted rows. It is for trusted catalog construction, not authorization.
func (d *Dataset) HasScope(want investigation.Scope) bool {
	if d == nil {
		return false
	}
	for _, scope := range d.scopes {
		if scope == want {
			return true
		}
	}
	return false
}

// AdmittedKey resolves an exact trusted input reference for internal workflow
// catalogs. It does not authorize display or return a key for rejected rows.
func (d *Dataset) AdmittedKey(ref Ref) (investigation.EvidenceKey, bool) {
	if d == nil {
		return investigation.EvidenceKey{}, false
	}
	key, ok := d.keys[ref]
	return key, ok
}
