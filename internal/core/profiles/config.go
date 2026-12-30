package profiles

import "github.com/pug-sh/pug/internal/config"

// Config says whether pug stores who people are. Off, the server takes no identify calls, which only the profile workers
// can carry out.
type Config struct {
	Enabled config.DefaultOn `env:"PUG_PROFILES_ENABLED,default=true"`
}
