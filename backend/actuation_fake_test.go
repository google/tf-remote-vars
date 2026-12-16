package backend

import (
	"context"
	"sync"

	pb "github.com/google/varlet/proto/v1"
)

type FakeActuationManager struct {
	mu             sync.Mutex
	ActiveUUIDs    map[string]string
	StartCalls     []StartActuationCall
	RecordChanges  []RecordChangeCall
	StatusesResult map[string]*pb.NamespaceStatusInfo
	StatusesErr    error
}

type StartActuationCall struct {
	NS      string
	UUID    string
	Parents []string
}

type RecordChangeCall struct {
	NS      string
	VarName string
	Changed bool
	ActUUID string
}

func NewFakeActuationManager() *FakeActuationManager {
	return &FakeActuationManager{
		ActiveUUIDs: make(map[string]string),
	}
}

func (f *FakeActuationManager) StartActuation(ctx context.Context, ns string, uuid string, parents []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.StartCalls = append(f.StartCalls, StartActuationCall{NS: ns, UUID: uuid, Parents: parents})
	f.ActiveUUIDs[ns] = uuid
	return nil
}

func (f *FakeActuationManager) RecordActuationChange(ctx context.Context, ns string, varName string, changed bool, actUUID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.RecordChanges = append(f.RecordChanges, RecordChangeCall{NS: ns, VarName: varName, Changed: changed, ActUUID: actUUID})
	if !changed {
		delete(f.ActiveUUIDs, ns)
	}
}

func (f *FakeActuationManager) GetActiveActuationUUID(ns string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	uuid, ok := f.ActiveUUIDs[ns]
	return uuid, ok
}

func (f *FakeActuationManager) GetStatuses(ctx context.Context, namespaces []string) (map[string]*pb.NamespaceStatusInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.StatusesErr != nil {
		return nil, f.StatusesErr
	}
	if f.StatusesResult != nil {
		return f.StatusesResult, nil
	}
	// Default to idle for all
	res := make(map[string]*pb.NamespaceStatusInfo)
	for _, ns := range namespaces {
		res[ns] = &pb.NamespaceStatusInfo{
			Status: "idle",
		}
	}
	return res, nil
}
