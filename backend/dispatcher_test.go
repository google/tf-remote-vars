package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
)

func TestDispatcher_WebhookProcessing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, err := NewSQLiteStore(":memory:")
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	received := make(chan string, 1)
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			ConsumerNamespace string `json:"consumer_namespace"`
			ActuationUUID     string `json:"actuation_uuid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received <- payload.ConsumerNamespace
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	// Setup database state
	err = store.RegisterNamespace(ctx, &Namespace{Name: "source"})
	if err != nil {
		t.Fatalf("failed to register source: %v", err)
	}
	err = store.RegisterNamespace(ctx, &Namespace{
		Name:          "consumer",
		RunWebhookURL: testServer.URL,
	})
	if err != nil {
		t.Fatalf("failed to register consumer: %v", err)
	}
	err = store.RegisterConsumer(ctx, "consumer", "source", "var")
	if err != nil {
		t.Fatalf("failed to register consumer: %v", err)
	}

	// We need a latest variable version to trigger webhook propagation
	v := &Variable{
		Namespace:     "source",
		Name:          "var",
		Value:         []byte(`"val"`),
		Version:       1,
		ActuationUUID: "parent-act",
	}
	if err := store.PutVariable(ctx, v); err != nil {
		t.Fatalf("failed to put variable: %v", err)
	}

	fakeClock := clockwork.NewFakeClock()
	dispatcher := NewHookDispatcher(store, fakeClock, http.DefaultClient, 3)
	dispatcher.Start()
	defer dispatcher.Stop()

	// Trigger propagation
	err = dispatcher.TriggerWebhookPropagation(ctx, "source", "var")
	if err != nil {
		t.Fatalf("failed to trigger: %v", err)
	}

	// Advance clock to trigger firing (default dedup/delay is 0, but worker ticker is 2s)
	fakeClock.Advance(3 * time.Second)

	select {
	case consumer := <-received:
		if consumer != "consumer" {
			t.Errorf("expected consumer %q, got %q", "consumer", consumer)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for webhook")
	}
}
