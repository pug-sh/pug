package recordings

// SetPerIP lowers the per-IP brake so a test can reach it.
func SetPerIP(l *Limits, n int64) { l.perIP = n }
