package sessionstore

import "strings"

// maxUserAgent is how much of a User-Agent header DeviceOf reads.
const maxUserAgent = 512

// unknownDevice is the label for a User-Agent that names no browser and no system we know.
const unknownDevice = "Unknown browser"

// The first match wins. Most browsers also name the ones they want to pass for, so those
// that do so come before those that are named.
var (
	browsers = []struct{ token, name string }{
		{"Edg/", "Edge"}, {"EdgA/", "Edge"}, {"EdgiOS/", "Edge"},
		{"OPR/", "Opera"}, {"SamsungBrowser/", "Samsung Internet"},
		{"Firefox/", "Firefox"}, {"FxiOS/", "Firefox"},
		{"Chrome/", "Chrome"}, {"CriOS/", "Chrome"},
		{"Safari/", "Safari"},
	}
	systems = []struct{ token, name string }{
		{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"},
		{"Windows", "Windows"}, {"CrOS", "ChromeOS"}, {"Macintosh", "macOS"}, {"Linux", "Linux"},
	}
)

// DeviceOf names the browser and the system in a User-Agent header, such as "Firefox on
// Linux", so that people recognise their own session in a list. It only ever returns words
// from the lists above: the header is whatever a client likes to send.
func DeviceOf(userAgent string) string {
	if len(userAgent) > maxUserAgent {
		userAgent = userAgent[:maxUserAgent]
	}
	browser, system := "", ""
	for _, b := range browsers {
		if strings.Contains(userAgent, b.token) {
			browser = b.name
			break
		}
	}
	for _, s := range systems {
		if strings.Contains(userAgent, s.token) {
			system = s.name
			break
		}
	}
	switch {
	case browser == "" && system == "":
		return unknownDevice
	case browser == "":
		return unknownDevice + " on " + system
	case system == "":
		return browser
	}
	return browser + " on " + system
}
