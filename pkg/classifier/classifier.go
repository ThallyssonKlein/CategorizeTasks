// Package classifier asks Claude Haiku to pick, for a task, one option for each
// of the fields to fill.
package classifier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const model = "claude-haiku-5-5"

const (
	// The Anthropic API rate limits (requests/tokens per minute) depend on the
	// account's usage tier. Traffic here is one request per webhook event, so
	// the SDK's built-in retry (which honors Retry-After on 429/5xx) is the
	// throttle; revisit with a rate.Limiter if classification becomes parallel.
	requestTimeout = 20 * time.Second
	maxRetries     = 2
	// maxTokens caps thinking plus the JSON answer. Only the tokens used are
	// billed; hitting the cap turns the whole answer into ErrBadAnswer.
	maxTokens = 4096
)

// ErrBadAnswer wraps responses that cannot be turned into one option per field
// (refusal, truncation, invalid JSON). Retrying the same input rarely helps.
var ErrBadAnswer = errors.New("classifier: unusable answer")

const systemPrompt = `You fill in properties of items in a task list. Given a task's title and description, choose for each field the single option from that field's list that best fits the task.

Base each choice on what the work actually is, not on incidental words, and judge every field on its own. When the task is vague, pick the closest fit; a field's list is the only set of valid answers for it. When a field declares an if_none_fits option, choose that one if no other option fits.`

// Usage is the token consumption of one Classify call.
type Usage struct {
	Model            string
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	// Estimated is true when the numbers come from Estimate, not a real call.
	Estimated bool
}

// Option is one value the model may choose for a field.
type Option struct {
	Name        string
	Description string
}

// Field is one property to fill.
type Field struct {
	Name    string
	Options []Option
	// Fallback is the option to choose when none of the others fit. Empty
	// means the model always picks the closest one.
	Fallback string
}

type Classifier struct {
	client anthropic.Client
}

// New builds a classifier. The API key is read from ANTHROPIC_API_KEY.
func New(opts ...option.RequestOption) *Classifier {
	opts = append([]option.RequestOption{
		option.WithRequestTimeout(requestTimeout),
		option.WithMaxRetries(maxRetries),
	}, opts...)
	return &Classifier{client: anthropic.NewClient(opts...)}
}

// key is the schema property of the i-th field. Property names are not used as
// keys so that any name (spaces, accents) works.
func key(i int) string { return fmt.Sprintf("field_%d", i+1) }

// build returns the user prompt and the output schema.
func build(title, description string, fields []Field) (prompt string, schema map[string]any) {
	var list strings.Builder
	properties := make(map[string]any, len(fields))
	required := make([]string, len(fields))
	for i, f := range fields {
		fmt.Fprintf(&list, "<field key=%q name=%q", key(i), f.Name)
		if f.Fallback != "" {
			fmt.Fprintf(&list, " if_none_fits=%q", f.Fallback)
		}
		list.WriteString(">\n")
		names := make([]string, len(f.Options))
		for j, o := range f.Options {
			names[j] = o.Name
			list.WriteString("- " + o.Name)
			if o.Description != "" {
				list.WriteString(": " + o.Description)
			}
			list.WriteString("\n")
		}
		list.WriteString("</field>\n")
		properties[key(i)] = map[string]any{"type": "string", "enum": names}
		required[i] = key(i)
	}
	if description == "" {
		description = "(no description)"
	}

	prompt = fmt.Sprintf("<fields>\n%s</fields>\n\n<task>\n<title>%s</title>\n<description>%s</description>\n</task>",
		list.String(), title, description)
	schema = map[string]any{
		"type":                 "object",
		"properties":           properties,
		"required":             required,
		"additionalProperties": false,
	}
	return prompt, schema
}

// InputHash identifies everything Classify would send for a task: the model,
// the instructions, the fields with their options, the title and the
// description. Equal hashes mean the model would be asked the same question.
func InputHash(title, description string, fields []Field) string {
	prompt, _ := build(title, description, fields)
	sum := sha256.Sum256([]byte(model + "\x00" + systemPrompt + "\x00" + prompt))
	return hex.EncodeToString(sum[:])
}

func check(fields []Field) error {
	if len(fields) == 0 {
		return errors.New("classifier: no fields to fill")
	}
	for _, f := range fields {
		if len(f.Options) == 0 {
			return fmt.Errorf("classifier: field %q has no options", f.Name)
		}
	}
	return nil
}

