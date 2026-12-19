package web

import "testing"

func TestParseMacOSScutilProxy(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		output string
		want   ProxyConfig
	}{
		{
			name: "clash_mihomo_http_https_socks_and_exceptions",
			output: `<dictionary> {
  ExceptionsList : <array> {
    0 : 127.0.0.1
    1 : 192.168.0.0/16
    2 : 10.0.0.0/8
    3 : 172.16.0.0/12
    4 : localhost
    5 : *.local
    6 : *.crashlytics.com
    7 : <local>
  }
  FTPPassive : 1
  HTTPEnable : 1
  HTTPPort : 7897
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 7897
  HTTPSProxy : 127.0.0.1
  ProxyAutoConfigEnable : 0
  SOCKSEnable : 1
  SOCKSPort : 7897
  SOCKSProxy : 127.0.0.1
}`,
			want: ProxyConfig{
				HTTPProxy:  "http://127.0.0.1:7897",
				HTTPSProxy: "http://127.0.0.1:7897",
				NoProxy:    "127.0.0.1,192.168.0.0/16,10.0.0.0/8,172.16.0.0/12,localhost,*.local,*.crashlytics.com,<local>",
			},
		},
		{
			name: "socks_only_falls_back_to_socks5h_for_http_and_https",
			output: `<dictionary> {
  HTTPEnable : 0
  HTTPSEnable : 0
  SOCKSEnable : 1
  SOCKSPort : 1080
  SOCKSProxy : ::1
}`,
			want: ProxyConfig{
				HTTPProxy:  "socks5h://[::1]:1080",
				HTTPSProxy: "socks5h://[::1]:1080",
			},
		},
		{
			name: "all_disabled_returns_direct",
			output: `<dictionary> {
  HTTPEnable : 0
  HTTPSEnable : 0
  SOCKSEnable : 0
}`,
			want: ProxyConfig{Direct: true},
		},
		{
			name:   "empty_or_malformed_returns_direct",
			output: "not a dictionary",
			want:   ProxyConfig{Direct: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := parseMacOSScutilProxy(tc.output)
			if got != tc.want {
				t.Fatalf("parseMacOSScutilProxy() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseWindowsProxySettings(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		enable   uint64
		server   string
		override string
		want     ProxyConfig
	}{
		{
			name:     "disabled_returns_direct",
			enable:   0,
			server:   "127.0.0.1:7897",
			override: "localhost;<local>",
			want:     ProxyConfig{Direct: true},
		},
		{
			name:     "single_host_port_applies_to_http_and_https",
			enable:   1,
			server:   "127.0.0.1:7897",
			override: "localhost;127.*;10.*;192.168.*;*.local;<local>",
			want: ProxyConfig{
				HTTPProxy:  "http://127.0.0.1:7897",
				HTTPSProxy: "http://127.0.0.1:7897",
				NoProxy:    "localhost,127.*,10.*,192.168.*,*.local,<local>",
			},
		},
		{
			name:     "per_scheme_server_with_socks_fallback",
			enable:   1,
			server:   "https=127.0.0.1:8443;socks=127.0.0.1:1080",
			override: "*.corp.example;<local>",
			want: ProxyConfig{
				HTTPProxy:  "socks5h://127.0.0.1:1080",
				HTTPSProxy: "http://127.0.0.1:8443",
				NoProxy:    "*.corp.example,<local>",
			},
		},
		{
			name:   "empty_server_returns_direct",
			enable: 1,
			server: "   ",
			want:   ProxyConfig{Direct: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := parseWindowsProxySettings(tc.enable, tc.server, tc.override)
			if got != tc.want {
				t.Fatalf("parseWindowsProxySettings() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestProxyConfigFromEnvOrSystemWithPrecedence(t *testing.T) {
	t.Parallel()

	sysProxy := func() ProxyConfig {
		return ProxyConfig{
			HTTPProxy:  "http://127.0.0.1:7897",
			HTTPSProxy: "http://127.0.0.1:7897",
			NoProxy:    "localhost,*.local",
		}
	}

	// 1) Empty env falls back to OS system proxy and merges NO_PROXY.
	gotFallback := proxyConfigFromEnvOrSystemWith(
		func(k string) string {
			if k == "NO_PROXY" {
				return "direct.example"
			}
			return ""
		},
		sysProxy,
	)
	wantFallback := ProxyConfig{
		HTTPProxy:  "http://127.0.0.1:7897",
		HTTPSProxy: "http://127.0.0.1:7897",
		NoProxy:    "localhost,*.local,direct.example",
	}
	if gotFallback != wantFallback {
		t.Fatalf("system proxy fallback = %+v, want %+v", gotFallback, wantFallback)
	}

	// 2) ERI_WEB_PROXY=direct suppresses OS system proxy completely.
	gotDirect := proxyConfigFromEnvOrSystemWith(
		func(k string) string {
			if k == EnvProxy {
				return "direct"
			}
			return ""
		},
		sysProxy,
	)
	if !gotDirect.Direct || gotDirect.HTTPProxy != "" || gotDirect.HTTPSProxy != "" {
		t.Fatalf("ERI_WEB_PROXY=direct should suppress system proxy, got %+v", gotDirect)
	}

	// 3) Standard HTTPS_PROXY overrides OS system proxy (does not call system proxy).
	systemCalled := false
	gotEnv := proxyConfigFromEnvOrSystemWith(
		func(k string) string {
			if k == "HTTPS_PROXY" {
				return "http://127.0.0.1:9999"
			}
			return ""
		},
		func() ProxyConfig {
			systemCalled = true
			return sysProxy()
		},
	)
	if systemCalled || gotEnv.HTTPSProxy != "http://127.0.0.1:9999" || gotEnv.HTTPProxy != "" {
		t.Fatalf("env proxy override = %+v (systemCalled=%v)", gotEnv, systemCalled)
	}
}

func TestNoProxyMatcherWildcardsAndLocalToken(t *testing.T) {
	t.Parallel()

	m := parseNoProxy("10.*, 192.168.*, *.crashlytics.com, <local>")
	for _, tc := range []struct {
		host string
		port string
		want bool
	}{
		{"10.1.2.3", "80", true},
		{"192.168.50.1", "443", true},
		{"172.16.0.1", "80", false},
		{"api.crashlytics.com", "443", true},
		{"crashlytics.com", "443", true},
		{"evilcrashlytics.com", "443", false},
		{"intranet", "80", true},
		{"public.example", "443", false},
	} {
		if got := m.matches(tc.host, tc.port); got != tc.want {
			t.Errorf("noProxy.matches(%q, %q) = %v, want %v", tc.host, tc.port, got, tc.want)
		}
	}
}
