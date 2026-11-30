package memory

import (
	"sync"
	"testing"
	"time"

	"github.com/ethan-adams/loupe/internal/store"
	"github.com/ethan-adams/loupe/internal/store/storetest"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func TestStoreConformance(t *testing.T) {
	var clk *fakeClock
	storetest.Run(t, storetest.Harness{
		New: func(t *testing.T) store.Store {
			clk = &fakeClock{t: time.Unix(1_700_000_000, 0)}
			return NewWithClock(clk.now)
		},
		Lease: 30 * time.Second,
		Advance: func(_ *testing.T, d time.Duration) {
			clk.mu.Lock()
			clk.t = clk.t.Add(d)
			clk.mu.Unlock()
		},
	})
}
