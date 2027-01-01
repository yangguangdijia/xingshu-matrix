package observability

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

type IntakeDisposition string

const (
	IntakeUnassigned       IntakeDisposition = "unassigned"
	IntakeFiring           IntakeDisposition = "firing"
	IntakeResolved         IntakeDisposition = "resolved"
	IntakeDuplicate        IntakeDisposition = "duplicate"
	IntakeStale            IntakeDisposition = "stale"
	IntakeRecoveryPending  IntakeDisposition = "recovery_pending"
	IntakeAlreadyRecovered IntakeDisposition = "already_recovered"
)

// ScopedAlertIntake is an explicit internal entry point, separate from the
// existing webhook and alert queries. It never dispatches notifications.
type ScopedAlertIntake struct {
	db        store.DB
	authorize IntakeAuthorizer
}

func NewScopedAlertIntake(db store.DB, authorize IntakeAuthorizer) (*ScopedAlertIntake, error) {
	if db == nil || authorize == nil {
		return nil, ErrAlertIntakeDenied
	}
	return &ScopedAlertIntake{db: db, authorize: authorize}, nil
}

func (s *ScopedAlertIntake) IngestAlertmanager(ctx context.Context, sourceID uuid.UUID, e IntakeAlertmanagerEvent) (IntakeDisposition, error) {
	return s.ingest(ctx, IntakeSource{ID: sourceID, Kind: IntakeAlertmanager}, alertmanagerIntakeEvent(e))
}

func (s *ScopedAlertIntake) IngestZabbix(ctx context.Context, sourceID uuid.UUID, e IntakeZabbixEvent) (IntakeDisposition, error) {
	return s.ingest(ctx, IntakeSource{ID: sourceID, Kind: IntakeZabbix}, zabbixIntakeEvent(e))
}

// IngestWebhook accepts values already mapped by a trusted source adapter.
func (s *ScopedAlertIntake) IngestWebhook(ctx context.Context, sourceID uuid.UUID, e IntakeEvent) (IntakeDisposition, error) {
	return s.ingest(ctx, IntakeSource{ID: sourceID, Kind: IntakeWebhook}, e)
}

func (s *ScopedAlertIntake) intakeGrant(ctx context.Context, source IntakeSource, route string) (IntakeGrant, IntakeBinding, error) {
	if s == nil || s.authorize == nil || source.ID == uuid.Nil || ctx.Err() != nil {
		return IntakeGrant{}, IntakeBinding{}, ErrAlertIntakeDenied
	}
	g, err := s.authorize(ctx, source)
	if err != nil || ctx.Err() != nil || g.Source != source || g.TenantID == uuid.Nil || g.Version == uuid.Nil ||
		g.Class != IntakeOrdinaryAlert || !g.Synthetic || len(g.Bindings) > 1024 {
		return IntakeGrant{}, IntakeBinding{}, ErrAlertIntakeDenied
	}
	var binding IntakeBinding
	routes := make(map[string]bool, len(g.Bindings))
	ids := make(map[uuid.UUID]bool, len(g.Bindings))
	for _, b := range g.Bindings {
		if b.ID == uuid.Nil || b.ClusterID <= 0 || !rbac.ValidNamespace(b.Namespace) ||
			strings.TrimSpace(b.Route) == "" || !validIntakeText(b.Route, 128) || strings.TrimSpace(b.Environment) == "" ||
			!validIntakeText(b.Environment, 128) || !validIntakeText(b.Service, 128) || ids[b.ID] || routes[b.Route] {
			return IntakeGrant{}, IntakeBinding{}, ErrAlertIntakeDenied
		}
		routes[b.Route], ids[b.ID] = true, true
		if b.Route == route {
			binding = b
		}
	}
	return g, binding, nil
}

func (s *ScopedAlertIntake) ingest(ctx context.Context, source IntakeSource, e IntakeEvent) (IntakeDisposition, error) {
	g, binding, err := s.intakeGrant(ctx, source, e.Route)
	if err != nil {
		return "", err
	}
	event, err := normalizeIntakeEvent(source, e)
	if err != nil {
		return "", err
	}
	var outcome IntakeDisposition
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		if binding.ID == uuid.Nil {
			_, err = tx.Exec(ctx, `INSERT INTO obs_intake_unassigned(tenant_id,source_id,source_kind,grant_version,reason)
				VALUES ($1,$2,$3,$4,'unmapped_route') ON CONFLICT DO NOTHING`, g.TenantID, source.ID, source.Kind, g.Version)
			outcome = IntakeUnassigned
		} else {
			outcome, err = applyIntakeAlert(ctx, tx, g, binding, event)
		}
		if err != nil {
			return err
		}
		if current, route, err := s.intakeGrant(ctx, source, e.Route); err != nil || current.TenantID != g.TenantID || current.Version != g.Version || route != binding {
			return ErrAlertIntakeDenied
		}
		return nil
	})
	if errors.Is(err, ErrAlertIntakeDenied) {
		return "", ErrAlertIntakeDenied
	}
	if err != nil {
		return "", ErrAlertIntakeUnavailable
	}
	return outcome, nil
}

