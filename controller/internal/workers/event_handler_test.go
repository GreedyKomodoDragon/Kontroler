package workers

import (
	"context"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"kontroler-controller/internal/queue"
)

func TestEventHandlerQueuesWarningForKontrolerPod(t *testing.T) {
	client := fake.NewSimpleClientset(&v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "task-pod", Namespace: "operator-system",
			Labels: map[string]string{"managed-by": "kontroler", "kontroler/id": "db-id"},
		},
	})
	q := queue.NewMemoryQueue(context.Background())
	handler := NewEventHandler([]queue.Queue{q}, client, "", "")
	handler.HandleAdd(&v1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: "warning"},
		Type:       v1.EventTypeWarning,
		InvolvedObject: v1.ObjectReference{
			Kind: "Pod", Name: "task-pod", Namespace: "operator-system",
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	item, err := q.PopWithContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	event := item
	if event.Event != "update" || event.Pod.Name != "task-pod" {
		t.Fatalf("unexpected queued event: %+v", event)
	}
}

func TestEventHandlerFiltersWarningsByWorkerID(t *testing.T) {
	client := fake.NewSimpleClientset(&v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "task-pod", Namespace: "operator-system",
			Labels: map[string]string{"managed-by": "kontroler", "kontroler/id": "other-worker"},
		},
	})
	q := queue.NewMemoryQueue(context.Background())
	handler := NewEventHandler([]queue.Queue{q}, client, "this-worker", "")
	handler.HandleAdd(&v1.Event{
		Type:           v1.EventTypeWarning,
		InvolvedObject: v1.ObjectReference{Kind: "Pod", Name: "task-pod", Namespace: "operator-system"},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := q.PopWithContext(ctx); err == nil {
		t.Fatal("warning for another worker's pod was queued")
	}
}

func TestEventHandlerFiltersWarningsByWorkerPool(t *testing.T) {
	client := fake.NewSimpleClientset(&v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "task-pod", Namespace: "operator-system",
			Labels: map[string]string{
				"managed-by": "kontroler", "kontroler/id": "old-worker", "kontroler/workerpool": "other-pool",
			},
		},
	})
	q := queue.NewMemoryQueue(context.Background())
	handler := NewEventHandler([]queue.Queue{q}, client, "", "this-pool")
	handler.HandleAdd(&v1.Event{
		Type:           v1.EventTypeWarning,
		InvolvedObject: v1.ObjectReference{Kind: "Pod", Name: "task-pod", Namespace: "operator-system"},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := q.PopWithContext(ctx); err == nil {
		t.Fatal("warning for another worker pool's pod was queued")
	}
}
