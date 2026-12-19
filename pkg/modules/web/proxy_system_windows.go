//go:build windows

package web

import "golang.org/x/sys/windows/registry"

const windowsInternetSettingsKey = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`

func detectSystemProxy() ProxyConfig {
	k, err := registry.OpenKey(registry.CURRENT_USER, windowsInternetSettingsKey, registry.QUERY_VALUE)
	if err != nil {
		return ProxyConfig{Direct: true}
	}
	defer func() { _ = k.Close() }()

	enable, _, err := k.GetIntegerValue("ProxyEnable")
	if err != nil || enable != 1 {
		return ProxyConfig{Direct: true}
	}
	server, _, err := k.GetStringValue("ProxyServer")
	if err != nil {
		return ProxyConfig{Direct: true}
	}
	override, _, _ := k.GetStringValue("ProxyOverride")
	return parseWindowsProxySettings(enable, server, override)
}
