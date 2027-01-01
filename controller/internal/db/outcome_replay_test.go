package db_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	cron "github.com/robfig/cron/v3"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"kontroler-controller/api/v1alpha1"
	"kontroler-controller/internal/db"
)

func TestTaskOutcomeReplay(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgresql"} {
		t.Run(backend, func(t *testing.T) {
			var manager db.DBDAGManager
			if backend == "postgresql" {
				manager = getPostgresManager(t)
			} else {
				parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
				dm, conn, err := db.NewSqliteManager(context.Background(), &parser, &db.SQLiteConfig{
					DBPath: filepath.Join(t.TempDir(), "outcomes.db"),
				})
				require.NoError(t, err)
				conn.SetMaxOpenConns(1)
				t.Cleanup(func() { conn.Close() })
				require.NoError(t, dm.InitaliseDatabase(context.Background()))
				manager = dm
			}
			for _, outcome := range []string{"success", "retry", "failure"} {
				t.Run(outcome, func(t *testing.T) {
					testTaskOutcomeReplay(t, manager, outcome)
				})
			}
			for _, outcome := range []string{"success", "retry", "failure-recovery"} {
				t.Run("suspension-"+outcome, func(t *testing.T) {
					testTaskSuspensionOutcome(t, manager, outcome)
				})
			}
		})
	}
}

func testTaskSuspensionOutcome(t *testing.T, manager db.DBDAGManager, outcome string) {
	ctx := context.Background()
	namespace := uuid.NewString()
	dag := &v1alpha1.DAG{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
		Spec: v1alpha1.DAGSpec{Task: []v1alpha1.TaskSpec{
			{Name: "first", Image: "alpine", Command: []string{"true"}},
			{Name: "other", Image: "alpine", Command: []string{"true"}},
			{Name: "next", Image: "alpine", Command: []string{"true"}, RunAfter: []string{"first", "other"}},
		}},
	}
	require.NoError(t, manager.InsertDAG(ctx, dag, namespace))
	runID, err := manager.CreateDAGRun(ctx, namespace, &v1alpha1.DagRunSpec{DagName: dag.Name},
		map[string]v1alpha1.ParameterSpec{}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.DeleteDagRun(context.Background(), runID)) })
	tasks, err := manager.GetStartingTasks(ctx, dag.Name, runID)
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	var firstID, otherID int
	for _, task := range tasks {
		id, err := manager.AddPendingTaskRun(ctx, runID, task.Id)
		require.NoError(t, err)
		if task.Name == "first" {
			firstID = id
		} else {
			otherID = id
		}
	}
	var retryID int
	switch outcome {
	case "success":
		_, err = manager.MarkSuccessAndGetNextTasks(ctx, firstID)
	case "retry":
		retryID, err = manager.RetryTaskRun(ctx, firstID, "[]")
	case "failure-recovery":
		err = manager.MarkTaskAsFailed(ctx, firstID)
	}
	require.NoError(t, err)
	require.ErrorIs(t, manager.MarkTaskAsFailed(ctx, firstID), db.ErrTaskRunCompleted)
	names, err := manager.MarkConnectingTasksAsSuspended(ctx, runID, firstID)
	require.NoError(t, err)
	if outcome == "failure-recovery" {
		require.Equal(t, []string{"next"}, names, "resume a final failure whose suspension was interrupted")
		names, err = manager.MarkConnectingTasksAsSuspended(ctx, runID, firstID)
		require.NoError(t, err)
		require.Empty(t, names)
		return
	}
	require.Empty(t, names, "a successful or superseded attempt must not suspend successors")
	if retryID != 0 {
		_, err = manager.MarkSuccessAndGetNextTasks(ctx, retryID)
		require.NoError(t, err)
	}
	_, err = manager.MarkSuccessAndGetNextTasks(ctx, otherID)
	require.NoError(t, err)
	claims, err := manager.ClaimTasks(ctx, 10, "worker", time.Minute, namespace)
	require.NoError(t, err)
	require.Len(t, claims, 1, "the fan-in successor must remain runnable")
}

