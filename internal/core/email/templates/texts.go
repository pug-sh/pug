package templates

import (
	"reflect"
	"strings"

	"github.com/pug-sh/pug/internal/attribution"
)

// Texts is every word of the sign-in and invite emails in one language. {product},
// {org} and {inviter} stand for names, {sender} for the inviter's name and address.
type Texts struct {
	Language string // Its tag, as attribution.NormalizeLocale writes it.

	Tagline  string
	LinkHint string

	SignInSubject     string
	SignInPreview     string
	SignInHeading     string
	SignInBody        string
	SignInButton      string
	SignInFooter      string
	SignInPlainBody   string
	SignInPlainFooter string

	InviteSubject     string
	InvitePreview     string
	InviteHeading     string
	InviteBody        string
	InviteButton      string
	InviteFooter      string
	InvitePlainBody   string
	InvitePlainLink   string
	InvitePlainFooter string

	// In place of InviteSubject when the inviter has no name.
	UnnamedInviteSubject string
	// In place of the others when there is no address to show either.
	UnnamedInvitePreview   string
	UnnamedInviteBody      string
	UnnamedInvitePlainBody string
}

// Languages is what the two emails can be written in.
var Languages = []Texts{english}

// closest finds the language for a browser's tag as browsers do: "ru-RU" gets "ru"
// when only that is there. With no match it is English.
func closest(language string) Texts {
	tag, more := attribution.NormalizeLocale(language), true
	for more {
		for _, texts := range Languages {
			if texts.Language == tag {
				return texts
			}
		}
		tag, _, more = strings.CutLast(tag, "-")
	}
	return english
}

// TextsFor returns the texts for a browser's language tag with names put in, each
// after its placeholder: "{org}", "Acme".
func TextsFor(language string, names ...string) Texts {
	texts := closest(language)
	replacer := strings.NewReplacer(names...)
	for _, text := range reflect.ValueOf(&texts).Elem().Fields() {
		text.SetString(replacer.Replace(text.String()))
	}
	return texts
}
