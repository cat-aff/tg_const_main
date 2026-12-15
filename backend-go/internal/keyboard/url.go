package keyboard

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

type Referral struct {
	RedirectURL string      `json:"redirectUrl"`
	Replace     bool        `json:"replace"`
	Parameters  []Parameter `json:"parameters"`
}

type Parameter struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// WebURL normalizes HTTP(S) links for Telegram and rejects embedded credentials.
func WebURL(raw string) string {
	return address(raw, false)
}

func httpsURL(raw string) string {
	link := WebURL(raw)
	if strings.HasPrefix(link, "https://") {
		return link
	}
	return ""
}

// JS URL percent-encodes non-ASCII bytes and spaces, but leaves existing
// percent escapes in the query unchanged (some networks sign that string).
func escapeComponent(raw, extra string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 32 || c >= 127 || strings.IndexByte(extra, c) >= 0 {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

var stripURLSpace = strings.NewReplacer("\t", "", "\r", "", "\n", "")

func address(raw string, allowTG bool) string {
	raw = stripURLSpace.Replace(strings.TrimSpace(raw))
	base, fragment, hash := strings.Cut(raw, "#")
	base, query, search := strings.Cut(base, "?")
	scheme, rest, found := strings.Cut(base, "://")
	scheme = strings.ToLower(scheme)
	if !found || scheme != "https" && scheme != "http" && !(scheme == "tg" && allowTG) {
		return ""
	}
	if scheme != "tg" {
		rest = strings.ReplaceAll(rest, "\\", "/")
	}
	authority, path, slash := strings.Cut(rest, "/")
	u, err := url.Parse(scheme + "://" + authority)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return ""
	}
	host := u.Hostname()
	if strings.Contains(host, ":") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return ""
		}
		host = "[" + ip.String() + "]"
	} else if scheme != "tg" {
		host, err = idna.Lookup.ToASCII(host)
		if err != nil || host == "" {
			return ""
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return ""
		}
		if !(n == 443 && scheme == "https" || n == 80 && scheme == "http") {
			host += ":" + strconv.FormatUint(n, 10)
		}
	}
	href := scheme + "://" + host
	if slash || scheme != "tg" {
		href += "/" + escapeComponent(cleanPath(path), "\"<>?#`{}^")
	}
	if search {
		extra := "\"<>#"
		if scheme != "tg" {
			extra += "'"
		}
		href += "?" + escapeComponent(query, extra)
	}
	if hash {
		href += "#" + escapeComponent(fragment, "\"<>`")
	}
	return href
}

// Collapse only dot segments. Empty segments and escaped slashes are data.
func cleanPath(path string) string {
	parts := strings.Split(path, "/")
	out := parts[:0]
	for i, part := range parts {
		switch strings.ToLower(part) {
		case ".", "%2e":
		case "..", "%2e.", ".%2e", "%2e%2e":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		default:
			out = append(out, part)
			continue
		}
		if i == len(parts)-1 {
			out = append(out, "")
		}
	}
	return strings.Join(out, "/")
}

func control(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 32 || r == 127 }) >= 0
}

// URLSearchParams writes application/x-www-form-urlencoded, whose escaping
// of '*' and '~' differs from Go's url.QueryEscape.
func form(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(url.QueryEscape(s), "%2A", "*"), "~", "%7E")
}

func (r Referral) link(raw string) string {
	if r.RedirectURL != "" {
		return r.RedirectURL
	}
	if len(utf16.Encode([]rune(raw))) > 4096 || control(raw) || len(r.Parameters) > 20 {
		return ""
	}
	base := WebURL(raw)
	if base == "" {
		return ""
	}
	head, fragment, hash := strings.Cut(base, "#")
	root, query, _ := strings.Cut(head, "?")
	var pairs []string
	if query != "" {
		pairs = strings.Split(query, "&")
	}
	seen := map[string]bool{}
	for _, p := range r.Parameters {
		key := strings.TrimSpace(p.Key)
		if key == "" && p.Value == "" {
			continue
		}
		if key == "" || seen[key] || strings.ContainsAny(key, "&=#") || strings.IndexFunc(key, unicode.IsSpace) >= 0 || control(key) || utf8.RuneCountInString(key) > 64 ||
			len(utf16.Encode([]rune(p.Value))) > 512 || control(p.Value) {
			return ""
		}
		seen[key] = true
		found := false
		filtered := pairs[:0]
		for _, pair := range pairs {
			encoded, _, _ := strings.Cut(pair, "=")
			name, err := url.QueryUnescape(encoded)
			if err == nil && name == key {
				found = true
				if r.Replace {
					continue
				}
			}
			filtered = append(filtered, pair)
		}
		pairs = filtered
		if !found || r.Replace {
			pairs = append(pairs, form(key)+"="+form(p.Value))
		}
	}
	if len(seen) > 0 {
		base = root + "?" + strings.Join(pairs, "&")
		if hash {
			base += "#" + fragment
		}
	}
	if len(utf16.Encode([]rune(base))) > 8192 {
		return ""
	}
	return base
}
