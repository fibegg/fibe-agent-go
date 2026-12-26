package playgrounds

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCoalescedReadDeadlineAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCoalescer()
		waiter, cancel := context.WithCancel(context.Background())
		defer cancel()
		first := make(chan error, 1)
		started := time.Now()
		go func() {
			_, err := coalesceDo(waiter, c, "tree", func(ctx context.Context) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			})
			first <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-first, context.Canceled)
		// The second caller still joins the shared execution, then receives
		// its own deadline failure. A subsequent call can retry immediately.
		retry := func(context.Context) (string, error) { return "fresh", nil }
		_, err := coalesceDo(t.Context(), c, "tree", retry)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 30*time.Second, time.Since(started))
		got, err := coalesceDo(t.Context(), c, "tree", retry)
		require.NoError(t, err)
		require.Equal(t, "fresh", got)
	})
}
