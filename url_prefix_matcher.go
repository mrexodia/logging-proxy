package loggingproxy

import (
	"fmt"
	"net"
	"net/url"
	"path"
	"strings"
)

type urlPrefixRule struct {
	path        string
	isPrefix    bool
	queryPrefix string
}

type urlPrefixMatcher struct {
	rules map[string][]urlPrefixRule
}

func newURLPrefixMatcher(rawPrefixes []string) (*urlPrefixMatcher, error) {
	matcher := &urlPrefixMatcher{
		rules: map[string][]urlPrefixRule{},
	}
	for _, rawPrefix := range rawPrefixes {
		rawPrefix = strings.TrimSpace(rawPrefix)
		if rawPrefix == "" {
			continue
		}

		parsed, err := url.Parse(rawPrefix)
		if err != nil {
			return nil, fmt.Errorf("invalid logging exclude URL prefix %q: %w", rawPrefix, err)
		}
		if parsed.Scheme == "" || parsed.Host == "" {
			return nil, fmt.Errorf("invalid logging exclude URL prefix %q: expected absolute URL", rawPrefix)
		}

		scheme := strings.ToLower(parsed.Scheme)
		if scheme != "http" && scheme != "https" {
			return nil, fmt.Errorf("invalid logging exclude URL prefix %q: unsupported scheme %q", rawPrefix, parsed.Scheme)
		}

		normalizedPath, isPrefix := normalizeURLPrefixPath(parsed.Path)
		hostKey := urlPrefixHostKey(parsed)
		matcher.rules[hostKey] = append(matcher.rules[hostKey], urlPrefixRule{
			path:        normalizedPath,
			isPrefix:    isPrefix,
			queryPrefix: parsed.RawQuery,
		})
	}
	return matcher, nil
}

func normalizeURLPrefixPath(rawPath string) (string, bool) {
	if rawPath == "" {
		return "/", true
	}
	isPrefix := strings.HasSuffix(rawPath, "/")
	cleaned := path.Clean(rawPath)
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	if isPrefix && !strings.HasSuffix(cleaned, "/") {
		cleaned += "/"
	}
	return cleaned, isPrefix
}

func (m *urlPrefixMatcher) Empty() bool {
	return m == nil || len(m.rules) == 0
}

func (m *urlPrefixMatcher) Match(target *url.URL) bool {
	if m == nil || target == nil {
		return false
	}

	rules := m.rules[urlPrefixHostKey(target)]
	if len(rules) == 0 {
		return false
	}

	targetPath, _ := normalizeURLPrefixPath(target.Path)
	for _, rule := range rules {
		if rule.isPrefix {
			if !strings.HasPrefix(targetPath, rule.path) {
				continue
			}
		} else {
			if targetPath != rule.path {
				continue
			}
		}
		if rule.queryPrefix == "" || strings.HasPrefix(target.RawQuery, rule.queryPrefix) {
			return true
		}
	}
	return false
}

func urlPrefixHostKey(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "\x00" + normalizeURLHost(u)
}

func normalizeURLHost(u *url.URL) string {
	if u == nil {
		return ""
	}

	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	port := u.Port()
	if port == "" || (strings.EqualFold(u.Scheme, "https") && port == "443") || (strings.EqualFold(u.Scheme, "http") && port == "80") {
		return host
	}
	return net.JoinHostPort(host, port)
}
