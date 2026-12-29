package investigationhttp

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"

	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
)

const maxCitations = 16

// Citations name evidence within a caller's exact ledger view. They do not
// grant access, and the ledger still validates grants and revisions at write.
type citationList []string

type citationBinding struct {
	Actor                                       wf.Actor
	Kind                                        string
	Scope, Object                               string
	StateVersion, EvidenceVersion, ScopeVersion uint64
}

func (s *Service) references(binding citationBinding, evidence []wf.EvidenceRef) citationList {
	refs := make(citationList, 0, len(evidence))
	for _, ref := range evidence {
		payload, _ := json.Marshal(struct {
			View citationBinding
			Ref  wf.EvidenceRef
		}{binding, ref})
		mac := hmac.New(sha256.New, s.citationKey[:])
		_, _ = mac.Write(payload)
		refs = append(refs, base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))
	}
	return refs
}

func (s *Service) resolve(binding citationBinding, evidence []wf.EvidenceRef, refs []string) ([]wf.EvidenceRef, bool) {
	if len(refs) > maxCitations {
		return nil, false
	}
	if len(refs) == 0 {
		return nil, true
	}
	byRef := make(map[string]wf.EvidenceRef, len(evidence))
	for i, token := range s.references(binding, evidence) {
		byRef[token] = evidence[i]
	}
	out := make([]wf.EvidenceRef, 0, len(refs))
	for _, ref := range refs {
		item, ok := byRef[ref]
		if !ok {
			return nil, false
		}
		delete(byRef, ref)
		out = append(out, item)
	}
	return out, true
}

func localBinding(a wf.Actor, r wf.LocalRef, state, evidence uint64) citationBinding {
	return citationBinding{Actor: a, Kind: "local", Scope: r.Scope, Object: r.WorkID, StateVersion: state, EvidenceVersion: evidence}
}

func caseBinding(a wf.Actor, r wf.CaseRef, v wf.Revision) citationBinding {
	return citationBinding{Actor: a, Kind: "case", Object: r.CaseID, StateVersion: v.State, EvidenceVersion: v.Evidence, ScopeVersion: v.Scope}
}
