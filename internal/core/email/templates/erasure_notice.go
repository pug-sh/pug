package templates

import "time"

// ErasureNoticeRow is one request an erasure notice lists.
type ErasureNoticeRow struct {
	RequestID   string
	ProjectName string
	RequestedAt time.Time
	CompletedAt time.Time
}

// Requested is when the request was made, in UTC to the minute.
func (r ErasureNoticeRow) Requested() string { return utcMinute(r.RequestedAt) }

// Completed is when the request completed, in UTC to the minute.
func (r ErasureNoticeRow) Completed() string { return utcMinute(r.CompletedAt) }

func utcMinute(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") }
