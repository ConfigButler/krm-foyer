package sessionstore

import (
	"strings"
	"testing"
)

func TestDeviceOf(t *testing.T) {
	for _, c := range []struct{ userAgent, want string }{
		{"Mozilla/5.0 (X11; Linux x86_64; rv:146.0) Gecko/20100101 Firefox/146.0", "Firefox on Linux"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/144.0.0.0 Safari/537.36", "Chrome on Windows"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/144.0.0.0 Safari/537.36 Edg/144.0.0.0", "Edge on Windows"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/19.0 Safari/605.1.15", "Safari on macOS"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/144.0.0.0 Safari/537.36 OPR/128.0.0.0", "Opera on macOS"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 19_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/19.0 Mobile/15E148 Safari/604.1", "Safari on iPhone"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 19_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/144.0.0.0 Mobile/15E148 Safari/604.1", "Chrome on iPhone"},
		{"Mozilla/5.0 (iPad; CPU OS 19_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) FxiOS/146.0 Mobile/15E148 Safari/605.1.15", "Firefox on iPad"},
		{"Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/144.0.0.0 Mobile Safari/537.36", "Chrome on Android"},
		{"Mozilla/5.0 (Linux; Android 16; SM-S938B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/29.0 Chrome/136.0.0.0 Mobile Safari/537.36", "Samsung Internet on Android"},
		{"Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/144.0.0.0 Safari/537.36", "Chrome on ChromeOS"},
		{"Firefox/146.0", "Firefox"},
		{"something (X11; Linux x86_64)", "Unknown browser on Linux"},
		{"curl/8.17.0", "Unknown browser"},
		{"", "Unknown browser"},
		{strings.Repeat("x", maxUserAgent) + " Firefox/146.0 Linux", "Unknown browser"},
	} {
		if got := DeviceOf(c.userAgent); got != c.want {
			t.Errorf("DeviceOf(%.80q) = %q, want %q", c.userAgent, got, c.want)
		}
	}
}

// Nothing of the header itself gets into the label: it is shown on a page and stored.
func TestDeviceOfRepeatsNothing(t *testing.T) {
	const planted = "<script>alert(1)</script> jane@example.com"
	for _, userAgent := range []string{planted, planted + " Firefox/" + planted, "Mozilla/5.0 (Windows; " + planted + ") Chrome/" + planted} {
		for _, part := range []string{"<", "alert", "jane", "@", "example"} {
			if got := DeviceOf(userAgent); strings.Contains(got, part) {
				t.Errorf("DeviceOf(%q) = %q, which repeats %q", userAgent, got, part)
			}
		}
	}
}