func applyIntakeAlert(ctx context.Context, tx pgx.Tx, g IntakeGrant, binding IntakeBinding, e intakeAlert) (IntakeDisposition, error) {
	key := []any{g.TenantID, g.Source.ID, g.Source.Kind, binding.ID, e.Fingerprint}
	// Serialize first insert and early recovery even when the current row does
	// not exist yet. A lock hash collision only delays an unrelated transaction.
	lockKey := "obs:intake:" + g.TenantID.String() + ":" + g.Source.ID.String() + ":" + string(g.Source.Kind) + ":" + binding.ID.String() + ":" + e.Fingerprint
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); err != nil {
		return "", err
	}
	const predicate = `tenant_id=$1 AND source_id=$2 AND source_kind=$3 AND binding_id=$4 AND fingerprint=$5`
	var starts time.Time
	var status, environment, namespace, service string
	var clusterID int64
	err := tx.QueryRow(ctx, `SELECT starts_at,status,environment,cluster_id,namespace,service FROM obs_intake_alerts WHERE `+predicate, key...).Scan(
		&starts, &status, &environment, &clusterID, &namespace, &service)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if exists && (environment != binding.Environment || clusterID != binding.ClusterID || namespace != binding.Namespace || service != binding.Service) {
		return "", ErrAlertIntakeDenied
	}
	if exists && e.StartsAt.Before(starts) {
		return IntakeStale, nil
	}
	if e.Status == "resolved" {
		if exists && e.StartsAt.Equal(starts) {
			if status == "resolved" {
				return IntakeDuplicate, nil
			}
			_, err := tx.Exec(ctx, `UPDATE obs_intake_alerts SET status='resolved',ends_at=$6,last_received_at=clock_timestamp() WHERE `+predicate, append(key, e.EndsAt)...)
			return IntakeResolved, err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO obs_intake_early_recoveries(tenant_id,source_id,source_kind,binding_id,fingerprint,starts_at,ends_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT DO NOTHING`, append(key, e.StartsAt, e.EndsAt)...)
		if err != nil {
			return "", err
		}
		if tag.RowsAffected() == 0 {
			return IntakeDuplicate, nil
		}
		return IntakeRecoveryPending, nil
	}
	if exists && e.StartsAt.Equal(starts) {
		if status == "resolved" {
			return IntakeAlreadyRecovered, nil
		}
		return IntakeDuplicate, nil
	}
	var recoveredAt *time.Time
	err = tx.QueryRow(ctx, `SELECT ends_at FROM obs_intake_early_recoveries WHERE `+predicate+` AND starts_at=$6`, append(key, e.StartsAt)...).Scan(&recoveredAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	status, disposition := "firing", IntakeFiring
	if recoveredAt != nil {
		status, disposition = "resolved", IntakeAlreadyRecovered
	}
	_, err = tx.Exec(ctx, `INSERT INTO obs_intake_alerts(tenant_id,source_id,source_kind,binding_id,fingerprint,
		environment,cluster_id,namespace,service,title,description,severity,status,generator_url,starts_at,ends_at,fire_count)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,1)
		ON CONFLICT (tenant_id,source_id,source_kind,binding_id,fingerprint) DO UPDATE SET
			title=EXCLUDED.title,description=EXCLUDED.description,severity=EXCLUDED.severity,generator_url=EXCLUDED.generator_url,
			status=EXCLUDED.status,starts_at=EXCLUDED.starts_at,ends_at=EXCLUDED.ends_at,
			fire_count=obs_intake_alerts.fire_count+1,last_received_at=clock_timestamp()`,
		append(key, binding.Environment, binding.ClusterID, binding.Namespace, binding.Service,
			e.Title, e.Description, e.Severity, status, e.GeneratorURL, e.StartsAt, recoveredAt)...)
	if err != nil {
		return "", err
	}
	// These markers can no longer match an occurrence that advances the state.
	_, err = tx.Exec(ctx, `DELETE FROM obs_intake_early_recoveries WHERE `+predicate+` AND starts_at <= $6`, append(key, e.StartsAt)...)
	return disposition, err
}
