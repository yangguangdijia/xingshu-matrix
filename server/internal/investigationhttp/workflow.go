package investigationhttp

import (
	"github.com/gin-gonic/gin"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	ih "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationhandoff"
	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
)

type localView struct {
	Version          uint64       `json:"version"`
	EvidenceVersion  uint64       `json:"evidence_version"`
	Claimed          bool         `json:"claimed"`
	AssignedToCaller bool         `json:"assigned_to_caller"`
	Concluded        bool         `json:"concluded"`
	Evidence         citationList `json:"evidence"`
}

func localRef(c *gin.Context, a wf.Actor) (wf.LocalRef, bool) {
	scope, work := c.Param("scope"), c.Param("work")
	if !validID(scope) || !validID(work) {
		fail(c, wf.ErrInvalid)
		return wf.LocalRef{}, false
	}
	return wf.LocalRef{Tenant: a.Tenant, Scope: scope, WorkID: work}, true
}

func (s *Service) local(c *gin.Context) {
	a := actor(c)
	ref, ok := localRef(c, a)
	if !ok {
		return
	}
	current, err := s.ledger.Local(c.Request.Context(), a, ref)
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, localView{Version: current.Work.Version, EvidenceVersion: current.Basis.Version,
		Claimed: current.Work.Assignee != "", AssignedToCaller: current.Work.Assignee == a.Subject,
		Concluded: current.Work.Conclusion != "", Evidence: s.references(localBinding(a, ref, current.Work.Version, current.Basis.Version), current.Basis.Evidence)})
}

type localAction struct {
	Version         uint64         `json:"version"`
	EvidenceVersion uint64         `json:"evidence_version"`
	Action          wf.LocalAction `json:"action"`
	Reason          string         `json:"reason"`
	Evidence        []string       `json:"evidence"`
}

func (s *Service) localAction(c *gin.Context) {
	a := actor(c)
	ref, ok := localRef(c, a)
	if !ok {
		return
	}
	var in localAction
	if !decode(c, &in) {
		return
	}
	if in.Version == 0 || in.EvidenceVersion == 0 || !validLocal(in) {
		fail(c, wf.ErrInvalid)
		return
	}
	ctx := c.Request.Context()
	current, err := s.ledger.Local(ctx, a, ref)
	if err != nil {
		fail(c, err)
		return
	}
	if current.Work.Version != in.Version || current.Basis.Version != in.EvidenceVersion {
		fail(c, wf.ErrConflict)
		return
	}
	evidence, ok := s.resolve(localBinding(a, ref, in.Version, in.EvidenceVersion), current.Basis.Evidence, in.Evidence)
	if !ok {
		fail(c, wf.ErrInvalid)
		return
	}
	next, err := s.ledger.ApplyLocal(ctx, a, ref, ih.LocalInput{
		Command: wf.LocalCommand{Action: in.Action, Expected: in.Version, Reason: in.Reason}, EvidenceVersion: in.EvidenceVersion, Evidence: evidence,
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, struct {
		Version uint64 `json:"version"`
	}{next.Version})
}

// Request text is a small vocabulary, not arbitrary copied evidence. The
// offline adapter deliberately does not implement notes with free-form text.
func validLocal(in localAction) bool {
	switch in.Action {
	case wf.Claim:
		return in.Reason == "" && len(in.Evidence) == 0
	case wf.Note:
		return in.Reason == "evidence_reviewed" || in.Reason == "follow_up_needed"
	case wf.Conclude:
		return (in.Reason == "resolved" || in.Reason == "no_action_needed") && len(in.Evidence) > 0
	default:
		return false
	}
}

type revision struct {
	State    uint64 `json:"state"`
	Evidence uint64 `json:"evidence"`
	Scope    uint64 `json:"scope"`
}

func (r revision) workflow() wf.Revision {
	return wf.Revision{State: r.State, Evidence: r.Evidence, Scope: r.Scope}
}
func publicRevision(r wf.Revision) revision { return revision(r) }

type caseView struct {
	Revision revision      `json:"revision"`
	Status   wf.CaseStatus `json:"status"`
	Verified bool          `json:"verified"`
	Evidence citationList  `json:"evidence"`
}

func caseRef(c *gin.Context, a wf.Actor) (wf.CaseRef, bool) {
	id := c.Param("case")
	if !validID(id) {
		fail(c, wf.ErrInvalid)
		return wf.CaseRef{}, false
	}
	return wf.CaseRef{Tenant: a.Tenant, CaseID: id}, true
}

func (s *Service) review(c *gin.Context) {
	a := actor(c)
	ref, ok := caseRef(c, a)
	if !ok {
		return
	}
	state, err := s.ledger.Review(c.Request.Context(), a, ref)
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, caseView{Revision: publicRevision(state.Revision()), Status: state.Status, Verified: state.Verification != nil, Evidence: s.references(caseBinding(a, ref, state.Revision()), state.Basis.Evidence)})
}

type reviewAction struct {
	Expected             revision `json:"expected"`
	Reason               string   `json:"reason"`
	Conclusion           string   `json:"conclusion"`
	Evidence             []string `json:"evidence"`
	InsufficientEvidence string   `json:"insufficient_evidence"`
}

func (s *Service) close(c *gin.Context)  { s.caseAction(c, wf.Close) }
func (s *Service) reopen(c *gin.Context) { s.caseAction(c, wf.Reopen) }

func (s *Service) caseAction(c *gin.Context, action wf.GlobalAction) {
	a := actor(c)
	ref, ok := caseRef(c, a)
	if !ok {
		return
	}
	var input reviewAction
	if !decode(c, &input) {
		return
	}
	expected := input.Expected.workflow()
	if expected.State == 0 || expected.Scope == 0 || expected.Evidence == 0 || !validReview(action, input) {
		fail(c, wf.ErrInvalid)
		return
	}
	ctx := c.Request.Context()
	state, err := s.ledger.Review(ctx, a, ref)
	if err != nil {
		fail(c, err)
		return
	}
	if state.Revision() != expected {
		fail(c, wf.ErrConflict)
		return
	}
	evidence, ok := s.resolve(caseBinding(a, ref, expected), state.Basis.Evidence, input.Evidence)
	if !ok {
		fail(c, wf.ErrInvalid)
		return
	}
	in := wf.ReviewInput{Expected: expected, Reason: input.Reason, Conclusion: input.Conclusion, Evidence: evidence, InsufficientEvidence: input.InsufficientEvidence}
	var next wf.GlobalState
	if action == wf.Close {
		next, err = s.ledger.Close(ctx, a, ref, in)
	} else {
		next, err = s.ledger.Reopen(ctx, a, ref, in)
	}
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, struct {
		Revision revision      `json:"revision"`
		Status   wf.CaseStatus `json:"status"`
	}{publicRevision(next.Revision()), next.Status})
}

func validReview(action wf.GlobalAction, in reviewAction) bool {
	switch action {
	case wf.Close:
		return in.Reason == "review_complete" && (in.Conclusion == "resolved" || in.Conclusion == "no_action_needed") &&
			((len(in.Evidence) > 0 && in.InsufficientEvidence == "") || (len(in.Evidence) == 0 && in.InsufficientEvidence == "no_citable_evidence"))
	case wf.Reopen:
		return (in.Reason == "additional_review_required" || in.Reason == "evidence_reassessment") &&
			in.Conclusion == "" && len(in.Evidence) == 0 && in.InsufficientEvidence == ""
	default:
		return false
	}
}
