package keepalive

import "math"

// Incremental feedback retains the load already present in the measurement.
// Replacing duty with target-observed each time would oscillate on an idle host.
type Controller struct {
	Target, Limit, Load float64
}

func (c *Controller) Update(observed float64) float64 {
	if math.IsNaN(observed) || math.IsInf(observed, 0) || observed < 0 || observed > 1 {
		c.Load = 0
		return 0
	}
	err := c.Target - observed
	// Large foreground spikes immediately release all supplemental load.
	if observed >= c.Target+0.10 {
		c.Load = 0
	} else if math.Abs(err) > 0.005 {
		c.Load = math.Max(0, math.Min(c.Limit, c.Load+0.7*err))
	}
	return c.Load
}

// Do not manufacture CPU work after the daily goal, or when natural work
// already qualifies and we are not contributing load. Existing load must still
// use feedback: otherwise its own qualified sample would cause oscillation.
func (c *Controller) UpdateBudget(observed, qualify float64, needsLoad bool) float64 {
	if !needsLoad {
		c.Load = 0
		return 0
	}
	if c.Load == 0 && observed >= qualify {
		return 0
	}
	return c.Update(observed)
}