func testTaskOutcomeReplay(t *testing.T, manager db.DBDAGManager, outcome string) {
	ctx := context.Background()
	namespace := uuid.NewString()
	dag := &v1alpha1.DAG{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
		Spec: v1alpha1.DAGSpec{Task: []v1alpha1.TaskSpec{
			{Name: "first", Image: "alpine", Command: []string{"true"}, Backoff: v1alpha1.Backoff{Limit: 1}},
			{Name: "second", Image: "alpine", Command: []string{"true"}, RunAfter: []string{"first"}},
			{Name: "third", Image: "alpine", Command: []string{"true"}, RunAfter: []string{"second"}},
		}},
	}
	require.NoError(t, manager.InsertDAG(ctx, dag, namespace))
	runID, err := manager.CreateDAGRun(ctx, namespace, &v1alpha1.DagRunSpec{DagName: dag.Name},
		map[string]v1alpha1.ParameterSpec{}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.DeleteDagRun(context.Background(), runID)) })
	tasks, err := manager.GetStartingTasks(ctx, dag.Name, runID)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	taskRunID, err := manager.AddPendingTaskRun(ctx, runID, tasks[0].Id)
	require.NoError(t, err)
	// An outcome can arrive before allocation finalizes its claim.
	_, err = manager.ClaimTaskByID(ctx, taskRunID, "allocator", time.Minute)
	require.NoError(t, err)

	const retryEnv = `[{"name":"PASSWORD","valueFrom":{"secretKeyRef":{"name":"task-secret","key":"password"}}}]`
	results := make(chan error, 8)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			switch outcome {
			case "success":
				_, err = manager.MarkSuccessAndGetNextTasks(ctx, taskRunID)
			case "retry":
				_, err = manager.RetryTaskRun(ctx, taskRunID, retryEnv)
			case "failure":
				err = manager.MarkTaskAsFailed(ctx, taskRunID)
			}
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	completed := 0
	for err := range results {
		if err == nil {
			completed++
		} else {
			require.ErrorIs(t, err, db.ErrTaskRunCompleted)
		}
	}
	require.Equal(t, 1, completed, "exactly one handler must record the outcome")
	require.Error(t, manager.FinalizeClaimToRunning(ctx, taskRunID, "allocator", "old-pod"),
		"late allocation must not overwrite the terminal outcome")

	if outcome == "failure" {
		names, err := manager.MarkConnectingTasksAsSuspended(ctx, runID, taskRunID)
		require.NoError(t, err)
		require.Len(t, names, 2)
		names, err = manager.MarkConnectingTasksAsSuspended(ctx, runID, taskRunID)
		require.NoError(t, err)
		require.Empty(t, names)
		done, err := manager.CheckIfAllTasksDone(ctx, runID)
		require.NoError(t, err)
		require.True(t, done, "a failed task and its suspended successors must each count once")
		return
	}
	done, err := manager.CheckIfAllTasksDone(ctx, runID)
	require.NoError(t, err)
	require.False(t, done, "replaying the first task must not complete the DAG")
	claims, err := manager.ClaimTasks(ctx, 10, "next-worker", time.Minute, namespace)
	require.NoError(t, err)
	require.Len(t, claims, 1, "the transaction must queue exactly one successor or retry")
	if outcome == "retry" {
		require.Equal(t, tasks[0].Id, claims[0].TaskID)
		retry, err := manager.ShouldRerun(ctx, claims[0].TaskRunID, 1)
		require.NoError(t, err)
		require.False(t, retry, "one allowed retry must not reset the attempt count")
		task, _, env, err := manager.GetTaskForRun(ctx, runID, claims[0].TaskID)
		require.NoError(t, err)
		require.Equal(t, []string{"true"}, task.Command)
		var expected, actual any
		require.NoError(t, json.Unmarshal([]byte(retryEnv), &expected))
		require.NoError(t, json.Unmarshal([]byte(env), &actual))
		require.Equal(t, expected, actual, "retry environment must come from the new attempt")
	} else {
		require.NotEqual(t, tasks[0].Id, claims[0].TaskID)
		_, err = manager.MarkSuccessAndGetNextTasks(ctx, claims[0].TaskRunID)
		require.NoError(t, err)
		done, err = manager.CheckIfAllTasksDone(ctx, runID)
		require.NoError(t, err)
		require.False(t, done)
		claims, err = manager.ClaimTasks(ctx, 10, "last-worker", time.Minute, namespace)
		require.NoError(t, err)
		require.Len(t, claims, 1, "later completions must use the DAG run ID when finding successors")
		_, err = manager.MarkSuccessAndGetNextTasks(ctx, claims[0].TaskRunID)
		require.NoError(t, err)
		done, err = manager.CheckIfAllTasksDone(ctx, runID)
		require.NoError(t, err)
		require.True(t, done)
	}
	_, err = manager.MarkSuccessAndGetNextTasks(ctx, taskRunID)
	require.ErrorIs(t, err, db.ErrTaskRunCompleted)
}
