package web

import (
	"net"
	"net/netip"
	"net/url"
	"strings"
	"unicode"
)

// parseMacOSScutilProxy parses the top-level dictionary output of `/usr/sbin/scutil --proxy` into a ProxyConfig.
// It tracks brace nesting depth so interface-scoped sub-dictionaries (__SCOPED__, __SUPPLEMENTAL__)
// cannot overwrite top-level proxy settings or duplicate ExceptionsList entries.
// It is kept platform-independent so all platforms and CI runners can unit test it offline.
func parseMacOSScutilProxy(output string) ProxyConfig {
	var (
		depth        int
		inExceptions bool
		exceptions   []string
		values       = make(map[string]string)
	)

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if line == "}" {
			if depth > 0 {
				depth--
			}
			if depth < 2 {
				inExceptions = false
			}
			continue
		}

		opensBlock := strings.HasSuffix(line, "{")
		if depth == 0 {
			if opensBlock {
				depth = 1
			}
			continue
		}

		if inExceptions && depth == 2 {
			if opensBlock {
				depth++
				continue
			}
			if _, val, ok := strings.Cut(line, ":"); ok {
				if entry := strings.TrimSpace(val); entry != "" {
					exceptions = append(exceptions, entry)
				}
			}
			continue
		}

		if depth == 1 {
			if key, val, ok := strings.Cut(line, ":"); ok {
				key = strings.TrimSpace(key)
				val = strings.TrimSpace(val)
				if key == "ExceptionsList" && strings.Contains(val, "<array>") && opensBlock {
					inExceptions = true
				} else if !opensBlock {
					values[key] = val
				}
			}
		}

		if opensBlock {
			depth++
		}
	}

	var httpProxy, httpsProxy, socksProxy string
	if values["HTTPEnable"] == "1" {
		httpProxy = formatSystemProxyURL("http", values["HTTPProxy"], values["HTTPPort"])
	}
	if values["HTTPSEnable"] == "1" {
		// macOS HTTPSProxy is an HTTP CONNECT proxy unless an explicit scheme is present.
		httpsProxy = formatSystemProxyURL("http", values["HTTPSProxy"], values["HTTPSPort"])
	}
	if values["SOCKSEnable"] == "1" {
		// Use socks5h so hostnames resolve on the proxy side, avoiding local DNS pollution / Fake-IP.
		socksProxy = formatSystemProxyURL("socks5h", values["SOCKSProxy"], values["SOCKSPort"])
	}
	if httpProxy == "" {
		httpProxy = socksProxy
	}
	if httpsProxy == "" {
		httpsProxy = socksProxy
	}
	if httpProxy == "" && httpsProxy == "" {
		return ProxyConfig{Direct: true}
	}

	return ProxyConfig{
		HTTPProxy:  httpProxy,
		HTTPSProxy: httpsProxy,
		NoProxy:    strings.Join(exceptions, ","),
	}
}

// parseWindowsProxySettings converts Windows HKCU Internet Settings registry values
// (ProxyEnable, ProxyServer, ProxyOverride) into a ProxyConfig.
// It is kept platform-independent so all platforms and CI runners can unit test it offline.
func parseWindowsProxySettings(enable uint64, proxyServer, proxyOverride string) ProxyConfig {
	if enable != 1 {
		return ProxyConfig{Direct: true}
	}
	server := strings.TrimSpace(proxyServer)
	if server == "" {
		return ProxyConfig{Direct: true}
	}

	var httpProxy, httpsProxy, socksProxy string
	if strings.Contains(server, "=") {
		for _, part := range strings.FieldsFunc(server, isWindowsProxyListSeparator) {
			proto, addr, ok := strings.Cut(part, "=")
			if !ok {
				continue
			}
			addr = strings.TrimSpace(addr)
			if addr == "" {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(proto)) {
			case "http":
				httpProxy = formatSystemProxyURL("http", addr, "")
			case "https":
				httpsProxy = formatSystemProxyURL("http", addr, "")
			case "socks", "socks5", "socks5h":
				socksProxy = formatSystemProxyURL("socks5h", addr, "")
			}
		}
		if httpProxy == "" {
			httpProxy = socksProxy
		}
		if httpsProxy == "" {
			httpsProxy = socksProxy
		}
	} else {
		u := formatSystemProxyURL("http", server, "")
		httpProxy = u
		httpsProxy = u
	}

	if httpProxy == "" && httpsProxy == "" {
		return ProxyConfig{Direct: true}
	}

	var bypass []string
	for _, entry := range strings.FieldsFunc(proxyOverride, isWindowsProxyListSeparator) {
		if trimmed := strings.TrimSpace(entry); trimmed != "" {
			bypass = append(bypass, trimmed)
		}
	}

	return ProxyConfig{
		HTTPProxy:  httpProxy,
		HTTPSProxy: httpsProxy,
		NoProxy:    strings.Join(bypass, ","),
	}
}

func isWindowsProxyListSeparator(r rune) bool {
	return r == ';' || unicode.IsSpace(r)
}

func formatSystemProxyURL(defaultScheme, rawHost, rawPort string) string {
	host := strings.TrimSpace(rawHost)
	port := strings.TrimSpace(rawPort)
	if host == "" {
		return ""
	}
	if strings.Contains(host, "://") {
		parsed, err := url.Parse(host)
		if err != nil {
			return host
		}
		scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
		if scheme == "socks" {
			scheme = "socks5h"
		}
		parsed.Scheme = scheme
		if strings.TrimRight(parsed.Path, "/") == "" {
			parsed.Path = ""
		}
		if hostname := parsed.Hostname(); hostname != "" && parsed.Port() == "" && port != "" && port != "0" {
			parsed.Host = net.JoinHostPort(hostname, port)
		}
		return parsed.String()
	}
	host = strings.TrimRight(host, "/")
	if host == "" {
		return ""
	}
	if port != "" && port != "0" {
		// Avoid double-appending port when rawHost already includes one.
		if _, _, err := net.SplitHostPort(host); err != nil {
			bare := strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
			host = net.JoinHostPort(bare, port)
		}
	} else if ip, err := netip.ParseAddr(host); err == nil && ip.Is6() {
		host = "[" + ip.String() + "]"
	}
	return defaultScheme + "://" + host
}

func mergeNoProxyLists(parts ...string) string {
	var out []string
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return strings.Join(out, ",")
}
