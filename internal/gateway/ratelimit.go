package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// class is one rate-limit bucket: `limit` requests per `window`, with a burst
// allowance. Classes are the route groups in reference/api.md.
type class struct {
	limit  int
	window time.Duration
	burst  int
}

var classes = map[string]class{
	"auth:login":      {limit: 10, window: time.Minute, burst: 3},
	"auth:register":   {limit: 5, window: time.Hour, burst: 2},
	"wallet:read":     {limit: 300, window: time.Minute, burst: 50},
	"wallet:write":    {limit: 60, window: time.Minute, burst: 10},
	"transfer:create": {limit: 30, window: time.Minute, burst: 5},
	"transfer:read":   {limit: 300, window: time.Minute, burst: 50},
	"default":         {limit: 600, window: time.Minute, burst: 100},
}

// tokenBucket refills at limit/window per second and never holds more than
// burst. It returns 1 when the request may proceed and 0 when it may not.
var tokenBucket = redis.NewScript(`
local key   = KEYS[1]
local rate  = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local now   = tonumber(ARGV[3])

local data   = redis.call('HMGET', key, 'tokens', 'ts')
local tokens = tonumber(data[1])
local ts     = tonumber(data[2])
if tokens == nil then tokens = burst end
if ts == nil then ts = now end

tokens = math.min(burst, tokens + (now - ts) / 1000.0 * rate)
local allowed = tokens >= 1
if allowed then tokens = tokens - 1 end

redis.call('HSET', key, 'tokens', tokens, 'ts', now)
redis.call('PEXPIRE', key, math.ceil(burst / rate * 1000) + 1000)
return allowed and 1 or 0
`)

// Limiter applies the classes in Redis. Scale multiplies every class, which
// exists for load and chaos runs: a rig hammering the API from one address
// would otherwise meet the limits that protect it in production. It is 1
// everywhere except a load run.
type Limiter struct {
	rdb    *redis.Client
	logger *slog.Logger
	scale  float64
}

// NewLimiter returns a Limiter over rdb.
func NewLimiter(rdb *redis.Client, logger *slog.Logger, scale float64) *Limiter {
	if scale <= 0 {
		scale = 1
	}
	return &Limiter{rdb: rdb, logger: logger, scale: scale}
}

// Allow reports whether principal may make one more request in class. When
// Redis is unreachable it allows the request and logs: a limit is a
// protection, and an outage of the limiter must not become an outage of the
// API.
func (l *Limiter) Allow(ctx context.Context, class, principal string) (bool, time.Duration, error) {
	c, ok := classes[class]
	if !ok {
		c = classes["default"]
	}
	rate := float64(c.limit) / c.window.Seconds() * l.scale
	burst := float64(c.burst) * l.scale
	key := fmt.Sprintf("gateway:rl:%s:%s", class, principal)

	res, err := tokenBucket.Run(ctx, l.rdb, []string{key},
		rate, burst, time.Now().UnixMilli()).Int()
	if err != nil {
		l.logger.WarnContext(ctx, "rate limiter unavailable, allowing request", "err", err)
		return true, 0, nil
	}
	if res == 1 {
		return true, 0, nil
	}
	retry := time.Duration(float64(time.Second) / rate)
	if retry < time.Second {
		retry = time.Second
	}
	return false, retry, nil
}
