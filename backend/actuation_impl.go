package backend

import (
	"context"
	"errors"
	"log"
	"slices"
	"sync"
	"time"

	pb "github.com/google/varlet/proto/v1"
	"github.com/jonboulle/clockwork"
)

type NamespaceStatus string

const (
	StatusIdle                NamespaceStatus = "idle"
	StatusActuating           NamespaceStatus = "actuating"
	StatusSucceeded           NamespaceStatus = "succeeded"
	StatusAffected            NamespaceStatus = "affected"
	StatusPotentiallyAffected NamespaceStatus = "potentially-affected"
)

type activeActuation struct {
	uuid      string
	startTime time.Time
}

type debounceState struct {
	timer            clockwork.Timer
	changedVariables map[string]bool
	actuationUUIDs   map[string]bool
}

type varletActuationManager struct {
	store      Store
	clock      clockwork.Clock
	dispatcher HookDispatcher

	mu             sync.Mutex
	actuating      map[string]*activeActuation
	succeeded      map[string]bool
	debounceTimers map[string]*debounceState
}

// NewActuationManager creates a new ActuationManager.
func NewActuationManager(store Store, clock clockwork.Clock, dispatcher HookDispatcher) ActuationManager {
	return &varletActuationManager{
		store:          store,
		clock:          clock,
		dispatcher:     dispatcher,
		actuating:      make(map[string]*activeActuation),
		succeeded:      make(map[string]bool),
		debounceTimers: make(map[string]*debounceState),
	}
}

func (m *varletActuationManager) StartActuation(ctx context.Context, ns string, uuid string, parents []string) error {
	m.mu.Lock()
	m.actuating[ns] = &activeActuation{
		uuid:      uuid,
		startTime: m.clock.Now(),
	}
	delete(m.succeeded, ns)
	m.mu.Unlock()

	act := &Actuation{
		UUID:      uuid,
		Namespace: ns,
		Source:    "organic",
		Status:    ActuationStatusActuating,
		CreatedAt: m.clock.Now(),
	}
	if err := m.store.CreateActuation(ctx, act, parents); err != nil {
		m.mu.Lock()
		delete(m.actuating, ns)
		m.mu.Unlock()
		return err
	}
	return nil
}

func (m *varletActuationManager) GetActiveActuationUUID(ns string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if active, ok := m.actuating[ns]; ok {
		return active.uuid, true
	}
	return "", false
}

func (m *varletActuationManager) RecordActuationChange(ctx context.Context, ns string, varName string, changed bool, actUUID string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var state *debounceState
	if existing, ok := m.debounceTimers[ns]; ok {
		existing.timer.Stop()
		state = existing
	} else {
		state = &debounceState{
			changedVariables: make(map[string]bool),
			actuationUUIDs:   make(map[string]bool),
		}
	}

	if changed && varName != "" {
		state.changedVariables[varName] = true
	}
	if actUUID != "" {
		state.actuationUUIDs[actUUID] = true
	}

	timer := m.clock.AfterFunc(2*time.Second, func() {
		m.mu.Lock()
		active, ok := m.actuating[ns]
		var currentActUUID string
		if ok {
			currentActUUID = active.uuid
			delete(m.actuating, ns)
		}
		m.succeeded[ns] = true
		
		varsToPropagate := make([]string, 0, len(state.changedVariables))
		for v := range state.changedVariables {
			varsToPropagate = append(varsToPropagate, v)
		}

		causalUUIDs := make([]string, 0, len(state.actuationUUIDs))
		for u := range state.actuationUUIDs {
			causalUUIDs = append(causalUUIDs, u)
		}
		if currentActUUID != "" && !slices.Contains(causalUUIDs, currentActUUID) {
			causalUUIDs = append(causalUUIDs, currentActUUID)
		}
		
		delete(m.debounceTimers, ns)
		m.mu.Unlock()

		if currentActUUID != "" {
			if err := m.store.UpdateActuationStatus(context.Background(), currentActUUID, ActuationStatusCompleted); err != nil {
				log.Printf("[WARNING] failed to update actuation %s status to completed: %v", currentActUUID, err)
			}
		}

		if len(varsToPropagate) > 0 {
			if err := m.propagateAffected(context.Background(), ns, causalUUIDs); err != nil {
				log.Printf("[WARNING] failed to propagate affected state from %s: %v", ns, err)
			}
			
			for _, vName := range varsToPropagate {
				hasCons, err := m.store.HasConsumers(context.Background(), ns, vName)
				if err == nil && hasCons {
					if err := m.dispatcher.TriggerWebhookPropagation(context.Background(), ns, vName); err != nil {
						log.Printf("[WARNING] failed to trigger webhook propagation: %v", err)
					}
				}
			}
		}
	})
	state.timer = timer
	m.debounceTimers[ns] = state
}

