package p

import "slices"

type budgetEvidence struct { Lane string }
type laneConfig struct { Lane string }

func makeLanePlan(p policy, c laneConfig) bool {
	for _, b := range p.Budgets {
		if !slices.Contains(b.Lane, c.Lane) {
			return false
		}
	}
	return true
}

func neutral(c laneConfig) bool {
	return slices.Contains([]string{"smoke"}, c.Lane)
}
