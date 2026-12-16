package backend

import (
	"context"
	pb "github.com/google/varlet/proto/v1"
)

// ActuationManager manages the lifecycle of actuations, including their
// in-memory state, debouncing of changes, and status calculation.
type ActuationManager interface {
	// StartActuation records the start of an actuation (organic or webhook-triggered).
	StartActuation(ctx context.Context, ns string, uuid string, parents []string) error

	// RecordActuationChange registers a change to a variable during an actuation.
	// This triggers debouncing before completing the actuation.
	RecordActuationChange(ctx context.Context, ns string, varName string, changed bool, actUUID string)

	// GetActiveActuationUUID returns the active actuation UUID for a namespace, if any.
	GetActiveActuationUUID(ns string) (string, bool)

	// GetStatuses calculates the statuses for the given namespaces.
	GetStatuses(ctx context.Context, namespaces []string) (map[string]*pb.NamespaceStatusInfo, error)
}
