package events

import (
	"slices"
	"strings"

	"github.com/pug-sh/pug/internal/app/dlq"
)

func (b *batch) why() string {
	var whys []string
	if b.broken != "" {
		whys = append(whys, b.broken)
	}
	for _, v := range b.verdicts {
		if v.why != "" && !slices.Contains(whys, v.why) {
			whys = append(whys, v.why)
		}
	}
	return strings.Join(whys, "; ")
}

func batchCount(n int) string { return dlq.Count(n, "batch", "batches") }

func eventCount(n int) string { return dlq.Count(n, "event", "events") }
