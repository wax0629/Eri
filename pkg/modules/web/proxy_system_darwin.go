//go:build darwin

package web

import (
	"context"
	"os/exec"
	"time"
)

const systemProxyProbeTimeout = 500 * time.Millisecond

func detectSystemProxy() ProxyConfig {
	ctx, cancel := context.WithTimeout(context.Background(), systemProxyProbeTimeout)
	defer cancel()

	out, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--proxy").Output()
	if err != nil {
		return ProxyConfig{Direct: true}
	}
	return parseMacOSScutilProxy(string(out))
}
