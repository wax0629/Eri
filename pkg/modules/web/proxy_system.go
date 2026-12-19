package web

import (
	"net"
	"net/netip"
	"strings"
)

// parseMacOSScutilProxy parses the dictionary output of `/usr/sbin/scutil --proxy` into a ProxyConfig.
// It is kept platform-independent so all platforms and CI runners can unit test it offline.
func parseMacOSScutilProxy(output string) ProxyConfig {
	var (
		inExceptions bool
		exceptions   []string
		values       = make(map[string]string)
	)

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || line == "<dictionary> {" {
			continue
		}
		if inExceptions {
			if line == "}" {
				inExceptions = false
				continue
			}
			if _, val, ok := strings.Cut(line, ":"); ok {
				if entry := strings.TrimSpace(val); entry != "" {
					exceptions = append(exceptions, entry)
				}
			}
			continue
		}
		if line == "}" {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if key == "ExceptionsList" && strings.Contains(val, "<array>") {
			inExceptions = true
			continue
		}
		values[key] = val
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
		for _, part := range strings.Split(server, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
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
	for _, entry := range strings.Split(proxyOverride, ";") {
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

func formatSystemProxyURL(defaultScheme, rawHost, rawPort string) string {
	host := strings.TrimSpace(rawHost)
	port := strings.TrimSpace(rawPort)
	if host == "" {
		return ""
	}
	if strings.Contains(host, "://") {
		return host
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
