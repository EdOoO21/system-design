//go:build integration

package payments

import "context"

// Test seam for the crash boundary immediately after committing a claim but before HTTP.
func (w *Worker) ClaimWithoutSendingForTest(ctx context.Context) (bool, error) {
	j, err := w.store.claim(ctx, w.lease)
	return j != nil, err
}
