package backend

import "context"

// FakeHookDispatcher is a fake implementation of HookDispatcher for testing.
type FakeHookDispatcher struct {
	TriggeredPropagationFunc func(ctx context.Context, sourceNS, varName string) error
	StartFunc                func()
	StopFunc                 func()
}

// TriggerWebhookPropagation implements HookDispatcher.
func (f *FakeHookDispatcher) TriggerWebhookPropagation(ctx context.Context, sourceNS, varName string) error {
	if f.TriggeredPropagationFunc != nil {
		return f.TriggeredPropagationFunc(ctx, sourceNS, varName)
	}
	return nil
}

// Start implements HookDispatcher.
func (f *FakeHookDispatcher) Start() {
	if f.StartFunc != nil {
		f.StartFunc()
	}
}

// Stop implements HookDispatcher.
func (f *FakeHookDispatcher) Stop() {
	if f.StopFunc != nil {
		f.StopFunc()
	}
}
