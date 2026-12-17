package idempotency

import (
	"context"

	apperr "github.com/donaina/echo/internal/platform/errors"
)

type recordKey struct{}

// WithRecord marks ctx as executing the request that claimed record id.
func WithRecord(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, recordKey{}, id)
}

// Bind ties the key to the resource the request created. Call it inside the
// database transaction that creates the resource: the two then commit
// together, so a key without a resource proves that nothing happened and may
// be given up, and a key with one is never run again.
//
// update sets resource_id on an in-progress record that has none, and reports
// the rows it changed. No row means another request took the key over, and
// this one must not commit. Work that no key guards is left alone.
func Bind(ctx context.Context, resourceID string, update func(ctx context.Context, recordID, resourceID string) (int64, error)) error {
	id, ok := ctx.Value(recordKey{}).(string)
	if !ok {
		return nil
	}
	n, err := update(ctx, id, resourceID)
	if err != nil {
		return err
	}
	if n != 1 {
		return apperr.New(apperr.RequestInProgress, "another request took over this key")
	}
	return nil
}
