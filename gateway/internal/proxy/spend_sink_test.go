package proxy

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fakeDynamo throttles the first `throttle` items of each call it sees for
// the first `throttleCalls` calls, and records every item it accepts.
type fakeDynamo struct {
	throttleCalls, throttle, calls int
	stored                         map[string]bool
	keys                           map[string]bool
}

func (f *fakeDynamo) BatchWriteItem(_ context.Context, in *dynamodb.BatchWriteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error) {
	f.calls++
	var unproc []types.WriteRequest
	for i, w := range in.RequestItems["t"] {
		if f.calls <= f.throttleCalls && i < f.throttle {
			unproc = append(unproc, w)
			continue
		}
		f.stored[w.PutRequest.Item["ts_trace"].(*types.AttributeValueMemberS).Value] = true
		f.keys[w.PutRequest.Item["tenant_id"].(*types.AttributeValueMemberS).Value] = true
	}
	out := &dynamodb.BatchWriteItemOutput{}
	if len(unproc) > 0 {
		out.UnprocessedItems = map[string][]types.WriteRequest{"t": unproc}
	}
	return out, nil
}

func events(n int) []SpendEvent {
	b := make([]SpendEvent, n)
	for i := range b {
		b[i] = SpendEvent{TenantID: "ten", TraceID: fmt.Sprint("trace-", i), CreatedAt: time.Unix(0, 0)}
	}
	return b
}

func TestDynamoSpendSink_RetriesThrottledItemsAndKeepsGoing(t *testing.T) {
	f := &fakeDynamo{throttleCalls: 3, throttle: 25, stored: map[string]bool{}, keys: map[string]bool{}}
	s := &DynamoSpendSink{Client: f, TableName: "t", Backoff: time.Microsecond}
	if err := s.WriteBatch(context.Background(), events(100)); err != nil {
		t.Fatalf("WriteBatch: %v", err)
	}
	if len(f.stored) != 100 {
		t.Fatalf("stored %d of 100 events", len(f.stored))
	}
	if len(f.keys) < 2 {
		t.Fatalf("one tenant should spread over several partition keys, got %v", f.keys)
	}
}

func TestDynamoSpendSink_ReportsExactLossAndSendsLaterChunks(t *testing.T) {
	// First chunk keeps failing hard; later chunks must still be written.
	f := &fakeDynamo{stored: map[string]bool{}, keys: map[string]bool{}}
	s := &DynamoSpendSink{Client: &alwaysFailFirstChunk{f}, TableName: "t", Backoff: time.Microsecond}
	err := s.WriteBatch(context.Background(), events(60))
	var le *LostEventsError
	if !errors.As(err, &le) || le.Lost != 25 {
		t.Fatalf("want LostEventsError{Lost:25}, got %v", err)
	}
	if len(f.stored) != 35 {
		t.Fatalf("later chunks: stored %d, want 35", len(f.stored))
	}
}

// alwaysFailFirstChunk errors on every call carrying trace-0, i.e. the first chunk.
type alwaysFailFirstChunk struct{ f *fakeDynamo }

func (a *alwaysFailFirstChunk) BatchWriteItem(ctx context.Context, in *dynamodb.BatchWriteItemInput, o ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error) {
	for _, w := range in.RequestItems["t"] {
		if v := w.PutRequest.Item["ts_trace"].(*types.AttributeValueMemberS).Value; v[len(v)-8:] == "#trace-0" {
			return nil, errors.New("boom")
		}
	}
	return a.f.BatchWriteItem(ctx, in, o...)
}
