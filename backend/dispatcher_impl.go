package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"google.golang.org/grpc/metadata"
)

// HTTPHookDispatcher implements HookDispatcher using HTTP calls.
type HTTPHookDispatcher struct {
	store               Store
	clock               clockwork.Clock
	httpClient          *http.Client
	maxActuationAgeDays int

	stopChan chan struct{}
	wg       sync.WaitGroup
	stopOnce sync.Once
}

// NewHookDispatcher creates a new HTTPHookDispatcher.
func NewHookDispatcher(
	store Store,
	clock clockwork.Clock,
	httpClient *http.Client,
	maxActuationAgeDays int,
) *HTTPHookDispatcher {
	return &HTTPHookDispatcher{
		store:               store,
		clock:               clock,
		httpClient:          httpClient,
		maxActuationAgeDays: maxActuationAgeDays,
		stopChan:            make(chan struct{}),
	}
}

// Start starts the background workers.
func (d *HTTPHookDispatcher) Start() {
	d.wg.Add(2)
	go d.webhookWorker()
	go d.completionHookWorker()
}

// Stop stops the background workers and waits for them to finish.
func (d *HTTPHookDispatcher) Stop() {
	d.stopOnce.Do(func() {
		close(d.stopChan)
		d.wg.Wait()
	})
}

// TriggerWebhookPropagation queues webhooks for consumers of the updated variable.
func (d *HTTPHookDispatcher) TriggerWebhookPropagation(ctx context.Context, sourceNS, varName string) error {
	consumers, err := d.store.GetConsumers(ctx, sourceNS, varName)
	if err != nil {
		return err
	}

	// Retrieve the latest variable version to find the parent actuation UUID
	latest, err := d.store.GetLatestVariable(ctx, sourceNS, varName)
	if err != nil {
		return err
	}
	parentUUID := latest.ActuationUUID

	for _, consumerNS := range consumers {
		ns, err := d.store.GetNamespace(ctx, consumerNS)
		if err != nil {
			log.Printf("[ERROR] failed to get namespace %s for webhook: %v", consumerNS, err)
			continue
		}
		if ns.RunWebhookURL == "" {
			continue
		}

		// Queue the webhook with sliding window and max change count rules
		triggerUUID := uuid.New().String()
		now := d.clock.Now()
		err = d.store.QueueWebhook(ctx, consumerNS, ns.WebhookDelayMinutes, ns.DedupDelayMinutes, triggerUUID, parentUUID, now)
		if err != nil {
			log.Printf("[ERROR] failed to queue webhook for %s: %v", consumerNS, err)
		}
	}
	return nil
}

func (d *HTTPHookDispatcher) webhookWorker() {
	defer d.wg.Done()
	ticker := d.clock.NewTicker(2 * time.Second) // poll queue every 2 seconds
	defer ticker.Stop()

	for {
		select {
		case <-d.stopChan:
			return
		case <-ticker.Chan():
			d.processPendingWebhooks(context.Background())
		}
	}
}

func (d *HTTPHookDispatcher) processPendingWebhooks(ctx context.Context) {
	now := d.clock.Now()
	infos, err := d.store.GetPendingWebhooksToFire(ctx, now)
	if err != nil {
		log.Printf("[ERROR] failed to get pending webhooks: %v", err)
		return
	}

	for _, info := range infos {
		parents, err := d.store.GetPendingWebhookParents(ctx, info.TriggerUUID)
		if err != nil {
			log.Printf("[ERROR] failed to get parents for trigger %s: %v", info.TriggerUUID, err)
			continue
		}

		ns, err := d.store.GetNamespace(ctx, info.ConsumerNamespace)
		if err != nil {
			log.Printf("[ERROR] failed to get namespace %s for webhook: %v", info.ConsumerNamespace, err)
			continue
		}

		d.promoteTriggerToActuation(ctx, info.TriggerUUID, info.ConsumerNamespace, parents)

		if err := d.store.RemovePendingWebhook(ctx, info.ConsumerNamespace); err != nil {
			log.Printf("[ERROR] failed to remove pending webhook for %s: %v", info.ConsumerNamespace, err)
			continue
		}

		if ns.RunWebhookURL == "" {
			continue
		}

		auditDetails, _ := json.Marshal(map[string]any{
			"trigger_uuid": info.TriggerUUID,
			"parent_uuids": parents,
		})
		d.writeAudit(ctx, "WebhookTriggered", info.ConsumerNamespace, string(auditDetails))

		go d.sendWebhook(ctx, ns.RunWebhookURL, info.ConsumerNamespace, info.TriggerUUID)
	}
}

func (d *HTTPHookDispatcher) promoteTriggerToActuation(ctx context.Context, triggerUUID, namespace string, parents []string) {
	log.Printf("[DEBUG] promoteTriggerToActuation: promote trigger %s for ns %s, parents: %v", triggerUUID, namespace, parents)
	act := &Actuation{
		UUID:      triggerUUID,
		Namespace: namespace,
		Source:    "webhook",
		Status:    ActuationStatusTriggered,
		CreatedAt: d.clock.Now(),
	}
	if err := d.store.CreateActuation(ctx, act, parents); err != nil {
		log.Printf("[ERROR] failed to promote trigger to actuation: %v", err)
	}
}

