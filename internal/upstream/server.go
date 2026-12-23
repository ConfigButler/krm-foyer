package upstream

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ServerURL checks the configured URL of the API server and returns what of it requests
// are built from: https, a host, and the path the API is at on that host, or none.
//
// The path is written into every request in two ways: the proxy writes its bytes as they
// are, and client-go joins and encodes it anew. So only a path both write the same is
// accepted: no empty or dot segment, no trailing slash, and only characters that need no
// percent-encoding. See "Path hygiene" in docs/design.md.
func ServerURL(u *url.URL) (url.URL, error) {
	if u == nil {
		return url.URL{}, errors.New("no API server URL")
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return url.URL{}, fmt.Errorf("the API server must be an https URL with no query, fragment or user info, got %q", u.Redacted())
	}
	path := u.EscapedPath()
	if path == "/" {
		path = ""
	}
	server := url.URL{Scheme: u.Scheme, Host: u.Host, Path: path}
	if path == "" {
		return server, nil
	}
	for _, s := range strings.Split(path[1:], "/") {
		if s == "" || s == "." || s == ".." {
			return url.URL{}, fmt.Errorf("the API server's path must have no empty or dot segment and no trailing slash, got %q", u.Redacted())
		}
	}
	// EscapedPath encodes Path as client-go's requests do; a "%" in it is encoded again.
	if server.EscapedPath() != path {
		return url.URL{}, fmt.Errorf("the API server's path must have no percent-encoding, and no character that needs it, got %q", u.Redacted())
	}
	return server, nil
}
