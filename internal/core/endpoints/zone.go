package endpoints

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/custom_hostnames"
	"github.com/cloudflare/cloudflare-go/v7/option"

	"github.com/pug-sh/pug/internal/httpx"
)

const (
	// zoneTimeout is the longest that Cloudflare may take for one call. setUp and remove make two at most, and nobody else asks
	// about the name within 30 seconds (StartEdgeNameSetup), so the calls of two never mix.
	zoneTimeout = 10 * time.Second
	// codeDuplicate is Cloudflare's for a name that the zone has already, and the codes from codeNameFirst to codeNameLast are
	// for names that it doesn't take.
	codeDuplicate, codeNameFirst, codeNameLast = 1406, 1407, 1411
)

// errCloudflare is in every error of a call to Cloudflare.
var errCloudflare = errors.New("it failed")

// zone is pug's zone at Cloudflare in which customers' names are set up (Cloudflare for SaaS). Cloudflare gets a name's
// certificate, answers for it and passes the calls on to pug.
type zone struct {
	id, token string
	hostnames *custom_hostnames.CustomHostnameService
}

func newZone(id, token string, opts ...option.RequestOption) *zone {
	client := httpx.NewClient(zoneTimeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &zone{
		id: url.PathEscape(id), token: token, // the library puts the ID into the path as given
		// Only this service: the library's root client would build every API of Cloudflare's into pug.
		hostnames: custom_hostnames.NewCustomHostnameService(slices.Concat([]option.RequestOption{
			option.WithEnvironmentProduction(), option.WithAPIToken(token), option.WithHTTPClient(client), option.WithMiddleware(onlyAnswers),
			option.WithMaxRetries(0), // the next check tries again
		}, opts)...),
	}
}

// onlyAnswers makes an error of what isn't an answer of the API, such as a redirect, which the library would take for success,
// or a page that says Cloudflare has trouble, of which it would only say that it can't be read.
func onlyAnswers(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	resp, err := next(req)
	if err != nil || resp.StatusCode/100 != 3 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return resp, err
	}
	_ = resp.Body.Close()
	return nil, fmt.Errorf("HTTP %d, which isn't an answer of the API", resp.StatusCode)
}

// setUp has Cloudflare answer for name, and returns what is still in the way of that. When Cloudflare has given up on a name,
// it looks again only if recordRight, and until then the record leads elsewhere as far as Cloudflare knows.
func (z *zone) setUp(ctx context.Context, name string, recordRight bool) (Problem, error) {
	h, err := z.find(ctx, name)
	if err != nil {
		return "", err
	}
	if h == nil {
		return z.create(ctx, name)
	}
	const (
		active, redeploying = custom_hostnames.CustomHostnameListResponseStatusActive, custom_hostnames.CustomHostnameListResponseStatusActiveRedeploying
		moved, deleted      = custom_hostnames.CustomHostnameListResponseStatusMoved, custom_hostnames.CustomHostnameListResponseStatusDeleted
		blocked             = custom_hostnames.CustomHostnameListResponseStatusBlocked
		certified, expired  = custom_hostnames.CustomHostnameListResponseSSLStatusActive, custom_hostnames.CustomHostnameListResponseSSLStatusExpired
	)
	if (h.Status == active || h.Status == redeploying) && h.SSL.Status == certified {
		return "", nil
	}
	left := h.Status == moved || h.Status == deleted
	if recordRight && (left || h.Status == blocked || h.SSL.Status == expired || strings.HasSuffix(string(h.SSL.Status), "_timed_out")) {
		if err := z.restart(ctx, h.ID); err != nil {
			return "", err
		}
	}
	switch {
	case h.Status == blocked:
		return ProblemNameRefused, nil
	case left && !recordRight:
		return ProblemOtherTarget, nil
	case slices.ContainsFunc(h.SSL.ValidationErrors, func(e custom_hostnames.CustomHostnameListResponseSSLValidationError) bool {
		return strings.Contains(e.Message, "CAA")
	}):
		return ProblemCAA, nil
	}
	return ProblemCertificate, nil
}

// remove has Cloudflare forget name, if it knows it.
func (z *zone) remove(ctx context.Context, name string) error {
	h, err := z.find(ctx, name)
	if err != nil || h == nil {
		return err
	}
	var params custom_hostnames.CustomHostnameDeleteParams
	params.ZoneID.Value, params.ZoneID.Present = z.id, true
	_, err = z.hostnames.Delete(ctx, h.ID, params)
	if answer, ok := errors.AsType[*custom_hostnames.Error](err); ok && answer.StatusCode == http.StatusNotFound {
		return nil
	}
	return z.failed("delete a name", err)
}

