package compare

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/pug-sh/pug/internal/sdkcompat/capture"
)

const (
	allowOrigin      = "Access-Control-Allow-Origin"
	allowCredentials = "Access-Control-Allow-Credentials"
)

// preflight compares the answers to a CORS preflight: the candidate must allow everything
// hosted allowed, so a browser lets through every request it let through before.
func preflight(hosted, got capture.Response) []string {
	if ok(hosted.Status) && !ok(got.Status) {
		return []string{fmt.Sprintf("hosted answered the preflight with HTTP %d; the candidate answered HTTP %d", hosted.Status, got.Status)}
	}
	creds := credentialed(hosted.Header)
	problems := allowed(hosted, got)
	problems = append(problems, covers(hosted.Header, got.Header, "Access-Control-Allow-Methods", creds)...)
	return append(problems, covers(hosted.Header, got.Header, "Access-Control-Allow-Headers", creds)...)
}

func ok(status int) bool { return status >= 200 && status < 300 }

func credentialed(h http.Header) bool { return h.Get(allowCredentials) == "true" }

// allowed compares what a browser needs from any answer: the origin allowed, credentials
// allowed, and the headers exposed to the page.
func allowed(hosted, got capture.Response) []string {
	var problems []string
	creds := credentialed(hosted.Header)
	if origin := hosted.Header.Get(allowOrigin); origin != "" {
		g := got.Header.Get(allowOrigin)
		if g != origin && (g != "*" || creds) {
			problems = append(problems, fmt.Sprintf("hosted answered %s: %s; the candidate answered %s", allowOrigin, origin, orNone(g)))
		}
	}
	if creds && !credentialed(got.Header) {
		problems = append(problems, fmt.Sprintf("hosted answered %s: true; the candidate answered %s", allowCredentials, orNone(got.Header.Get(allowCredentials))))
	}
	return append(problems, covers(hosted.Header, got.Header, "Access-Control-Expose-Headers", creds)...)
}

// covers names, in one problem, each token of a list header that hosted's answer had and the
// candidate's lacks, case aside. The candidate's "*" covers a token for a request without
// credentials, but never Authorization, which a browser doesn't let "*" allow.
func covers(hosted, got http.Header, name string, creds bool) []string {
	have := map[string]bool{}
	for _, t := range tokens(got, name) {
		have[strings.ToLower(t)] = true
	}
	var missing []string
	for _, t := range tokens(hosted, name) {
		if !have[strings.ToLower(t)] && !wildcard(have, t, creds) {
			missing = append(missing, t)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("hosted answered %s: %s; the candidate answered %s, without %s",
		name, strings.Join(hosted.Values(name), ", "), orNone(strings.Join(got.Values(name), ", ")), strings.Join(missing, ", "))}
}

func wildcard(have map[string]bool, token string, creds bool) bool {
	return have["*"] && !creds && !strings.EqualFold(token, "authorization")
}

// tokens splits every value of a list header on commas.
func tokens(h http.Header, name string) []string {
	var out []string
	for _, v := range h.Values(name) {
		for t := range strings.SplitSeq(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				out = append(out, t)
			}
		}
	}
	return out
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
