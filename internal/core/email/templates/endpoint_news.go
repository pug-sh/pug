package templates

import "time"

// EndpointNews is what the email about a proxy on a project's own site says, in words that email.NewEndpointNews chose.
type EndpointNews struct {
	Address     string   // the proxy's host and path
	Happened    string   // what became of it, as the headline's end
	Paragraphs  []string // the first is also the preview
	Button      string
	SettingsURL string
	Footer      string
}

// Headline is the email's subject and what both bodies open with.
func (n EndpointNews) Headline() string { return n.Address + " " + n.Happened }

// At is a time to the minute. It names the zone, since nothing else in an email does.
func At(t time.Time) string { return t.Format("Mon, Jan 2, 3:04 PM ") + zoneName(t) }
