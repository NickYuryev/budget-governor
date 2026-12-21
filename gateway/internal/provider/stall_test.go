package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type collect struct{ chunks []StreamChunk }

func (c *collect) Write(s StreamChunk) error { c.chunks = append(c.chunks, s); return nil }

// stream runs one raw streaming call against a scripted upstream with a
// 100 ms stall limit.
func stream(t *testing.T, upstream func(w http.ResponseWriter, flush func(), r *http.Request)) (*collect, time.Duration, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream(w, w.(http.Flusher).Flush, r)
	}))
	t.Cleanup(srv.Close)
	p := NewOpenAIProvider("k", srv.URL)
	p.StreamStall = 100 * time.Millisecond
	out := &collect{}
	start := time.Now()
	err := p.Stream(context.Background(), Request{Model: "openai/gpt-4.1-mini", Stream: true, Raw: map[string]json.RawMessage{}}, out)
	return out, time.Since(start), err
}

func TestStream_StalledUpstreamFailsFast(t *testing.T) {
	hang := func(r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}
	for name, upstream := range map[string]func(http.ResponseWriter, func(), *http.Request){
		"no headers": func(_ http.ResponseWriter, _ func(), r *http.Request) { hang(r) },
		"mid-stream": func(w http.ResponseWriter, flush func(), r *http.Request) {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			flush()
			hang(r)
		},
	} {
		_, took, err := stream(t, upstream)
		var perr *ProviderError
		if !errors.As(err, &perr) || perr.Type != "upstream_stalled" || perr.StatusCode != http.StatusGatewayTimeout {
			t.Errorf("%s: err = %v, want upstream_stalled", name, err)
		}
		if took > 2*time.Second {
			t.Errorf("%s: took %s", name, took)
		}
	}
}

func TestStream_KeepAlivesOutliveTheStallLimit(t *testing.T) {
	out, took, err := stream(t, func(w http.ResponseWriter, flush func(), _ *http.Request) {
		for range 8 { // 240 ms of thinking, never silent for 100 ms
			fmt.Fprint(w, ": OPENROUTER PROCESSING\n\n")
			flush()
			time.Sleep(30 * time.Millisecond)
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	})
	alive := 0
	for _, c := range out.chunks {
		if c.KeepAlive {
			alive++
		}
	}
	if err != nil || alive != 8 || len(out.chunks) != 10 {
		t.Fatalf("after %s: err = %v, chunks = %d (%d keep-alives), want 8 passed on and a normal reply", took, err, len(out.chunks), alive)
	}
}