func (d *HTTPHookDispatcher) sendWebhook(ctx context.Context, url, consumerNS, triggerUUID string) {
	payload := struct {
		ConsumerNamespace string `json:"consumer_namespace"`
		ActuationUUID     string `json:"actuation_uuid"`
	}{
		ConsumerNamespace: consumerNS,
		ActuationUUID:     triggerUUID,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[ERROR] failed to marshal webhook payload: %v", err)
		return
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		log.Printf("[ERROR] failed to create webhook request: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		log.Printf("[ERROR] webhook call to %s failed: %v", url, err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("[WARNING] webhook call to %s returned status %d", url, resp.StatusCode)
	}
}

func (d *HTTPHookDispatcher) writeAudit(ctx context.Context, action, target, details string) {
	actor := "system"
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if actors := md.Get("x-actor"); len(actors) > 0 {
			actor = actors[0]
		}
	}
	auditLog := &AuditLog{
		Timestamp: d.clock.Now(),
		Actor:     actor,
		Action:    action,
		Target:    target,
		Details:   details,
	}
	if err := d.store.WriteAuditLog(ctx, auditLog); err != nil {
		log.Printf("[ERROR] failed to write audit log: %v", err)
	}
}

func (d *HTTPHookDispatcher) completionHookWorker() {
	defer d.wg.Done()
	ticker := d.clock.NewTicker(5 * time.Second) // poll completions every 5 seconds
	defer ticker.Stop()

	for {
		select {
		case <-d.stopChan:
			return
		case <-ticker.Chan():
			d.processCompletionHooks(context.Background())
		}
	}
}

func (d *HTTPHookDispatcher) maxActuationAge() time.Duration {
	return time.Duration(d.maxActuationAgeDays) * 24 * time.Hour
}

type CompletedActuation struct {
	UUID   string          `json:"uuid"`
	Status ActuationStatus `json:"status"`
}

type CompletionWebhookPayload struct {
	CompletedActuations []CompletedActuation `json:"completed_actuations"`
}

func (d *HTTPHookDispatcher) processCompletionHooks(ctx context.Context) {
	roots, err := d.store.GetUnnotifiedRootActuations(ctx)
	if err != nil {
		log.Printf("[ERROR] failed to get unnotified root actuations: %v", err)
		return
	}

	if len(roots) == 0 {
		return
	}

	hookURLs, err := d.store.ListCompletionHooks(ctx)
	if err != nil {
		log.Printf("[ERROR] failed to list completion hooks: %v", err)
		return
	}
	if len(hookURLs) == 0 {
		// No hooks registered, but we still need to transition stale root runs to 'stale' status in the DB
		// so they don't stay 'active' forever.
		d.transitionStaleRootActuations(ctx, roots)
		return
	}

	maxAge := d.maxActuationAge()
	now := d.clock.Now()

	var completed []CompletedActuation

	for _, r := range roots {
		age := now.Sub(r.CreatedAt)
		var status ActuationStatus
		if age > maxAge {
			status = ActuationStatusStale
		} else {
			isComplete, err := d.store.IsCascadeComplete(ctx, r.UUID)
			if err != nil {
				log.Printf("[WARNING] failed to check cascade completion for %s: %v", r.UUID, err)
				continue
			}
			if isComplete {
				status = ActuationStatusCompleted
			}
		}

		if status != "" {
			if err := d.store.UpdateActuationStatus(ctx, r.UUID, status); err != nil {
				log.Printf("[WARNING] failed to update database status for root actuation %s to %s: %v", r.UUID, status, err)
				continue
			}
			completed = append(completed, CompletedActuation{UUID: r.UUID, Status: status})
		}
	}

	if len(completed) == 0 {
		return
	}

	payload := CompletionWebhookPayload{CompletedActuations: completed}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[ERROR] failed to marshal completion hook payload: %v", err)
		return
	}

	success := true
	for _, hookURL := range hookURLs {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, hookURL, bytes.NewBuffer(payloadBytes))
		if err != nil {
			log.Printf("[WARNING] failed to create HTTP request for hook %s: %v", hookURL, err)
			success = false
			continue
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := d.httpClient.Do(req)
		if err != nil {
			log.Printf("[WARNING] failed to dispatch completion hook to %s: %v", hookURL, err)
			success = false
			continue
		}
		resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			log.Printf("[WARNING] completion hook to %s returned status %d", hookURL, resp.StatusCode)
			success = false
		}
	}

	if success {
		// Mark all notified root runs as notified in DB
		for _, c := range completed {
			if err := d.store.SetActuationNotified(ctx, c.UUID, c.Status); err != nil {
				log.Printf("[WARNING] failed to mark root actuation %s as notified in DB: %v", c.UUID, err)
			}
		}
	}
}

func (d *HTTPHookDispatcher) transitionStaleRootActuations(ctx context.Context, roots []*Actuation) {
	maxAge := d.maxActuationAge()
	now := d.clock.Now()

	for _, r := range roots {
		age := now.Sub(r.CreatedAt)
		if age > maxAge {
			log.Printf("[INFO] Transitioning stale unnotified root actuation %s to 'stale' status", r.UUID)
			if err := d.store.SetActuationNotified(ctx, r.UUID, ActuationStatusStale); err != nil {
				log.Printf("[ERROR] failed to update stale actuation status: %v", r.UUID)
			}
		}
	}
}
