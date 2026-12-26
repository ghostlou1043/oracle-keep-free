package keepalive

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

type Workers struct {
	duty atomic.Uint64
	wg   sync.WaitGroup
}

func (w *Workers) SetDuty(duty float64) {
	if math.IsNaN(duty) || math.IsInf(duty, 0) {
		duty = 0
	}
	w.duty.Store(math.Float64bits(math.Max(0, math.Min(1, duty))))
}

func (w *Workers) Start(ctx context.Context, count int, cycle time.Duration) {
	for i := 0; i < count; i++ {
		w.wg.Add(1)
		go func(seed uint64) {
			defer w.wg.Done()
			timer := time.NewTimer(time.Hour)
			defer timer.Stop()
			if !timer.Stop() {
				<-timer.C
			}
			var sink atomic.Uint64
			for ctx.Err() == nil {
				start := time.Now()
				duty := math.Float64frombits(w.duty.Load())
				deadline := start.Add(time.Duration(float64(cycle) * duty))
				for duty > 0 && time.Now().Before(deadline) {
					// Small, allocation-free chunks keep shutdown and zero-duty responsive.
					for j := 0; j < 2048; j++ {
						seed ^= seed << 13
						seed ^= seed >> 7
						seed ^= seed << 17
					}
					if ctx.Err() != nil || math.Float64frombits(w.duty.Load()) == 0 {
						break
					}
				}
				sink.Store(seed)
				rest := time.Until(start.Add(cycle))
				if rest <= 0 {
					continue
				}
				timer.Reset(rest)
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
				}
			}
		}(uint64(i + 1))
	}
}

func (w *Workers) Wait() { w.wg.Wait() }
