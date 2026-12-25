package s3store

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"
)

// Prefix is a folder DeletePrefix may empty: one UTC day of recordings, one
// project's day, or one session. Only DayPrefix, ProjectDayPrefix and
// SessionPrefix build one, and each checks its parts, so no caller can hand
// DeletePrefix the root, an empty segment or a slash that widens the folder.
type Prefix struct {
	path string
}

// String is the key prefix, ending in a slash.
func (p Prefix) String() string { return p.path }

// projectID is one path segment: a project id is char(20) in Postgres, and tests
// use short readable ones.
var projectID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// DayPrefix is the folder holding every recording of one UTC day.
func DayPrefix(day time.Time) (Prefix, error) {
	if day.IsZero() {
		return Prefix{}, errors.New("s3store: no day for the prefix")
	}
	return Prefix{rootPrefix + day.UTC().Format(time.DateOnly) + "/"}, nil
}

// ProjectDayPrefix is the folder holding one project's recordings of one UTC day.
func ProjectDayPrefix(day time.Time, project string) (Prefix, error) {
	d, err := DayPrefix(day)
	if err != nil {
		return Prefix{}, err
	}
	if !projectID.MatchString(project) {
		return Prefix{}, fmt.Errorf("s3store: %q is not a project id", project)
	}
	return Prefix{d.path + project + "/"}, nil
}

// SessionPrefix is the folder holding one session's chunks.
func SessionPrefix(day time.Time, project, session string) (Prefix, error) {
	p, err := ProjectDayPrefix(day, project)
	if err != nil {
		return Prefix{}, err
	}
	id, err := uuid.Parse(session)
	if err != nil {
		return Prefix{}, fmt.Errorf("s3store: %q is not a session id: %w", session, err)
	}
	return Prefix{p.path + id.String() + "/"}, nil
}
