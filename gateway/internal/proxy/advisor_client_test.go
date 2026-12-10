package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// An agent with no call history must still send recent_calls as a list:
// the advisor rejects null with a 422, which silently disabled advice.
func TestAdvise_NoHistorySendsEmptyList(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.Write([]byte(`{"suggestions":[]}`))
	}))
	defer srv.Close()

	c := NewAdvisorClient(srv.URL, time.Second)
	if _, err := c.Advise(context.Background(), adviseRequest{TenantID: "t", RequestedModel: "mock-large"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `"recent_calls":[]`) {
		t.Errorf("recent_calls not sent as an empty list: %s", body)
	}
}
