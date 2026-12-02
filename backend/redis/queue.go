package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cschleiden/go-workflows/workflow"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type taskQueue[T any] struct {
	keyPrefix   string
	tasktype    string
	groupName   string
	workerName  string
	queueSetKey string
}

var (
	prepareCmd  *redis.Script
	enqueueCmd  *redis.Script
	completeCmd *redis.Script
	pollCmd     *redis.Script
	sizeCmd     *redis.Script
)

type TaskItem[T any] struct {
	// TaskID is the generated ID of the task item
	TaskID string

	// ID is the provided id
	ID string

	// Optional data stored with a task, needs to be serializable
	Data T
}

type KeyInfo struct {
	StreamKey string
	SetKey    string
}

func newTaskQueue[T any](ctx context.Context, rdb redis.UniversalClient, keyPrefix string, tasktype string, workerName string) (*taskQueue[T], error) {
	// Ensure the key prefix ends with a colon
	if keyPrefix != "" && keyPrefix[len(keyPrefix)-1] != ':' {
		keyPrefix += ":"
	}

	// Use provided worker name or generate UUID if empty
	if workerName == "" {
		workerName = uuid.NewString()
	}

	tq := &taskQueue[T]{
		keyPrefix:   keyPrefix,
		tasktype:    tasktype,
		groupName:   "task-workers",
		workerName:  workerName,
		queueSetKey: fmt.Sprintf("%s%s:queues", keyPrefix, tasktype),
	}

	// Load all Lua scripts
	cmdMapping := map[string]**redis.Script{
		"queue/prepare.lua":  &prepareCmd,
		"queue/enqueue.lua":  &enqueueCmd,
		"queue/poll.lua":     &pollCmd,
		"queue/complete.lua": &completeCmd,
		"queue/size.lua":     &sizeCmd,
	}

	if err := loadScripts(ctx, rdb, cmdMapping); err != nil {
		return nil, fmt.Errorf("loading Lua scripts: %w", err)
	}

	return tq, nil
}

func (q *taskQueue[T]) Prepare(ctx context.Context, rdb redis.UniversalClient, queues []workflow.Queue) error {
	keys := []string{}
	for _, queue := range queues {
		keys = append(keys, q.Keys(queue).StreamKey)
	}

	_, err := prepareCmd.Run(ctx, rdb, keys, q.groupName).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("preparing queues: %w", err)
	}

	return nil
}

func (q *taskQueue[T]) Keys(queue workflow.Queue) KeyInfo {
	return KeyInfo{
		StreamKey: fmt.Sprintf("%stask-stream:%s:%s", q.keyPrefix, queue, q.tasktype),
		SetKey:    fmt.Sprintf("%stask-set:%s:%s", q.keyPrefix, queue, q.tasktype),
	}
}

func (q *taskQueue[T]) Size(ctx context.Context, rdb redis.UniversalClient) (map[workflow.Queue]int64, error) {
	sizeData, err := sizeCmd.Run(ctx, rdb, []string{q.queueSetKey}).Slice()
	if err != nil {
		return nil, fmt.Errorf("getting queue size: %w", err)
	}

	res := map[workflow.Queue]int64{}

	for i := 0; i < len(sizeData); i += 2 {
		queueName := sizeData[i].(string)

		// Parse queue name from key
		queueName = strings.TrimPrefix(queueName, q.keyPrefix)
		queueName = strings.Split(queueName, ":")[1] // queue name is the third part of the key (0-indexed)

		queue := workflow.Queue(queueName)
		size := sizeData[i+1].(int64)
		res[queue] = size
	}

	return res, nil
}

func (q *taskQueue[T]) Enqueue(ctx context.Context, p redis.Pipeliner, queue workflow.Queue, id string, data *T) error {
	ds, err := json.Marshal(data)
	if err != nil {
		return err
	}

	keys := q.Keys(queue)

	enqueueCmd.Run(ctx, p, []string{q.queueSetKey, keys.SetKey, keys.StreamKey}, q.groupName, id, string(ds))

	return nil
}

