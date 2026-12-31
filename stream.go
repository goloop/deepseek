package deepseek

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strconv"
	"strings"

	"github.com/goloop/ai"
)

// ChatStreamChunk is one streamed chat completions event. For reasoning models
// (deepseek-reasoner) the chain-of-thought arrives in Delta.ReasoningContent
// before the answer arrives in Delta.Content.
type ChatStreamChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *ChatUsage `json:"usage"`
}

func (c *Client) openStream(ctx context.Context, req *ChatRequest) (*http.Response, error) {
	if req == nil {
		return nil, ai.ErrNoRequest
	}
	r := *req // do not mutate the caller's request
	r.Stream = true
	if r.StreamOptions == nil {
		r.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	body, err := json.Marshal(&r)
	if err != nil {
		return nil, err
	}
	h := c.headers()
	h.Set("accept", "text/event-stream")
	resp, err := c.opts.DoStream(ctx, http.MethodPost, c.opts.BaseURL+"/chat/completions", body, h)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		data, readErr := ai.ReadResponse(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		return nil, parseError(resp.StatusCode, data)
	}
	return resp, nil
}

// ChatCompletionStream sends a native streaming chat request and returns an
// iterator over the raw chunks.
func (c *Client) ChatCompletionStream(ctx context.Context, req *ChatRequest) iter.Seq2[ChatStreamChunk, error] {
	return func(yield func(ChatStreamChunk, error) bool) {
		resp, err := c.openStream(ctx, req)
		if err != nil {
			yield(ChatStreamChunk{}, err)
			return
		}
		defer resp.Body.Close()

		finished := false
		for data, err := range ai.SSEEvents(resp.Body) {
			if err != nil {
				yield(ChatStreamChunk{}, err)
				return
			}
			if data == "[DONE]" {
				return
			}
			var chunk ChatStreamChunk
			if e := json.Unmarshal([]byte(data), &chunk); e != nil {
				yield(ChatStreamChunk{}, e)
				return
			}
			if e := streamError(data, &chunk); e != nil {
				yield(ChatStreamChunk{}, e)
				return
			}
			for _, choice := range chunk.Choices {
				if choice.FinishReason != "" {
					finished = true
				}
			}
			if !yield(chunk, nil) {
				return
			}
		}
		if !finished {
			yield(ChatStreamChunk{}, io.ErrUnexpectedEOF)
		}
	}
}

// streamError reports a failure announced inside a stream. The HTTP status was
// 200 by then, so the event is the only place the failure is written; read as
// an ordinary chunk it is empty, and the stream would end as if it succeeded.
// A finish reason of "insufficient_system_resource" is the other form: the
// generation was interrupted and what arrived is not a whole answer.
func streamError(data string, chunk *ChatStreamChunk) error {
	for _, choice := range chunk.Choices {
		if choice.FinishReason == "insufficient_system_resource" {
			return &ai.APIError{
				Status:  http.StatusServiceUnavailable,
				Type:    choice.FinishReason,
				Message: "the generation was interrupted",
				Raw:     json.RawMessage(data),
			}
		}
	}
	if !strings.Contains(data, `"error"`) {
		return nil
	}
	var w struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(data), &w) != nil || w.Error == nil || string(w.Error) == "null" {
		return nil
	}
	err := parseError(0, []byte(data))
	var apiErr *ai.APIError
	if errors.As(err, &apiErr) {
		if code, e := strconv.Atoi(apiErr.Code); e == nil && code >= 400 && code < 600 {
			apiErr.Status = code
		}
	}
	return err
}

type toolAcc struct {
	id, name string
	args     []byte
}

// Stream implements [ai.Client] over streaming chat completions. Reasoning
// deltas from reasoning models are not emitted here, since a Chunk carries the
// answer text; use [Client.ChatCompletionStream] to read Delta.ReasoningContent.
func (c *Client) Stream(ctx context.Context, req *ai.Request) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		cr, err := c.chatRequest(req, true)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		resp, err := c.openStream(ctx, cr)
		if err != nil {
			yield(ai.Chunk{}, wrapUnsupportedCapability(req, err))
			return
		}
		defer resp.Body.Close()

		tools := map[int]*toolAcc{}
		var order []int
		var usage ai.Usage

		// reasoning is what the model thought before calling a tool. It goes
		// out on the first call, see reasoningState.
		var reasoning strings.Builder

		flushTools := func() bool {
			for i, idx := range order {
				t := tools[idx]
				input := t.args
				if len(input) == 0 {
					input = []byte("{}")
				}
				if !json.Valid(input) {
					yield(ai.Chunk{}, fmt.Errorf(
						"%s: tool call %q has invalid JSON arguments",
						"deepseek", t.name))
					return false
				}
				call := ai.ToolUse{ID: t.id, Name: t.name, Input: json.RawMessage(input)}
				if i == 0 {
					call.ProviderState = reasoningState(reasoning.String())
				}
				if !yield(ai.Chunk{ToolCall: &call}, nil) {
					return false
				}
			}
			tools = map[int]*toolAcc{}
			order = nil
			return true
		}

		// The stream ends properly with a [DONE] sentinel or, at the least, a
		// finish_reason on a choice; anything else is a stream that was cut
		// off.
		sawDone, sawFinish := false, false
		for data, err := range ai.SSEEvents(resp.Body) {
			if err != nil {
				yield(ai.Chunk{}, err)
				return
			}
			if data == "[DONE]" {
				sawDone = true
				break
			}

			var chunk ChatStreamChunk
			if e := json.Unmarshal([]byte(data), &chunk); e != nil {
				yield(ai.Chunk{}, e)
				return
			}
			if e := streamError(data, &chunk); e != nil {
				yield(ai.Chunk{}, e)
				return
			}
			if chunk.Usage != nil {
				usage = ai.Usage{
					InputTokens:  chunk.Usage.PromptTokens,
					OutputTokens: chunk.Usage.CompletionTokens,
				}
			}

			for _, choice := range chunk.Choices {
				if choice.FinishReason != "" {
					sawFinish = true
				}
				reasoning.WriteString(choice.Delta.ReasoningContent)
				if choice.Delta.Content != "" {
					if !yield(ai.Chunk{Text: choice.Delta.Content, Raw: json.RawMessage(data)}, nil) {
						return
					}
				}
				for _, tc := range choice.Delta.ToolCalls {
					acc := tools[tc.Index]
					if acc == nil {
						acc = &toolAcc{}
						tools[tc.Index] = acc
						order = append(order, tc.Index)
					}
					if tc.ID != "" {
						acc.id = tc.ID
					}
					if tc.Function.Name != "" {
						acc.name = tc.Function.Name
					}
					acc.args = append(acc.args, tc.Function.Arguments...)
				}
				if choice.FinishReason == "tool_calls" {
					if !flushTools() {
						return
					}
				}
			}
		}

		// A stream that ended without either marker was truncated: the text
		// may be incomplete and the usage partial, so report it rather than
		// presenting a cut-off result as complete. Tool calls it left open
		// are not handed out either; their arguments may be cut off too, and
		// a tool loop must not run an action the model never finished.
		if !sawDone && !sawFinish {
			yield(ai.Chunk{}, io.ErrUnexpectedEOF)
			return
		}

		// Flush any tool calls the stream closed without a finish_reason of
		// "tool_calls" (gateways that omit it). A false return means the
		// consumer stopped or a tool call had invalid JSON arguments; either
		// way the stream is done.
		if !flushTools() {
			return
		}

		final := usage
		yield(ai.Chunk{Done: true, Usage: &final}, nil)
	}
}
