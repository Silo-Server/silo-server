package tv

import "time"

// guideCells tiles [from, to) with one channel's slots, which are in start
// order, as the guide does for a channel that merges nothing: a cell for
// each slot admits allows, and unavailable time for the rest.
func guideCells(slots []Program, from, to time.Time, admits func(Program) bool) []GuideCell {
	admitted := make([]*Program, 0, len(slots))
	for i := range slots {
		if admits(slots[i]) {
			admitted = append(admitted, &slots[i])
		}
	}
	return tileGuide(guideEntries(admitted, 0), from, to)
}
