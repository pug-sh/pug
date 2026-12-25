package erasure

import "time"

// checkPoint is the last point of the row-check schedule at or before age, a batch's time since
// it was created: 5, 10, 20, 40 and 80 minutes, then every hour. It is zero before the first. A
// batch is due a row check each time its age passes a new point.
func checkPoint(age time.Duration) time.Duration {
	const hourlyFrom = 80 * time.Minute
	if age >= hourlyFrom {
		return hourlyFrom + (age - hourlyFrom).Truncate(time.Hour)
	}
	var p time.Duration
	for q := 5 * time.Minute; q <= age; q *= 2 {
		p = q
	}
	return p
}
