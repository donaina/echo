package gateway

import (
	"context"
	"fmt"

	"github.com/redis/go-redis/v9"
)

// Denylist reads the session revocation list the auth service writes. The
// gateway is the only place that consults it: the services trust a signed
// assertion that is thirty seconds old at most.
type Denylist struct {
	rdb *redis.Client
}

// NewDenylist returns a Denylist over rdb.
func NewDenylist(rdb *redis.Client) *Denylist {
	return &Denylist{rdb: rdb}
}

// Denied reports whether a session has been revoked.
func (d *Denylist) Denied(ctx context.Context, sessionID string) (bool, error) {
	n, err := d.rdb.Exists(ctx, "auth:denylist:"+sessionID).Result()
	if err != nil {
		return false, fmt.Errorf("gateway: read denylist: %w", err)
	}
	return n > 0, nil
}
