package notify

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ifZenElse-team/watari/internal/config"
)

// Key layout (P is key_prefix, "watari:" by default):
//
//	P notify:due              ZSET  group → ready time (Unix ms)
//	P notify:group:<group>    LIST  the group's events in order (JSON)
//	P notify:lease:<group>    STRING  who took the group, TTL = lease
//	P notify:attempts:<group> STRING  failed delivery attempts in a row
//
// A group is "upstream:<upstream>", "instance" or "start": everything about
// one upstream is delivered in order by one instance, and identical events of
// different instances that arrive within the merge window become one
// message.
//
// Taking a group (Claim) is one Lua script: among the ready groups, the first
// one on which a lease could be set with SET NX PX is returned with all its
// events. While the lease is alive, no other instance takes the group. The
// instance that delivered removes the delivered events and the lease (Ack),
// also with a script and only if the lease is still its own. If it dies
// without acknowledging, the lease expires, the group is still in notify:due
// and another instance takes it: "at least once" delivery (a message may
// repeat if the instance died between sending and Ack).
//
// Reading a group is limited to queue.size events (Push keeps the list no
// longer, but an instance with another size may also have written to Redis).
// A lease with a TTL longer than the configured queue.lease (or with no TTL
// at all) is not honoured: it is cut to queue.lease, and the finding goes to
// the log and to the watari_notify_foreign_leases_total metric. Otherwise a
// key without expiry (a manual write, a foreign instance with a huge lease)
// would stop the delivery of the group forever.
//
// Keys are computed inside the scripts: this is correct for a single Redis
// and for Sentinel (one master), but not for Redis Cluster.

// ARGV: now_ms, owner, lease_ms, prefix, size. Reply: {group or "", events,
// {group, previous_ttl_ms, …} — the foreign leases that were cut}.
var claimScript = redis.NewScript(`
local due = KEYS[1]
local p = ARGV[4]
local lease = tonumber(ARGV[3])
local size = tonumber(ARGV[5])
local foreign = {}
local gks = redis.call('ZRANGEBYSCORE', due, '-inf', ARGV[1], 'LIMIT', 0, 20)
for _, gk in ipairs(gks) do
  local lk = p .. 'notify:lease:' .. gk
  if redis.call('SET', lk, ARGV[2], 'NX', 'PX', lease) then
    local items = redis.call('LRANGE', p .. 'notify:group:' .. gk, 0, size - 1)
    if #items == 0 then
      redis.call('ZREM', due, gk)
      redis.call('DEL', lk)
    else
      return {gk, items, foreign}
    end
  else
    local ttl = redis.call('PTTL', lk)
    if ttl == -1 or ttl > lease then
      redis.call('PEXPIRE', lk, lease)
      table.insert(foreign, gk)
      table.insert(foreign, ttl)
    end
  end
end
return {'', {}, foreign}
`)

