// Package sqlchangepreview evaluates one synthetic change from an approved
// metadata projection. It neither parses statement text nor connects to a
// database, and its decisions cannot authorize execution.
package sqlchangepreview

const ruleVersion = "offline-sql-rules-v1"
const maxEstimatedRows = 1_000_000_000
const maxNarrowRows = 1000

type Engine string

const (
	MySQL      Engine = "mysql"
	PostgreSQL Engine = "postgresql"
)

type Classification string

const (
	Classified  Classification = "classified"
	Incomplete  Classification = "incomplete"
	Unsupported Classification = "unsupported"
)

type Operation string

const (
	Read                   Operation = "read"
	Insert                 Operation = "insert"
	Update                 Operation = "update"
	Delete                 Operation = "delete"
	Merge                  Operation = "merge"
	CreateIndex            Operation = "create_index"
	ModifySchema           Operation = "modify_schema"
	RemoveData             Operation = "remove_data"
	DatabaseAdministration Operation = "database_administration"
)

type Impact string

const (
	ImpactUnknown   Impact = "unknown"
	ImpactBounded   Impact = "bounded"
	ImpactUnbounded Impact = "unbounded"
)

type SideEffects string

const (
	EffectsUnknown  SideEffects = "unknown"
	EffectsNone     SideEffects = "none_reported"
	EffectsLocking  SideEffects = "locking"
	EffectsExternal SideEffects = "external"
)

type Risk string

const (
	RiskLow      Risk = "low"
	RiskElevated Risk = "elevated"
	RiskHigh     Risk = "high"
)

type Disposition string

const (
	Blocked            Disposition = "blocked"
	ReadOnlyReview     Disposition = "read_only_review"
	ManualChangeReview Disposition = "manual_change_review"
)

type Rule string

const (
	UnsupportedEngine            Rule = "unsupported_engine"
	MissingStatement             Rule = "statement_missing"
	MultipleStatements           Rule = "multiple_statements"
	UnknownClassification        Rule = "classification_unverified"
	UnsupportedOperation         Rule = "operation_unsupported"
	UnverifiedSideEffects        Rule = "side_effects_unverified"
	ReadEffects                  Rule = "read_side_effects_reported"
	ExternalEffects              Rule = "external_effects_reported"
	AdministrativeChange         Rule = "administrative_change_excluded"
	ReadClassification           Rule = "read_classification_reported"
	UnknownRowImpact             Rule = "row_impact_unverified"
	UnboundedRowImpact           Rule = "row_impact_unbounded"
	LargeRowImpact               Rule = "estimated_rows_above_threshold"
	BoundedRowImpact             Rule = "bounded_row_impact_reported"
	SchemaChange                 Rule = "schema_change_requires_review"
	DestructiveChange            Rule = "data_removal_excluded"
	MySQLDDLBoundary             Rule = "mysql_schema_implicit_commit_possible"
	MySQLStorageUnverified       Rule = "mysql_transaction_support_unverified"
	MySQLStorageNontransactional Rule = "mysql_nontransactional_storage_reported"
	PGTransactionUnverified      Rule = "postgresql_transaction_mode_unverified"
	PGDDLBoundary                Rule = "postgresql_schema_recovery_operation_specific"
	PGIndexBoundary              Rule = "postgresql_concurrent_index_outside_transaction"
	LockingImpact                Rule = "locking_reported"
)

type TransactionMode string

const (
	ModeUnknown                  TransactionMode = "unknown"
	MySQLTransactionalStorage    TransactionMode = "mysql_transactional_storage"
	MySQLNontransactionalStorage TransactionMode = "mysql_nontransactional_storage"
	PGStandardOperation          TransactionMode = "postgresql_standard_operation"
	PGConcurrentIndex            TransactionMode = "postgresql_concurrent_index"
)

// Facts are resolved by the trusted synthetic source, not a user assertion or
// a heuristic classification of executable text. Zero values are unknown.
type Facts struct {
	Engine         Engine
	Classification Classification
	Statements     int
	Operation      Operation
	SideEffects    SideEffects
	Impact         Impact
	RowEstimate    *int
	Mode           TransactionMode
}

type Decision struct {
	RuleVersion string      `json:"rule_version"`
	Risk        Risk        `json:"risk"`
	Disposition Disposition `json:"disposition"`
	Reasons     []Rule      `json:"reasons"`
}

