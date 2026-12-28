package policy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var (
	htmlCommentRe      = regexp.MustCompile(`(?s)<!--.*?-->`)
	untrustedTagWrapRe = regexp.MustCompile(`(?i)<\s*/?\s*untrusted_web_content`)
	_, cgnatNet, _     = net.ParseCIDR("100.64.0.0/10")
	_, benchmarkNet, _ = net.ParseCIDR("198.18.0.0/15")
	_, sixToFourNet, _ = net.ParseCIDR("2002::/16")
	_, nat64Net, _     = net.ParseCIDR("64:ff9b::/96")
)

var blockedHostSuffixes = []string{
	".localhost",
	".internal",
	".local",
	".lan",
	".home.arpa",
}

var blockedExactHosts = map[string]bool{
	"localhost":                true,
	"metadata.google.internal": true,
	"metadata":                 true,
}

// SanitizeUntrustedText removes invisible prompt-injection characters (zero-width chars,
// Unicode bidi overrides, stray control bytes) and HTML comments from untrusted external text,
// then bounds output length.
func SanitizeUntrustedText(s string, maxChars int) string {
	if s == "" {
		return ""
	}
	cleaned := htmlCommentRe.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(cleaned))
	count := 0
	for _, r := range cleaned {
		if isInvisibleOrUnsafeRune(r) {
			continue
		}
		if maxChars > 0 && count >= maxChars {
			b.WriteString("\n[truncated]")
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

// SanitizeUntrustedData recursively sanitizes string fields inside untrusted tool output maps.
// Keys ending in "_base64" are preserved untruncated so binary payloads (e.g. screenshots) remain intact.
func SanitizeUntrustedData(v any, maxChars int) any {
	switch x := v.(type) {
	case string:
		return SanitizeUntrustedText(x, maxChars)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = SanitizeUntrustedData(item, maxChars)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			if strings.HasSuffix(strings.ToLower(k), "_base64") {
				out[k] = item
				continue
			}
			out[k] = SanitizeUntrustedData(item, maxChars)
		}
		return out
	default:
		return v
	}
}

// WrapUntrustedContent wraps untrusted external text in <untrusted_web_content> delimiters
// and neutralizes any embedded closing/opening tags so page content cannot escape the boundary.
func WrapUntrustedContent(sourceURL, text string) string {
	safeURL := strings.ReplaceAll(strings.TrimSpace(sourceURL), `"`, "&quot;")
	safeText := untrustedTagWrapRe.ReplaceAllStringFunc(text, func(m string) string {
		return "&lt;" + m[1:]
	})
	return fmt.Sprintf("<untrusted_web_content url=\"%s\">\n%s\n</untrusted_web_content>", safeURL, safeText)
}

func isInvisibleOrUnsafeRune(r rune) bool {
	switch r {
	case '\u200B', '\u200C', '\u200D', '\u200E', '\u200F',
		'\u2060', '\u2061', '\u2062', '\u2063', '\u2064',
		'\uFEFF', '\u00AD', '\u180E':
		return true
	}
	if (r >= '\u202A' && r <= '\u202E') || (r >= '\u2066' && r <= '\u2069') {
		return true
	}
	if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
		return true
	}
	return false
}

// IsPublicIP returns true only for globally routable public IPs, blocking loopback,
// RFC1918/ULA private, link-local, multicast, unspecified, CGNAT, benchmarking,
// IPv4-mapped IPv6, 6to4 (2002::/16), and NAT64 (64:ff9b::/96) transition addresses.
func IsPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		if ip4.IsLoopback() || ip4.IsPrivate() || ip4.IsLinkLocalUnicast() ||
			ip4.IsLinkLocalMulticast() || ip4.IsMulticast() || ip4.IsUnspecified() {
			return false
		}
		if cgnatNet != nil && cgnatNet.Contains(ip4) {
			return false
		}
		if benchmarkNet != nil && benchmarkNet.Contains(ip4) {
			return false
		}
		return true
	}
	ip16 := ip.To16()
	if ip16 == nil {
		return false
	}
	if ip16.IsLoopback() || ip16.IsPrivate() || ip16.IsLinkLocalUnicast() ||
		ip16.IsLinkLocalMulticast() || ip16.IsMulticast() || ip16.IsUnspecified() {
		return false
	}
	if sixToFourNet != nil && sixToFourNet.Contains(ip16) {
		embedded := net.IPv4(ip16[2], ip16[3], ip16[4], ip16[5])
		return IsPublicIP(embedded)
	}
	if nat64Net != nil && nat64Net.Contains(ip16) {
		embedded := net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15])
		return IsPublicIP(embedded)
	}
	return true
}

