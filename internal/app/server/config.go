package server

import (
	"time"

	corealerts "github.com/pug-sh/pug/internal/core/alerts"
	coreinsights "github.com/pug-sh/pug/internal/core/insights"
	coreprofiles "github.com/pug-sh/pug/internal/core/profiles"
)

type config struct {
	Port        string        `env:"PUG_SERVER_PORT,default=3000"`
	JWTKey      string        `env:"PUG_JWT_SECRET_KEY,required"`
	CORSOrigins string        `env:"PUG_CORS_ORIGINS,default=*"`
	DrainDelay  time.Duration `env:"PUG_SERVER_DRAIN_DELAY,default=5s"`
	// DemoEnabled mirrors the demo worker's PUG_DEMO_ENABLED switch: when true,
	// the server exposes the credential-less AuthService.DemoSignIn viewer login.
	// Off everywhere else so the demo login can't be minted on a real deployment.
	DemoEnabled bool `env:"PUG_DEMO_ENABLED,default=false"`
	// Where shared.dashboards.v1 links a dashboard, and the unsubscribe page the
	// setting that turns alerts back on; empty leaves both without a link.
	DashboardBaseURL string `env:"PUG_DASHBOARD_BASE_URL"`
	// The kinds that `pug cron alerts` sends, so that the dashboard can hide the
	// setting of one it doesn't.
	AlertEmails corealerts.Kinds
	// Whether new versions of a project's websites and apps get chart notes, which `pug cron notes` reads too. A finding
	// names the versions near its window only where they do.
	ReleaseNotesEnabled bool `env:"PUG_RELEASE_NOTES_ENABLED,default=false"`
	// Off for a server with no internet access: crawler requests then read
	// unchecked instead of being checked against their operators' IP ranges.
	CrawlerRangesEnabled bool `env:"PUG_CRAWLER_RANGES_ENABLED,default=true"`
	Insights             coreinsights.Config
	Profiles             coreprofiles.Config
}
