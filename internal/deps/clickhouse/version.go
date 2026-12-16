package clickhouse

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
)

// versionFloors maps each release line before 26.8 that got both fixes
// CheckVersion requires to its first release with both. 26.4 never got them,
// and every 26.8 or later release has them.
var versionFloors = map[[2]int][4]int{
	{26, 3}: {26, 3, 18, 32},
	{26, 5}: {26, 5, 7, 64},
	{26, 6}: {26, 6, 3, 62},
	{26, 7}: {26, 7, 4, 58},
}

// CheckVersion refuses a ClickHouse server too old for events' bucketed
// property maps. The first releases with bucketed Map serialization store a
// map's keys in bucket order, which breaks ORDER BY, DISTINCT, GROUP BY, min,
// max and equality on whole maps. ClickHouse #109178 restores the written
// order from one more stream, and #113047 keeps that stream in step when a
// read skips rows. Each release line got both in a different release
// (docs/architecture/map-buckets.md, "Version floor").
//
// version is what SELECT version() returns. Its first four dot-separated
// fields are compared as numbers and the rest is ignored, since vendor builds
// append text. A version CheckVersion can't read passes with a warning: a
// version format pug doesn't know is no reason to stop a working deployment.
func CheckVersion(ctx context.Context, version string) error {
	v, ok := parseVersion(version)
	if !ok {
		slog.WarnContext(ctx, "could not read the ClickHouse version; skipping the version check", slog.String("version", version))
		return nil
	}
	const fix = "Upgrade ClickHouse, 26.8 LTS recommended, then run pug again"
	line := [2]int{v[0], v[1]}
	switch {
	case slices.Compare(line[:], []int{26, 3}) < 0:
		return fmt.Errorf("ClickHouse %s is too old for this release of pug: it needs %s or later. %s",
			version, dotted(versionFloors[[2]int{26, 3}]), fix)
	case line == [2]int{26, 4}:
		return fmt.Errorf("ClickHouse %s is too old for this release of pug: no 26.4 release has the fixes it needs. %s", version, fix)
	}
	if floor, ok := versionFloors[line]; ok && slices.Compare(v[:], floor[:]) < 0 {
		return fmt.Errorf("ClickHouse %s is too old for this release of pug: on the %d.%d line it needs %s or later. %s",
			version, v[0], v[1], dotted(floor), fix)
	}
	return nil
}

// parseVersion reads a version's first four dot-separated fields as numbers.
// It is false for fewer than four fields or a field that isn't a number of
// zero or more. Atoi returns an int, so no conversion can overflow one.
func parseVersion(s string) ([4]int, bool) {
	fields := strings.SplitN(s, ".", 5)
	if len(fields) < 4 {
		return [4]int{}, false
	}
	var v [4]int
	for i := range v {
		n, err := strconv.Atoi(fields[i])
		if err != nil || n < 0 {
			return [4]int{}, false
		}
		v[i] = n
	}
	return v, true
}

func dotted(v [4]int) string {
	return fmt.Sprintf("%d.%d.%d.%d", v[0], v[1], v[2], v[3])
}
