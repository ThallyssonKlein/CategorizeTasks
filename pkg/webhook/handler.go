// Package webhook receives Notion webhook events and fills select properties
// with options chosen by Claude from the page's title and description.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"golang.org/x/sync/errgroup"

	"github.com/thallyssonklein/categorize-tasks/pkg/classifier"
	"github.com/thallyssonklein/categorize-tasks/pkg/notion"
	"github.com/thallyssonklein/categorize-tasks/pkg/state"
)

// Notion is the subset of the Notion API the handler uses.
type Notion interface {
	GetPage(ctx context.Context, pageID string) (*notion.Page, error)
	GetDataSource(ctx context.Context, dataSourceID string) (*notion.DataSource, error)
	SetOptions(ctx context.Context, pageID string, choices []notion.Choice) error
}

// Classifier picks one option per field for a task.
type Classifier interface {
	Classify(ctx context.Context, title, description string, fields []classifier.Field) ([]string, classifier.Usage, error)
	Estimate(ctx context.Context, title, description string, fields []classifier.Field) (classifier.Usage, error)
}

type Config struct {
	// Secret is the verification_token Notion sent when the subscription was
	// created. It signs every event. While empty, every event is rejected and
	// only the verification request is accepted, so the token can be read
	// from the logs.
	Secret string
	// DatabaseID, if set, limits processing to pages of that database.
	DatabaseID string
	// DescriptionProperty and CategoryProperties are property names in the
	// database. The title property is found by type. CategoryProperties are
	// the select or multi_select properties to fill.
	DescriptionProperty string
	CategoryProperties  []string
	// FallbackCategory is the option used when the model cannot pick one
	// (nothing fits, refusal, truncation, invalid answer). It only applies to
	// the properties that have that option. Empty disables the fallback.
	FallbackCategory string
	// DryRun never runs the model nor writes to Notion: it only counts the
	// tokens a classification would use (free count_tokens call) and logs them.
	DryRun bool
	// Paused acknowledges every event without processing it.
	Paused bool
}

// ConfigFromEnv reads the configuration from environment variables. No
// property or option name has a built-in default.
func ConfigFromEnv() Config {
	return Config{
		Secret:              os.Getenv("NOTION_WEBHOOK_SECRET"),
		DatabaseID:          os.Getenv("NOTION_DATABASE_ID"),
		DescriptionProperty: os.Getenv("NOTION_DESCRIPTION_PROPERTY"),
		CategoryProperties:  splitList(os.Getenv("NOTION_CATEGORY_PROPERTY")),
		FallbackCategory:    os.Getenv("NOTION_FALLBACK_CATEGORY"),
		DryRun:              os.Getenv("DRY_RUN") == "true",
		Paused:              os.Getenv("WEBHOOK_PAUSED") == "true",
	}
}

// splitList splits a comma-separated value, ignoring blanks and repeats.
func splitList(value string) []string {
	var items []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" && !slices.Contains(items, item) {
			items = append(items, item)
		}
	}
	return items
}

type Handler struct {
	cfg        Config
	notion     Notion
	classifier Classifier
	state      state.Store
}

// WithState makes the handler remember the last classification of each page
// and skip pages whose input did not change since then. Failures to save or
// read are logged and never fail the event.
func (h *Handler) WithState(s state.Store) *Handler {
	h.state = s
	return h
}

func NewHandler(cfg Config, n Notion, c Classifier) *Handler {
	return &Handler{cfg: cfg, notion: n, classifier: c}
}

// Event is the part of a Notion webhook payload the handler reads.
type Event struct {
	ID                string `json:"id"`
	Type              string `json:"type"`
	VerificationToken string `json:"verification_token"`
	Entity            struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	} `json:"entity"`
	Data struct {
		UpdatedProperties []string `json:"updated_properties"`
	} `json:"data"`
}

// errSkip marks events that are valid but need no work.
type errSkip struct{ reason string }

func (e errSkip) Error() string { return e.reason }

func skip(format string, args ...any) error { return errSkip{fmt.Sprintf(format, args...)} }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}

	var ev Event
	if err := json.Unmarshal(body, &ev); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	// The one-time verification request is unsigned. Log the token so it
	// can be pasted into Notion and saved as NOTION_WEBHOOK_SECRET. Only
	// while there is no secret: afterwards it must be signed like any other
	// request, so strangers cannot write a fake token to the logs.
	if h.cfg.Secret == "" && ev.VerificationToken != "" {
		log.Printf("notion verification_token: %s", ev.VerificationToken)
		w.WriteHeader(http.StatusOK)
		return
	}

	// Fail closed: without a secret nothing can be authenticated.
	if h.cfg.Secret == "" {
		log.Printf("rejected unsigned request: NOTION_WEBHOOK_SECRET is not set")
		http.Error(w, "webhook secret not configured", http.StatusUnauthorized)
		return
	}
	if !validSignature(body, r.Header.Get("X-Notion-Signature"), h.cfg.Secret) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	if h.cfg.Paused {
		// Acknowledge so Notion does not queue retries; the event is dropped.
		log.Printf("event %s (%s): skipped: WEBHOOK_PAUSED is set", ev.ID, ev.Type)
		w.WriteHeader(http.StatusOK)
		return
	}

	err = h.process(r.Context(), ev)
	var s errSkip
	switch {
	case err == nil:
		w.WriteHeader(http.StatusOK)
	case errors.As(err, &s):
		log.Printf("event %s (%s): skipped: %s", ev.ID, ev.Type, s.reason)
		w.WriteHeader(http.StatusOK)
	case retryable(err):
		// A non-2xx answer makes Notion retry the delivery later.
		log.Printf("event %s (%s): retryable error: %v", ev.ID, ev.Type, err)
		http.Error(w, "temporary failure", http.StatusServiceUnavailable)
	default:
		// Retrying will not fix it (bad config, missing property...), so
		// acknowledge to stop Notion from redelivering.
		log.Printf("event %s (%s): error: %v", ev.ID, ev.Type, err)
		w.WriteHeader(http.StatusOK)
	}
}

