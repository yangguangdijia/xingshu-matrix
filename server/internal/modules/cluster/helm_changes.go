package cluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/jobs"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

const (
	helmApprovalType   = "cluster.helm-change"
	HelmReviewJobType  = "cluster.helm-review"
	helmPlanningSchema = 1
	helmEnvelopeLimit  = 256 << 10
)

// HelmUpgradeValuesSource resolves the proposed overrides in memory at plan,
// approval and job review time. A missing or changed source fails closed.
type HelmUpgradeValuesSource interface {
	HelmUpgradeValues(context.Context, HelmChangeRequest) (json.RawMessage, error)
}

type HelmChangeDependencies struct {
	Planning  HelmPlanningSource
	Artifacts HelmArtifactSource
	Values    HelmUpgradeValuesSource
}

type helmChangeService struct {
	inputs HelmChangeDependencies
}

// helmPlanEnvelope is the approval ticket payload. The review is encrypted so
// that the plan summary and input digest are not stored in plaintext.
type helmPlanEnvelope struct {
	Schema int    `json:"schema"`
	PlanID string `json:"plan_id"`
	Seal   string `json:"review_seal"`
}

type helmSealedReview struct {
	ApplicantID int64
	ClusterName string
	Env         string
	Registry    string
	Evidence    helmPlanEvidence
	Summary     HelmPlanSummary
}

type helmReviewJob struct {
	Schema   int    `json:"schema"`
	PlanID   string `json:"plan_id"`
	TicketID int64  `json:"ticket_id"`
}

type HelmReviewReceipt struct {
	PlanID           string `json:"plan_id"`
	JobID            int64  `json:"job_id"`
	ReviewStatus     string `json:"review_status"`
	ExecutionEnabled bool   `json:"execution_enabled"`
}

func helmPlanningUnavailable() error {
	return httpx.NewError(http.StatusServiceUnavailable, httpx.CodeUnavailable, "Helm change planning is not available")
}

// RegisterHelmChanges opts in to the non-executing workflow during module setup,
// after Register supplies the core dependencies and before the jobs worker starts.
// Normal startup does not call it or wire real sources.
func (m *Module) RegisterHelmChanges(in HelmChangeDependencies) error {
	if m == nil || m.d == nil || m.d.DB == nil || m.d.RBAC == nil || m.d.Approval == nil ||
		m.d.Crypto == nil || m.d.Jobs == nil || m.d.Jobs.DB == nil || m.d.Jobs.Registry == nil || in.Planning == nil ||
		(in.Artifacts == nil) != (in.Values == nil) {
		return helmPlanningUnavailable()
	}
	if m.helmChanges != nil {
		return httpx.Conflict("Helm change planning is already registered")
	}
	if err := m.d.Approval.Register(approval.TypeSpec{
		Type: helmApprovalType, Module: "cluster", Description: "Helm release plan approval (review only)",
		CreatePermission: PermWorkloadWrite, Timeout: time.Minute, HandoffOnly: true,
		Handler: approval.HandlerFunc(m.onHelmApproved), AuthorizeDecision: m.authorizeHelmDecision,
		SanitizePayload: func(json.RawMessage) json.RawMessage {
			return json.RawMessage(`{"helm_plan_redacted":true}`)
		},
	}); err != nil {
		return err
	}
	if err := m.d.Jobs.Registry.Register(HelmReviewJobType, m.reviewHelmJob, jobs.HandlerOptions{MaxAttempts: 1, Timeout: time.Minute}); err != nil {
		return err
	}
	m.helmChanges = &helmChangeService{inputs: in}
	return nil
}

func (m *Module) helmReady() bool { return m != nil && m.helmChanges != nil }

// PrepareHelmChange returns only the authorized summary. It never opens a ticket or job.
func (m *Module) PrepareHelmChange(ctx context.Context, in HelmChangeRequest) (HelmPlanSummary, error) {
	_, review, err := m.prepareHelmChange(ctx, in)
	return review.Summary, err
}

