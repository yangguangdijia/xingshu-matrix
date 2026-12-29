package investigationhttp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/investigationevidence"
	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
)

// RegisterEvidence explicitly mounts payload access on an authenticated group.
// Existing investigation paths still expose only opaque citations.
func (s *Service) RegisterEvidence(group *gin.RouterGroup, evidence *investigationevidence.Store) error {
	if group == nil || s == nil || s.auth == nil || s.ledger == nil || !evidence.UsesPool(s.pool) {
		return wf.ErrUnavailable
	}
	g := group.Group("/investigations", s.authenticate)
	g.POST("/scopes/:scope/work/:work/evidence", func(c *gin.Context) { s.readEvidence(c, evidence) })
	return nil
}

type evidenceRequest struct {
	Version         uint64 `json:"version"`
	EvidenceVersion uint64 `json:"evidence_version"`
	Ref             string `json:"ref"`
}

func (s *Service) readEvidence(c *gin.Context, evidence *investigationevidence.Store) {
	a := actor(c)
	work, ok := localRef(c, a)
	if !ok {
		return
	}
	var in evidenceRequest
	if !decode(c, &in) {
		return
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(in.Ref)
	if err != nil || len(b) != sha256.Size || in.Version == 0 || in.EvidenceVersion == 0 {
		fail(c, wf.ErrInvalid)
		return
	}
	request := investigationevidence.ReadRequest{Scope: work.Scope, Attempt: sha256.Sum256(b)}
	view, err := evidence.Access(c.Request.Context(), a, request, func(ctx context.Context, tx pgx.Tx) (wf.EvidenceRef, bool) {
		current, err := s.ledger.LockLocalEvidence(ctx, tx, a, work)
		if err != nil || current.Work.Version != in.Version || current.Basis.Version != in.EvidenceVersion {
			return wf.EvidenceRef{}, false
		}
		refs, ok := s.resolve(localBinding(a, work, in.Version, in.EvidenceVersion), current.Basis.Evidence, []string{in.Ref})
		if !ok || len(refs) != 1 {
			return wf.EvidenceRef{}, false
		}
		return refs[0], true
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, view)
}
