package server

import "time"

type config struct {
	Port        string        `env:"PUG_SERVER_PORT,default=3000"`
	JWTKey      string        `env:"PUG_JWT_SECRET_KEY,required"`
	CORSOrigins string        `env:"PUG_CORS_ORIGINS,default=*"`
	DrainDelay  time.Duration `env:"PUG_SERVER_DRAIN_DELAY,default=5s"`
	// DemoEnabled mirrors the demo worker's PUG_DEMO_ENABLED switch: when true,
	// the server exposes the credential-less AuthService.DemoSignIn viewer login.
	// Off everywhere else so the demo login can't be minted on a real deployment.
	DemoEnabled bool `env:"PUG_DEMO_ENABLED,default=false"`
	// Where shared.dashboards.v1 links a dashboard; empty leaves it without a link.
	DashboardBaseURL string `env:"PUG_DASHBOARD_BASE_URL"`
	// Off for a server with no internet access: crawler requests then read
	// unchecked instead of being checked against their operators' IP ranges.
	CrawlerRangesEnabled bool `env:"PUG_CRAWLER_RANGES_ENABLED,default=true"`
	// Serves rollup-eligible insights from the two 30-minute rollups: counts and
	// visitors from the event rollup instead of the daily one, once migration 019
	// has built it, and SUM, AVG, MIN and MAX of a custom property from the
	// numeric rollup instead of raw events, once migration 022 has. Until a
	// rollup is built the server warns and reads what that rollup would serve as
	// with the setting off.
	Rollup30mEnabled bool `env:"PUG_ROLLUP_30M_ENABLED,default=false"`
}
