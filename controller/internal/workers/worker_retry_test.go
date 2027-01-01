package workers

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"kontroler-controller/internal/queue"
	"kontroler-controller/internal/webhook"
)

type retryDB struct {
	fakeDB
	env string
}

func (f *retryDB) RetryTaskRun(ctx context.Context, taskRunID int, env string) (int, error) {
	f.env = env
	return 2, nil
}

func TestRetryWaitsForPollerCapacity(t *testing.T) {
	t.Setenv("MAX_CONCURRENT_CLAIMS", "1")
	manager := &retryDB{}
	w := NewWorker(
		queue.NewMemoryQueue(t.Context()), nil, make(chan webhook.WebhookPayload),
		manager, nil, nil, time.Second, "default",
	).(*worker)
	atomic.StoreInt32(&w.inFlight, 1)
	env := []v1.EnvVar{{Name: "PASSWORD", ValueFrom: &v1.EnvVarSource{
		SecretKeyRef: &v1.SecretKeySelector{
			LocalObjectReference: v1.LocalObjectReference{Name: "task-secret"}, Key: "password",
		},
	}}}
	pod := &v1.Pod{Spec: v1.PodSpec{Containers: []v1.Container{{Name: "task", Env: env}}}}
	require.NoError(t, w.retryFailedTask(t.Context(), pod, 1, 1))
	require.Equal(t, int32(1), atomic.LoadInt32(&w.inFlight), "a retry must not bypass occupied capacity")
	var saved []v1.EnvVar
	require.NoError(t, json.Unmarshal([]byte(manager.env), &saved))
	require.Equal(t, env, saved, "retry must preserve Secret references")
}