func (q *taskQueue[T]) Dequeue(ctx context.Context, rdb redis.UniversalClient, queues []workflow.Queue, lockTimeout, timeout time.Duration) (*TaskItem[T], error) {
	streams := make([]string, len(queues))
	for i, queue := range queues {
		streams[i] = q.Keys(queue).StreamKey
	}
	if len(streams) == 0 {
		return nil, errors.New("dequeueing task: no queues")
	}

	deadline := time.Now().Add(timeout)
	for {
		reply, err := pollCmd.Run(ctx, rdb, streams, q.groupName, q.workerName, lockTimeout.Milliseconds()).Slice()
		if err != nil {
			return nil, fmt.Errorf("polling queues: %w", err)
		}
		if reply[0] != nil {
			return taskFromEntry[T](reply[0].([]any))
		}

		if len(streams) == 1 {
			// A blocking group read can safely lease a single entry from one stream.
			result, err := rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
				Streams:  []string{streams[0], ">"},
				Group:    q.groupName,
				Consumer: q.workerName,
				Count:    1,
				Block:    timeout,
			}).Result()
			if errors.Is(err, redis.Nil) {
				return nil, nil
			}
			if err != nil {
				return nil, fmt.Errorf("dequeueing task: %w", err)
			}
			if len(result) == 0 || len(result[0].Messages) == 0 {
				return nil, nil
			}
			return msgToTaskItem[T](&result[0].Messages[0])
		}

		wait := timeout
		if timeout > 0 {
			wait = time.Until(deadline)
		}
		if wait < 0 || (timeout > 0 && wait < time.Millisecond) {
			return nil, nil
		}

		// XREAD only waits for a change. Competing workers repeat the atomic poll
		// to lease one task, even when several streams become ready together.
		streamsAndIDs := make([]string, 0, 2*len(streams))
		streamsAndIDs = append(streamsAndIDs, streams...)
		for _, cursor := range reply[1].([]any) {
			streamsAndIDs = append(streamsAndIDs, cursor.(string))
		}
		err = rdb.XRead(ctx, &redis.XReadArgs{Streams: streamsAndIDs, Count: 1, Block: wait}).Err()
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("waiting for tasks: %w", err)
		}
	}
}

func (q *taskQueue[T]) Extend(ctx context.Context, p redis.Pipeliner, queue workflow.Queue, taskID string) error {
	// Claiming a message resets the idle timer. Don't use the `JUSTID` variant, we
	// want to increase the retry counter.
	_, err := p.XClaim(ctx, &redis.XClaimArgs{
		Stream:   q.Keys(queue).StreamKey,
		Group:    q.groupName,
		Consumer: q.workerName,
		Messages: []string{taskID},
		MinIdle:  0, // Always claim this message
	}).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("extending lease: %w", err)
	}

	return nil
}

func (q *taskQueue[T]) Complete(ctx context.Context, p redis.Pipeliner, queue workflow.Queue, taskID string) (*redis.Cmd, error) {
	cmd := completeCmd.Run(ctx, p, []string{
		q.Keys(queue).SetKey,
		q.Keys(queue).StreamKey,
	}, taskID, q.groupName)
	if err := cmd.Err(); err != nil && !errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("completing task: %w", err)
	}

	return cmd, nil
}

func (q *taskQueue[T]) Data(ctx context.Context, p redis.Pipeliner, queue workflow.Queue, taskID string) (*TaskItem[T], error) {
	msg, err := p.XRange(ctx, q.Keys(queue).StreamKey, taskID, taskID).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("finding task: %w", err)
	}

	return msgToTaskItem[T](&msg[0])
}

func taskFromEntry[T any](entry []any) (*TaskItem[T], error) {
	fields := entry[1].([]any)
	values := make(map[string]any, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		values[fields[i].(string)] = fields[i+1]
	}
	return msgToTaskItem[T](&redis.XMessage{ID: entry[0].(string), Values: values})
}

func msgToTaskItem[T any](msg *redis.XMessage) (*TaskItem[T], error) {
	id := msg.Values["id"].(string)
	data := msg.Values["data"].(string)

	var t T
	if data != "" {
		if err := json.Unmarshal([]byte(data), &t); err != nil {
			return nil, err
		}
	}

	return &TaskItem[T]{
		TaskID: msg.ID,
		ID:     id,
		Data:   t,
	}, nil
}
