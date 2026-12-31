package server

import (
	"context"

	"github.com/sethvargo/go-envconfig"

	endpointrpc "github.com/pug-sh/pug/internal/app/server/rpc/public/endpoint"
	coreendpoints "github.com/pug-sh/pug/internal/core/endpoints"
)

type endpointsConfig struct {
	// For a self-hosted server whose customers' proxies are on an internal network.
	AllowPrivate bool `env:"PUG_PROXY_ALLOW_PRIVATE"`
}

// newEndpointCheck returns both ends of a check: what calls the proxies on customers' sites, and what answers behind them.
// All servers with one secret know each other's answers.
func newEndpointCheck(ctx context.Context, secret []byte) (coreendpoints.Checker, *endpointrpc.Server, error) {
	var cfg endpointsConfig
	if err := envconfig.Process(ctx, &cfg); err != nil {
		return coreendpoints.Checker{}, nil, err
	}
	prover, err := coreendpoints.NewProver(secret)
	if err != nil {
		return coreendpoints.Checker{}, nil, err
	}
	return coreendpoints.NewChecker(prover, cfg.AllowPrivate), endpointrpc.NewServer(prover, cfg.AllowPrivate), nil
}
