package keepalive

import "math"

// Incremental feedback retains the load already present in the measurement.
// Replacing duty with target-observed each time would oscillate on an idle host.
type Controller struct {
	Target, Limit, Load float64
	YieldThreshold      float64
}

// Scale the release threshold with a small calibrated target instead of always
// waiting for a ten-percentage-point spike. Explicit values use host capacity.
func (c *Controller) YieldAt() float64 {
	if c.YieldThreshold > 0 {
		return c.YieldThreshold
	}
	return math.Min(1, c.Target+math.Max(.02, math.Min(.10, c.Target*.5)))
}

func (c *Controller) Deadband() float64 { return math.Min(.005, c.Target*.05) }

func (c *Controller) Update(observed float64) float64 {
	if math.IsNaN(observed) || math.IsInf(observed, 0) || observed < 0 || observed > 1 {
		c.Load = 0
		return 0
	}
	err := c.Target - observed
	// Large foreground spikes immediately release all supplemental load.
	if observed >= c.YieldAt() {
		c.Load = 0
	} else if err < 0 || err > c.Deadband() {
		// Any overshoot reduces load. Increase slowly so stolen time does not
		// produce a large load/steal spike followed by a full reset.
		change := math.Min(.02, .7*err)
		c.Load = math.Max(0, math.Min(c.Limit, c.Load+change))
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
