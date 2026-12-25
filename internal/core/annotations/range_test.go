package annotations

import (
	"fmt"
	"testing"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
)

// Only the range refusals map to ErrInvalidRange: another data exception from
// a note's write is a fault, and must not pass as the caller's mistake.
func TestRangeViolation(t *testing.T) {
	for _, c := range []struct {
		err  *pgconn.PgError
		want bool
	}{
		{&pgconn.PgError{Code: pgerrcode.CheckViolation, ConstraintName: "annotations_span_length"}, true},
		{&pgconn.PgError{Code: pgerrcode.CheckViolation, ConstraintName: "annotations_ongoing_has_no_end"}, true},
		{&pgconn.PgError{Code: pgerrcode.CheckViolation, ConstraintName: "annotations_uri_https"}, false},
		{&pgconn.PgError{Code: pgerrcode.DataException, Message: "range lower bound must be less than or equal to range upper bound"}, true},
		{&pgconn.PgError{Code: pgerrcode.DataException, Message: "some other data exception"}, false},
	} {
		if got := rangeViolation(fmt.Errorf("update annotation: %w", c.err)); got != c.want {
			t.Errorf("rangeViolation(%s %q %q) = %v, want %v", c.err.Code, c.err.ConstraintName, c.err.Message, got, c.want)
		}
	}
}
