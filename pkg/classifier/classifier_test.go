package classifier

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

var testFields = []Field{
	{Name: "Task Type", Options: []Option{{Name: "Finance"}, {Name: "Unknown"}}, Fallback: "Unknown"},
	{Name: "Priority", Options: []Option{{Name: "P1", Description: "urgent"}, {Name: "P2"}}},
}

// fakeAPI answers every request with text and keeps the last request body.
func fakeAPI(t *testing.T, text string, request *string) *Classifier {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*request = string(b)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": model,
			"content":     []map[string]any{{"type": "text", "text": text}},
			"stop_reason": "end_turn",
			"usage":       map[string]int{"input_tokens": 10, "output_tokens": 5},
		})
	}))
	t.Cleanup(srv.Close)
	return New(option.WithBaseURL(srv.URL), option.WithAPIKey("test"))
}

func TestClassifyAnswersEveryFieldInOrder(t *testing.T) {
	var request string
	c := fakeAPI(t, `{"field_2":"P1","field_1":"Finance"}`, &request)
	got, u, err := c.Classify(context.Background(), "Pay rent", "", testFields)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"Finance", "P1"}) || u.InputTokens != 10 {
		t.Errorf("answers=%q usage=%+v", got, u)
	}

	var sent struct {
		MaxTokens    int `json:"max_tokens"`
		OutputConfig struct {
			Format struct {
				Schema struct {
					Required   []string `json:"required"`
					Properties map[string]struct {
						Enum []string `json:"enum"`
					} `json:"properties"`
				} `json:"schema"`
			} `json:"format"`
		} `json:"output_config"`
	}
	if err := json.Unmarshal([]byte(request), &sent); err != nil {
		t.Fatal(err)
	}
	schema := sent.OutputConfig.Format.Schema
	if sent.MaxTokens != maxTokens || !slices.Equal(schema.Required, []string{"field_1", "field_2"}) ||
		!slices.Equal(schema.Properties["field_2"].Enum, []string{"P1", "P2"}) {
		t.Errorf("request = %s", request)
	}
	if strings.Count(request, "if_none_fits=") != 1 {
		t.Errorf("want the fallback only on the field that has one: %s", request)
	}
}

func TestClassifyIgnoresCapitalization(t *testing.T) {
	var request string
	c := fakeAPI(t, `{"field_1":"finance","field_2":"p1"}`, &request)
	got, _, err := c.Classify(context.Background(), "Pay rent", "", testFields)
	if err != nil || !slices.Equal(got, []string{"Finance", "P1"}) {
		t.Errorf("answers=%q err=%v; want the options' own spelling", got, err)
	}
}

func TestClassifyRejectsIncompleteAnswer(t *testing.T) {
	var request string
	c := fakeAPI(t, `{"field_1":"Finance"}`, &request)
	if _, _, err := c.Classify(context.Background(), "Pay rent", "", testFields); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("err = %v, want ErrBadAnswer", err)
	}
}
