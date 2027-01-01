package observability

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

var (
	ErrAlertIntakeDenied      = errors.New("alert intake source is not authorized")
	ErrAlertIntakeInvalid     = errors.New("invalid ordinary alert event")
	ErrAlertIntakeUnavailable = errors.New("alert intake store unavailable")
)

type IntakeSourceKind string

const (
	IntakeAlertmanager IntakeSourceKind = "alertmanager"
	IntakeZabbix       IntakeSourceKind = "zabbix"
	IntakeWebhook      IntakeSourceKind = "webhook"
)

const IntakeOrdinaryAlert = "ordinary_alert"

// IntakeSource identifies a source, not an authority. The injected resolver
// must authenticate the source from trusted server-side context.
type IntakeSource struct {
	ID   uuid.UUID
	Kind IntakeSourceKind
}

// IntakeBinding maps one exact, source-specific routing value to one confirmed
// workload scope. ID is immutable: never reuse it for a different scope.
type IntakeBinding struct {
	ID          uuid.UUID
	Route       string
	Environment string
	ClusterID   int64
	Namespace   string
	Service     string
}

// IntakeGrant is an approved synthetic ordinary-alert source configuration.
// Version changes when authorization or routing changes. No default binding
// exists. Source adapters must not classify security or audit feeds as ordinary.
type IntakeGrant struct {
	Source    IntakeSource
	TenantID  uuid.UUID
	Version   uuid.UUID
	Class     string
	Synthetic bool
	Bindings  []IntakeBinding
}

type IntakeAuthorizer func(context.Context, IntakeSource) (IntakeGrant, error)

// IntakeEvent is the selected ordinary-alert projection, not a raw webhook.
// StartsAt is the original occurrence start and must also accompany recovery.
// Distinct occurrences of one fingerprint must have distinct starts at
// microsecond resolution. Only IdentityLabels are used for fallback identity.
type IntakeEvent struct {
	Route, Fingerprint, Status, Severity string
	Title, Description, GeneratorURL     string
	StartsAt, EndsAt                     time.Time
	IdentityLabels                       map[string]string
}

type IntakeAlertmanagerEvent struct {
	Route, Status, Fingerprint, GeneratorURL string
	Labels, Annotations                      map[string]string
	StartsAt, EndsAt                         time.Time
}

// IntakeZabbixEvent carries the mapped problem start and stable alert key on
// both PROBLEM and OK. The recovery event's own ID is not the alert key.
type IntakeZabbixEvent struct {
	Route, State, AlertKey, Severity string
	Title, Description, GeneratorURL string
	ProblemStartedAt, RecoveredAt    time.Time
	IdentityLabels                   map[string]string
}

type intakeAlert struct {
	Fingerprint, Status, Severity    string
	Title, Description, GeneratorURL string
	StartsAt, EndsAt                 time.Time
}

func alertmanagerIntakeEvent(a IntakeAlertmanagerEvent) IntakeEvent {
	severity := a.Labels["severity"]
	if severity == "warning" {
		severity = "minor"
	}
	end := a.EndsAt
	if a.Status == "firing" {
		// Alertmanager attaches a prospective expiry to firing notifications.
		end = time.Time{}
	}
	return IntakeEvent{Route: a.Route, Fingerprint: a.Fingerprint, Status: a.Status, Severity: severity,
		Title: a.Labels["alertname"], Description: a.Annotations["description"], GeneratorURL: a.GeneratorURL,
		StartsAt: a.StartsAt, EndsAt: end, IdentityLabels: a.Labels}
}

func zabbixIntakeEvent(a IntakeZabbixEvent) IntakeEvent {
	status, severity := "", ""
	switch a.State {
	case "PROBLEM":
		status = "firing"
	case "OK":
		status = "resolved"
	}
	switch a.Severity {
	case "Disaster", "High":
		severity = "critical"
	case "Average":
		severity = "major"
	case "Warning":
		severity = "minor"
	case "Information", "Not classified":
		severity = "info"
	}
	return IntakeEvent{Route: a.Route, Fingerprint: a.AlertKey, Status: status, Severity: severity,
		Title: a.Title, Description: a.Description, GeneratorURL: a.GeneratorURL,
		StartsAt: a.ProblemStartedAt, EndsAt: a.RecoveredAt, IdentityLabels: a.IdentityLabels}
}

func normalizeIntakeEvent(source IntakeSource, e IntakeEvent) (intakeAlert, error) {
	if !validIntakeText(e.Route, 128) || !validIntakeText(e.Fingerprint, 256) || !validIntakeText(e.Severity, 32) ||
		!validIntakeText(e.Title, 512) || !validIntakeText(e.Description, 2048) || !validIntakeText(e.GeneratorURL, 2048) ||
		!validIntakeTimestamp(e.StartsAt) || (e.Status != "firing" && e.Status != "resolved") {
		return intakeAlert{}, ErrAlertIntakeInvalid
	}
	if e.GeneratorURL != "" {
		u, err := url.Parse(e.GeneratorURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
			return intakeAlert{}, ErrAlertIntakeInvalid
		}
	}
	starts := e.StartsAt.UTC().Truncate(time.Microsecond)
	var ends time.Time
	if e.Status == "resolved" {
		if !validIntakeTimestamp(e.EndsAt) || e.EndsAt.Before(e.StartsAt) {
			return intakeAlert{}, ErrAlertIntakeInvalid
		}
		ends = e.EndsAt.UTC().Truncate(time.Microsecond)
	} else if !e.EndsAt.IsZero() {
		return intakeAlert{}, ErrAlertIntakeInvalid
	}
	if e.Status == "firing" && strings.TrimSpace(e.Title) == "" {
		return intakeAlert{}, ErrAlertIntakeInvalid
	}
	if e.Severity != "" {
		switch e.Severity {
		case "critical", "major", "minor", "info":
		default:
			return intakeAlert{}, ErrAlertIntakeInvalid
		}
	}
	fingerprint := "source:" + e.Fingerprint
	if e.Fingerprint == "" {
		if len(e.IdentityLabels) == 0 || len(e.IdentityLabels) > 64 {
			return intakeAlert{}, ErrAlertIntakeInvalid
		}
		labels := make(map[string]string, len(e.IdentityLabels)+1)
		for k, v := range e.IdentityLabels {
			if !validIntakeText(k, 128) || !labelNameRe.MatchString(k) || !validIntakeText(v, 512) {
				return intakeAlert{}, ErrAlertIntakeInvalid
			}
			labels[k] = v
		}
		// The non-label key cannot collide with a validated upstream label.
		labels["@source"] = source.ID.String()
		fingerprint = "labels:" + labelFingerprint(labels)
	}
	return intakeAlert{Fingerprint: fingerprint, Status: e.Status, Severity: e.Severity, Title: e.Title,
		Description: e.Description, GeneratorURL: e.GeneratorURL, StartsAt: starts, EndsAt: ends}, nil
}

func validIntakeText(s string, maxBytes int) bool {
	return len(s) <= maxBytes && utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t'
	}) == -1
}

func validIntakeTimestamp(t time.Time) bool {
	return !t.IsZero() && t.UTC().Year() >= 1971 && t.UTC().Year() <= 9999
}
