package keyboard

import (
	"strings"
	"testing"
)

func TestURL(t *testing.T) {
	for input, want := range map[string]string{
		"https://[::FF00:0:1]/":                       "https://[::ff00:0:1]/",
		"https://[::FF00:0:ZZ]/":                      "",
		"http://test.com/a\\b?x=\\":                   "http://test.com/a/b?x=\\",
		"https://www.exa\nmple.com/hi^world":          "https://www.example.com/hi%5Eworld",
		"https://EXAMPLE.test:443":                    "https://example.test/",
		"http://Foo.com:80/ігр и/?x=аб в&y=a%2Fb#реф": "http://foo.com/%D1%96%D0%B3%D1%80%20%D0%B8/?x=%D0%B0%D0%B1%20%D0%B2&y=a%2Fb#%D1%80%D0%B5%D1%84",
		"tg://user?id=42":                             "tg://user?id=42",
		"https://приклад.укр/1?x=а":                   "https://xn--80aikifvh.xn--j1amh/1?x=%D0%B0",
		"https://foo.test/a//b/%2e%2E/./c/..":         "https://foo.test/a//",
		"https://[::1]:8080/a":                        "https://[::1]:8080/a",
		"https://example.test:70000":                  "",
		"https://user:pass@example.test":              "",
		"https:///path":                               "",
		"javascript:alert(1)":                         "",
	} {
		if got := address(input, true); got != want {
			t.Errorf("address(%q) = %q, want %q", input, got, want)
		}
	}
	for _, raw := range []string{"http://test.com", "tg://user?id=42", "https://a@b.test"} {
		if got := httpsURL(raw); got != "" {
			t.Errorf("httpsURL(%q) = %q", raw, got)
		}
	}
}

func TestReferralButtons(t *testing.T) {
	compareJSON(t, `{
   "block":{"id":"a","buttons":[
   {"label":"Override","action":"url","url":"https://example.test/p?src=a&raw=%2f+x&src=b&raw=other#ref",
     "referral":{"replace":true,"parameters":[{"key":" src ","value":"*~ /🔔"}]}},
   {"label":"Keep","action":"url","url":"https://example.test/p?%73rc=a&src=b#ref",
     "referral":{"parameters":[{"key":"src","value":"override"},{"key":"x","value":"&="},{"key":"","value":""}]}},
   {"label":"Tracked","action":"url","url":"https://example.test",
     "referral":{"redirectUrl":"https://tracked.test/go","parameters":[{"key":"x","value":"1"}]}}
   ]}
 }`, `{
   "keyboard":[],"replyOptions":{},
   "inlineKeyboard":[
     [{"text":"Override","url":"https://example.test/p?raw=%2f+x&raw=other&src=*%7E+%2F%F0%9F%94%94#ref"},
      {"text":"Keep","url":"https://example.test/p?%73rc=a&src=b&x=%26%3D#ref"}],
     [{"text":"Tracked","url":"https://tracked.test/go"}]
   ]
 }`)
}

func TestInvalidReferral(t *testing.T) {
	for _, parameters := range [][]Parameter{
		{{Key: "a", Value: "x"}, {Key: " a ", Value: "y"}},
		{{Key: "a=b"}}, {{Key: "a b"}}, {{Value: "x"}},
		{{Key: "x", Value: strings.Repeat("😀", 257)}},
		{{Key: "x", Value: "a\nb"}},
		make([]Parameter, 21),
	} {
		if got := (Referral{Parameters: parameters}).link("https://example.test"); got != "" {
			t.Errorf("accepted invalid referral %s", got)
		}
	}
	for _, raw := range []string{"tg://user?id=42", "https://example.test/a\nb", "https://example.test/" + strings.Repeat("a", 4096), "https://example.test/" + strings.Repeat("界", 1000)} {
		if got := (Referral{}).link(raw); got != "" {
			t.Errorf("accepted invalid referral of length %d", len(got))
		}
	}
}
