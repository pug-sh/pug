package ses

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/smithy-go"
	emailspec "github.com/pug-sh/pug/internal/core/email/spec"
)

type Config struct {
	Region string `env:"PUG_SES_REGION"`
}

type emailSender interface {
	SendEmail(context.Context, *sesv2.SendEmailInput, ...func(*sesv2.Options)) (*sesv2.SendEmailOutput, error)
}

type Provider struct {
	client emailSender
}

func New(ctx context.Context, cfg Config) (*Provider, error) {
	if cfg.Region == "" {
		return nil, errors.New("ses: region is required (set PUG_SES_REGION)")
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Region))
	if err != nil {
		return nil, fmt.Errorf("ses: load AWS config: %w", err)
	}

	// One attempt, not the SDK's three. Whoever sends an email tries it again, and
	// SES can't tell a repeat: every attempt whose answer is lost is one more copy.
	// Set on this client alone, so that fetching AWS credentials keeps its retries.
	return &Provider{client: sesv2.NewFromConfig(awsCfg, func(o *sesv2.Options) { o.RetryMaxAttempts = 1 })}, nil
}

// sanitizeHeader strips line breaks from a header's value, where one could start
// another header. It is a second pass: the service has already stripped them from
// the names people choose.
func sanitizeHeader(v string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(v)
}

// utf8Content marks text as UTF-8. SES takes it for 7-bit ASCII otherwise, and
// an org's or a project's name can have an accent.
func utf8Content(text string) *types.Content {
	return &types.Content{Data: &text, Charset: new("UTF-8")}
}

func (p *Provider) Send(ctx context.Context, msg emailspec.Message) error {
	from := sanitizeHeader(msg.From)
	replyTo := sanitizeHeader(msg.ReplyTo)
	input := &sesv2.SendEmailInput{
		FromEmailAddress: &from,
		Destination: &types.Destination{
			ToAddresses: []string{sanitizeHeader(msg.To)},
		},
		Content: &types.EmailContent{
			Simple: &types.Message{
				Subject: utf8Content(sanitizeHeader(msg.Subject)),
				Body: &types.Body{
					Html: utf8Content(msg.HTMLBody),
					Text: utf8Content(msg.TextBody),
				},
			},
		},
	}
	if replyTo != "" {
		input.ReplyToAddresses = []string{replyTo}
	}
	headers := msg.UnsubscribeHeaders()
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		value := headers[name]
		input.Content.Simple.Headers = append(input.Content.Simple.Headers,
			types.MessageHeader{Name: &name, Value: &value})
	}

	sent, err := p.client.SendEmail(ctx, input)
	if err != nil {
		wrappedErr := fmt.Errorf("ses send email: %w", err)
		if isPermanentSendError(err) {
			return emailspec.NewPermanentError(wrappedErr)
		}
		return wrappedErr
	}
	if sent == nil || sent.MessageId == nil || *sent.MessageId == "" {
		return emailspec.NewPermanentError(errors.New("ses send email: empty response"))
	}
	return nil
}

func isPermanentSendError(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}

	switch apiErr.ErrorCode() {
	case "BadRequestException", "MailFromDomainNotVerifiedException", "MessageRejected", "NotFoundException":
		return true
	default:
		return false
	}
}
