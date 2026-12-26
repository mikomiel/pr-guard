package forge

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

// ParseAddress accepts the address of a forge, or of a repository on it. A token
// goes there, so it must use https; plain http is only for this computer. The
// errors never hold the address.
func ParseAddress(address string) (*url.URL, error) {
	u, err := url.Parse(address)
	// The text of err has the address.
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(address, "#") {
		return nil, errors.New("the forge address must be a URL without user, query or fragment")
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback) {
		return nil, errors.New("the forge address must use https; http is only for this computer")
	}
	return u, nil
}