// SubmitHelmChange rebuilds the plan, sends it through runChange and returns only
// a pending ticket. The input is the same request used to preview the plan.
func (m *Module) SubmitHelmChange(ctx context.Context, in HelmChangeRequest) (*approval.Ticket, error) {
	cl, review, err := m.prepareHelmChange(ctx, in)
	if err != nil {
		return nil, err
	}
	planID := uuid.NewString()
	plaintext, err := json.Marshal(review)
	if err != nil {
		return nil, helmPlanningUnavailable()
	}
	seal, err := m.d.Crypto.EncryptBytes(plaintext, helmReviewAAD(planID))
	if err != nil {
		return nil, helmPlanningUnavailable()
	}
	in = review.Summary.Request
	plan, err := json.Marshal(helmPlanEnvelope{Schema: helmPlanningSchema, PlanID: planID, Seal: seal})
	if err != nil {
		return nil, helmPlanningUnavailable()
	}
	_, ticket, err := m.runChange(ctx, rbac.FromContext(ctx), cl, changePayload{
		ClusterID: cl.ID, Cluster: cl.Name, Action: in.Operation, Namespace: in.Target.Namespace, Kind: "HelmRelease", Name: in.Target.Release, Params: plan,
	}, "")
	return ticket, err
}

func (m *Module) prepareHelmChange(ctx context.Context, in HelmChangeRequest) (*Cluster, helmSealedReview, error) {
	var out helmSealedReview
	if !m.helmReady() {
		return nil, out, helmPlanningUnavailable()
	}
	in, err := normalizeHelmChange(in)
	if err != nil {
		return nil, out, err
	}
	p := rbac.FromContext(ctx)
	if err := helmPrincipal(p, in.Target, PermWorkloadWrite); err != nil {
		return nil, out, err
	}
	cl, err := m.loadCluster(ctx, in.Target.ClusterID)
	if err != nil {
		return nil, out, err
	}
	out, err = m.rebuildHelmReview(ctx, p, cl, in)
	return cl, out, err
}

func helmPrincipal(p *rbac.Principal, target HelmTarget, permission string) error {
	if p == nil || p.UserID < 1 {
		return httpx.Unauthorized("authentication required for Helm review")
	}
	if p.ViaToken() || p.AuthMethod == "token" || p.ServiceAccount || p.MustChangePassword ||
		!p.Can(permission) || !p.CanCluster(target.ClusterID) || !p.CanNamespace(target.ClusterID, target.Namespace) ||
		!p.CanIn(permission, target.ClusterID, target.Namespace) {
		return httpx.Forbidden("interactive Helm review permission and target scope are required")
	}
	return nil
}

func helmClusterAdmin(p *rbac.Principal, clusterID int64) bool {
	return slices.Contains(p.Roles, "admin") && p.HasClusterWide(clusterID)
}

func helmClusterScoped(s HelmPlanSummary) bool {
	return s.Before.ClusterScoped > 0 || s.After.ClusterScoped > 0
}

func helmRegistryBinding(cl *Cluster) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{cl.ConnectMode, cl.APIServer, cl.encKubeconfig, cl.agentFingerprint}, "\x00")))
	return hex.EncodeToString(sum[:])
}

