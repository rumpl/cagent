package oauthflow

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

const (
	oauthASWellKnown = "/.well-known/oauth-authorization-server"
	oidcWellKnown    = "/.well-known/openid-configuration"
)

// ExpectedIssuerFromURL derives the expected RFC 8414 issuer identifier from
// an authorization server URL, supporting both issuer URLs and direct
// /.well-known/oauth-authorization-server or /.well-known/openid-configuration
// URLs (both path-inserted and path-appended forms).
func ExpectedIssuerFromURL(authServerURL string) (expectedIssuer string, isWellKnown bool, err error) {
	parsed, err := url.Parse(authServerURL)
	if err != nil {
		return "", false, fmt.Errorf("invalid authorization server URL %q: %w", authServerURL, err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", false, fmt.Errorf("invalid authorization server URL %q: scheme and host are required", authServerURL)
	}
	// RFC 8414 §2 forbids query and fragment components on issuer URLs.
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false, fmt.Errorf("authorization server URL %q must not contain a query or fragment", authServerURL)
	}

	if !strings.Contains(authServerURL, "/.well-known/") {
		return authServerURL, false, nil
	}

	origin := parsed.Scheme + "://" + parsed.Host
	path := parsed.EscapedPath()
	for _, wk := range []string{oauthASWellKnown, oidcWellKnown} {
		switch {
		case path == wk:
			return origin, true, nil
		case strings.HasPrefix(path, wk+"/"):
			rest := strings.TrimPrefix(path, wk)
			if !strings.Contains(rest, "/.well-known/") {
				return origin + rest, true, nil
			}
		case strings.HasSuffix(path, wk):
			prefix := strings.TrimSuffix(path, wk)
			if !strings.Contains(prefix, "/.well-known/") {
				return origin + prefix, true, nil
			}
		}
	}

	return "", true, fmt.Errorf("unsupported well-known authorization server URL %q", authServerURL)
}

// ValidateDiscoveryIssuer verifies that a discovered metadata issuer is
// non-empty and matches expectedIssuer by exact string comparison (RFC 8414 §3.3).
func ValidateDiscoveryIssuer(metadataIssuer, expectedIssuer string) error {
	if expectedIssuer == "" {
		return errors.New("expected authorization server issuer must not be empty")
	}
	if metadataIssuer == "" {
		return errors.New("authorization server metadata missing issuer")
	}
	if metadataIssuer != expectedIssuer {
		return fmt.Errorf("authorization server metadata issuer %q does not match expected issuer %q", metadataIssuer, expectedIssuer)
	}
	return nil
}

// ValidateAuthorizationResponseIssuer validates an RFC 9207 `iss` parameter
// against expectedIssuer and requireIssuer (advertised via
// authorization_response_iss_parameter_supported).
func ValidateAuthorizationResponseIssuer(expectedIssuer string, requireIssuer bool, iss string, present bool) error {
	if present {
		if iss == "" {
			return errors.New("authorization response iss parameter must not be empty")
		}
		if expectedIssuer == "" {
			return errors.New("authorization response included iss parameter without an expected issuer")
		}
		if iss != expectedIssuer {
			return fmt.Errorf("authorization response issuer %q does not match expected issuer %q", iss, expectedIssuer)
		}
		return nil
	}
	if requireIssuer {
		return errors.New("authorization response missing required iss parameter")
	}
	return nil
}

// ValidateAuthorizationResponseIssuerFromQuery extracts `iss` from url.Values,
// rejecting duplicate `iss` parameters as malformed, and delegates to
// ValidateAuthorizationResponseIssuer.
func ValidateAuthorizationResponseIssuerFromQuery(expectedIssuer string, requireIssuer bool, query url.Values) error {
	values, present := query["iss"]
	if present && len(values) != 1 {
		return errors.New("authorization response contains multiple iss parameters")
	}
	var iss string
	if present {
		iss = values[0]
	}
	return ValidateAuthorizationResponseIssuer(expectedIssuer, requireIssuer, iss, present)
}