func assess(f Facts) Decision {
	d := Decision{RuleVersion: ruleVersion, Risk: RiskHigh, Disposition: Blocked}
	if f.Engine != MySQL && f.Engine != PostgreSQL {
		d.Reasons = append(d.Reasons, UnsupportedEngine)
	}
	if f.Statements <= 0 {
		d.Reasons = append(d.Reasons, MissingStatement)
	} else if f.Statements > 1 {
		d.Reasons = append(d.Reasons, MultipleStatements)
	}
	if f.Classification != Classified {
		d.Reasons = append(d.Reasons, UnknownClassification)
	}
	if len(d.Reasons) > 0 {
		return d
	}
	switch f.SideEffects {
	case EffectsNone, EffectsLocking:
	case EffectsExternal:
		d.Reasons = append(d.Reasons, ExternalEffects)
		return d
	default:
		d.Reasons = append(d.Reasons, UnverifiedSideEffects)
		return d
	}
	if !validMode(f) {
		d.Reasons = append(d.Reasons, UnknownClassification)
		return d
	}
	switch f.Operation {
	case Read:
		if f.SideEffects != EffectsNone {
			d.Reasons = append(d.Reasons, ReadEffects)
			return d
		}
		d.Risk, d.Disposition = RiskLow, ReadOnlyReview
		d.Reasons = append(d.Reasons, ReadClassification)
	case DatabaseAdministration:
		d.Reasons = append(d.Reasons, AdministrativeChange)
	case RemoveData:
		d.Reasons = append(d.Reasons, DestructiveChange)
	case CreateIndex, ModifySchema:
		d.Disposition = ManualChangeReview
		d.Reasons = append(d.Reasons, SchemaChange)
		switch {
		case f.Engine == MySQL:
			d.Reasons = append(d.Reasons, MySQLDDLBoundary)
		case f.Mode == PGConcurrentIndex:
			d.Reasons = append(d.Reasons, PGIndexBoundary)
		default:
			d.Reasons = append(d.Reasons, PGDDLBoundary)
		}
	case Insert, Update, Delete, Merge:
		if f.Operation == Merge && f.Engine != PostgreSQL {
			d.Reasons = append(d.Reasons, UnsupportedOperation)
			return d
		}
		switch f.Impact {
		case ImpactUnbounded:
			d.Reasons = append(d.Reasons, UnboundedRowImpact)
			return d
		case ImpactBounded:
		default:
			d.Reasons = append(d.Reasons, UnknownRowImpact)
			return d
		}
		if f.RowEstimate == nil || *f.RowEstimate < 0 || *f.RowEstimate > maxEstimatedRows {
			d.Reasons = append(d.Reasons, UnknownRowImpact)
			return d
		}
		d.Disposition = ManualChangeReview
		if *f.RowEstimate > maxNarrowRows {
			d.Reasons = append(d.Reasons, LargeRowImpact)
		} else {
			d.Risk = RiskElevated
			d.Reasons = append(d.Reasons, BoundedRowImpact)
		}
		switch {
		case f.Engine == MySQL && f.Mode == MySQLNontransactionalStorage:
			d.Risk = RiskHigh
			d.Reasons = append(d.Reasons, MySQLStorageNontransactional)
		case f.Engine == MySQL && f.Mode != MySQLTransactionalStorage:
			d.Risk = RiskHigh
			d.Reasons = append(d.Reasons, MySQLStorageUnverified)
		case f.Engine == PostgreSQL && f.Mode != PGStandardOperation:
			d.Risk = RiskHigh
			d.Reasons = append(d.Reasons, PGTransactionUnverified)
		}
	default:
		d.Reasons = append(d.Reasons, UnsupportedOperation)
	}
	if f.SideEffects == EffectsLocking && d.Disposition == ManualChangeReview {
		d.Risk = RiskHigh
		d.Reasons = append(d.Reasons, LockingImpact)
	}
	return d
}

func validMode(f Facts) bool {
	switch f.Mode {
	case "", ModeUnknown:
		return true
	case MySQLTransactionalStorage, MySQLNontransactionalStorage:
		return f.Engine == MySQL
	case PGStandardOperation:
		return f.Engine == PostgreSQL
	case PGConcurrentIndex:
		return f.Engine == PostgreSQL && f.Operation == CreateIndex
	default:
		return false
	}
}