func (m *Module) rebuildHelmReview(ctx context.Context, p *rbac.Principal, cl *Cluster, in HelmChangeRequest) (helmSealedReview, error) {
	var out helmSealedReview
	if err := helmPrincipal(p, in.Target, PermWorkloadWrite); err != nil {
		return out, err
	}
	if cl.ID != in.Target.ClusterID || strings.TrimSpace(cl.Env) == "" || !p.CanEnv(cl.Env) {
		return out, httpx.Forbidden("Helm target environment is not authorized")
	}
	inputs := m.helmChanges.inputs
	var proposed json.RawMessage
	var err error
	if in.Operation == HelmUpgrade {
		if inputs.Artifacts == nil || inputs.Values == nil {
			return out, helmPlanningUnavailable()
		}
		proposed, err = inputs.Values.HelmUpgradeValues(ctx, in)
		if err != nil {
			return out, helmPlanningUnavailable()
		}
	}
	summary, evidence, err := buildHelmPlan(ctx, in, proposed, inputs.Planning, inputs.Artifacts, helmClusterAdmin(p, cl.ID))
	if err != nil {
		return out, err
	}
	return helmSealedReview{ApplicantID: p.UserID, ClusterName: cl.Name, Env: cl.Env,
		Registry: helmRegistryBinding(cl), Evidence: evidence, Summary: summary}, nil
}

func helmReviewAAD(planID string) []byte { return []byte(helmApprovalType + ":" + planID) }

func (m *Module) openHelmReview(raw json.RawMessage) (string, helmSealedReview, error) {
	var envelope helmPlanEnvelope
	var review helmSealedReview
	if len(raw) > helmEnvelopeLimit || json.Unmarshal(raw, &envelope) != nil || envelope.Schema != helmPlanningSchema {
		return "", review, httpx.Validation("invalid Helm approval plan")
	}
	if id, err := uuid.Parse(envelope.PlanID); err != nil || id.String() != envelope.PlanID {
		return "", review, httpx.Validation("invalid Helm plan identity")
	}
	plaintext, err := m.d.Crypto.DecryptBytes(envelope.Seal, helmReviewAAD(envelope.PlanID))
	if err != nil || json.Unmarshal(plaintext, &review) != nil {
		return "", review, httpx.Conflict("Helm approval plan binding could not be verified")
	}
	in, err := normalizeHelmChange(review.Summary.Request)
	if err != nil || !reflect.DeepEqual(in, review.Summary.Request) || review.ApplicantID < 1 {
		return "", review, httpx.Conflict("Helm approval request binding could not be verified")
	}
	return envelope.PlanID, review, nil
}

// helmPlanTitle names the target because generic approval views redact the payload.
func helmPlanTitle(clusterName string, in HelmChangeRequest) string {
	title := fmt.Sprintf("[%s] %s %s/%s r%d", clusterName, in.Operation, in.Target.Namespace, in.Target.Release, in.ExpectedRevision)
	switch {
	case in.Artifact != nil:
		title += " -> " + in.Artifact.CatalogID + "@" + in.Artifact.ChartVersion
	case in.RollbackRevision > 0:
		title += " -> r" + strconv.Itoa(in.RollbackRevision)
	}
	return title + " (plan review only)"
}

func (m *Module) runHelmChange(ctx context.Context, p *rbac.Principal, cl *Cluster, pl changePayload) (any, *approval.Ticket, error) {
	if !m.helmReady() {
		return nil, nil, helmPlanningUnavailable()
	}
	_, review, err := m.openHelmReview(pl.Params)
	if err != nil {
		return nil, nil, err
	}
	in := review.Summary.Request
	if err := helmPrincipal(p, in.Target, PermWorkloadWrite); err != nil {
		return nil, nil, err
	}
	if cl == nil || p.UserID != review.ApplicantID || !p.CanEnv(review.Env) || cl.ID != in.Target.ClusterID ||
		cl.Name != review.ClusterName || cl.Env != review.Env || helmRegistryBinding(cl) != review.Registry ||
		pl.ClusterID != cl.ID || pl.Cluster != cl.Name || pl.Namespace != in.Target.Namespace || pl.Name != in.Target.Release || pl.Action != in.Operation {
		return nil, nil, httpx.Conflict("Helm approval plan does not match the requested target")
	}
	ticket, pending, err := m.d.Approval.Gate(ctx, p, approval.CreateInput{
		Type: helmApprovalType, Title: helmPlanTitle(cl.Name, in), Env: cl.Env, Payload: pl.Params,
	})
	if err != nil {
		return nil, nil, err
	}
	if !pending || ticket == nil {
		return nil, nil, httpx.Forbidden("Helm changes require an explicit environment approval policy")
	}
	return nil, ticket, nil
}