// ARGV: owner, n, now_ms, prefix, group, mode ("ack"|"nack"), window_ms,
// base_ms, cap_ms, retry_after_ms, max_attempts, then the batch's list
// items as read by Claim (ARGV[12…]). The first n of them were delivered
// and are removed by value (LREM: the group's head may have changed during
// the delivery — Push trims the list to queue.size — and an event pushed
// meanwhile must stay, #101); when the attempts are exhausted the rest of
// the batch is removed, and events pushed meanwhile stay, with the merge
// window. Reply: {attempt, backoff_ms, dropped(0/1)} or -1 if the lease is
// no longer ours.
var settleScript = redis.NewScript(`
local due = KEYS[1]
local p, gk = ARGV[4], ARGV[5]
local lk = p .. 'notify:lease:' .. gk
if redis.call('GET', lk) ~= ARGV[1] then return -1 end
local g = p .. 'notify:group:' .. gk
local ak = p .. 'notify:attempts:' .. gk
local n = tonumber(ARGV[2])
local now = tonumber(ARGV[3])
local items = #ARGV - 11
for i = 1, math.min(n, items) do redis.call('LREM', g, 1, ARGV[11 + i]) end
local attempts, wait, dropped = 0, 0, 0
if redis.call('LLEN', g) == 0 then
  redis.call('DEL', g, ak)
  redis.call('ZREM', due, gk)
elseif ARGV[6] == 'nack' then
  attempts = redis.call('INCR', ak)
  redis.call('PEXPIRE', ak, 86400000)
  wait = tonumber(ARGV[8]) * (2 ^ math.min(attempts - 1, 20))
  if wait > tonumber(ARGV[9]) then wait = tonumber(ARGV[9]) end
  if tonumber(ARGV[10]) > wait then wait = tonumber(ARGV[10]) end
  if attempts >= tonumber(ARGV[11]) then
    dropped = 1
    for i = n + 1, items do redis.call('LREM', g, 1, ARGV[11 + i]) end
    redis.call('DEL', ak)
    if redis.call('LLEN', g) == 0 then
      redis.call('DEL', g)
      redis.call('ZREM', due, gk)
    else
      redis.call('ZADD', due, now + tonumber(ARGV[7]), gk)
    end
  else
    redis.call('ZADD', due, now + wait, gk)
  end
else
  redis.call('DEL', ak)
  redis.call('ZADD', due, now + tonumber(ARGV[7]), gk)
end
redis.call('DEL', lk)
return {attempts, math.floor(wait), dropped}
`)

type redisStore struct {
	rdb    redis.UniversalClient
	prefix string
	window time.Duration
	lease  time.Duration
	size   int
	owner  string
	to     time.Duration
	// onForeign: a lease with a TTL longer than queue.lease was found (ttl =
	// -1: no expiry); it was cut. Called from the sender goroutine.
	onForeign func(group string, ttl time.Duration)
}

func newRedisStore(q config.Queue, instance string) (*redisStore, error) {
	rc := q.Redis
	var password string
	if rc.PasswordFile != "" {
		b, err := os.ReadFile(rc.PasswordFile)
		if err != nil {
			return nil, fmt.Errorf("password file of Redis: %w", err)
		}
		password = strings.TrimSpace(string(b))
	}
	tlsConfig, err := redisTLS(rc.TLS)
	if err != nil {
		return nil, err
	}
	to := rc.Timeout.D()
	opt := &redis.UniversalOptions{
		TLSConfig:        tlsConfig,
		Addrs:            []string{rc.Addr},
		MasterName:       rc.MasterName,
		Username:         rc.Username,
		Password:         password,
		SentinelPassword: password,
		DB:               rc.DB,
		DialTimeout:      to,
		ReadTimeout:      to,
		WriteTimeout:     to,
		PoolSize:         2,
		MaxRetries:       0,
		DisableIdentity:  true,
	}
	if len(rc.SentinelAddrs) > 0 {
		opt.Addrs = rc.SentinelAddrs
	}
	rnd := make([]byte, 4)
	_, _ = rand.Read(rnd)
	return &redisStore{
		rdb:    redis.NewUniversalClient(opt),
		prefix: rc.KeyPrefix,
		window: q.MergeWindow.D(),
		lease:  q.Lease.D(),
		size:   q.Size,
		owner:  instance + "/" + hex.EncodeToString(rnd),
		to:     to,
	}, nil
}

// redisTLS builds the TLS settings of the Redis and Sentinel connections;
// nil when TLS is off. With an empty ServerName the client checks the
// certificate against the host of the address it connects to.
func redisTLS(t config.RedisTLS) (*tls.Config, error) {
	if !t.Enabled {
		return nil, nil
	}
	c := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: t.ServerName,
		InsecureSkipVerify: t.InsecureSkipVerify} //nolint:gosec // off by default; an explicit setting of the administrator
	if t.CAFile != "" {
		pem, err := os.ReadFile(t.CAFile)
		if err != nil {
			return nil, fmt.Errorf("CA file of Redis: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("CA file of Redis: no certificates in it")
		}
		c.RootCAs = pool
	}
	return c, nil
}

