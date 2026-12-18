package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	// maxCallTime bounds one whole upstream call, streaming included. Long
	// agent replies stream for minutes, so this is only a backstop.
	maxCallTime = 10 * time.Minute
	// directStall is the longest silence allowed from OpenAI and Anthropic,
	// and from any non-streaming call: reasoning models can think this long
	// without sending a byte.
	directStall = 2 * time.Minute
	// OpenRouterStall is the longest silence in an OpenRouter stream.
	// OpenRouter sends keep-alive comments every few seconds while a model
	// works, so this much silence means the call is stuck, not thinking.
	OpenRouterStall = 25 * time.Second
)

var errStalled = errors.New("upstream stalled")

// doWithStall sends req and fails the call once the upstream has sent
// nothing (headers or body bytes) for stall.
func doWithStall(client *http.Client, req *http.Request, stall time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	b := &stallBody{ctx: ctx, cancel: cancel, stall: stall}
	b.timer = time.AfterFunc(stall, func() { cancel(errStalled) })
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		defer b.stop()
		return nil, b.translate(err)
	}
	b.timer.Reset(stall)
	b.ReadCloser = resp.Body
	resp.Body = b
	return resp, nil
}

type stallBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
	stall  time.Duration
}

func (b *stallBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(b.stall)
	}
	if err != nil && err != io.EOF {
		err = b.translate(err)
	}
	return n, err
}

func (b *stallBody) Close() error {
	b.stop()
	return b.ReadCloser.Close()
}

func (b *stallBody) stop() {
	b.timer.Stop()
	b.cancel(nil)
}

func (b *stallBody) translate(err error) error {
	if context.Cause(b.ctx) != errStalled {
		return err
	}
	return &ProviderError{
		StatusCode: http.StatusGatewayTimeout,
		Type:       "upstream_stalled",
		Message:    fmt.Sprintf("Budget Governor: the model provider sent nothing for %s. Try again, or pick another model.", b.stall),
	}
}