func (m *Module) helmCurrentPrincipal(ctx context.Context, id int64) (*rbac.Principal, error) {
	var humanActive bool
	if id < 1 || m.d.DB.QueryRow(ctx, `SELECT status='active' AND account_type='human' AND NOT must_change_password FROM users WHERE id=$1`, id).Scan(&humanActive) != nil || !humanActive {
		return nil, httpx.Forbidden("Helm review identity is no longer eligible")
	}
	roles, perms, envs, err := m.d.RBAC.UserAccess(ctx, id)
	if err != nil {
		return nil, helmPlanningUnavailable()
	}
	p, err := m.d.RBAC.ScopedPrincipal(ctx, &rbac.Principal{UserID: id, Roles: roles, Permissions: perms, EnvScope: envs})
	if err != nil {
		return nil, helmPlanningUnavailable()
	}
	return p, nil
}

func (m *Module) helmApprover(ctx context.Context, p *rbac.Principal, review helmSealedReview) error {
	target := review.Summary.Request.Target
	if err := helmPrincipal(p, target, PermWorkloadRead); err != nil {
		return err
	}
	pol, err := m.d.RBAC.GetEnvPolicy(ctx, review.Env)
	if err != nil || pol == nil || !pol.RequireApproval {
		return helmPlanningUnavailable()
	}
	perm := pol.ApproverPermission
	if perm == "" {
		perm = "approval:approve"
	}
	if p.UserID == review.ApplicantID || !p.Can(perm) || !p.CanEnv(review.Env) ||
		(helmClusterScoped(review.Summary) && !helmClusterAdmin(p, target.ClusterID)) {
		return httpx.Forbidden("Helm approver no longer has authority for this plan")
	}
	return nil
}

func (m *Module) authorizeHelmDecision(ctx context.Context, p *rbac.Principal, t *approval.Ticket) error {
	if !m.helmReady() {
		return helmPlanningUnavailable()
	}
	_, review, err := m.openHelmReview(t.Payload)
	if err != nil || t.Env != review.Env || t.ApplicantID != review.ApplicantID {
		return httpx.Conflict("Helm approval no longer matches the plan")
	}
	if err := m.helmApprover(ctx, p, review); err != nil {
		return err
	}
	fresh, err := m.helmCurrentPrincipal(ctx, p.UserID)
	if err != nil {
		return err
	}
	return m.helmApprover(ctx, fresh, review)
}

// verifyHelmApproval rechecks both people and rebuilds the plan from current inputs.
func (m *Module) verifyHelmApproval(ctx context.Context, t *approval.Ticket) (string, helmSealedReview, error) {
	var none helmSealedReview
	if t.Type != helmApprovalType || t.Status != approval.StatusApproved || t.ApproverID == nil {
		return "", none, httpx.Forbidden("Helm plan does not have a recorded approval")
	}
	planID, original, err := m.openHelmReview(t.Payload)
	if err != nil || t.ApplicantID != original.ApplicantID || t.Env != original.Env {
		return "", none, httpx.Conflict("Helm approval no longer matches the plan")
	}
	approver, err := m.helmCurrentPrincipal(ctx, *t.ApproverID)
	if err != nil {
		return "", none, err
	}
	if err := m.helmApprover(ctx, approver, original); err != nil {
		return "", none, err
	}
	applicant, err := m.helmCurrentPrincipal(ctx, t.ApplicantID)
	if err != nil {
		return "", none, err
	}
	in := original.Summary.Request
	if err := helmPrincipal(applicant, in.Target, PermWorkloadWrite); err != nil {
		return "", none, err
	}
	cl, err := m.loadCluster(ctx, in.Target.ClusterID)
	if err != nil || cl.Name != original.ClusterName || cl.Env != original.Env || helmRegistryBinding(cl) != original.Registry {
		return "", none, httpx.Conflict("Helm cluster binding changed since approval was requested")
	}
	current, err := m.rebuildHelmReview(ctx, rbac.WithPrincipal(ctx, applicant), cl, in)
	if err != nil {
		return "", none, err
	}
	if !reflect.DeepEqual(original, current) {
		return "", none, httpx.Conflict("Helm inputs changed since approval was requested")
	}
	return planID, original, nil
}

