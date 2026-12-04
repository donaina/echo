package auth

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Denylist is the session revocation list the gateway consults. It lives in
// Redis because it is short-lived by nature: an entry expires when the access
// token it denies would have expired anyway.
type Denylist struct {
	rdb *redis.Client
}

// NewDenylist returns a Denylist over rdb.
func NewDenylist(rdb *redis.Client) *Denylist {
	return &Denylist{rdb: rdb}
}

func key(sessionID string) string { return "auth:denylist:" + sessionID }

// Deny refuses a session until ttl elapses.
func (d *Denylist) Deny(ctx context.Context, sessionID string, ttl time.Duration) error {
	if ttl <= 0 {
		return nil
	}
	if err := d.rdb.Set(ctx, key(sessionID), "1", ttl).Err(); err != nil {
		return fmt.Errorf("auth: deny session: %w", err)
	}
	return nil
}

// Denied reports whether a session has been revoked.
func (d *Denylist) Denied(ctx context.Context, sessionID string) (bool, error) {
	n, err := d.rdb.Exists(ctx, key(sessionID)).Result()
	if err != nil {
		return false, fmt.Errorf("auth: read denylist: %w", err)
	}
	return n > 0, nil
}
