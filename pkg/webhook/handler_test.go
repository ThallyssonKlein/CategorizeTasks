package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/thallyssonklein/categorize-tasks/pkg/classifier"
	"github.com/thallyssonklein/categorize-tasks/pkg/notion"
	"github.com/thallyssonklein/categorize-tasks/pkg/state"
)

const secret = "secret_test"

type fakeNotion struct {
	page   *notion.Page
	ds     *notion.DataSource
	getErr error
	// writes holds the choices of each SetOptions call.
	writes  [][]notion.Choice
	setPage string
}

func (f *fakeNotion) GetPage(context.Context, string) (*notion.Page, error) {
	return f.page, f.getErr
}
func (f *fakeNotion) GetDataSource(context.Context, string) (*notion.DataSource, error) {
	return f.ds, nil
}
func (f *fakeNotion) SetOptions(_ context.Context, pageID string, choices []notion.Choice) error {
	f.setPage = pageID
	f.writes = append(f.writes, choices)
	return nil
}

// multiSelect turns the select fixtures into multi_select ones.
func multiSelect(page *notion.Page, ds *notion.DataSource, current ...string) {
	p := page.Properties["Category"]
	p.Type, p.Select = "multi_select", nil
	for _, name := range current {
		p.MultiSelect = append(p.MultiSelect, notion.SelectOption{Name: name})
	}
	page.Properties["Category"] = p

	d := ds.Properties["Category"]
	d.Type, d.MultiSelect, d.Select = "multi_select", d.Select, nil
	ds.Properties["Category"] = d
}

// addSelect adds a select property to both fixtures.
func addSelect(page *notion.Page, ds *notion.DataSource, name, current string, options ...string) {
	var sel *notion.SelectOption
	if current != "" {
		sel = &notion.SelectOption{Name: current}
	}
	page.Properties[name] = notion.PageProperty{ID: name, Type: "select", Select: sel}
	list := &notion.OptionList{}
	for _, o := range options {
		list.Options = append(list.Options, notion.SelectOption{Name: o})
	}
	ds.Properties[name] = notion.DataSourceProperty{ID: name, Name: name, Type: "select", Select: list}
}

type fakeClassifier struct {
	// answer is given to the first field; answers, when set, covers them all.
	answer  string
	answers []string
	err     error
	calls   int
	title   string
	desc    string
	fields  []classifier.Field
	// estimates counts Estimate calls.
	estimates int
}

func (f *fakeClassifier) Classify(_ context.Context, title, desc string, fields []classifier.Field) ([]string, classifier.Usage, error) {
	f.calls++
	f.title, f.desc, f.fields = title, desc, fields
	u := classifier.Usage{Model: "test", InputTokens: 10, OutputTokens: 5}
	if f.err != nil {
		return nil, u, f.err
	}
	if f.answers != nil {
		return f.answers, u, nil
	}
	return []string{f.answer}, u, nil
}

func (f *fakeClassifier) Estimate(context.Context, string, string, []classifier.Field) (classifier.Usage, error) {
	f.estimates++
	return classifier.Usage{Model: "test", InputTokens: 10, OutputTokens: 5, Estimated: true}, f.err
}

// written returns the choices written to Notion as "property=option" pairs.
func written(n *fakeNotion) string {
	var out []string
	for _, call := range n.writes {
		for _, c := range call {
			pair := c.Property + "=" + c.Option
			if c.Multi {
				pair += " (multi)"
			}
			out = append(out, pair)
		}
	}
	return strings.Join(out, ", ")
}

func newPage(category string) *notion.Page {
	var sel *notion.SelectOption
	if category != "" {
		sel = &notion.SelectOption{Name: category}
	}
	return &notion.Page{
		ID:     "page-1",
		Parent: notion.Parent{Type: "data_source_id", DataSourceID: "ds-1", DatabaseID: "1234-abcd"},
		Properties: map[string]notion.PageProperty{
			"Name":        {ID: "title", Type: "title", Title: []notion.RichText{{PlainText: "Pay "}, {PlainText: "rent"}}},
			"Description": {ID: "%3AUPp", Type: "rich_text", RichText: []notion.RichText{{PlainText: "monthly bill"}}},
			"Category":    {ID: "cat%40", Type: "select", Select: sel},
		},
	}
}

