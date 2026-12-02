package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/backend"
	"github.com/cschleiden/go-workflows/backend/history"
	"github.com/cschleiden/go-workflows/backend/test"
	"github.com/cschleiden/go-workflows/core"
	"github.com/cschleiden/go-workflows/workflow"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

const (
	address  = "localhost:6379"
	user     = ""
	password = "RedisPassw0rd"
)

func Test_RedisBackend(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	client := getClient()
	setup := getCreateBackend(client)

	test.BackendTest(t, setup, nil)
}

func Test_CompleteActivityTaskAcknowledgesDelivery(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	ctx := t.Context()
	rdb := getClient()
	t.Cleanup(func() { _ = rdb.Close() })
	b := getCreateBackend(rdb)().(*redisBackend)
	queues := []workflow.Queue{workflow.QueueDefault}
	require.NoError(t, b.PrepareWorkflowQueues(ctx, queues))
	require.NoError(t, b.PrepareActivityQueues(ctx, queues))

	instance := core.NewWorkflowInstance("instance", "execution")
	started := history.NewHistoryEvent(1, time.Now(), history.EventType_WorkflowExecutionStarted, &history.ExecutionStartedAttributes{Queue: workflow.QueueDefault})
	require.NoError(t, b.CreateWorkflowInstance(ctx, instance, started))
	task, err := b.GetWorkflowTask(ctx, queues)
	require.NoError(t, err)
	require.NotNil(t, task)
	scheduled := history.NewHistoryEvent(2, time.Now(), history.EventType_ActivityScheduled, &history.ActivityScheduledAttributes{})
	require.NoError(t, b.CompleteWorkflowTask(ctx, task, core.WorkflowInstanceStateActive, []*history.Event{started, scheduled}, []*history.Event{scheduled}, nil, nil))

	activity, err := b.GetActivityTask(ctx, queues)
	require.NoError(t, err)
	require.NotNil(t, activity)
	completed := history.NewPendingEvent(time.Now(), history.EventType_ActivityCompleted, &history.ActivityCompletedAttributes{})
	require.NoError(t, b.CompleteActivityTask(ctx, activity, completed))

	pending, err := rdb.XPending(ctx, b.activityQueue.Keys(activity.Queue).StreamKey, b.activityQueue.groupName).Result()
	require.NoError(t, err)
	require.Zero(t, pending.Count)
}

func Test_EndToEndRedisBackend(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	client := getClient()
	setup := getCreateBackend(client)

	test.EndToEndBackendTest(t, setup, nil)
}

func getClient() redis.UniversalClient {
	client := redis.NewUniversalClient(&redis.UniversalOptions{
		Addrs:    []string{address},
		Username: user,
		Password: password,
		DB:       0,
	})

	return client
}

func getCreateBackend(client redis.UniversalClient, additionalOptions ...RedisBackendOption) func(options ...backend.BackendOption) test.TestBackend {
	return func(options ...backend.BackendOption) test.TestBackend {
		// Flush database
		if err := client.FlushDB(context.Background()).Err(); err != nil {
			panic(err)
		}

		r, err := client.Keys(context.Background(), "*").Result()
		if err != nil {
			panic(err)
		}

		if len(r) > 0 {
			panic("Keys should've been empty" + strings.Join(r, ", "))
		}

		redisOptions := []RedisBackendOption{
			WithBlockTimeout(time.Millisecond * 10),
			WithBackendOptions(options...),
		}

		redisOptions = append(redisOptions, additionalOptions...)

		b, err := NewRedisBackend(client, redisOptions...)
		if err != nil {
			panic(err)
		}

		return b
	}
}

var _ test.TestBackend = (*redisBackend)(nil)

// GetFutureEvents
func (rb *redisBackend) GetFutureEvents(ctx context.Context) ([]*history.Event, error) {
	r, err := rb.rdb.ZRangeByScore(ctx, rb.keys.futureEventsKey(), &redis.ZRangeBy{
		Min: "-inf",
		Max: "+inf",
	}).Result()

	if err != nil {
		return nil, fmt.Errorf("getting future events: %w", err)
	}

	events := make([]*history.Event, 0)

	for _, eventID := range r {
		eventStr, err := rb.rdb.HGet(ctx, eventID, "event").Result()
		if err != nil {
			return nil, fmt.Errorf("getting event %v: %w", eventID, err)
		}

		var event *history.Event
		if err := json.Unmarshal([]byte(eventStr), &event); err != nil {
			return nil, fmt.Errorf("unmarshaling event %v: %w", eventID, err)
		}

		events = append(events, event)
	}

	return events, nil
}