func (h *Handler) process(ctx context.Context, ev Event) error {
	switch ev.Type {
	case "page.created", "page.properties_updated":
	default:
		return skip("event type not handled")
	}
	if ev.Entity.Type != "page" || ev.Entity.ID == "" {
		return skip("entity is not a page")
	}

	page, err := h.notion.GetPage(ctx, ev.Entity.ID)
	if err != nil {
		return fmt.Errorf("get page: %w", err)
	}
	if page.InTrash {
		return skip("page is in trash")
	}
	if page.Parent.DataSourceID == "" {
		return skip("page is not in a database")
	}
	if h.cfg.DatabaseID != "" && notion.NormalizeID(page.Parent.DatabaseID) != notion.NormalizeID(h.cfg.DatabaseID) {
		return skip("page belongs to another database")
	}

	_, titleProp, ok := page.TitleProperty()
	if !ok {
		return permanent("page has no title property")
	}
	descProp, hasDesc := page.Properties[h.cfg.DescriptionProperty]
	if len(h.cfg.CategoryProperties) == 0 {
		return permanent("NOTION_CATEGORY_PROPERTY is not set")
	}

	// Only react to edits of the title or description. This also stops the
	// loop: our own write fires another properties_updated event, which
	// lists only the properties we filled.
	if ev.Type == "page.properties_updated" {
		watched := []string{titleProp.ID}
		if hasDesc {
			watched = append(watched, descProp.ID)
		}
		if !touches(ev.Data.UpdatedProperties, watched) {
			return skip("title and description unchanged")
		}
	}

	title := titleProp.PlainText()
	description := ""
	if hasDesc {
		description = descProp.PlainText()
	}
	if title == "" && description == "" {
		return skip("title and description are empty")
	}

	ds, last, err := h.load(ctx, ev.ID, page)
	if err != nil {
		return err
	}
	targets := h.targets(ev.ID, page, ds)
	if len(targets) == 0 {
		return permanent("none of the properties %q can be filled", h.cfg.CategoryProperties)
	}
	fields := make([]classifier.Field, len(targets))
	for i, t := range targets {
		fields[i] = t.field
	}

	if h.cfg.DryRun {
		u, err := h.classifier.Estimate(ctx, title, description, fields)
		if err != nil {
			return err
		}
		log.Printf("event %s: dry-run: page %s %q: ~%d input + ~%d output tokens (not classified)",
			ev.ID, page.ID, title, u.InputTokens, u.OutputTokens)
		return nil
	}

	// Several events can find the page with the same content; asking again
	// would pay for an answer it already holds.
	hash := classifier.InputHash(title, description, fields)
	if last != nil && last.InputHash == hash && holdsAll(targets, last.Categories) {
		return skip("same input as the last classification")
	}

	answers, u, err := h.classifier.Classify(ctx, title, description, fields)
	if errors.Is(err, classifier.ErrBadAnswer) {
		if fallbacks, ok := fallbacksOf(fields); ok {
			log.Printf("event %s: page %s: %v; using %q", ev.ID, page.ID, err, h.cfg.FallbackCategory)
			answers, err = fallbacks, nil
			// Not an answer to this input: a later event should ask again.
			hash = ""
		}
	}

	// An empty answer leaves its property untouched.
	var chosen []state.Choice
	var writes []notion.Choice
	var summary []string
	for i, answer := range answers {
		if answer == "" {
			continue
		}
		t := targets[i]
		chosen = append(chosen, state.Choice{Property: t.field.Name, Option: answer})
		if t.holds(answer) {
			continue
		}
		writes = append(writes, notion.Choice{Property: t.field.Name, Option: answer, Multi: t.multi})
		summary = append(summary, fmt.Sprintf("%q=%q", t.field.Name, answer))
	}
	if u.Model != "" {
		h.saveState(ctx, ev.ID, state.Page{ID: page.ID, InputHash: hash, Categories: chosen})
	}
	if err != nil {
		return err
	}

	if len(writes) == 0 {
		return skip("nothing to change")
	}
	if err := h.notion.SetOptions(ctx, page.ID, writes); err != nil {
		return fmt.Errorf("set properties: %w", err)
	}
	log.Printf("event %s: page %s %q -> %s", ev.ID, page.ID, title, strings.Join(summary, ", "))
	return nil
}

