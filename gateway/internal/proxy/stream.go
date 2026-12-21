package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/NickYuryev/budget-governor/gateway/internal/budget"
	"github.com/NickYuryev/budget-governor/gateway/internal/provider"
)

// sseChunkWriter adapts gin's ResponseWriter into a provider.StreamWriter,
// translating each normalized provider.StreamChunk into an
// OpenAI-compatible `chat.completion.chunk` SSE event as it arrives, so
// existing OpenAI-SDK streaming clients work against this gateway
// unmodified.
type sseChunkWriter struct {
	c            *gin.Context
	notice       string // sent as the first text delta, then cleared
	id           string
	model        string
	flusher      http.Flusher
	wroteHeaders bool
	finalUsage   provider.Usage
	chunks       int // text/tool chunks sent, about one token each
}

type sseDelta struct {
	Role    string `json:"role,omitempty"`
	Content string `json:"content,omitempty"`
}

type sseChoice struct {
	Index        int      `json:"index"`
	Delta        sseDelta `json:"delta"`
	FinishReason *string  `json:"finish_reason"`
}

type sseChunkPayload struct {
	ID      string      `json:"id"`
	Object  string      `json:"object"`
	Model   string      `json:"model"`
	Choices []sseChoice `json:"choices"`
}

func (w *sseChunkWriter) ensureHeaders() {
	if w.wroteHeaders {
		return
	}
	w.c.Header("Content-Type", "text/event-stream")
	w.c.Header("Cache-Control", "no-cache")
	w.c.Header("Connection", "keep-alive")
	w.c.Status(http.StatusOK)
	w.wroteHeaders = true
}

func (w *sseChunkWriter) Write(chunk provider.StreamChunk) error {
	w.ensureHeaders()
	if chunk.KeepAlive {
		_, err := w.c.Writer.Write([]byte(": keep-alive\n\n"))
		w.flusher.Flush()
		return err
	}

	if w.notice != "" {
		b, err := json.Marshal(sseChunkPayload{ID: w.id, Object: "chat.completion.chunk", Model: w.model,
			Choices: []sseChoice{{Delta: sseDelta{Role: "assistant", Content: w.notice}}}})
		w.notice = ""
		if err != nil {
			return err
		}
		if err := w.writeData(b); err != nil {
			return err
		}
	}

	if chunk.Done {
		w.finalUsage = chunk.Usage
		_, err := w.c.Writer.Write([]byte("data: [DONE]\n\n"))
		w.flusher.Flush()
		return err
	}

	w.chunks++
	if chunk.Raw != nil {
		return w.writeData(chunk.Raw)
	}

	var finishPtr *string
	if chunk.FinishReason != "" {
		finishPtr = &chunk.FinishReason
	}
	payload := sseChunkPayload{
		ID:     w.id,
		Object: "chat.completion.chunk",
		Model:  w.model,
		Choices: []sseChoice{{
			Index:        0,
			Delta:        sseDelta{Content: chunk.DeltaContent},
			FinishReason: finishPtr,
		}},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return w.writeData(b)
}

func (w *sseChunkWriter) writeData(b []byte) error {
	if _, err := w.c.Writer.Write([]byte("data: ")); err != nil {
		return err
	}
	if _, err := w.c.Writer.Write(b); err != nil {
		return err
	}
	if _, err := w.c.Writer.Write([]byte("\n\n")); err != nil {
		return err
	}
	w.flusher.Flush()
	return nil
}

// streamDispatch mirrors doDispatch's non-streaming path but for SSE:
// budget was already reserved by the caller before this runs, and is
// reconciled against actual usage once the stream's terminal chunk
// (carrying Usage) arrives.
func (h *Handler) streamDispatch(c *gin.Context, req provider.Request, refs []budget.BucketRef, estTokens int64, estUSD float64, decisionLabel, reason, advice, notice string, start time.Time, p provider.Provider) {
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		// Should not happen with gin's default ResponseWriter, but fail
		// safely rather than panicking on an exotic transport.
		c.JSON(http.StatusInternalServerError, ErrorResponse{}.withMessage("streaming not supported by this transport", "internal_error"))
		return
	}

	writer := &sseChunkWriter{c: c, id: req.TraceID, model: req.Model, flusher: flusher, notice: notice}
	if advice != "" {
		c.Header("X-Budget-Advisory", advice)
	}

	err := p.Stream(c.Request.Context(), req, writer)
	if err != nil {
		if !writer.wroteHeaders {
			h.handleProviderError(c, req, refs, estTokens, estUSD, start, err)
			return
		}
		// Headers/partial body already flushed to the client; we can no
		// longer switch to a JSON error response. Log it and reconcile
		// whatever usage we do have (possibly zero).
		h.Logf.Error("stream error after headers sent", "trace_id", req.TraceID, "error", err)
		cause := "client_cancelled"
		if c.Request.Context().Err() == nil { // upstream broke, client is still there: tell it
			cause = "stream_interrupted"
			b, _ := json.Marshal(ErrorResponse{}.withMessage(providerMessage(err), "upstream_error"))
			_ = writer.writeData(b)
		}
		if reason == "" { // a reroute's reason is worth more to the spend views
			reason = cause
		}
	}
	if writer.finalUsage.TokensIn+writer.finalUsage.TokensOut == 0 {
		// Cut short before the usage chunk (the member pressed Esc, or the
		// upstream broke). The provider still bills the prompt and what was
		// generated, so refunding it all would make cancelled calls free.
		writer.finalUsage = provider.Usage{TokensIn: int(estTokens) - outputEstimate(req), TokensOut: writer.chunks}
	}

	actualUSD := writer.finalUsage.CostUSD
	if actualUSD == 0 {
		actualUSD = provider.CostUSD(req.Model, writer.finalUsage.TokensIn, 0, writer.finalUsage.TokensOut)
	}
	if rerr := h.Enforcer.Reconcile(context.WithoutCancel(c.Request.Context()), refs, estTokens, estUSD, int64(writer.finalUsage.TokensIn+writer.finalUsage.TokensOut), actualUSD); rerr != nil {
		h.Logf.Warn("bucket reconcile failed (stream)", "trace_id", req.TraceID, "error", rerr)
	}

	h.finish(c, req, refs, budget.Decision{Allowed: true}, decisionLabel, reason, start, writer.finalUsage, actualUSD, http.StatusOK)
}
