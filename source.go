package main

import (
	"errors"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

type sourceConfig struct {
	primary    string // stable oplog identity, also the dial address for a single host
	setName    string
	seeds      []string
	listener   string
	advertised string
	excluded   []string
}

// The raw connection carries the application's own authentication. Accept
// only options the relay can honor and keep all errors free of URI contents.
func parseSource(uri, target, listen string) (sourceConfig, error) {
	s := sourceConfig{listener: listen}
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return s, errors.New("invalid -listen address")
	}
	const invalid = "forward mode requires plain mongodb://host[:port] or mongodb://host1,host2/?replicaSet=name, clients authenticate directly"
	rest, ok := strings.CutPrefix(uri, "mongodb://")
	authority, query, _ := strings.Cut(rest, "?")
	authority = strings.TrimSuffix(authority, "/")
	if !ok || strings.Contains(rest, "#") || strings.ContainsAny(authority, "/@") {
		return s, errors.New(invalid)
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return s, errors.New(invalid)
	}
	s.setName = values.Get("replicaSet")
	for key, v := range values {
		if len(v) != 1 {
			return s, errors.New(invalid)
		}
		switch key {
		case "replicaSet":
			if strings.TrimSpace(s.setName) == "" || strings.ContainsRune(s.setName, 0) {
				return s, errors.New(invalid)
			}
		case "directConnection":
			if !(s.setName == "" && v[0] == "true" || s.setName != "" && v[0] == "false") {
				return s, errors.New(invalid)
			}
		default:
			return s, errors.New(invalid)
		}
	}
	if target != "" {
		if err := s.excludeTarget(target); err != nil {
			return s, err
		}
	}
	for _, host := range strings.Split(authority, ",") {
		addr := endpoint(host)
		if addr == "" {
			return s, errors.New(invalid)
		}
		if !s.allowMember(addr) {
			return s, errors.New("primary, mirror and adapter listener must be separate")
		}
		if s.setName != "" {
			addr = strings.ToLower(addr)
		}
		s.seeds = append(s.seeds, addr)
	}
	if s.setName == "" {
		if len(s.seeds) != 1 {
			return s, errors.New(invalid)
		}
		s.primary = s.seeds[0]
	} else {
		// Elections and seed order must not invalidate a verification window.
		slices.Sort(s.seeds)
		s.seeds = slices.Compact(s.seeds)
		s.primary = "mongodb://" + strings.Join(s.seeds, ",") + "/?replicaSet=" + url.QueryEscape(s.setName)
	}
	return s, nil
}

// Reject overlaps between any two deployments, including seeds learned
// later by the forwarding primary's replica set monitor.
func (s *sourceConfig) excludeTarget(uri string) error {
	dst, err := url.Parse(uri)
	if err != nil || dst.Host == "" || (dst.Scheme != "mongodb" && dst.Scheme != "mongodb+srv") {
		return errors.New("invalid target MongoDB URI")
	}
	var addrs []string
	for _, host := range strings.Split(dst.Host, ",") {
		addr := endpoint(host)
		if addr == "" || !s.allowMember(addr) || slices.ContainsFunc(s.seeds, func(seed string) bool {
			return sameEndpoint(seed, addr)
		}) {
			return errors.New("invalid target address or overlap with another target or listener")
		}
		addrs = append(addrs, addr)
	}
	s.excluded = append(s.excluded, addrs...)
	return nil
}

func endpoint(host string) string {
	u, err := url.Parse("mongodb://" + host)
	if err != nil || u.Hostname() == "" || u.Host != host || u.User != nil || strings.HasSuffix(host, ":") ||
		strings.Contains(u.Hostname(), ":") && (!strings.HasPrefix(host, "[") || net.ParseIP(u.Hostname()) == nil) {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "27017"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n > 65535 {
		return ""
	}
	return net.JoinHostPort(u.Hostname(), strconv.Itoa(n))
}

func sameEndpoint(a, b string) bool {
	h, p, _ := net.SplitHostPort(a)
	other, port, _ := net.SplitHostPort(b)
	return p == port && sameHost(h, other)
}

func pointsAtListener(addr, listen string) bool {
	host, port, _ := net.SplitHostPort(addr)
	h, p, _ := net.SplitHostPort(listen)
	return p == port && (sameHost(h, host) || (h == "" || net.ParseIP(h).IsUnspecified()) && isLoopback(host))
}

// Apply the same exclusions to addresses learned from replica set discovery.
func (s sourceConfig) allowMember(addr string) bool {
	normalized := endpoint(addr)
	return normalized != "" && !pointsAtListener(normalized, s.listener) &&
		!sameEndpoint(normalized, s.advertised) && !slices.ContainsFunc(s.excluded, func(t string) bool {
		return sameEndpoint(normalized, t)
	})
}

func defaultExposure(listen string) string {
	host, port, _ := net.SplitHostPort(listen)
	if host == "" || net.ParseIP(host).IsUnspecified() {
		host = "127.0.0.1"
	}
	if port == "0" {
		return "" // resolved from the bound socket
	}
	return net.JoinHostPort(host, port)
}

func (s *sourceConfig) setExposure(addr string) error {
	if addr == "" && strings.HasSuffix(s.listener, ":0") {
		return nil
	}
	h, _, err := net.SplitHostPort(addr)
	if err != nil || net.ParseIP(h).IsUnspecified() || endpoint(addr) != addr ||
		slices.ContainsFunc(s.seeds, func(seed string) bool { return sameEndpoint(addr, seed) }) ||
		slices.ContainsFunc(s.excluded, func(t string) bool { return sameEndpoint(addr, t) }) {
		return errors.New("replica set -expose must be a client-reachable adapter host:port separate from the source and mirror")
	}
	s.advertised = addr
	return nil
}

func sameHost(a, b string) bool {
	a, b = strings.TrimSuffix(a, "."), strings.TrimSuffix(b, ".")
	return strings.EqualFold(a, b) || (isLoopback(a) && isLoopback(b)) || net.ParseIP(a) != nil && net.ParseIP(a).Equal(net.ParseIP(b))
}

func isLoopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}
