package connector

import (
	"errors"
	"net/url"
	"strings"
)

var errHTTPQueryNotRelative = errors.New("connector HTTP query must be a relative path or query string")

// ValidateHTTPQuery checks that a Playbook query cannot name another origin.
func ValidateHTTPQuery(query string) error {
	_, err := parseHTTPQuery(query)
	return err
}

func parseHTTPQuery(query string) (*url.URL, error) {
	query = strings.TrimSpace(query)
	if strings.HasPrefix(query, "//") || strings.Contains(query, `\`) {
		return nil, errHTTPQueryNotRelative
	}
	ref, err := url.Parse(query)
	if err != nil || ref.IsAbs() || ref.Host != "" || ref.User != nil {
		return nil, errHTTPQueryNotRelative
	}
	return ref, nil
}

// ResolveHTTPQueryURL appends a Playbook path or query to the configured endpoint
// without changing its scheme or authority.
func ResolveHTTPQueryURL(endpoint, query string) (string, error) {
	ref, err := parseHTTPQuery(query)
	if err != nil {
		return "", err
	}
	base, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" || base.User != nil {
		return "", errors.New("connector endpoint must be an HTTP(S) URL without userinfo")
	}
	if path := ref.EscapedPath(); path != "" && path != "/" {
		base = base.JoinPath(path)
	}
	if ref.RawQuery != "" || ref.ForceQuery {
		base.RawQuery, base.ForceQuery = ref.RawQuery, ref.ForceQuery
	}
	return base.String(), nil
}
