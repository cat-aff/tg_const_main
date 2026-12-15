package telegram

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"brandbot/internal/keyboard"
)

type FormatRequest struct {
	Text      string `json:"text"`
	Formatted bool   `json:"formatted"`
	Legacy    bool   `json:"legacy"`
}

type FormatResult struct {
	HTML string `json:"html"`
}

func Format(input FormatRequest) FormatResult {
	var html strings.Builder
	pattern := links
	switch {
	case input.Legacy:
		pattern = legacyLinks
	case input.Formatted:
		pattern = styled
	}
	render(&html, input.Text, pattern, nil)
	return FormatResult{HTML: html.String()}
}

// Keep link precedence, whitespace and marker nesting in sync with message-format.js.
const linkPattern = `\[([^[\]\n]+)\]\(([^\s\v\p{Z}\x{FEFF})]+)\)`

var (
	links       = regexp.MustCompile(linkPattern)
	styled      = regexp.MustCompile(linkPattern + `|(?s)\*\*(.+?)\*\*|\+\+(.+?)\+\+|~~(.+?)~~` + "|`([^`]+)`|_([^_]+)_")
	legacyLinks = regexp.MustCompile(`\[([^\]]*)\]\(([^)]+)\)`)
	scheme      = regexp.MustCompile("(?i)^[a-z][a-z0-9+.-]*:")
	escape      = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
)

func EscapeHTML(value string) string { return escape.Replace(value) }

func link(raw, label, href string, legacy bool) string {
	if legacy {
		href = strings.TrimSpace(href)
		if !scheme.MatchString(href) {
			href = "https://" + href
		}
	}
	href = keyboard.WebURL(href)
	if href == "" {
		return EscapeHTML(raw)
	}
	href = strings.ReplaceAll(EscapeHTML(href), `"`, "&quot;")
	return `<a href="` + href + `">` + EscapeHTML(label) + "</a>"
}

// Studio wraps individual text and link runs. Telegram code entities cannot
// share their contents with any other entity, even inside styled text.
func render(html *strings.Builder, text string, pattern *regexp.Regexp, tags []string) {
	write := func(body string) {
		if body == "" {
			return
		}
		for _, tag := range tags {
			html.WriteString("<" + tag + ">")
		}
		html.WriteString(body)
		for i := len(tags) - 1; i >= 0; i-- {
			html.WriteString("</" + tags[i] + ">")
		}
	}
	for len(text) > 0 {
		m := pattern.FindStringSubmatch(text)
		if m == nil {
			write(EscapeHTML(text))
			return
		}
		before, after, _ := strings.Cut(text, m[0])
		write(EscapeHTML(before))
		text = after
		if m[2] != "" {
			write(link(m[0], m[1], m[2], pattern == legacyLinks))
			continue
		}
		for i, tag := range []string{"b", "u", "s", "code", "i"} {
			body := m[i+3]
			if body == "" {
				continue
			}
			if tag == "code" {
				html.WriteString("<code>" + EscapeHTML(body) + "</code>")
			} else if slices.Contains(tags, tag) {
				render(html, body, styled, tags)
			} else {
				render(html, body, styled, append(tags, tag))
			}
			break
		}
	}
}

func UTF16Length(value string) int {
	n := 0
	for _, r := range value {
		n += utf16.RuneLen(r)
	}
	return n
}

var htmlToken = regexp.MustCompile(`^(?:<(/?)(a|b|i|u|s|code)(?: href="[^"]*")?>|&(?:amp|lt|gt|quot);)`)

// SplitHTML counts visible UTF-16 units as Telegram does. Reopen the same
// links and styles on the next message and keep each entity and rune intact.
func SplitHTML(html string) []string {
	const limit = 4096
	if UTF16Length(html) <= limit {
		return []string{html}
	}
	var chunks []string
	type tag struct{ name, token string }
	var open []tag
	var part strings.Builder
	length := 0
	for len(html) > 0 {
		r, n := utf8.DecodeRuneInString(html)
		if r == '<' || r == '&' {
			if match := htmlToken.FindStringSubmatch(html); match != nil {
				n = len(match[0])
				if match[2] != "" {
					part.WriteString(match[0])
					if match[1] == "" {
						open = append(open, tag{match[2], match[0]})
					} else if len(open) > 0 {
						open = open[:len(open)-1]
					}
					html = html[n:]
					continue
				}
			}
		}
		units := utf16.RuneLen(r)
		if length+units > limit {
			for i := len(open) - 1; i >= 0; i-- {
				part.WriteString("</" + open[i].name + ">")
			}
			chunks = append(chunks, part.String())
			part.Reset()
			for _, t := range open {
				part.WriteString(t.token)
			}
			length = 0
		}
		part.WriteString(html[:n])
		length += units
		html = html[n:]
	}
	return append(chunks, part.String())
}
