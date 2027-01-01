package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/sethvargo/go-envconfig"

	endpointrpc "github.com/pug-sh/pug/internal/app/server/rpc/public/endpoint"
	"github.com/pug-sh/pug/internal/app/server/sdkfiles"
	coreendpoints "github.com/pug-sh/pug/internal/core/endpoints"
	"github.com/pug-sh/pug/internal/visitor"
)

// newEndpointCheck returns both ends of a check: what calls the proxies on customers' sites, and what answers behind them.
// All servers with one secret know each other's answers. A server that runs names has to hand out the SDK's files: a site loads
// them by its name too, and no check would notice that they aren't there.
func newEndpointCheck(ctx context.Context, secret []byte) (coreendpoints.Checker, *endpointrpc.Server, error) {
	var cfg struct {
		Endpoints coreendpoints.Config
		Files     sdkFilesConfig
	}
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return coreendpoints.Checker{}, nil, err
	}
	prover, err := coreendpoints.NewProver(secret)
	if err != nil {
		return coreendpoints.Checker{}, nil, err
	}
	checker, err := coreendpoints.NewChecker(prover, cfg.Endpoints)
	if err != nil {
		return coreendpoints.Checker{}, nil, err
	}
	if checker.RunsNames() && cfg.Files.CDN == "" {
		return coreendpoints.Checker{}, nil, errors.New("PUG_SDK_CDN_URL isn't set. A server with the PUG_NAMES_ settings needs it, since a site loads the browser SDK by its name too. Usually it is https://cdn.pugs.dev")
	}
	return checker, endpointrpc.NewServer(prover, cfg.Endpoints.AllowPrivate), nil
}

type sdkFilesConfig struct {
	CDN string `env:"PUG_SDK_CDN_URL"`
}

// sdkCalls are the paths of an SDK's calls. /d/ is kept for other names of theirs, and customers' proxies pass it on already.
var sdkCalls = regexp.MustCompile(`^/(d/|(sdk\.[a-z0-9]+|public\.(endpoint|protocol))\.v[0-9]+\.)`)

// onlySDKCalls refuses all else that comes through a customer's proxy. Some proxies pass every path on, and pug's sign-in
// and pages would then be a part of the customer's site.
func onlySDKCalls(api http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(visitor.Header) != "" && !sdkCalls.MatchString(r.URL.Path) {
			http.Error(w, "with the "+visitor.Header+" header, pug answers only the SDKs' calls", http.StatusNotFound)
			return
		}
		api.ServeHTTP(w, r)
	})
}

// forProxies returns api with what customers' proxies need: nothing but the SDKs' calls gets through them, and the browser
// SDK's files are served too when it is set where they are, which client fetches. It isn't by default, so that a self-hosted
// server never calls out unasked. One that runs names doesn't start without it.
func forProxies(ctx context.Context, api http.Handler, client *http.Client) (http.Handler, error) {
	api = onlySDKCalls(api)
	var cfg sdkFilesConfig
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return nil, err
	}
	if cfg.CDN == "" {
		return api, nil
	}
	u, err := url.Parse(cfg.CDN)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.ContainsAny(cfg.CDN, "?#") {
		// Without the value, since a password may be in it.
		return nil, errors.New("PUG_SDK_CDN_URL isn't an address such as https://cdn.example.com: with https, and without a user name, a password or a query")
	}
	slog.InfoContext(ctx, "serving the browser SDK's files", slog.String("cdn", cfg.CDN))
	return sdkfiles.New(strings.TrimRight(cfg.CDN, "/"), client).Wrap(api), nil
}
