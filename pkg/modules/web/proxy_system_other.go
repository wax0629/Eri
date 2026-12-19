//go:build !darwin && !windows

package web

func detectSystemProxy() ProxyConfig {
	return ProxyConfig{Direct: true}
}
