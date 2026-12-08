package appverification

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	androidPackage = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*(\.[a-zA-Z][a-zA-Z0-9_]*)+$`)
	appleStorePath = regexp.MustCompile(`^/(?:[a-zA-Z]{2}/)?app/(?:[^/]+/)?id([0-9]+)/?$`)
	digits         = regexp.MustCompile(`^[0-9]+$`)
	appleKey       = regexp.MustCompile(`^[A-Z0-9]{10}$`)
)

// NormalizeAppID accepts a store identifier or a listing URL. It parses URLs
// locally, without asking the store or following redirects.
func NormalizeAppID(provider Provider, input string) (string, error) {
	input = strings.TrimSpace(input)
	if len(input) > 2048 {
		return "", ErrInvalidInput
	}
	if strings.Contains(input, "://") {
		listing, err := url.Parse(input)
		if err != nil || listing.Scheme != "https" || listing.User != nil {
			return "", ErrInvalidInput
		}
		switch provider {
		case GooglePlay:
			if !strings.EqualFold(listing.Host, "play.google.com") || listing.Path != "/store/apps/details" {
				return "", ErrInvalidInput
			}
			query, err := url.ParseQuery(listing.RawQuery)
			if err != nil || len(query["id"]) != 1 {
				return "", ErrInvalidInput
			}
			input = query["id"][0]
		case AppStoreConnect:
			if !strings.EqualFold(listing.Host, "apps.apple.com") && !strings.EqualFold(listing.Host, "itunes.apple.com") {
				return "", ErrInvalidInput
			}
			match := appleStorePath.FindStringSubmatch(listing.Path)
			if match == nil {
				return "", ErrInvalidInput
			}
			input = match[1]
		}
	}
	switch provider {
	case GooglePlay:
		if len(input) <= 255 && androidPackage.MatchString(input) {
			return input, nil
		}
	case AppStoreConnect:
		id, err := strconv.ParseUint(input, 10, 64)
		if err == nil && id > 0 && digits.MatchString(input) {
			return strconv.FormatUint(id, 10), nil
		}
	}
	return "", ErrInvalidInput
}