// target is a property of one page that can be filled.
type target struct {
	field   classifier.Field
	multi   bool
	current []string
}

// load fetches, in parallel, the data source of the page and its last
// classification. last is nil when there is none, when it cannot be read and
// in dry-run, which always estimates.
func (h *Handler) load(ctx context.Context, eventID string, page *notion.Page) (ds *notion.DataSource, last *state.Page, err error) {
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		if ds, err = h.notion.GetDataSource(ctx, page.Parent.DataSourceID); err != nil {
			return fmt.Errorf("get data source: %w", err)
		}
		return nil
	})
	if h.state != nil && !h.cfg.DryRun {
		g.Go(func() error {
			p, found, err := h.state.Load(ctx, page.ID)
			if err != nil {
				log.Printf("event %s: %v", eventID, err)
			} else if found {
				last = &p
			}
			return nil
		})
	}
	err = g.Wait()
	return ds, last, err
}

// holds reports whether the property already has exactly this option.
func (t target) holds(option string) bool {
	return len(t.current) == 1 && t.current[0] == option
}

// holdsAll reports whether the page still has every saved choice. It is false
// without choices, and after a failed write or a manual change.
func holdsAll(targets []target, choices []state.Choice) bool {
	for _, c := range choices {
		i := slices.IndexFunc(targets, func(t target) bool { return t.field.Name == c.Property })
		if i < 0 || !targets[i].holds(c.Option) {
			return false
		}
	}
	return len(choices) > 0
}

// targets returns the configured properties that can be filled on the page.
// The others are logged and skipped, so one bad name does not block the rest.
func (h *Handler) targets(eventID string, page *notion.Page, ds *notion.DataSource) []target {
	var targets []target
	for _, name := range h.cfg.CategoryProperties {
		prop, ok := page.Properties[name]
		if !ok {
			log.Printf("event %s: property %q skipped: not in the database", eventID, name)
			continue
		}
		if prop.Type != "select" && prop.Type != "multi_select" {
			log.Printf("event %s: property %q skipped: it is a %s, not a select or multi_select", eventID, name, prop.Type)
			continue
		}
		options, _ := ds.Properties[name].Options()
		if len(options) == 0 {
			log.Printf("event %s: property %q skipped: it has no options; add them in Notion", eventID, name)
			continue
		}

		field := classifier.Field{Name: name, Options: make([]classifier.Option, len(options))}
		for i, o := range options {
			field.Options[i] = classifier.Option{Name: o.Name, Description: o.Description}
			// Writing an option that does not exist would create it in
			// Notion, so the fallback only applies where it is one.
			if o.Name == h.cfg.FallbackCategory {
				field.Fallback = o.Name
			}
		}
		targets = append(targets, target{field: field, multi: prop.Type == "multi_select", current: prop.Values()})
	}
	return targets
}

// fallbacksOf returns each field's fallback; ok is false when none has one.
func fallbacksOf(fields []classifier.Field) (fallbacks []string, ok bool) {
	fallbacks = make([]string, len(fields))
	for i, f := range fields {
		fallbacks[i] = f.Fallback
		ok = ok || f.Fallback != ""
	}
	return fallbacks, ok
}

func (h *Handler) saveState(ctx context.Context, eventID string, p state.Page) {
	if h.state == nil {
		return
	}
	p.Time = time.Now().UTC()
	if err := h.state.Save(ctx, p); err != nil {
		log.Printf("event %s: %v", eventID, err)
	}
}

// touches reports whether any updated property ID is one of watched. Notion
// returns property IDs URL-encoded; compare both forms to be safe.
func touches(updated, watched []string) bool {
	for _, u := range updated {
		for _, w := range watched {
			if u == w || unescape(u) == unescape(w) {
				return true
			}
		}
	}
	return false
}

func unescape(s string) string {
	if v, err := url.PathUnescape(s); err == nil {
		return v
	}
	return s
}

func validSignature(body []byte, header, secret string) bool {
	sig, ok := strings.CutPrefix(header, "sha256=")
	if !ok {
		return false
	}
	got, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// permanentError marks failures that a redelivery will not fix, such as a
// missing property in the database.
type permanentError struct{ error }

func permanent(format string, args ...any) error {
	return permanentError{fmt.Errorf(format, args...)}
}

func retryable(err error) bool {
	var perm permanentError
	if errors.As(err, &perm) || errors.Is(err, classifier.ErrBadAnswer) {
		return false
	}
	var nerr *notion.APIError
	if errors.As(err, &nerr) {
		return nerr.Retryable()
	}
	var aerr *anthropic.Error
	if errors.As(err, &aerr) {
		return aerr.StatusCode == http.StatusTooManyRequests || aerr.StatusCode >= 500
	}
	// Timeouts and network failures: let Notion try again later.
	return true
}