func newDataSource() *notion.DataSource {
	p := notion.DataSourceProperty{ID: "cat%40", Name: "Category", Type: "select"}
	p.Select = &struct {
		Options []notion.SelectOption `json:"options"`
	}{Options: []notion.SelectOption{{Name: "Finance"}, {Name: "Work"}}}
	return &notion.DataSource{ID: "ds-1", Properties: map[string]notion.DataSourceProperty{"Category": p}}
}

func sign(body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func send(h http.Handler, body, signature string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/webhook", strings.NewReader(body))
	if signature != "" {
		req.Header.Set("X-Notion-Signature", signature)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func cfg() Config {
	return Config{Secret: secret, DatabaseID: "1234abcd", DescriptionProperty: "Description", CategoryProperties: []string{"Category"}}
}

const updatedDesc = `{"id":"ev1","type":"page.properties_updated","entity":{"id":"page-1","type":"page"},"data":{"updated_properties":["%3AUPp"]}}`

func TestUpdatesCategoryWhenDescriptionChanges(t *testing.T) {
	n := &fakeNotion{page: newPage(""), ds: newDataSource()}
	c := &fakeClassifier{answer: "Finance"}
	rec := send(NewHandler(cfg(), n, c), updatedDesc, sign(updatedDesc))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if c.title != "Pay rent" || c.desc != "monthly bill" {
		t.Errorf("classified %q / %q", c.title, c.desc)
	}
	if n.setPage != "page-1" || written(n) != "Category=Finance" {
		t.Errorf("wrote %q on %q", written(n), n.setPage)
	}
}

func TestWritesMultiSelectCategory(t *testing.T) {
	page, ds := newPage(""), newDataSource()
	multiSelect(page, ds, "Work", "Finance")
	n := &fakeNotion{page: page, ds: ds}
	c := &fakeClassifier{answer: "Finance"}
	rec := send(NewHandler(cfg(), n, c), updatedDesc, sign(updatedDesc))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if written(n) != "Category=Finance (multi)" {
		t.Errorf("wrote %q", written(n))
	}
}

func TestSkipsMultiSelectWhenOnlyThatCategory(t *testing.T) {
	page, ds := newPage(""), newDataSource()
	multiSelect(page, ds, "Finance")
	n := &fakeNotion{page: page, ds: ds}
	c := &fakeClassifier{answer: "Finance"}
	send(NewHandler(cfg(), n, c), updatedDesc, sign(updatedDesc))
	if c.calls != 1 || written(n) != "" {
		t.Errorf("calls=%d set=%q; want classify but no write", c.calls, written(n))
	}
}

func TestIgnoresOwnCategoryWrite(t *testing.T) {
	body := `{"id":"ev2","type":"page.properties_updated","entity":{"id":"page-1","type":"page"},"data":{"updated_properties":["cat%40"]}}`
	n := &fakeNotion{page: newPage("Finance"), ds: newDataSource()}
	c := &fakeClassifier{answer: "Finance"}
	rec := send(NewHandler(cfg(), n, c), body, sign(body))

	if rec.Code != http.StatusOK || c.calls != 0 || written(n) != "" {
		t.Errorf("status=%d calls=%d set=%q; want no work", rec.Code, c.calls, written(n))
	}
}

func TestClassifiesNewPage(t *testing.T) {
	body := `{"id":"ev3","type":"page.created","entity":{"id":"page-1","type":"page"}}`
	n := &fakeNotion{page: newPage(""), ds: newDataSource()}
	c := &fakeClassifier{answer: "Work"}
	send(NewHandler(cfg(), n, c), body, sign(body))
	if written(n) != "Category=Work" {
		t.Errorf("wrote %q, want Category=Work", written(n))
	}
}

func TestSkipsWriteWhenCategoryUnchanged(t *testing.T) {
	n := &fakeNotion{page: newPage("Finance"), ds: newDataSource()}
	c := &fakeClassifier{answer: "Finance"}
	send(NewHandler(cfg(), n, c), updatedDesc, sign(updatedDesc))
	if c.calls != 1 || written(n) != "" {
		t.Errorf("calls=%d set=%q; want classify but no write", c.calls, written(n))
	}
}

func TestIgnoresOtherDatabase(t *testing.T) {
	p := newPage("")
	p.Parent.DatabaseID = "ffff"
	n := &fakeNotion{page: p, ds: newDataSource()}
	c := &fakeClassifier{answer: "Finance"}
	send(NewHandler(cfg(), n, c), updatedDesc, sign(updatedDesc))
	if c.calls != 0 {
		t.Errorf("classified a page from another database")
	}
}

func TestPausedSkipsProcessing(t *testing.T) {
	c := cfg()
	c.Paused = true
	n := &fakeNotion{page: newPage(""), ds: newDataSource()}
	cls := &fakeClassifier{answer: "Finance"}
	rec := send(NewHandler(c, n, cls), updatedDesc, sign(updatedDesc))
	if rec.Code != http.StatusOK || cls.calls != 0 || written(n) != "" {
		t.Errorf("status=%d calls=%d set=%q; want ack without work", rec.Code, cls.calls, written(n))
	}
}

func TestRejectsBadSignature(t *testing.T) {
	n := &fakeNotion{page: newPage(""), ds: newDataSource()}
	c := &fakeClassifier{answer: "Finance"}
	rec := send(NewHandler(cfg(), n, c), updatedDesc, "sha256=00")
	if rec.Code != http.StatusUnauthorized || c.calls != 0 {
		t.Errorf("status=%d calls=%d", rec.Code, c.calls)
	}
}

const verification = `{"verification_token":"secret_abc"}`

// captureLog returns what the handler logs during the test.
func captureLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &buf
}

func TestVerificationRequestWithoutSecretLogsToken(t *testing.T) {
	conf := cfg()
	conf.Secret = ""
	logs := captureLog(t)
	c := &fakeClassifier{}
	rec := send(NewHandler(conf, &fakeNotion{}, c), verification, "")
	if rec.Code != http.StatusOK || c.calls != 0 {
		t.Errorf("status=%d calls=%d", rec.Code, c.calls)
	}
	if !strings.Contains(logs.String(), "notion verification_token: secret_abc") {
		t.Errorf("token not logged: %q", logs.String())
	}
}

func TestRejectsUnsignedVerificationWhenSecretSet(t *testing.T) {
	logs := captureLog(t)
	rec := send(NewHandler(cfg(), &fakeNotion{}, &fakeClassifier{}), verification, "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
	if strings.Contains(logs.String(), "secret_abc") {
		t.Errorf("unauthenticated token was logged: %q", logs.String())
	}
}

func TestRejectsEventsWithoutSecret(t *testing.T) {
	mac := hmac.New(sha256.New, nil)
	mac.Write([]byte(updatedDesc))
	signatures := map[string]string{
		"unsigned":              "",
		"signed with test key":  sign(updatedDesc),
		"signed with empty key": "sha256=" + hex.EncodeToString(mac.Sum(nil)),
	}
	for name, signature := range signatures {
		t.Run(name, func(t *testing.T) {
			conf := cfg()
			conf.Secret = ""
			n := &fakeNotion{page: newPage(""), ds: newDataSource()}
			c := &fakeClassifier{answer: "Finance"}
			rec := send(NewHandler(conf, n, c), updatedDesc, signature)
			if rec.Code != http.StatusUnauthorized || c.calls != 0 || written(n) != "" {
				t.Errorf("status=%d calls=%d set=%q; want 401 without work", rec.Code, c.calls, written(n))
			}
		})
	}
}

func TestRetryableErrors(t *testing.T) {
	cases := []struct {
		name   string
		getErr error
		clsErr error
		want   int
	}{
		{"notion 429 retries", &notion.APIError{Status: 429}, nil, http.StatusServiceUnavailable},
		{"notion 404 acks", &notion.APIError{Status: 404}, nil, http.StatusOK},
		{"network error retries", errors.New("dial tcp: timeout"), nil, http.StatusServiceUnavailable},
		{"bad model answer acks", nil, classifier.ErrBadAnswer, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &fakeNotion{page: newPage(""), ds: newDataSource(), getErr: tc.getErr}
			c := &fakeClassifier{err: tc.clsErr}
			rec := send(NewHandler(cfg(), n, c), updatedDesc, sign(updatedDesc))
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

// fourFields configures four properties on fixtures that have them all.
func fourFields() (Config, *fakeNotion) {
	page, ds := newPage(""), newDataSource()
	addSelect(page, ds, "Task Cost", "Low", "Low", "High")
	addSelect(page, ds, "Priority", "", "P1", "P2")
	addSelect(page, ds, "Task Source", "", "Email", "Unknown")
	conf := cfg()
	conf.CategoryProperties = []string{"Category", "Task Cost", "Priority", "Task Source"}
	conf.FallbackCategory = "Unknown"
	return conf, &fakeNotion{page: page, ds: ds}
}

func TestFillsEveryPropertyWithOneCallAndOneWrite(t *testing.T) {
	conf, n := fourFields()
	c := &fakeClassifier{answers: []string{"Finance", "Low", "P1", "Email"}}
	send(NewHandler(conf, n, c), updatedDesc, sign(updatedDesc))

	if c.calls != 1 || len(c.fields) != 4 || len(n.writes) != 1 {
		t.Fatalf("calls=%d fields=%d writes=%d; want 1, 4, 1", c.calls, len(c.fields), len(n.writes))
	}
	// Task Cost already holds "Low", so it is not written again.
	if want := "Category=Finance, Priority=P1, Task Source=Email"; written(n) != want {
		t.Errorf("wrote %q, want %q", written(n), want)
	}
}

func TestFallbackOnlyWhereTheOptionExists(t *testing.T) {
	conf, n := fourFields()
	c := &fakeClassifier{err: classifier.ErrBadAnswer}
	rec := send(NewHandler(conf, n, c), updatedDesc, sign(updatedDesc))

	if rec.Code != http.StatusOK || written(n) != "Task Source=Unknown" {
		t.Errorf("status=%d wrote %q; want only Task Source=Unknown", rec.Code, written(n))
	}
	for _, f := range c.fields {
		if want := map[string]string{"Task Source": "Unknown"}[f.Name]; f.Fallback != want {
			t.Errorf("%s: fallback = %q, want %q", f.Name, f.Fallback, want)
		}
	}
}

func TestUnusablePropertiesDoNotBlockTheOthers(t *testing.T) {
	conf, n := fourFields()
	n.page.Properties["Task Cost"] = notion.PageProperty{ID: "cost", Type: "number"}
	delete(n.page.Properties, "Priority")
	addSelect(n.page, n.ds, "Task Source", "")
	c := &fakeClassifier{answers: []string{"Finance"}}
	send(NewHandler(conf, n, c), updatedDesc, sign(updatedDesc))

	if written(n) != "Category=Finance" {
		t.Errorf("wrote %q, want Category=Finance", written(n))
	}
}

func TestIgnoresOwnWriteOfAllProperties(t *testing.T) {
	body := `{"id":"ev4","type":"page.properties_updated","entity":{"id":"page-1","type":"page"},"data":{"updated_properties":["cat%40","Task Cost","Priority","Task Source"]}}`
	conf, n := fourFields()
	c := &fakeClassifier{}
	send(NewHandler(conf, n, c), body, sign(body))
	if c.calls != 0 || len(n.writes) != 0 {
		t.Errorf("calls=%d writes=%d; want no work", c.calls, len(n.writes))
	}
}

func TestConfigFromEnv(t *testing.T) {
	t.Setenv("NOTION_CATEGORY_PROPERTY", " Task Type, Task Cost ,,Priority,Task Type")
	t.Setenv("NOTION_DESCRIPTION_PROPERTY", "")
	t.Setenv("NOTION_FALLBACK_CATEGORY", "")
	got := ConfigFromEnv()
	if want := []string{"Task Type", "Task Cost", "Priority"}; !slices.Equal(got.CategoryProperties, want) {
		t.Errorf("properties = %q, want %q", got.CategoryProperties, want)
	}
	if got.DescriptionProperty != "" || got.FallbackCategory != "" {
		t.Errorf("built-in defaults: description=%q fallback=%q", got.DescriptionProperty, got.FallbackCategory)
	}
}

// fakeState keeps the state saved last, as the store of one page would.
type fakeState struct {
	last    *state.Page
	loadErr error
}

func (f *fakeState) Save(_ context.Context, p state.Page) error {
	f.last = &p
	return nil
}

func (f *fakeState) Load(context.Context, string) (state.Page, bool, error) {
	if f.loadErr != nil || f.last == nil {
		return state.Page{}, false, f.loadErr
	}
	return *f.last, true, nil
}

func TestSameInputIsNotClassifiedAgain(t *testing.T) {
	cases := []struct {
		name   string
		change func(*notion.Page, *notion.DataSource, *fakeState)
		calls  int
	}{
		{"nothing changed", func(*notion.Page, *notion.DataSource, *fakeState) {}, 1},
		{"title changed", func(p *notion.Page, _ *notion.DataSource, _ *fakeState) {
			p.Properties["Name"] = notion.PageProperty{ID: "title", Type: "title", Title: []notion.RichText{{PlainText: "Pay taxes"}}}
		}, 2},
		{"option added", func(_ *notion.Page, ds *notion.DataSource, _ *fakeState) {
			o := ds.Properties["Category"].Select
			o.Options = append(o.Options, notion.SelectOption{Name: "Home"})
		}, 2},
		// Also what a failed write looks like on redelivery.
		{"page lost the category", func(p *notion.Page, _ *notion.DataSource, _ *fakeState) {
			p.Properties["Category"] = newPage("").Properties["Category"]
		}, 2},
		{"lookup fails", func(_ *notion.Page, _ *notion.DataSource, u *fakeState) {
			u.loadErr = errors.New("mongo down")
		}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &fakeNotion{page: newPage(""), ds: newDataSource()}
			c := &fakeClassifier{answer: "Finance"}
			u := &fakeState{}
			h := NewHandler(cfg(), n, c).WithState(u)

			send(h, updatedDesc, sign(updatedDesc))
			n.page.Properties["Category"] = newPage("Finance").Properties["Category"]
			tc.change(n.page, n.ds, u)
			rec := send(h, updatedDesc, sign(updatedDesc))

			if rec.Code != http.StatusOK || c.calls != tc.calls {
				t.Errorf("status=%d calls=%d, want 200 and %d", rec.Code, c.calls, tc.calls)
			}
		})
	}
}

func TestDryRunAlwaysEstimates(t *testing.T) {
	conf := cfg()
	conf.DryRun = true
	c := &fakeClassifier{}
	store := &fakeState{}
	h := NewHandler(conf, &fakeNotion{page: newPage(""), ds: newDataSource()}, c).WithState(store)
	send(h, updatedDesc, sign(updatedDesc))
	send(h, updatedDesc, sign(updatedDesc))
	if c.estimates != 2 || c.calls != 0 {
		t.Errorf("estimates=%d calls=%d, want 2 and 0", c.estimates, c.calls)
	}
	if store.last != nil {
		t.Errorf("dry-run saved %+v", *store.last)
	}
}

func TestFallbackAfterBadAnswerIsClassifiedAgain(t *testing.T) {
	conf := cfg()
	conf.FallbackCategory = "Work"
	n := &fakeNotion{page: newPage(""), ds: newDataSource()}
	c := &fakeClassifier{err: classifier.ErrBadAnswer}
	h := NewHandler(conf, n, c).WithState(&fakeState{})

	send(h, updatedDesc, sign(updatedDesc))
	n.page.Properties["Category"] = newPage("Work").Properties["Category"]
	send(h, updatedDesc, sign(updatedDesc))

	if c.calls != 2 {
		t.Errorf("calls = %d, want 2", c.calls)
	}
}
