package investigationbridge

import (
	"context"
	"errors"
	"slices"
)

// AcceptManual registers a request once and returns a receipt only after the
// store confirms commit. An identical retry must pass current authorization.
func (s *Service) AcceptManual(ctx context.Context, p Projection, request ManualRequest) (Receipt, error) {
	return s.intake(ctx, p, request, true)
}

// LookupManual verifies the exact request binding without registering anything.
func (s *Service) LookupManual(ctx context.Context, p Projection, request ManualRequest) (Receipt, error) {
	return s.intake(ctx, p, request, false)
}

func (s *Service) intake(ctx context.Context, p Projection, request ManualRequest, insert bool) (Receipt, error) {
	evidence, err := normalize(p, request.Evidence)
	if err != nil || !validRefs(request.ID, request.ScopeID) || !validPurpose(RecordManualRequest, string(request.Reason)) || !oneScope(evidence, request.ScopeID) {
		return Receipt{}, ErrInvalid
	}
	if s == nil || s.store == nil || ctx.Err() != nil {
		return Receipt{}, ErrUnavailable
	}
	var state ReceiptState
	err = s.store.WithinRequest(ctx, Audience, request.ID, func(tx Tx, key RequestKey) error {
		if key != (RequestKey{TenantID: p.TenantID, SubjectID: p.SubjectID, RequestID: request.ID}) {
			return ErrUnauthorized
		}
		if err := authorize(ctx, tx, p, RecordManualRequest, string(request.Reason), evidence); err != nil {
			return err
		}
		requested := Registration{Key: key, Audience: Audience, ProjectionID: p.ID, ProjectionVersion: p.Version,
			PermissionVersion: p.PermissionVersion, ScopeID: request.ScopeID, Reason: request.Reason, Evidence: evidence}
		existing, found, err := tx.ReadRegistration(ctx, key)
		if err != nil {
			return ErrUnavailable
		}
		if found {
			if !sameRegistration(existing, requested) {
				return ErrConflict
			}
			state = Received
			return nil
		}
		if !insert {
			state = NotFound
			return nil
		}
		audit := IntakeAudit{Key: key, Audience: Audience, Action: RecordManualRequest}
		if err := tx.InsertRegistration(ctx, requested, audit); err != nil {
			return ErrUnavailable
		}
		state = Received
		return nil
	})
	switch {
	case errors.Is(err, ErrUnauthorized):
		return Receipt{}, ErrUnauthorized
	case errors.Is(err, ErrConflict):
		return Receipt{}, ErrConflict
	case err != nil || ctx.Err() != nil || state == "":
		return Receipt{}, ErrUnavailable
	default:
		return Receipt{RequestID: request.ID, State: state}, nil
	}
}

func sameRegistration(a, b Registration) bool {
	return a.Key == b.Key && a.Audience == b.Audience && a.ProjectionID == b.ProjectionID &&
		a.ProjectionVersion == b.ProjectionVersion && a.PermissionVersion == b.PermissionVersion &&
		a.ScopeID == b.ScopeID && a.Reason == b.Reason && slices.Equal(a.Evidence, b.Evidence)
}