func (r *redisStore) dueKey() string { return r.prefix + "notify:due" }

func (r *redisStore) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, r.to*2)
}

func (r *redisStore) ping(ctx context.Context) error {
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	return r.rdb.Ping(ctx).Err()
}

func (r *redisStore) Push(ctx context.Context, e Event) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	g := r.prefix + "notify:group:" + e.Group()
	_, err = r.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.RPush(ctx, g, b)
		p.LTrim(ctx, g, int64(-r.size), -1)
		p.PExpire(ctx, g, 24*time.Hour)
		// NX: the merge window counts from the first event of the group.
		p.ZAddNX(ctx, r.dueKey(), redis.Z{Score: float64(e.Emitted.Add(r.window).UnixMilli()), Member: e.Group()})
		return nil
	})
	return err
}

func (r *redisStore) Claim(ctx context.Context, now time.Time) (*Batch, error) {
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	res, err := claimScript.Run(ctx, r.rdb, []string{r.dueKey()},
		now.UnixMilli(), r.owner, r.lease.Milliseconds(), r.prefix, max(r.size, 1)).Slice()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(res) != 3 {
		return nil, fmt.Errorf("Claim: unexpected reply")
	}
	if foreign, _ := res[2].([]any); len(foreign) > 0 && r.onForeign != nil {
		for i := 0; i+1 < len(foreign); i += 2 {
			g, _ := foreign[i].(string)
			ttl, _ := foreign[i+1].(int64)
			if ttl > 0 {
				ttl *= int64(time.Millisecond)
			}
			r.onForeign(g, time.Duration(ttl))
		}
	}
	gk, _ := res[0].(string)
	if gk == "" {
		return nil, nil
	}
	items, _ := res[1].([]any)
	b := &Batch{Group: gk, src: "redis", owner: r.owner}
	var garbage []string
	for _, it := range items {
		s, _ := it.(string)
		var e Event
		if err := json.Unmarshal([]byte(s), &e); err == nil {
			b.Events = append(b.Events, e)
			b.raw = append(b.raw, s)
		} else {
			garbage = append(garbage, s)
		}
	}
	if len(b.Events) == 0 {
		// Garbage in the group: remove it so as not to get stuck.
		_, _ = r.settle(ctx, &Batch{Group: gk, owner: r.owner, raw: garbage}, len(garbage), now, "ack", Retry{})
		return nil, nil
	}
	return b, nil
}

func (r *redisStore) settle(ctx context.Context, b *Batch, n int, now time.Time, mode string, rt Retry) (NackResult, error) {
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	args := []any{b.owner, n, now.UnixMilli(), r.prefix, b.Group, mode, r.window.Milliseconds(),
		rt.Base.Milliseconds(), rt.Cap.Milliseconds(), rt.RetryAfter.Milliseconds(), max(rt.MaxAttempts, 1)}
	for _, s := range b.raw {
		args = append(args, s)
	}
	v, err := settleScript.Run(ctx, r.rdb, []string{r.dueKey()}, args...).Result()
	if err != nil {
		return NackResult{}, err
	}
	arr, ok := v.([]any)
	if !ok || len(arr) != 3 {
		return NackResult{}, errLeaseLost
	}
	num := func(x any) int64 { i, _ := x.(int64); return i }
	return NackResult{Attempts: int(num(arr[0])), Wait: time.Duration(num(arr[1])) * time.Millisecond, Dropped: num(arr[2]) == 1}, nil
}

var errLeaseLost = errors.New("the group is no longer ours (lease expired)")

func (r *redisStore) Ack(ctx context.Context, b *Batch, n int, now time.Time) error {
	_, err := r.settle(ctx, b, n, now, "ack", Retry{})
	return err
}

func (r *redisStore) Nack(ctx context.Context, b *Batch, n int, now time.Time, rt Retry) (NackResult, error) {
	return r.settle(ctx, b, n, now, "nack", rt)
}

func (r *redisStore) Len() int { return 0 }

func (r *redisStore) close() { _ = r.rdb.Close() }
