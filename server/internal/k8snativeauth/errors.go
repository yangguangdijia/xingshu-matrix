package k8snativeauth

import (
	"errors"
	"fmt"
)

var (
	ErrUnauthenticated = errors.New("k8snativeauth: caller is no longer authenticated")
	ErrDenied          = errors.New("k8snativeauth: read is not permitted")
	ErrStale           = errors.New("k8snativeauth: expected binding is stale")
	ErrUnavailable     = errors.New("k8snativeauth: authorization state is unavailable")
	ErrInvalid         = errors.New("k8snativeauth: cluster rejected the read request")
	ErrNotFound        = errors.New("k8snativeauth: object not found")
	ErrExpired         = errors.New("k8snativeauth: continuation expired")
	ErrThrottled       = errors.New("k8snativeauth: cluster throttled the read")
	ErrTimeout         = errors.New("k8snativeauth: cluster read timed out")
	ErrUpstream        = errors.New("k8snativeauth: cluster read failed")
)

var sentinels = []error{
	ErrUnauthenticated, ErrDenied, ErrStale, ErrUnavailable, ErrInvalid,
	ErrNotFound, ErrExpired, ErrThrottled, ErrTimeout, ErrUpstream,
}

// classify keeps errors that already carry a package sentinel and treats
// anything else from an authorization source as unavailable, never as success.
func classify(err error) error {
	for _, sentinel := range sentinels {
		if errors.Is(err, sentinel) {
			return err
		}
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}