func helmDedupeKey(t HelmTarget) string {
	return fmt.Sprintf("%d/%s/%s", t.ClusterID, t.Namespace, t.Release)
}

func (m *Module) onHelmApproved(ctx context.Context, ticket *approval.Ticket) (any, error) {
	if !m.helmReady() {
		return nil, helmPlanningUnavailable()
	}
	planID, review, err := m.verifyHelmApproval(ctx, ticket)
	if err != nil {
		return nil, err
	}
	in := review.Summary.Request
	payload := helmReviewJob{Schema: helmPlanningSchema, PlanID: planID, TicketID: ticket.ID}
	var jobID int64
	err = store.InTx(ctx, m.d.DB, func(tx pgx.Tx) error {
		var enqueueErr error
		jobID, enqueueErr = m.d.Jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{
			Type: HelmReviewJobType, Payload: payload, MaxAttempts: 1,
			DedupeKey: helmDedupeKey(in.Target), CreatedBy: ticket.ApplicantID,
		})
		if enqueueErr != nil {
			return enqueueErr
		}
		return recordHelmReview(ctx, tx, ticket, planID, in, jobID, "helm_review_queued")
	})
	if errors.Is(err, jobs.ErrDuplicate) {
		return nil, httpx.Conflict("an unfinished Helm review already exists for this release")
	}
	if err != nil {
		return nil, helmPlanningUnavailable()
	}
	return HelmReviewReceipt{PlanID: planID, JobID: jobID, ReviewStatus: jobs.StatusQueued}, nil
}

func recordHelmReview(ctx context.Context, tx pgx.Tx, t *approval.Ticket, planID string, in HelmChangeRequest, jobID int64, action string) error {
	detail, err := json.Marshal(struct {
		helmReviewJob
		Request HelmChangeRequest `json:"request"`
	}{helmReviewJob{Schema: helmPlanningSchema, PlanID: planID, TicketID: t.ID}, in})
	if err != nil {
		return err
	}
	_, err = audit.WriteChained(ctx, tx, audit.Entry{
		UserID: &t.ApplicantID, Username: t.ApplicantName, Resource: "helm_plan_review", ResourceID: strconv.FormatInt(jobID, 10),
		Action: action, StatusCode: http.StatusOK, Result: audit.ResultSuccess, Detail: detail,
	})
	return err
}

func (m *Module) reviewHelmJob(ctx context.Context, job *jobs.Job) error {
	if !m.helmReady() {
		return jobs.Permanent(helmPlanningUnavailable())
	}
	payload, err := readHelmReviewJob(job)
	if err != nil {
		return jobs.Permanent(err)
	}
	ticket, err := (&approval.PgRepo{DB: m.d.DB}).Get(ctx, payload.TicketID)
	if err != nil {
		return jobs.Permanent(helmPlanningUnavailable())
	}
	planID, review, err := m.verifyHelmApproval(ctx, ticket)
	if err != nil {
		return jobs.Permanent(err)
	}
	in := review.Summary.Request
	if payload.PlanID != planID || job.CreatedBy == nil || *job.CreatedBy != ticket.ApplicantID ||
		job.DedupeKey == nil || *job.DedupeKey != helmDedupeKey(in.Target) {
		return jobs.Permanent(httpx.Conflict("Helm job binding does not match the approved plan"))
	}
	if err := store.InTx(ctx, m.d.DB, func(tx pgx.Tx) error {
		return recordHelmReview(ctx, tx, ticket, planID, in, job.ID, "helm_review_verified")
	}); err != nil {
		return jobs.Permanent(helmPlanningUnavailable())
	}
	return nil
}