func (m *varletActuationManager) propagateAffected(ctx context.Context, sourceNS string, causalUUIDs []string) error {
	allDeps, err := m.store.GetAllDependencies(ctx)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	for _, d := range allDeps {
		if d.Source == sourceNS {
			delete(m.succeeded, d.Consumer)

			if err := m.store.RecordAffectedNamespace(ctx, d.Consumer, causalUUIDs); err != nil {
				log.Printf("[WARNING] failed to record affected namespace: %v", err)
			}
		}
	}

	return nil
}

func (m *varletActuationManager) GetStatuses(ctx context.Context, namespaces []string) (map[string]*pb.NamespaceStatusInfo, error) {
	m.handleTimeouts(ctx)

	allDeps, err := m.store.GetAllDependencies(ctx)
	if err != nil {
		return nil, err
	}

	upstream := make(map[string][]string)
	for _, d := range allDeps {
		upstream[d.Consumer] = append(upstream[d.Consumer], d.Source)
	}

	m.mu.Lock()
	actuatingCopy := make(map[string]*activeActuation)
	for k, v := range m.actuating {
		actuatingCopy[k] = &activeActuation{uuid: v.uuid, startTime: v.startTime}
	}
	succeededCopy := make(map[string]bool)
	for k, v := range m.succeeded {
		succeededCopy[k] = v
	}
	m.mu.Unlock()

	statuses := make(map[string]*pb.NamespaceStatusInfo)
	for _, ns := range namespaces {
		causalUUIDs, err := m.store.GetCausalActuationUUIDs(ctx, ns)
		if err != nil {
			log.Printf("[WARNING] failed to get causal UUIDs for %s: %v", ns, err)
		}

		var lastActUUID string
		var lastActTime int64
		lastAct, err := m.store.GetLastActuation(ctx, ns)
		if err == nil {
			lastActUUID = lastAct.UUID
			lastActTime = lastAct.CreatedAt.Unix()
		} else if !errors.Is(err, ErrNotFound) {
			log.Printf("[WARNING] failed to get last actuation for %s: %v", ns, err)
		}

		statusStr := string(StatusIdle)
		var activeUUID string
		var activeStartTime int64

		if active, ok := actuatingCopy[ns]; ok {
			statusStr = string(StatusActuating)
			activeUUID = active.uuid
			activeStartTime = active.startTime.Unix()
		} else if len(causalUUIDs) > 0 {
			statusStr = string(StatusAffected)
		} else {
			if m.hasActuatingAncestor(ns, actuatingCopy, upstream) {
				statusStr = string(StatusPotentiallyAffected)
			} else if succeededCopy[ns] {
				statusStr = string(StatusSucceeded)
			}
		}

		statuses[ns] = &pb.NamespaceStatusInfo{
			Status:                   statusStr,
			CausalActuationUuids:     causalUUIDs,
			ActiveActuationUuid:      activeUUID,
			LastActuationUuid:        lastActUUID,
			ActiveActuationStartTime: activeStartTime,
			LastActuationTime:        lastActTime,
		}
	}
	return statuses, nil
}

func (m *varletActuationManager) handleTimeouts(ctx context.Context) {
	m.mu.Lock()
	candidates := make(map[string]time.Time)
	for k, v := range m.actuating {
		candidates[k] = v.startTime
	}
	m.mu.Unlock()

	now := m.clock.Now()
	shortTimeout := 45 * time.Second
	longTimeout := 5 * time.Minute

	var toSucceed []string
	for ns, startTime := range candidates {
		elapsed := now.Sub(startTime)
		if elapsed > shortTimeout {
			hasVars, err := m.store.HasVariables(ctx, ns)
			if err != nil {
				log.Printf("[WARNING] failed to check if namespace %s has variables: %v", ns, err)
				continue
			}
			if !hasVars {
				toSucceed = append(toSucceed, ns)
			} else if elapsed > longTimeout {
				log.Printf("[INFO] Actuation for namespace %s (with outputs) timed out after long duration, marking as succeeded", ns)
				toSucceed = append(toSucceed, ns)
			}
		}
	}

	var uuidsToComplete []string
	if len(toSucceed) > 0 {
		m.mu.Lock()
		for _, ns := range toSucceed {
			if act, ok := m.actuating[ns]; ok {
				log.Printf("[INFO] Marking namespace %s as succeeded due to timeout", ns)
				uuidsToComplete = append(uuidsToComplete, act.uuid)
				delete(m.actuating, ns)
				m.succeeded[ns] = true
			}
		}
		m.mu.Unlock()
	}

	for _, u := range uuidsToComplete {
		if err := m.store.UpdateActuationStatus(ctx, u, ActuationStatusCompleted); err != nil {
			log.Printf("[WARNING] failed to update database status for timed out actuation %s: %v", u, err)
		}
	}
}

func (m *varletActuationManager) hasActuatingAncestor(ns string, actuating map[string]*activeActuation, upstream map[string][]string) bool {
	queue := []string{ns}
	visited := make(map[string]bool)
	visited[ns] = true

	first := true

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		if !first {
			if _, ok := actuating[curr]; ok {
				return true
			}
		}
		first = false

		for _, parent := range upstream[curr] {
			if !visited[parent] {
				visited[parent] = true
				queue = append(queue, parent)
			}
		}
	}

	return false
}
