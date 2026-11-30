package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// lease.go: the GS-9 service record in the event table (§4). The lease is item
// (lease/{cluster}, 0); a gap is item (svc/{cluster}, start_ms). They reuse the
// table's keys, so DynamoAPI is unchanged. Every attribute name is aliased: the
// expressions never depend on what DynamoDB reserves.

var _ game.LeaseStore = (*Store)(nil)

// The expressions the fake interprets by exact text (fake_lease_test.go). The
// DynamoDB Local contract run proves they mean what the fake takes them to.
const (
	// leaseCond: the lease is the one the writer expects and is older than t2.
	leaseCond = "#inc = :pi AND #nonce = :pn AND #ren < :t2"
	// leaseSet: a renewal or claim. enabled_at_ms is not named, so it is kept.
	leaseSet = "SET #inc = :i, #nonce = :n, #ren = :t2, #node = :node"
	// gapCond: a gap is new, or an earlier write of it ended before t2 (a retry
	// with the same last-acknowledged time extends the gap).
	gapCond = "attribute_not_exists(seq) OR #end < :t2"
	// enableSet and enableCond: the switch. It never creates a lease.
	enableSet  = "SET #en = :at"
	enableCond = "attribute_exists(seq)"
)

func leaseKey(cluster string) map[string]ddbtypes.AttributeValue {
	return map[string]ddbtypes.AttributeValue{"stream_id": str(game.LeaseStreamID(cluster)), "seq": num(0)}
}

// ReadLease implements game.LeaseStore.
func (s *Store) ReadLease(ctx context.Context, cluster string) (game.Lease, bool, error) {
	items, err := s.queryPartition(ctx, game.LeaseStreamID(cluster))
	if err != nil {
		return game.Lease{}, false, err
	}
	switch len(items) {
	case 0:
		return game.Lease{}, false, nil
	case 1:
		l, err := decodeLease(items[0])
		return l, err == nil, err
	}
	return game.Lease{}, false, fmt.Errorf("store: lease %s has %d items", cluster, len(items))
}

func decodeLease(it map[string]ddbtypes.AttributeValue) (game.Lease, error) {
	var l game.Lease
	var ok1, ok2, ok3, ok4, ok5 bool
	l.Incarnation, ok1 = numAttr(it, "incarnation")
	l.Nonce, ok2 = strAttr(it, "nonce")
	l.RenewedMs, ok3 = numAttr(it, "renewed_ms")
	l.EnabledAtMs, ok4 = numAttr(it, "enabled_at_ms")
	l.NodeID, ok5 = strAttr(it, "node_id")
	if !(ok1 && ok2 && ok3 && ok4 && ok5) {
		return game.Lease{}, errors.New("store: malformed lease item")
	}
	return l, nil
}

// ReadGaps implements game.LeaseStore.
func (s *Store) ReadGaps(ctx context.Context, cluster string) ([]game.Gap, error) {
	items, err := s.queryPartition(ctx, game.GapStreamID(cluster))
	if err != nil {
		return nil, err
	}
	out := make([]game.Gap, 0, len(items))
	for _, it := range items {
		start, ok1 := numAttr(it, "seq")
		end, ok2 := numAttr(it, "end_ms")
		inc, ok3 := numAttr(it, "incarnation")
		node, ok4 := strAttr(it, "node_id")
		sus, ok5 := it["suspect"].(*ddbtypes.AttributeValueMemberBOOL)
		if !(ok1 && ok2 && ok3 && ok4 && ok5) || end <= start {
			return nil, errors.New("store: malformed gap item")
		}
		out = append(out, game.Gap{StartMs: start, EndMs: end, Suspect: sus.Value, Incarnation: inc, NodeID: node})
	}
	return out, nil
}

// queryPartition reads every item of one event-table partition, ascending by
// seq, strongly consistent, following every page.
func (s *Store) queryPartition(ctx context.Context, streamID string) ([]map[string]ddbtypes.AttributeValue, error) {
	var out []map[string]ddbtypes.AttributeValue
	var start map[string]ddbtypes.AttributeValue
	for {
		q, err := s.db.Query(ctx, &dynamodb.QueryInput{
			TableName:                 aws.String(tableName),
			KeyConditionExpression:    aws.String("stream_id = :sid"),
			ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":sid": str(streamID)},
			ScanIndexForward:          aws.Bool(true),
			ExclusiveStartKey:         start,
			ConsistentRead:            aws.Bool(true),
		})
		if err != nil {
			return nil, fmt.Errorf("store: query %s: %w", streamID, err)
		}
		out = append(out, q.Items...)
		if len(q.LastEvaluatedKey) == 0 {
			return out, nil
		}
		start = q.LastEvaluatedKey
	}
}

