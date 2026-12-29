// Package auditsource persists explicitly imported, approved audit metadata.
// It does not authenticate senders, open a source, or start background work.
package auditsource

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

//go:embed migrations/*.up.sql
var sourceSQL embed.FS

// Migrations returns the opt-in schema. It does not apply or register it.
func Migrations() store.MigrationSource {
	files, err := fs.Sub(sourceSQL, "migrations")
	if err != nil {
		panic(err)
	}
	return store.MigrationSource{Module: "audit_offline_source", FS: files}
}

var (
	ErrInvalid     = errors.New("invalid offline audit source input")
	ErrUnavailable = errors.New("offline audit source unavailable")
	ErrExists      = errors.New("offline audit source already registered")
)

const (
	ImportVersion uint16 = 1
	MaxBatchRows         = 500
	maxBatchBytes        = 16 << 20
	maxRetention         = 366 * 24 * time.Hour
)

// Fields selects optional metadata. Audit ID, stage, request/stage times, verb,
// and namespace/API group/API version/resource are baseline import fields.
// The normalizer still validates applicable fields before optional projection.
type Fields struct {
	Subject, ObjectName, Subresource, ResponseCode bool
	ObservationAnnotations                         bool
}

// Config binds one authenticated offline lane to one canonical namespace. The
// owner-approved policy is immutable after registration. The operational
// switch is changed separately through SetEnabled.
type Config struct {
	Origin    auditmetadata.Origin
	Namespace string
	Version   uint16
	Stages    []auditmetadata.Stage
	Fields    Fields
	Retention time.Duration
}

type Actor struct{ Tenant, Subject string }
type Operation string

const (
	RegisterSource  Operation = "register_source"
	SwitchSource    Operation = "switch_source"
	ImportMetadata  Operation = "import_metadata"
	ReadMetadata    Operation = "read_metadata"
	ReadObservation Operation = "read_observation"
	ReadStatistics  Operation = "read_statistics"
	ExpireMetadata  Operation = "expire_metadata"
)

// Authority must authenticate the actor and pin the current per-source grant
// through commit within tx, including revoke conditions. For ImportMetadata it
// must also vouch for the source lane and importer, not trust event claims. It
// must not commit tx. There is no default authority or public route.
type Authority interface {
	LockSource(context.Context, pgx.Tx, Actor, auditmetadata.Origin, Operation) error
}

type Ledger struct {
	pool *pgxpool.Pool
	auth Authority
}