// find returns nil for a name that Cloudflare doesn't know.
func (z *zone) find(ctx context.Context, name string) (*custom_hostnames.CustomHostnameListResponse, error) {
	var params custom_hostnames.CustomHostnameListParams
	params.ZoneID.Value, params.ZoneID.Present = z.id, true
	params.Hostname.Value.Exact.Value, params.Hostname.Value.Exact.Present = name, true
	params.Hostname.Present = true
	page, err := z.hostnames.List(ctx, params)
	if err != nil {
		return nil, z.failed("look for a name", err)
	}
	// The zone has every customer's names, and remove deletes what this returns.
	i := slices.IndexFunc(page.Result, func(h custom_hostnames.CustomHostnameListResponse) bool { return h.Hostname == name })
	if i < 0 {
		return nil, nil
	}
	return &page.Result[i], nil
}

func (z *zone) create(ctx context.Context, name string) (Problem, error) {
	var ssl custom_hostnames.CustomHostnameNewParamsSSL
	ssl.Method.Value, ssl.Method.Present = custom_hostnames.DCVMethodHTTP, true
	ssl.Type.Value, ssl.Type.Present = custom_hostnames.DomainValidationTypeDv, true
	ssl.Settings.Value.MinTLSVersion.Value, ssl.Settings.Value.MinTLSVersion.Present = custom_hostnames.CustomHostnameNewParamsSSLSettingsMinTLSVersion1_2, true
	ssl.Settings.Present = true
	var params custom_hostnames.CustomHostnameNewParams
	params.ZoneID.Value, params.ZoneID.Present = z.id, true
	params.Hostname.Value, params.Hostname.Present = name, true
	params.SSL.Value, params.SSL.Present = ssl, true
	_, err := z.hostnames.New(ctx, params)
	if answer, ok := errors.AsType[*custom_hostnames.Error](err); ok {
		for _, e := range answer.Errors {
			switch {
			case e.Code == codeDuplicate: // another check was faster
				return ProblemCertificate, nil
			case e.Code >= codeNameFirst && e.Code <= codeNameLast:
				return ProblemNameRefused, nil
			}
		}
	}
	if err != nil {
		return "", z.failed("set up a name", err)
	}
	return ProblemCertificate, nil
}

// restart has Cloudflare look at a name's record again and get it a certificate. The settings have to be those of create.
func (z *zone) restart(ctx context.Context, id string) error {
	var ssl custom_hostnames.CustomHostnameEditParamsSSL
	ssl.Method.Value, ssl.Method.Present = custom_hostnames.DCVMethodHTTP, true
	ssl.Type.Value, ssl.Type.Present = custom_hostnames.DomainValidationTypeDv, true
	ssl.Settings.Value.MinTLSVersion.Value, ssl.Settings.Value.MinTLSVersion.Present = custom_hostnames.CustomHostnameEditParamsSSLSettingsMinTLSVersion1_2, true
	ssl.Settings.Present = true
	var params custom_hostnames.CustomHostnameEditParams
	params.ZoneID.Value, params.ZoneID.Present = z.id, true
	params.SSL.Value, params.SSL.Present = ssl, true
	_, err := z.hostnames.Edit(ctx, id, params)
	return z.failed("look at a name again", err)
}

// failed returns an error for the log: with Cloudflare's own words instead of the library's, which have the whole answer in
// them, and without the token, should anybody quote it.
func (z *zone) failed(what string, err error) error {
	if err == nil {
		return nil
	}
	if answer, ok := errors.AsType[*custom_hostnames.Error](err); ok {
		said := []string{fmt.Sprintf("HTTP %d", answer.StatusCode)}
		for _, e := range answer.Errors {
			said = append(said, fmt.Sprintf("%d %s", e.Code, e.Message))
		}
		err = errors.New(strings.Join(said, "; "))
	}
	if said := err.Error(); strings.Contains(said, z.token) {
		err = errors.New(strings.ReplaceAll(said, z.token, "[redacted]"))
	}
	return fmt.Errorf("have Cloudflare %s: %w: %w", what, errCloudflare, err)
}
