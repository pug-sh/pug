package email_test

import (
	"html"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	coreemail "github.com/pug-sh/pug/internal/core/email"
	"github.com/pug-sh/pug/internal/core/email/templates"
)

var letterOrName = regexp.MustCompile(`\{\w+\}|[A-Za-z]`)

// speakTestLanguage adds "qaa" until the test ends: English in wide letters, as in
// "Ｓａｖｅ". A word of an email that is still in plain letters isn't in Texts. Names go
// in brackets, so an empty one shows as "[]".
func speakTestLanguage(t *testing.T) {
	t.Helper()
	texts := templates.TextsFor("en")
	for _, text := range reflect.ValueOf(&texts).Elem().Fields() {
		text.SetString(letterOrName.ReplaceAllStringFunc(text.String(), func(m string) string {
			if len(m) > 1 {
				return "[" + m + "]"
			}
			return string(rune(m[0]) + 0xfee0)
		}))
	}
	texts.Language = "qaa"
	before := templates.Languages
	templates.Languages = append(slices.Clone(before), texts)
	t.Cleanup(func() { templates.Languages = before })
}

var (
	textAttr   = regexp.MustCompile(`<[^>]*\s(?:alt|title|aria-label)="([^"]*)"[^>]*>`)
	styleOrTag = regexp.MustCompile(`(?s)<style.*?</style>|<[^>]*>`)
)

// visibleText is what an HTML body says, in its images' alt texts too.
func visibleText(body string) string {
	return html.UnescapeString(styleOrTag.ReplaceAllString(textAttr.ReplaceAllString(body, " $1 "), " "))
}

func TestEmailsSayOnlyWhatTextsHolds(t *testing.T) {
	speakTestLanguage(t)
	wide, plain := regexp.MustCompile(`[Ａ-ｚ]`), regexp.MustCompile(`[A-Za-z{}]+`)
	names := strings.NewReplacer("Pug", "", "Acme", "", "Alice", "", "alice@example.com", "", "https://dashboard.example/magic-link?token=tok", "")
	for name, send := range map[string]func(*coreemail.Service) error{
		"magic link": func(svc *coreemail.Service) error {
			return svc.SendMagicLink(t.Context(), "to@example.com", "tok", "qaa", "key-1")
		},
		"invite": func(svc *coreemail.Service) error {
			return svc.SendOrgMemberInvite(t.Context(), "to@example.com", "Acme", coreemail.Inviter{Name: "Alice", Email: "alice@example.com"}, "tok", "qaa", "key-2")
		},
		"invite with no inviter name": func(svc *coreemail.Service) error {
			return svc.SendOrgMemberInvite(t.Context(), "to@example.com", "Acme", coreemail.Inviter{Email: "alice@example.com"}, "tok", "qaa", "key-3")
		},
		"invite with no inviter": func(svc *coreemail.Service) error {
			return svc.SendOrgMemberInvite(t.Context(), "to@example.com", "Acme", coreemail.Inviter{}, "tok", "qaa", "key-4")
		},
	} {
		cap := &captureProvider{}
		svc, err := coreemail.NewService(coreemail.Config{
			DashboardBaseURL: "https://dashboard.example",
			From:             "noreply@operator.com",
			LogoURL:          "https://cdn.example/logo.png",
		}, cap)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		if err := send(svc); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(cap.got.HTMLBody, `<html lang="qaa"`) {
			t.Errorf("%s: the HTML doesn't say it is in qaa", name)
		}
		for part, text := range map[string]string{
			"subject": cap.got.Subject, "HTML": visibleText(cap.got.HTMLBody), "plain text": cap.got.TextBody,
		} {
			if !wide.MatchString(text) {
				t.Errorf("%s: the %s isn't in the test language: %q", name, part, text)
			}
			if strings.Contains(text, "[]") {
				t.Errorf("%s: the %s has an empty name: %q", name, part, text)
			}
			if missed := plain.FindAllString(names.Replace(text), -1); missed != nil {
				t.Errorf("%s: the %s has words that aren't in Texts: %q", name, part, missed)
			}
		}
	}
}

func TestEveryLanguageHasEveryText(t *testing.T) {
	namesIn := func(text string) []string {
		return slices.Sorted(slices.Values(regexp.MustCompile(`\{\w+\}`).FindAllString(text, -1)))
	}
	english := reflect.ValueOf(templates.TextsFor("en"))
	for _, texts := range templates.Languages {
		if templates.TextsFor(texts.Language) != texts {
			t.Errorf("asking for %s gives another language's texts", texts.Language)
		}
		for field, text := range reflect.ValueOf(texts).Fields() {
			if strings.TrimSpace(text.String()) == "" {
				t.Errorf("%s has no %s", texts.Language, field.Name)
				continue
			}
			got, want := namesIn(text.String()), namesIn(english.FieldByIndex(field.Index).String())
			if !slices.Equal(got, want) {
				t.Errorf("%s of %s has the names %q, want %q", field.Name, texts.Language, got, want)
			}
		}
	}
}

func TestTextsForLanguage(t *testing.T) {
	speakTestLanguage(t)
	templates.Languages = append(templates.Languages, templates.Texts{Language: "qaa-BR"})
	for language, want := range map[string]string{
		"": "en", "en-US": "en", "xx-YY": "en",
		"qaa": "qaa", "qaa-PT": "qaa", "QAA_latn_pt": "qaa", "qaa-br": "qaa-BR",
	} {
		if got := templates.TextsFor(language).Language; got != want {
			t.Errorf("TextsFor(%q) is in %s, want %s", language, got, want)
		}
	}
}
