package keyboard

// URLValue validates the author-supplied destination before a referral redirect exists.
func (b Button) URLValue() string {
	if b.action() != "url" {
		return httpsURL(b.URL)
	}
	if b.Referral == nil {
		return address(b.URL, true)
	}
	ref := *b.Referral
	ref.RedirectURL = ""
	return ref.link(b.URL)
}

// Link keeps tracking parameters from the source URL intact.
func (r Referral) Link(raw string) string { return r.link(raw) }