func New(pool *pgxpool.Pool, auth Authority) (*Ledger, error) {
	if pool == nil || auth == nil {
		return nil, ErrUnavailable
	}
	return &Ledger{pool: pool, auth: auth}, nil
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func validOrigin(o auditmetadata.Origin) bool {
	return identifier.MatchString(o.Tenant) && identifier.MatchString(o.Source) && identifier.MatchString(o.Cluster)
}

func (c Config) binding() auditmetadata.Binding {
	return auditmetadata.Binding{
		Origin: c.Origin, Namespaces: []string{c.Namespace}, Stages: c.Stages, IncludeSubject: c.Fields.Subject,
	}
}

func (c Config) valid() bool {
	if c.Version != ImportVersion || c.Retention < time.Second || c.Retention > maxRetention || c.Retention%time.Second != 0 || len(c.Stages) > 4 {
		return false
	}
	seen := make(map[auditmetadata.Stage]bool, len(c.Stages))
	for _, stage := range c.Stages {
		if seen[stage] {
			return false
		}
		seen[stage] = true
	}
	_, err := auditmetadata.Normalize(c.binding(), nil)
	return err == nil
}

func transact[T any](ctx context.Context, l *Ledger, a Actor, o auditmetadata.Origin, op Operation, apply func(pgx.Tx) (T, error)) (T, error) {
	var out, zero T
	if l == nil || l.pool == nil || l.auth == nil || a.Tenant != o.Tenant || a.Subject == "" || !validOrigin(o) {
		return zero, ErrUnavailable
	}
	readyToCommit := false
	err := store.InTx(ctx, l.pool, func(tx pgx.Tx) error {
		if l.auth.LockSource(ctx, tx, a, o, op) != nil {
			return ErrUnavailable
		}
		var err error
		out, err = apply(tx)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		readyToCommit = true
		return nil
	})
	switch {
	case err == nil:
		return out, nil
	case readyToCommit && isOfflineOperation(op):
		return zero, ErrOutcomeUnknown
	case errors.Is(err, ErrInvalid):
		return zero, ErrInvalid
	case errors.Is(err, ErrExists):
		return zero, ErrExists
	case errors.Is(err, ErrBackpressure):
		return zero, ErrBackpressure
	case errors.Is(err, ErrCheckpoint):
		return zero, ErrCheckpoint
	default:
		return zero, ErrUnavailable
	}
}

// Register persists an approved source in the disabled state. The same
// tenant/source name cannot later acquire a different cluster or policy.
func (l *Ledger) Register(ctx context.Context, a Actor, c Config) error {
	c.Stages = slices.Clone(c.Stages)
	if !c.valid() {
		return ErrInvalid
	}
	stages := make([]string, len(c.Stages))
	for i, stage := range c.Stages {
		stages[i] = string(stage)
	}
	_, err := transact(ctx, l, a, c.Origin, RegisterSource, func(tx pgx.Tx) (struct{}, error) {
		o, f := c.Origin, c.Fields
		_, err := tx.Exec(ctx, `INSERT INTO audit_offline_sources
			(tenant_id, source_id, cluster_id, namespace, import_version, stages, include_subject,
			 include_object_name, include_subresource, include_response_code, retention_seconds, include_observation_annotations)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
			o.Tenant, o.Source, o.Cluster, c.Namespace, int32(c.Version), stages, f.Subject, f.ObjectName,
			f.Subresource, f.ResponseCode, int32(c.Retention/time.Second), f.ObservationAnnotations)
		if store.IsUniqueViolation(err) {
			return struct{}{}, ErrExists
		}
		return struct{}{}, err
	})
	return err
}

// SetEnabled serializes with in-flight imports. Disabling does not extend
// retention or prevent authorized expiry of previously approved data.
func (l *Ledger) SetEnabled(ctx context.Context, a Actor, o auditmetadata.Origin, enabled bool) error {
	_, err := transact(ctx, l, a, o, SwitchSource, func(tx pgx.Tx) (struct{}, error) {
		tag, err := tx.Exec(ctx, `UPDATE audit_offline_sources SET enabled=$4
			WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3`, o.Tenant, o.Source, o.Cluster, enabled)
		if err != nil || tag.RowsAffected() != 1 {
			return struct{}{}, ErrUnavailable
		}
		return struct{}{}, nil
	})
	return err
}

type sourceState struct {
	Config
	enabled bool
	now     time.Time
	totals  IntakeCounts
}

func lockSource(ctx context.Context, tx pgx.Tx, o auditmetadata.Origin) (sourceState, error) {
	s := sourceState{Config: Config{Origin: o}}
	var version, retention int32
	var stages []string
	var locked int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM audit_offline_sources WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3 FOR UPDATE`,
		o.Tenant, o.Source, o.Cluster).Scan(&locked); err != nil {
		return sourceState{}, ErrUnavailable
	}
	// A persisted high-water time prevents a backwards clock adjustment from
	// making previously expired metadata eligible again.
	err := tx.QueryRow(ctx, `UPDATE audit_offline_sources
		SET observed_at=GREATEST(observed_at, clock_timestamp())
		WHERE tenant_id=$1 AND source_id=$2 AND cluster_id=$3
		RETURNING namespace, import_version, stages, include_subject, include_object_name,
		          include_subresource, include_response_code, retention_seconds, enabled, observed_at, intake_totals,
		          include_observation_annotations`,
		o.Tenant, o.Source, o.Cluster).Scan(&s.Namespace, &version, &stages, &s.Fields.Subject,
		&s.Fields.ObjectName, &s.Fields.Subresource, &s.Fields.ResponseCode, &retention, &s.enabled, &s.now, &s.totals,
		&s.Fields.ObservationAnnotations)
	if err != nil {
		return sourceState{}, ErrUnavailable
	}
	s.Version, s.Retention = uint16(version), time.Duration(retention)*time.Second
	for _, stage := range stages {
		s.Stages = append(s.Stages, auditmetadata.Stage(stage))
	}
	if !s.Config.valid() {
		return sourceState{}, ErrUnavailable
	}
	return s, nil
}

func (s sourceState) cutoff() time.Time { return s.now.Add(-s.Retention) }