// Estimate returns the token usage a Classify call would have, without running
// the model. Input tokens come from the free count_tokens endpoint and are
// exact. Output tokens cannot be known without running the model, so they are
// estimated from the size of the JSON answer (~3 characters per token, using
// each field's longest option name). Thinking tokens are not included.
func (c *Classifier) Estimate(ctx context.Context, title, description string, fields []Field) (Usage, error) {
	if err := check(fields); err != nil {
		return Usage{}, err
	}
	prompt, schema := build(title, description, fields)

	resp, err := c.client.Messages.CountTokens(ctx, anthropic.MessageCountTokensParams{
		Model: model,
		System: anthropic.MessageCountTokensParamsSystemUnion{
			OfTextBlockArray: []anthropic.TextBlockParam{{Text: systemPrompt}},
		},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(prompt)),
		},
		OutputConfig: anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffortLow,
			Format: anthropic.JSONOutputFormatParam{Schema: schema},
		},
	})
	if err != nil {
		return Usage{}, fmt.Errorf("classifier: count tokens: %w", err)
	}

	answer := len(`{}`)
	for i, f := range fields {
		longest := 0
		for _, o := range f.Options {
			longest = max(longest, len(o.Name))
		}
		answer += len(`"":"",`) + len(key(i)) + longest
	}
	u := Usage{Model: model, InputTokens: resp.InputTokens, OutputTokens: int64((answer + 2) / 3), Estimated: true}
	log.Printf("usage (estimated, model not run): input_tokens=%d output_tokens~%d", u.InputTokens, u.OutputTokens)
	return u, nil
}

// Classify returns, for each field and in the same order, the name of the
// option that best fits the task. One request covers every field. The answers
// are constrained by JSON schema enums, so each is one of its field's options.
func (c *Classifier) Classify(ctx context.Context, title, description string, fields []Field) ([]string, Usage, error) {
	if err := check(fields); err != nil {
		return nil, Usage{}, err
	}
	prompt, schema := build(title, description, fields)

	resp, err := c.client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     model,
		MaxTokens: maxTokens,
		System:    []anthropic.TextBlockParam{{Text: systemPrompt}},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(prompt)),
		},
		OutputConfig: anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffortLow,
			Format: anthropic.JSONOutputFormatParam{Schema: schema},
		},
	})
	if err != nil {
		return nil, Usage{}, fmt.Errorf("classifier: %w", err)
	}

	// One greppable line per call, so usage can be summed from the logs.
	log.Printf("usage: input_tokens=%d output_tokens=%d cache_read=%d cache_write=%d",
		resp.Usage.InputTokens, resp.Usage.OutputTokens,
		resp.Usage.CacheReadInputTokens, resp.Usage.CacheCreationInputTokens)

	u := Usage{
		Model:            model,
		InputTokens:      int64(resp.Usage.InputTokens),
		OutputTokens:     int64(resp.Usage.OutputTokens),
		CacheReadTokens:  int64(resp.Usage.CacheReadInputTokens),
		CacheWriteTokens: int64(resp.Usage.CacheCreationInputTokens),
	}

	switch resp.StopReason {
	case anthropic.StopReasonRefusal:
		return nil, u, fmt.Errorf("%w: model refused (%s)", ErrBadAnswer, resp.StopDetails.Category)
	case anthropic.StopReasonMaxTokens:
		return nil, u, fmt.Errorf("%w: hit max_tokens before answering", ErrBadAnswer)
	}

	var text strings.Builder
	for _, block := range resp.Content {
		if b, ok := block.AsAny().(anthropic.TextBlock); ok {
			text.WriteString(b.Text)
		}
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(text.String()), &out); err != nil {
		return nil, u, fmt.Errorf("%w: parse %q: %v", ErrBadAnswer, text.String(), err)
	}
	answers := make([]string, len(fields))
	for i, f := range fields {
		// Claude may change the capitalization of an enum value, so match
		// ignoring case and return the option's own spelling.
		j := slices.IndexFunc(f.Options, func(o Option) bool { return strings.EqualFold(o.Name, out[key(i)]) })
		if j < 0 {
			return nil, u, fmt.Errorf("%w: unknown option %q for %q", ErrBadAnswer, out[key(i)], f.Name)
		}
		answers[i] = f.Options[j].Name
	}
	return answers, u, nil
}
