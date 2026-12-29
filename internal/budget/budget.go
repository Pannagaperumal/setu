// Package budget keeps monthly spending limits in Redis.
//
// The gateway reserves the highest possible cost before a request, and the ledger settles it with
// the real cost after. Both steps are atomic, so requests that arrive together can't overspend.
package budget

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"

	"github.com/pannagaperumal/setu/internal/usagepb"
)

var ErrExceeded = errors.New("the monthly budget is used up")

const expiries = "setu:reservations" // reservation IDs, ordered by the time they expire

type Budget struct {
	Redis *redis.Client
	// Spent reads this month's total from the ledger, for when Redis does not have it.
	Spent func(ctx context.Context, userID int64, month time.Time) (int64, error)
}

// Month returns the start of the budget period, in UTC.
func Month(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func keys(userID int64, at time.Time) (spent, held string) {
	prefix := fmt.Sprintf("setu:%d:%s:", userID, Month(at).Format("2006-01"))
	return prefix + "spent", prefix + "held"
}

func reservation(requestID string) string { return "setu:reservation:" + requestID }

// Returns 1 if reserved, 0 if the budget is too small, -1 if the total must be loaded first.
var reserve = redis.NewScript(`
local spent, held, res, expiries = KEYS[1], KEYS[2], KEYS[3], KEYS[4]
local amount, limit, expiry, id, event, ttl = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6]
if redis.call('EXISTS', res) == 1 then return 1 end
local used = redis.call('GET', spent)
if not used then return -1 end
if tonumber(used) + tonumber(redis.call('GET', held) or 0) + tonumber(amount) > tonumber(limit) then return 0 end
redis.call('INCRBY', held, amount)
redis.call('EXPIRE', held, ttl)
redis.call('HSET', res, 'amount', amount, 'event', event)
redis.call('ZADD', expiries, expiry, id)
return 1`)

// The first event of a request that has no reservation is still added: Redis may have lost its data.
var settle = redis.NewScript(`
local spent, held, res, expiries = KEYS[1], KEYS[2], KEYS[3], KEYS[4]
local cost, id, first = ARGV[1], ARGV[2], ARGV[3]
local amount = redis.call('HGET', res, 'amount')
if amount then
  redis.call('DECRBY', held, amount)
  redis.call('DEL', res)
  redis.call('ZREM', expiries, id)
elseif first == '0' then
  return 0
end
if redis.call('EXISTS', spent) == 1 then redis.call('INCRBY', spent, cost) end
return 1`)

const keep = 40 * 24 * time.Hour // longer than a month

// Reserve holds event.CostNanos of the limit until Settle, or until it expires.
func (b *Budget) Reserve(ctx context.Context, event *usagepb.UsageEvent, limit int64, expires time.Time) error {
	data, err := proto.Marshal(event)
	if err != nil {
		return err
	}
	at := event.CreatedAt.AsTime()
	spent, held := keys(event.UserId, at)
	for range 2 {
		result, err := reserve.Run(ctx, b.Redis,
			[]string{spent, held, reservation(event.RequestId), expiries},
			event.CostNanos, limit, expires.UnixMilli(), event.RequestId, data, int(keep.Seconds())).Int()
		if err != nil {
			return err
		}
		switch result {
		case 1:
			return nil
		case 0:
			return ErrExceeded
		}
		total, err := b.Spent(ctx, event.UserId, Month(at))
		if err != nil {
			return err
		}
		if err := b.Redis.SetNX(ctx, spent, total, keep).Err(); err != nil {
			return err
		}
	}
	return errors.New("the budget could not be loaded")
}

// Settlement is an event that is in the ledger. First is false if the ledger had it before.
type Settlement struct {
	Event *usagepb.UsageEvent
	First bool
}

// Settle replaces reservations with real costs. Settling the same request again changes nothing.
func (b *Budget) Settle(ctx context.Context, list []Settlement) error {
	if err := settle.Load(ctx, b.Redis).Err(); err != nil {
		return err
	}
	_, err := b.Redis.Pipelined(ctx, func(p redis.Pipeliner) error {
		for _, s := range list {
			spent, held := keys(s.Event.UserId, s.Event.CreatedAt.AsTime())
			first := 0
			if s.First {
				first = 1
			}
			settle.EvalSha(ctx, p, []string{spent, held, reservation(s.Event.RequestId), expiries},
				s.Event.CostNanos, s.Event.RequestId, first)
		}
		return nil
	})
	return err
}

// Expired returns the events of reservations that nobody settled in time.
func (b *Budget) Expired(ctx context.Context) ([]*usagepb.UsageEvent, error) {
	now := strconv.FormatInt(time.Now().UnixMilli(), 10)
	ids, err := b.Redis.ZRangeByScore(ctx, expiries, &redis.ZRangeBy{Min: "-inf", Max: now, Count: 100}).Result()
	if err != nil {
		return nil, err
	}
	var events []*usagepb.UsageEvent
	for _, id := range ids {
		data, err := b.Redis.HGet(ctx, reservation(id), "event").Bytes()
		if errors.Is(err, redis.Nil) {
			continue // settled a moment ago
		}
		if err != nil {
			return nil, err
		}
		event := &usagepb.UsageEvent{}
		if err := proto.Unmarshal(data, event); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}
