package proxy

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// SpendSink is the write destination for spend events. The gateway's
// SpendWriter batches events and flushes them through a sink; local
// dev uses Postgres, the AWS deploy uses DynamoDB (see
// deploy/aws/terraform/dynamodb.tf). A MultiSpendSink fans a batch out
// to several sinks for dual-write during migration.
type SpendSink interface {
	WriteBatch(ctx context.Context, batch []SpendEvent) error
}

// PostgresSpendSink keeps the original single-INSERT batch write path.
type PostgresSpendSink struct{ DB *sql.DB }

func (s *PostgresSpendSink) WriteBatch(ctx context.Context, batch []SpendEvent) error {
	const cols = 11
	values := make([]string, 0, len(batch))
	args := make([]interface{}, 0, len(batch)*cols)
	for i, e := range batch {
		base := i * cols
		placeholders := make([]string, cols)
		for j := 0; j < cols; j++ {
			placeholders[j] = fmt.Sprintf("$%d", base+j+1)
		}
		values = append(values, "("+strings.Join(placeholders, ",")+")")

		var agentID, taskID interface{}
		if e.AgentID != "" {
			agentID = e.AgentID
		}
		if e.TaskID != "" {
			taskID = e.TaskID
		}
		args = append(args, e.TenantID, agentID, taskID, e.Model, e.TokensIn, e.TokensOut, e.CostUSD, e.TraceID, e.Decision, e.DecisionReason, e.CreatedAt)
	}
	query := fmt.Sprintf(`
		INSERT INTO spend_events
			(tenant_id, agent_id, task_id, model, tokens_in, tokens_out, cost_usd, trace_id, decision, decision_reason, created_at)
		VALUES %s
	`, strings.Join(values, ","))
	_, err := s.DB.ExecContext(ctx, query, args...)
	return err
}

// LostEventsError reports how many events of a batch a sink could not store,
// so the SpendWriter can count exactly that many as dropped.
type LostEventsError struct {
	Lost int
	Err  error
}

func (e *LostEventsError) Error() string {
	return fmt.Sprintf("%d spend events not written: %v", e.Lost, e.Err)
}
func (e *LostEventsError) Unwrap() error { return e.Err }

// spendShards spreads one tenant's records over several partition keys.
// DynamoDB caps one partition key at ~1,000 writes/s, and a single busy
// tenant passed that in the AWS load test (docs/evidence/load-aws.md).
// Readers query tenant_id = "<tenant>#0" .. "<tenant>#9".
const spendShards = 10

// dynamoMaxAttempts bounds retries of throttled items per 25-item chunk.
// With the default 50 ms backoff doubling, the last retry waits 800 ms.
const dynamoMaxAttempts = 6

type dynamoBatchWriter interface {
	BatchWriteItem(ctx context.Context, in *dynamodb.BatchWriteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error)
}

// DynamoSpendSink writes each event as one item keyed by
// (tenant_id#shard, ts#trace_id) so a tenant's spend in a time window is
// spendShards Queries with a BETWEEN condition on the sort key.
// BatchWriteItem accepts at most 25 items per call, so larger batches are
// chunked; throttled items are retried with exponential backoff.
type DynamoSpendSink struct {
	Client    dynamoBatchWriter
	TableName string
	Backoff   time.Duration // first retry wait; zero means 50 ms
}

func (s *DynamoSpendSink) WriteBatch(ctx context.Context, batch []SpendEvent) error {
	lost := 0
	var firstErr error
	for start := 0; start < len(batch); start += 25 {
		end := min(start+25, len(batch))
		writes := make([]types.WriteRequest, 0, end-start)
		for _, e := range batch[start:end] {
			writes = append(writes, types.WriteRequest{PutRequest: &types.PutRequest{Item: dynamoItem(e)}})
		}
		// A failed chunk must not stop the rest of the batch from being sent.
		if n, err := s.writeChunk(ctx, writes); n > 0 {
			lost += n
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if lost > 0 {
		return &LostEventsError{Lost: lost, Err: firstErr}
	}
	return nil
}

// writeChunk returns how many items were still unwritten after all attempts.
func (s *DynamoSpendSink) writeChunk(ctx context.Context, writes []types.WriteRequest) (int, error) {
	wait := s.Backoff
	if wait == 0 {
		wait = 50 * time.Millisecond
	}
	for attempt := 1; ; attempt++ {
		out, err := s.Client.BatchWriteItem(ctx, &dynamodb.BatchWriteItemInput{
			RequestItems: map[string][]types.WriteRequest{s.TableName: writes},
		})
		if err == nil {
			writes = out.UnprocessedItems[s.TableName]
			if len(writes) == 0 {
				return 0, nil
			}
		}
		if attempt == dynamoMaxAttempts {
			if err == nil {
				err = fmt.Errorf("dynamodb: %d items still unprocessed after %d attempts", len(writes), attempt)
			}
			return len(writes), err
		}
		time.Sleep(wait)
		wait *= 2
	}
}

func dynamoItem(e SpendEvent) map[string]types.AttributeValue {
	h := fnv.New32a()
	h.Write([]byte(e.TraceID))
	item := map[string]types.AttributeValue{
		"tenant_id":       &types.AttributeValueMemberS{Value: e.TenantID + "#" + strconv.Itoa(int(h.Sum32()%spendShards))},
		"ts_trace":        &types.AttributeValueMemberS{Value: e.CreatedAt.UTC().Format(time.RFC3339Nano) + "#" + e.TraceID},
		"model":           &types.AttributeValueMemberS{Value: e.Model},
		"tokens_in":       &types.AttributeValueMemberN{Value: strconv.Itoa(e.TokensIn)},
		"tokens_out":      &types.AttributeValueMemberN{Value: strconv.Itoa(e.TokensOut)},
		"cost_usd":        &types.AttributeValueMemberN{Value: strconv.FormatFloat(e.CostUSD, 'f', -1, 64)},
		"decision":        &types.AttributeValueMemberS{Value: e.Decision},
		"decision_reason": &types.AttributeValueMemberS{Value: e.DecisionReason},
		// DynamoDB TTL: expire records after 90 days to keep the
		// table in the always-free tier (shortcut: 90d retention,
		// extend by raising this offset once you need more history).
		"ttl": &types.AttributeValueMemberN{Value: strconv.FormatInt(e.CreatedAt.Add(90*24*time.Hour).Unix(), 10)},
	}
	if e.AgentID != "" {
		item["agent_id"] = &types.AttributeValueMemberS{Value: e.AgentID}
	}
	if e.TaskID != "" {
		item["task_id"] = &types.AttributeValueMemberS{Value: e.TaskID}
	}
	return item
}

// MultiSpendSink fans a batch out to each wrapped sink and returns the
// first error so one broken backend never silently loses events on the
// others.
type MultiSpendSink struct{ Sinks []SpendSink }

func (s *MultiSpendSink) WriteBatch(ctx context.Context, batch []SpendEvent) error {
	var firstErr error
	for _, sink := range s.Sinks {
		if err := sink.WriteBatch(ctx, batch); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Compile-time check that the AWS config package stays in the module
// graph even when no sink ends up using it at runtime, so `go mod tidy`
// does not drop it from go.sum.
var _ = aws.ToString