// Renew implements game.LeaseStore: one transaction with an Update of the lease
// and, when the renewal carries a gap, a Put of the gap.
func (s *Store) Renew(ctx context.Context, r game.Renewal) error {
	if err := r.Validate(); err != nil {
		return err
	}
	writes := []ddbtypes.TransactWriteItem{{Update: &ddbtypes.Update{
		TableName:           aws.String(tableName),
		Key:                 leaseKey(r.Cluster),
		UpdateExpression:    aws.String(leaseSet),
		ConditionExpression: aws.String(leaseCond),
		ExpressionAttributeNames: map[string]string{
			"#inc": "incarnation", "#nonce": "nonce", "#ren": "renewed_ms", "#node": "node_id",
		},
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{
			":pi": num(r.ExpectIncarnation), ":pn": str(r.ExpectNonce),
			":i": num(r.Incarnation), ":n": str(r.Nonce),
			":t2": num(r.RenewedMs), ":node": str(r.NodeID),
		},
	}}}
	if g, ok := r.StoredGap(); ok {
		writes = append(writes, ddbtypes.TransactWriteItem{Put: &ddbtypes.Put{
			TableName: aws.String(tableName),
			Item: map[string]ddbtypes.AttributeValue{
				"stream_id":   str(game.GapStreamID(r.Cluster)),
				"seq":         num(g.StartMs),
				"end_ms":      num(g.EndMs),
				"suspect":     &ddbtypes.AttributeValueMemberBOOL{Value: g.Suspect},
				"incarnation": num(g.Incarnation),
				"node_id":     str(g.NodeID),
			},
			ConditionExpression:       aws.String(gapCond),
			ExpressionAttributeNames:  map[string]string{"#end": "end_ms"},
			ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":t2": num(g.EndMs)},
		}})
	}
	_, err := s.db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: writes})
	if err == nil {
		return nil
	}
	var tc *ddbtypes.TransactionCanceledException
	if errors.As(err, &tc) {
		for _, c := range tc.CancellationReasons {
			if c.Code != nil && *c.Code == "ConditionalCheckFailed" {
				return fmt.Errorf("store: renew %s: %w", r.Cluster, game.ErrLeaseCondition)
			}
		}
	}
	return fmt.Errorf("store: renew %s: %w", r.Cluster, err)
}

// SeedLease implements game.LeaseStore.
func (s *Store) SeedLease(ctx context.Context, cluster, nodeID string, nowMs int64) error {
	if cluster == "" || nodeID == "" || nowMs <= 0 {
		return fmt.Errorf("lease: seed needs a cluster, a node and a positive time (%q, %q, %d)", cluster, nodeID, nowMs)
	}
	it := leaseKey(cluster)
	it["incarnation"], it["nonce"] = num(0), str(game.SeedNonce)
	it["renewed_ms"], it["enabled_at_ms"], it["node_id"] = num(nowMs), num(0), str(nodeID)
	_, err := s.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:           aws.String(tableName),
		Item:                it,
		ConditionExpression: aws.String("attribute_not_exists(seq)"),
	})
	if err != nil {
		var cc *ddbtypes.ConditionalCheckFailedException
		if errors.As(err, &cc) {
			return fmt.Errorf("store: seed %s: %w", cluster, game.ErrLeaseExists)
		}
		return fmt.Errorf("store: seed %s: %w", cluster, err)
	}
	return nil
}

// SetLeaseEnabled implements game.LeaseStore. DynamoAPI has no UpdateItem, so
// the Update goes through a one-item transaction.
func (s *Store) SetLeaseEnabled(ctx context.Context, cluster string, atMs int64) error {
	if atMs < 0 {
		return fmt.Errorf("lease: negative enabled_at_ms %d", atMs)
	}
	_, err := s.db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []ddbtypes.TransactWriteItem{{
		Update: &ddbtypes.Update{
			TableName:                 aws.String(tableName),
			Key:                       leaseKey(cluster),
			UpdateExpression:          aws.String(enableSet),
			ConditionExpression:       aws.String(enableCond),
			ExpressionAttributeNames:  map[string]string{"#en": "enabled_at_ms"},
			ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":at": num(atMs)},
		},
	}}})
	if err == nil {
		return nil
	}
	var tc *ddbtypes.TransactionCanceledException
	if errors.As(err, &tc) {
		for _, c := range tc.CancellationReasons {
			if c.Code != nil && *c.Code == "ConditionalCheckFailed" {
				return fmt.Errorf("store: enable %s: %w", cluster, game.ErrNoLease)
			}
		}
	}
	return fmt.Errorf("store: enable %s: %w", cluster, err)
}
