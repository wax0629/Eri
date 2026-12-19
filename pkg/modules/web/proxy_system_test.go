package web

import (
	"errors"
	"testing"
)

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
			name: "scoped_and_supplemental_subdicts_do_not_override_top_level",
			output: `<dictionary> {
  ExceptionsList : <array> {
    0 : localhost
    1 : 127.0.0.1
  }
  HTTPEnable : 1
  HTTPPort : 7897
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 7897
  HTTPSProxy : 127.0.0.1
  __SCOPED__ : <dictionary> {
    en0 : <dictionary> {
      ExceptionsList : <array> {
        0 : *.local
        1 : 169.254/16
      }
      HTTPEnable : 1
      HTTPPort : 8888
      HTTPProxy : 10.0.0.2
    }
    utun4 : <dictionary> {
      HTTPEnable : 0
      HTTPSEnable : 0
      SOCKSEnable : 0
    }
  }
  __SUPPLEMENTAL__ : <array> {
    0 : <dictionary> {
      HTTPEnable : 0
      HTTPSEnable : 0
    }
  }
}`,
			want: ProxyConfig{
				HTTPProxy:  "http://127.0.0.1:7897",
				HTTPSProxy: "http://127.0.0.1:7897",
				NoProxy:    "localhost,127.0.0.1",
			},
		},
		{
			name: "top_level_disabled_ignores_scoped_enabled",
			output: `<dictionary> {
  HTTPEnable : 0
  HTTPSEnable : 0
  SOCKSEnable : 0
  __SCOPED__ : <dictionary> {
    en0 : <dictionary> {
      ExceptionsList : <array> {
        0 : *.local
      }
      HTTPEnable : 1
      HTTPPort : 7897
      HTTPProxy : 127.0.0.1
    }
  }
}`,
			want: ProxyConfig{Direct: true},
		},
		{
			name: "schemed_host_preserves_port_and_normalizes_socks",
			output: `<dictionary> {
  HTTPEnable : 1
  HTTPPort : 7897
  HTTPProxy : http://127.0.0.1/
  HTTPSEnable : 1
  HTTPSPort : 8443
  HTTPSProxy : http://[::1]
  SOCKSEnable : 1
  SOCKSPort : 1080
  SOCKSProxy : socks://127.0.0.1
}`,
			want: ProxyConfig{
				HTTPProxy:  "http://127.0.0.1:7897",
				HTTPSProxy: "http://[::1]:8443",
			},
		},
		{
			name: "socks_scheme_with_separate_port_normalizes_to_socks5h",
			output: `<dictionary> {
  HTTPEnable : 0
  HTTPSEnable : 0
  SOCKSEnable : 1
  SOCKSPort : 1080
  SOCKSProxy : socks://127.0.0.1/
}`,
			want: ProxyConfig{
				HTTPProxy:  "socks5h://127.0.0.1:1080",
				HTTPSProxy: "socks5h://127.0.0.1:1080",
			},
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
			name:     "whitespace_separated_per_scheme_and_override",
			enable:   1,
			server:   "http=127.0.0.1:7890 https=127.0.0.1:7891",
			override: "localhost; 10.* <local>",
			want: ProxyConfig{
				HTTPProxy:  "http://127.0.0.1:7890",
				HTTPSProxy: "http://127.0.0.1:7891",
				NoProxy:    "localhost,10.*,<local>",
			},
		},
		{
			name:     "socks_scheme_prefix_normalized_to_socks5h",
			enable:   1,
			server:   "socks=socks://127.0.0.1:1080/",
			override: "",
			want: ProxyConfig{
				HTTPProxy:  "socks5h://127.0.0.1:1080",
				HTTPSProxy: "socks5h://127.0.0.1:1080",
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
			if _, err := resolveProxyConfig(got); err != nil {
				t.Fatalf("resolveProxyConfig(%+v) unexpected error: %v", got, err)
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

	// 4) Invalid or unsupported implicit OS system proxy degrades safely to Direct without failing NewClient.
	for _, invalidSys := range []ProxyConfig{
		{HTTPProxy: "socks4://127.0.0.1:1080", HTTPSProxy: "socks4://127.0.0.1:1080"},
		{HTTPProxy: "http://", HTTPSProxy: "http://"},
		{HTTPProxy: "http://127.0.0.1:7897 bad", HTTPSProxy: "ftp://127.0.0.1:21"},
	} {
		gotDegraded := proxyConfigFromEnvOrSystemWith(
			func(string) string { return "" },
			func() ProxyConfig { return invalidSys },
		)
		if !gotDegraded.Direct || gotDegraded.HTTPProxy != "" || gotDegraded.HTTPSProxy != "" {
			t.Fatalf("invalid implicit system proxy %+v should degrade to Direct, got %+v", invalidSys, gotDegraded)
		}
		if rp, err := resolveProxyConfig(gotDegraded); err != nil || rp != nil {
			t.Fatalf("resolveProxyConfig(degraded) = (%v, %v), want (nil, nil)", rp, err)
		}
	}

	// 5) Partially invalid implicit OS system proxy drops only the bad field and keeps the valid one.
	gotPartial := proxyConfigFromEnvOrSystemWith(
		func(string) string { return "" },
		func() ProxyConfig {
			return ProxyConfig{
				HTTPProxy:  "socks4://127.0.0.1:1080",
				HTTPSProxy: "http://127.0.0.1:7897",
				NoProxy:    "localhost",
			}
		},
	)
	if gotPartial.Direct || gotPartial.HTTPProxy != "" || gotPartial.HTTPSProxy != "http://127.0.0.1:7897" || gotPartial.NoProxy != "localhost" {
		t.Fatalf("partially invalid system proxy = %+v", gotPartial)
	}
	if _, err := resolveProxyConfig(gotPartial); err != nil {
		t.Fatalf("resolveProxyConfig(partial) unexpected error: %v", err)
	}

	// 6) Explicit env var with invalid scheme still fails fast with ErrInvalidConfig (not silently degraded).
	gotBadEnv := proxyConfigFromEnvOrSystemWith(
		func(k string) string {
			if k == EnvProxy {
				return "socks4://127.0.0.1:1080"
			}
			return ""
		},
		sysProxy,
	)
	if _, err := resolveProxyConfig(gotBadEnv); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("explicit invalid env proxy err = %v, want ErrInvalidConfig", err)
	}
}

func TestIsPrivateTrustedSearchHost(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		host string
		want bool
	}{
		{"localhost", true},
		{"search.localhost", true},
		{"searxng", true},
		{"searxng.local", true},
		{"searxng.internal", true},
		{"searxng.home.arpa", true},
		{"searxng.lan", true},
		{"searxng.tail1234.ts.net", true},
		{"searxng.tail1234.ts.net.", true},
		{"127.0.0.1", true},
		{"192.168.1.50", true},
		{"100.64.0.5", true},
		{"::1", true},
		{"api.tavily.com", false},
		{"search.example", false},
		{"evilts.net", false},
		{"8.8.8.8", false},
		{"", false},
	} {
		if got := isPrivateTrustedSearchHost(tc.host); got != tc.want {
			t.Errorf("isPrivateTrustedSearchHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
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
