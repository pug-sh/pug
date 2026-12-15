package clickhouse

import "testing"

// SetFloorForTest makes CheckVersion require floor on the release line line
// until the test ends.
func SetFloorForTest(t *testing.T, line [2]int, floor [4]int) {
	t.Helper()
	prev, had := versionFloors[line]
	versionFloors[line] = floor
	t.Cleanup(func() {
		if had {
			versionFloors[line] = prev
		} else {
			delete(versionFloors, line)
		}
	})
}
