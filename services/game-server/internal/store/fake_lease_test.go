package store

import (
	"fmt"
	"strconv"

	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// The lease half of fakeDynamo. It interprets the exact expression texts the
// store sends (lease.go) and panics on any other, so a changed expression
// cannot pass here unmodelled. The DynamoDB Local contract run is what proves
// the real engine reads those expressions the way this fake does.

func numOf(it map[string]ddbtypes.AttributeValue, name string) int64 {
	v, ok := it[name].(*ddbtypes.AttributeValueMemberN)
	if !ok {
		return 0
	}
	n, _ := strconv.ParseInt(v.Value, 10, 64)
	return n
}

func valNum(m map[string]ddbtypes.AttributeValue, name string) int64 {
	return numOf(m, name)
}

func copyItem(it map[string]ddbtypes.AttributeValue) map[string]ddbtypes.AttributeValue {
	out := make(map[string]ddbtypes.AttributeValue, len(it))
	for k, v := range it {
		out[k] = v
	}
	return out
}

// stageLease evaluates one Update on the event table: the lease renewal or the
// enable switch. It reports false when the condition fails.
func (f *fakeDynamo) stageLease(u *ddbtypes.Update, staged map[string]map[string]ddbtypes.AttributeValue) bool {
	k := key(attrKey(u.Key["stream_id"]), attrKey(u.Key["seq"]))
	cur, ok := staged[k]
	if !ok {
		cur, ok = f.items[k]
	}
	if u.UpdateExpression == nil || u.ConditionExpression == nil {
		panic("fake: Update without an expression")
	}
	vals := u.ExpressionAttributeValues
	switch *u.UpdateExpression {
	case leaseSet:
		if *u.ConditionExpression != leaseCond {
			panic(fmt.Sprintf("fake: unmodelled lease condition %q", *u.ConditionExpression))
		}
		if !ok || numOf(cur, "incarnation") != valNum(vals, ":pi") ||
			attrKey(cur["nonce"]) != attrKey(vals[":pn"]) ||
			numOf(cur, "renewed_ms") >= valNum(vals, ":t2") {
			return false
		}
		next := copyItem(cur)
		next["incarnation"], next["nonce"] = vals[":i"], vals[":n"]
		next["renewed_ms"], next["node_id"] = vals[":t2"], vals[":node"]
		staged[k] = next
		return true
	case enableSet:
		if *u.ConditionExpression != enableCond {
			panic(fmt.Sprintf("fake: unmodelled enable condition %q", *u.ConditionExpression))
		}
		if !ok {
			return false
		}
		next := copyItem(cur)
		next["enabled_at_ms"] = vals[":at"]
		staged[k] = next
		return true
	}
	panic(fmt.Sprintf("fake: unmodelled update %q", *u.UpdateExpression))
}

// gapEndsLater reports whether the gap condition fails: an earlier write of the
// same gap (already in the store or staged in this transaction) ends at or
// after the new end.
func (f *fakeDynamo) gapEndsLater(p *ddbtypes.Put, stagedItem map[string]ddbtypes.AttributeValue) bool {
	k := key(attrKey(p.Item["stream_id"]), attrKey(p.Item["seq"]))
	old, ok := stagedItem, stagedItem != nil
	if !ok {
		old, ok = f.items[k]
	}
	return ok && numOf(old, "end_ms") >= valNum(p.ExpressionAttributeValues, ":t2")
}
