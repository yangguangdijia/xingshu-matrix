package crypto

import (
	"errors"
	"slices"

	"github.com/google/uuid"
)

var ErrOfflineRotationEvidence = errors.New("offline rotation inventory or evidence unavailable")

// EncryptedColumn names a registered storage field and its existing AAD
// convention. The description is metadata, not an AAD builder or SQL input.
type EncryptedColumn struct {
	Table, Column, AAD string
}

type EncryptedColumnRef struct{ Table, Column string }

// This allowlist covers the explicitly corroborated column-backed formats.
// It is not a census of nested approval payloads, backups or other copies.
var offlineEncryptedColumns = [...]EncryptedColumn{
	{"ai_models", "api_key_enc", "fixed:ai_models.api_key"},
	{"automation_ansible_preflights", "payload_enc", "automation:preflight:<token_hash>"},
	{"automation_config_changes", "payload_enc", "none"},
	{"automation_runs", "payload_enc", "automation:run:<run_id>"},
	{"bastion_accounts", "passphrase_enc", "none"},
	{"bastion_accounts", "pending_secret_enc", "none"},
	{"bastion_accounts", "secret_enc", "none"},
	{"bastion_db_queries", "sql_enc", "bastion:sql:<query_id>"},
	{"cicd_applications", "git_token_enc", "none"},
	{"cicd_applications", "webhook_secret_enc", "none"},
	{"cicd_argocd", "token_enc", "none"},
	{"cicd_config_changes", "payload_enc", "none"},
	{"cicd_credentials", "secret_enc", "none"},
	{"cicd_jenkins", "token_enc", "none"},
	{"cicd_targets", "kubeconfig_enc", "none"},
	{"cluster_agent_keys", "secret_enc", "fixed:cluster-agent:relay-key"},
	{"cluster_agent_sessions", "secret_enc", "cluster:<cluster_id>:agent-session"},
	{"cluster_clusters", "kubeconfig", "none"},
	{"cluster_component_operations", "config_encrypted", "cluster-component:<operation_id>"},
	{"cluster_registry_changes", "payload_enc", "cluster-registry:<id>:<env>:<action>:<applicant_id>"},
	{"hosts_relay_keys", "secret_enc", "fixed:hosts-agent:relay-key"},
	{"mfa_challenges", "pending_secret", "user_mfa:<user_id>"},
	{"middleware_instances", "auth_enc", "none"},
	{"obs_channels", "config_enc", "none"},
	{"obs_datasources", "secret_enc", "none"},
	{"provision_jobs", "request_enc", "provision:<name>"},
	{"settings", "value", "settings:<key> (secret=true only)"},
	{"user_mfa", "secret_enc", "user_mfa:<user_id>"},
	{"ws_tickets", "token_enc", "none"},
}

func OfflineEncryptedColumns() []EncryptedColumn { return slices.Clone(offlineEncryptedColumns[:]) }

func offlineColumnIndex(ref EncryptedColumnRef) int {
	return slices.IndexFunc(offlineEncryptedColumns[:], func(c EncryptedColumn) bool {
		return c.Table == ref.Table && c.Column == ref.Column
	})
}

// ExternalKeyReference only stores an opaque inventory ID. It has no provider
// fields, addresses, credentials, resolver, or key material access.
type ExternalKeyReference struct{ id uuid.UUID }

func NewExternalKeyReference(id uuid.UUID) (ExternalKeyReference, error) {
	if !offlineOpaqueID(id) {
		return ExternalKeyReference{}, ErrOfflineRotationEvidence
	}
	return ExternalKeyReference{id: id}, nil
}

func (r ExternalKeyReference) ID() uuid.UUID { return r.id }

func offlineOpaqueID(id uuid.UUID) bool { return id.Version() == 4 && id.Variant() == uuid.RFC4122 }

type OfflineColumnKeyBinding struct {
	Column EncryptedColumnRef
	Key    ExternalKeyReference
}

// OfflineKeyInventory is a caller-supplied synthetic snapshot, not a provider
// registry. An absent binding is not proof that a key has no references.
type OfflineKeyInventory struct {
	revision uuid.UUID
	bindings []OfflineColumnKeyBinding
}

func NewOfflineKeyInventory(revision uuid.UUID, bindings []OfflineColumnKeyBinding) (OfflineKeyInventory, error) {
	if !offlineOpaqueID(revision) || len(bindings) > len(offlineEncryptedColumns) {
		return OfflineKeyInventory{}, ErrOfflineRotationEvidence
	}
	seen := make(map[EncryptedColumnRef]bool, len(bindings))
	for _, binding := range bindings {
		if offlineColumnIndex(binding.Column) < 0 || !offlineOpaqueID(binding.Key.id) || seen[binding.Column] {
			return OfflineKeyInventory{}, ErrOfflineRotationEvidence
		}
		seen[binding.Column] = true
	}
	return OfflineKeyInventory{revision: revision, bindings: slices.Clone(bindings)}, nil
}

func (i OfflineKeyInventory) Bindings() []OfflineColumnKeyBinding { return slices.Clone(i.bindings) }