func readHelmReviewJob(job *jobs.Job) (helmReviewJob, error) {
	var payload helmReviewJob
	if job == nil || job.Type != HelmReviewJobType || len(job.Payload) > 1024 {
		return payload, httpx.Conflict("invalid Helm review job")
	}
	dec := json.NewDecoder(bytes.NewReader(job.Payload))
	dec.DisallowUnknownFields()
	if dec.Decode(&payload) != nil || payload.Schema != helmPlanningSchema || payload.TicketID < 1 {
		return payload, httpx.Conflict("invalid Helm review job")
	}
	return payload, nil
}

// HelmReviewPlan is the scoped read path for an applicant or eligible approver.
// The generic approval response intentionally does not expose this summary.
func (m *Module) HelmReviewPlan(ctx context.Context, ticketID int64) (HelmPlanSummary, error) {
	_, _, review, err := m.loadVisibleHelmPlan(ctx, ticketID)
	return review.Summary, err
}

// loadVisibleHelmPlan returns an empty review on every error.
func (m *Module) loadVisibleHelmPlan(ctx context.Context, ticketID int64) (*approval.Ticket, string, helmSealedReview, error) {
	var none helmSealedReview
	if !m.helmReady() {
		return nil, "", none, helmPlanningUnavailable()
	}
	p := rbac.FromContext(ctx)
	if p == nil || p.UserID < 1 {
		return nil, "", none, httpx.Unauthorized("authentication required for Helm review")
	}
	t, err := (&approval.PgRepo{DB: m.d.DB}).Get(ctx, ticketID)
	if err != nil || t.Type != helmApprovalType {
		return nil, "", none, httpx.ErrNotFound
	}
	planID, review, err := m.openHelmReview(t.Payload)
	if err != nil || t.Env != review.Env || t.ApplicantID != review.ApplicantID || !p.CanEnv(review.Env) {
		return nil, "", none, httpx.ErrNotFound
	}
	target := review.Summary.Request.Target
	if p.UserID == t.ApplicantID {
		if helmPrincipal(p, target, PermWorkloadWrite) != nil ||
			(helmClusterScoped(review.Summary) && !helmClusterAdmin(p, target.ClusterID)) {
			return nil, "", none, httpx.ErrNotFound
		}
	} else if m.helmApprover(ctx, p, review) != nil {
		return nil, "", none, httpx.ErrNotFound
	}
	cl, err := m.loadCluster(ctx, target.ClusterID)
	if err != nil || cl.Env != review.Env || cl.Name != review.ClusterName || helmRegistryBinding(cl) != review.Registry {
		return nil, "", none, httpx.ErrNotFound
	}
	return t, planID, review, nil
}

// HelmReviewStatus exposes queue progress without claiming a release mutation.
func (m *Module) HelmReviewStatus(ctx context.Context, ticketID, jobID int64) (HelmReviewReceipt, error) {
	var out HelmReviewReceipt
	t, planID, _, err := m.loadVisibleHelmPlan(ctx, ticketID)
	if err != nil {
		return out, err
	}
	job, err := m.d.Jobs.Get(ctx, jobID)
	if err != nil {
		return out, httpx.ErrNotFound
	}
	payload, err := readHelmReviewJob(job)
	if err != nil || payload.TicketID != t.ID || payload.PlanID != planID || !jobs.ValidStatus(job.Status) {
		return out, httpx.ErrNotFound
	}
	return HelmReviewReceipt{PlanID: planID, JobID: job.ID, ReviewStatus: job.Status}, nil
}
