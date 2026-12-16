package backend

import "context"

// HookDispatcher handles the propagation of changes to consumers via webhooks
// and notifies external completion hooks when actuation cascades finish.
type HookDispatcher interface {
	// TriggerWebhookPropagation queues webhooks for consumers of the updated variable.
	TriggerWebhookPropagation(ctx context.Context, sourceNS string, varName string) error

	// Start starts the background workers for processing webhooks and completion hooks.
	Start()

	// Stop stops the background workers and waits for them to finish.
	Stop()
}
