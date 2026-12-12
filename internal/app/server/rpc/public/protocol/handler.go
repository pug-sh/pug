// Package protocol serves public.protocol.v1's CheckCompatibility: the minor and status of
// each SDK-facing package this server serves, so an SDK can tell before its
// first call whether the server is behind it (docs/architecture/protocol.md).
package protocol

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	protocolv1 "github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1"
	"github.com/pug-sh/pug/internal/gen/proto/public/protocol/v1/protocolv1connect"
)

// cacheControl lets browsers and CDNs reuse an answer: it changes only with a
// deploy, and an SDK asks at every start.
const cacheControl = "public, max-age=300"

// severity ranks CheckCompatibility's outcomes, mildest first.
var severity = []string{"ok", "disabled", "sdk_behind", "server_behind"}

// otherSDK labels a caller that names no SDK pug publishes.
const otherSDK = "other"

// knownSDKs are the SDKs pug publishes, the only values the counter's sdk
// attribute takes besides otherSDK.
var knownSDKs = map[string]bool{
	"sdk-go": true, "sdk-node": true, "sdk-ruby": true, "sdk-rust": true, "sdk-browser": true,
	"sdk-crawlers": true, "sdk-android": true, "sdk-ios": true, "sdk-flutter": true, "sdk-react-native": true,
}

var checkCounter metric.Int64Counter

func init() {
	meter := otel.Meter("github.com/pug-sh/pug/internal/app/server/rpc/public/protocol")
	// Panic on failure: without the counter, every Add is a no-op and the
	// count of SDKs a server is behind goes dark.
	c, err := meter.Int64Counter(
		"protocol.check_compatibility_total",
		metric.WithDescription("CheckCompatibility calls by SDK and outcome: ok, disabled, sdk_behind or server_behind."),
	)
	if err != nil {
		panic("protocol: failed to register protocol.check_compatibility_total counter: " + err.Error())
	}
	checkCounter = c
}

type server struct {
	answer  *protocolv1.CheckCompatibilityResponse
	limiter *logLimiter
	protocolv1connect.UnimplementedProtocolServiceHandler
}

// NewServer answers every CheckCompatibility with answer, which Answer built once at
// startup; it is shared by every call and never changed.
func NewServer(answer *protocolv1.CheckCompatibilityResponse) *server {
	if answer == nil {
		panic("protocol: answer is nil")
	}
	return &server{answer: answer, limiter: newLogLimiter(time.Hour, time.Now)}
}

// CheckCompatibility gives every caller the same answer. It also counts how
// the caller's required_minors compare with it, and warns about each package
// the caller needs at a minor this server lacks: at most once an hour per SDK
// and package this server serves, and once an hour per SDK for the packages it
// doesn't serve at all.
func (s *server) CheckCompatibility(ctx context.Context, req *connect.Request[protocolv1.CheckCompatibilityRequest]) (*connect.Response[protocolv1.CheckCompatibilityResponse], error) {
	sdk, version := req.Msg.GetSdk(), req.Msg.GetSdkVersion()
	label := sdkLabel(sdk)
	outcome, behind := judge(s.answer, req.Msg.GetRequiredMinors())
	checkCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("sdk", label), attribute.String("outcome", outcome)))
	for _, b := range behind {
		// The caller needs no key, so the limiter's key holds only what it can't
		// make up: the SDK's label and a package of the answer. Packages missing
		// from the answer share one key per SDK. Keyed on what callers send, it
		// would let made-up names grow it, or crowd out a real SDK's warning.
		pkg := b.pkg
		if b.missing {
			pkg = ""
		}
		if !s.limiter.allow(label + "\x00" + pkg) {
			continue
		}
		attrs := []any{slog.String("sdk", sdk), slog.String("sdk_version", version), slog.String("package", b.pkg), slog.Int64("need_minor", int64(b.need))}
		serves := "doesn't serve it"
		if !b.missing {
			serves = fmt.Sprintf("serves minor %d", b.serve)
			attrs = append(attrs, slog.Int64("serve_minor", int64(b.serve)))
		}
		slog.WarnContext(ctx, fmt.Sprintf("%s %s needs %s minor %d; this server %s. Those clients won't call it until the server is upgraded. %s",
			sdk, version, b.pkg, b.need, serves, compatLink(label)), attrs...)
	}
	res := connect.NewResponse(s.answer)
	res.Header().Set("Cache-Control", cacheControl)
	return res, nil
}

// shortfall is a package an SDK needs at a minor this server doesn't serve:
// serve is the minor it serves, unless missing says it serves none.
type shortfall struct {
	pkg         string
	need, serve int32
	missing     bool
}

// judge compares an SDK's required minors with the answer, package by
// package. The outcome is the worst it finds: server_behind (a package
// missing, or below the minor needed), then sdk_behind (a package removed),
// then disabled, then ok. behind lists the server_behind packages, sorted by
// name.
func judge(answer *protocolv1.CheckCompatibilityResponse, required map[string]int32) (outcome string, behind []shortfall) {
	packages := map[string]*protocolv1.Package{}
	for _, p := range answer.GetPackages() {
		packages[p.GetName()] = p
	}
	worst := 0
	raise := func(outcome string) { worst = max(worst, slices.Index(severity, outcome)) }
	for _, pkg := range slices.Sorted(maps.Keys(required)) {
		need := required[pkg]
		p, ok := packages[pkg]
		if !ok {
			raise("server_behind")
			behind = append(behind, shortfall{pkg: pkg, need: need, missing: true})
			continue
		}
		switch p.GetStatus() {
		case protocolv1.PackageStatus_PACKAGE_STATUS_SERVED, protocolv1.PackageStatus_PACKAGE_STATUS_DEPRECATED:
			if p.GetMinor() < need {
				raise("server_behind")
				behind = append(behind, shortfall{pkg: pkg, need: need, serve: p.GetMinor()})
			}
		case protocolv1.PackageStatus_PACKAGE_STATUS_REMOVED:
			raise("sdk_behind")
		case protocolv1.PackageStatus_PACKAGE_STATUS_DISABLED:
			raise("disabled")
		}
	}
	return severity[worst], behind
}

// sdkLabel is sdk when pug publishes it, else otherSDK, so a caller can't mint
// metric series or limiter keys with made-up names.
func sdkLabel(sdk string) string {
	if knownSDKs[sdk] {
		return sdk
	}
	return otherSDK
}

// compatLink is the compatibility page's section for an SDK pug publishes,
// and the page itself for otherSDK, so a warning's link never carries what a
// caller sent.
func compatLink(label string) string {
	if label == otherSDK {
		return "https://compat.pugs.dev/"
	}
	return "https://compat.pugs.dev/#" + label
}
