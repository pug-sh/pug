package config

import (
	"cmp"
	"fmt"
	"strconv"
)

// DefaultOn is a setting that is on unless it is false. Tag it `default=true`.
type DefaultOn bool

// EnvDecode keeps a variable that is set but empty on. envconfig alone reads one as false, which would turn the
// setting off for someone who passes on a variable they never gave a value.
func (d *DefaultOn) EnvDecode(value string) error {
	on, err := strconv.ParseBool(cmp.Or(value, "true"))
	if err != nil {
		return fmt.Errorf("%q is neither true nor false", value)
	}
	*d = DefaultOn(on)
	return nil
}