// parseLegacyIPv4 detects legacy inet_aton encodings (hex 0x7f000001, octal 0177.0.0.1,
// single decimal 2130706433, shortened 127.1) that bypass net.ParseIP.
func parseLegacyIPv4(host string) (net.IP, bool) {
	if host == "" {
		return nil, false
	}
	parts := strings.Split(host, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return nil, false
	}
	vals := make([]uint64, len(parts))
	for i, p := range parts {
		if p == "" {
			return nil, false
		}
		v, err := strconv.ParseUint(p, 0, 32)
		if err != nil {
			return nil, false
		}
		vals[i] = v
	}
	var ipUint uint32
	switch len(vals) {
	case 1:
		ipUint = uint32(vals[0])
	case 2:
		if vals[0] > 0xff || vals[1] > 0xffffff {
			return nil, false
		}
		ipUint = uint32((vals[0] << 24) | vals[1])
	case 3:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xffff {
			return nil, false
		}
		ipUint = uint32((vals[0] << 24) | (vals[1] << 16) | vals[2])
	case 4:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xff || vals[3] > 0xff {
			return nil, false
		}
		ipUint = uint32((vals[0] << 24) | (vals[1] << 16) | (vals[2] << 8) | vals[3])
	}
	return net.IPv4(byte(ipUint>>24), byte(ipUint>>16), byte(ipUint>>8), byte(ipUint)), true
}

// ValidatePublicHTTPURL checks that raw is a safe public http(s) URL, blocking userinfo,
// backslashes, control chars, single-label hosts, internal suffixes, legacy inet_aton IPs,
// and non-public IPv4/IPv6 addresses.
func ValidatePublicHTTPURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("url is empty")
	}
	if len(trimmed) > 2048 {
		return errors.New("url exceeds maximum length (2048)")
	}
	if strings.ContainsAny(trimmed, "\\ \t\r\n") {
		return errors.New("url contains disallowed backslash or whitespace")
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return errors.New("url contains control characters")
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return errors.New("invalid url")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return errors.New("only http and https URLs are allowed")
	}
	if u.User != nil {
		return errors.New("url userinfo (user:pass@) is blocked")
	}
	if strings.Contains(u.Host, "%") {
		return errors.New("percent-encoded host authority is blocked")
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" {
		return errors.New("url host is empty")
	}
	if blockedExactHosts[host] {
		return errors.New("host is blocked")
	}
	for _, suffix := range blockedHostSuffixes {
		if strings.HasSuffix(host, suffix) {
			return errors.New("internal host suffix is blocked")
		}
	}
	if ip := net.ParseIP(host); ip != nil {
		if !IsPublicIP(ip) {
			return errors.New("private or loopback IP URLs are blocked")
		}
		return nil
	}
	if legacyIP, ok := parseLegacyIPv4(host); ok {
		if !IsPublicIP(legacyIP) {
			return errors.New("legacy numeric private/loopback IP URL is blocked")
		}
		return nil
	}
	if !strings.Contains(host, ".") {
		return errors.New("single-label hosts are blocked")
	}
	return nil
}

// NewSafeHTTPClient returns an HTTP client that pins DNS resolution to verified public IPs
// (preventing DNS rebinding) and re-validates every redirect hop (max 5).
func NewSafeHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 15 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			hostClean := strings.TrimSuffix(strings.TrimSpace(host), ".")
			if ip := net.ParseIP(hostClean); ip != nil {
				if !IsPublicIP(ip) {
					return nil, fmt.Errorf("blocked non-public ip %s", ip.String())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, hostClean)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %s", hostClean)
			}
			for _, ipAddr := range ips {
				if !IsPublicIP(ipAddr.IP) {
					return nil, fmt.Errorf("blocked resolved non-public ip %s for %s", ipAddr.IP.String(), hostClean)
				}
			}
			// Pin connection to the first verified public IP.
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
		MaxIdleConns:        16,
		IdleConnTimeout:     30 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects (max 5)")
			}
			return ValidatePublicHTTPURL(req.URL.String())
		},
	}
}

var riskyDesktopHotkeys = map[string]string{
	"alt+f4":       "close_window",
	"ctrl+w":       "close_tab",
	"ctrl+q":       "quit_app",
	"cmd+w":        "close_tab",
	"cmd+q":        "quit_app",
	"shift+delete": "permanent_delete",
	"shift+del":    "permanent_delete",
	"ctrl+enter":   "submit_send",
	"cmd+enter":    "submit_send",
}

var riskyDesktopKeywords = []string{
	"confirm payment", "send money", "wire transfer",
	"uninstall", "format ", "publish", "purchase",
	"delete ", "remove ", "buy ", "pay ",
}

// ClassifyDesktopRisk flags destructive hotkeys or high-risk action keywords on desktop.* tools
// so Safe Turbo mode still pauses for human approval (opendive-inspired Yes check).
func ClassifyDesktopRisk(toolName string, args map[string]any) (string, bool) {
	if !strings.HasPrefix(toolName, "desktop.") || args == nil {
		return "", false
	}
	if toolName == "desktop.key" {
		if combo, ok := args["combo"].(string); ok {
			norm := strings.ToLower(strings.Join(strings.Fields(combo), ""))
			if risk, hit := riskyDesktopHotkeys[norm]; hit {
				return risk, true
			}
		}
		return "", false
	}
	if toolName == "desktop.type" || toolName == "desktop.click" || toolName == "desktop.launch" {
		for _, field := range []string{"text", "label", "app"} {
			if val, ok := args[field].(string); ok {
				low := strings.ToLower(strings.TrimSpace(val)) + " "
				for _, kw := range riskyDesktopKeywords {
					if strings.Contains(low, kw) {
						return strings.TrimSpace(kw), true
					}
				}
			}
		}
	}
	return "", false
}
