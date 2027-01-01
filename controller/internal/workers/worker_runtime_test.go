package workers

import (
	"testing"
	"time"

	"kontroler-controller/internal/queue"
	"kontroler-controller/internal/webhook"
)

func TestNewWorkerUsesWorkerPoolRuntimeSettings(t *testing.T) {
	t.Setenv("MAX_CONCURRENT_CLAIMS", "7")
	t.Setenv("CLAIM_BATCH_SIZE", "3")
	t.Setenv("DEFAULT_LEASE_TTL_SECONDS", "19")

	worker := NewWorker(queue.NewMemoryQueue(t.Context()), nil, make(chan webhook.WebhookPayload), nil, nil, nil, time.Second, "operator-system").(*worker)
	if worker.namespace != "operator-system" || worker.maxConcurrentClaims != 7 || worker.claimBatchSize != 3 || worker.leaseTTL != 19*time.Second {
		t.Fatalf("unexpected runtime settings: namespace=%q concurrency=%d batch=%d ttl=%s", worker.namespace, worker.maxConcurrentClaims, worker.claimBatchSize, worker.leaseTTL)
	}
}
