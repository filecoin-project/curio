package pdp

import (
	"errors"
	"fmt"
	"net/url"

	"github.com/filecoin-project/curio/lib/keysmith"
)

const focGrantUser = "FOC Grant"

// WithFOCGrantUserinfo sets user "FOC Grant" and password token.
// A URL that already has that userinfo is returned unchanged. token is non-empty and already decoded.
func WithFOCGrantUserinfo(sourceURL, token string) (string, error) {
	if token == "" {
		return "", fmt.Errorf("FOC grant password is empty")
	}
	u, err := parseSourceURL(sourceURL)
	if err != nil {
		return "", err
	}
	if u.User != nil {
		if err := validateFOCUserinfo(u); err != nil {
			return "", err
		}
		return sourceURL, nil
	}
	u.User = url.UserPassword(focGrantUser, token)
	return u.String(), nil
}

// SplitPullGrantURL returns the URL without FOC grant userinfo, and that userinfo.
// user is nil when raw has none. The caller has not checked the host.
func SplitPullGrantURL(raw string) (clean string, user *url.Userinfo, err error) {
	u, err := parseSourceURL(raw)
	if err != nil {
		return "", nil, err
	}
	if u.User == nil {
		return raw, nil, nil
	}
	if err := validateFOCUserinfo(u); err != nil {
		return "", nil, err
	}
	user = u.User
	u.User = nil
	return u.String(), user, nil
}

// RedactPullSourceURL drops a grant from a pull source URL before logging or returning an error.
// A URL that cannot be parsed is still scrubbed, so the raw text is not returned with its password.
func RedactPullSourceURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return keysmith.Redact(raw)
	}
	if u.User != nil {
		u.User = url.User(u.User.Username())
	}
	// Query keys are decoded by URL.Query, so a percent-encoded foc_grant is a credential.
	// Diagnostic URLs keep the path and drop the query.
	u.RawQuery = ""
	u.Fragment = ""
	return keysmith.Redact(u.String())
}

// parseSourceURL parses raw. A failure is "invalid URL" and does not include raw,
// so a grant in the URL is not returned.
func parseSourceURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("invalid URL")
	}
	return u, nil
}

// validateFOCUserinfo accepts no user, or user "FOC Grant" / "FOC%20Grant" with a password.
// The caller has parsed the URL.
func validateFOCUserinfo(u *url.URL) error {
	if u.User == nil {
		return nil
	}
	name := u.User.Username()
	if name != focGrantUser && name != "FOC%20Grant" {
		return fmt.Errorf("url userinfo is not an FOC grant")
	}
	pass, ok := u.User.Password()
	if !ok || pass == "" {
		return fmt.Errorf("FOC grant password is empty")
	}
	return nil
}
