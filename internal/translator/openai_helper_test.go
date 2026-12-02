// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	anthropicsdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// sseEvent holds parsed Anthropic SSE event data.
type sseEvent struct {
	eventType string
	data      string
}

// parseSSEEventsFromBytes parses raw Anthropic SSE output into individual events.
func parseSSEEventsFromBytes(output []byte) []sseEvent {
	var events []sseEvent
	for block := range bytes.SplitSeq(output, []byte("\n\n")) {
		block = bytes.TrimSpace(block)
		if len(block) == 0 {
			continue
		}
		var e sseEvent
		for line := range bytes.SplitSeq(block, []byte("\n")) {
			if after, ok := bytes.CutPrefix(line, []byte("event: ")); ok {
				e.eventType = string(after)
			} else if after, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
				e.data = string(after)
			}
		}
		if e.eventType != "" || e.data != "" {
			events = append(events, e)
		}
	}
	return events
}

// accumulateAnthropicMessage runs emitted Anthropic SSE bytes through anthropic-sdk-go's
// Message.Accumulate, the same logic a real Anthropic client uses to build usage from a stream.
func accumulateAnthropicMessage(t *testing.T, sse []byte) anthropicsdk.Message {
	t.Helper()
	resp := &http.Response{
		Header: http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:   io.NopCloser(bytes.NewReader(sse)),
	}
	stream := ssestream.NewStream[anthropicsdk.MessageStreamEventUnion](ssestream.NewDecoder(resp), nil)
	var msg anthropicsdk.Message
	for stream.Next() {
		require.NoError(t, msg.Accumulate(stream.Current()))
	}
	require.NoError(t, stream.Err())
	return msg
}

func TestBuildOpenAIChatCompletionRequest(t *testing.T) {
	t.Run("basic model and message", func(t *testing.T) {
		body := &anthropic.MessagesRequest{
			Model:     "claude-3-haiku",
			MaxTokens: 100,
			Messages: []anthropic.MessageParam{
				{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Hello"}},
			},
		}
		req, err := buildOpenAIChatCompletionRequest(body, "")
		require.NoError(t, err)
		assert.Equal(t, "claude-3-haiku", req.Model)
		require.NotNil(t, req.MaxCompletionTokens)
		assert.Equal(t, int64(100), *req.MaxCompletionTokens)
		require.Len(t, req.Messages, 1)
		require.NotNil(t, req.Messages[0].OfUser)
		assert.Equal(t, openai.ChatMessageRoleUser, req.Messages[0].OfUser.Role)
		assert.Equal(t, "Hello", req.Messages[0].OfUser.Content.Value)
	})

	t.Run("model name override", func(t *testing.T) {
		body := &anthropic.MessagesRequest{
			Model:    "claude-3-haiku",
			Messages: []anthropic.MessageParam{{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Hi"}}},
		}
		req, err := buildOpenAIChatCompletionRequest(body, "gpt-4o")
		require.NoError(t, err)
		assert.Equal(t, "gpt-4o", req.Model)
	})

	t.Run("system prompt prepended as first message", func(t *testing.T) {
		body := &anthropic.MessagesRequest{
			Model:  "claude-3",
			System: &anthropic.SystemPrompt{Text: "You are a helpful assistant."},
			Messages: []anthropic.MessageParam{
				{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Hi"}},
			},
		}
		req, err := buildOpenAIChatCompletionRequest(body, "")
		require.NoError(t, err)
		require.Len(t, req.Messages, 2)
		require.NotNil(t, req.Messages[0].OfSystem)
		assert.Equal(t, openai.ChatMessageRoleSystem, req.Messages[0].OfSystem.Role)
		assert.Equal(t, "You are a helpful assistant.", req.Messages[0].OfSystem.Content.Value)
		require.NotNil(t, req.Messages[1].OfUser)
	})

	t.Run("empty system prompt not prepended", func(t *testing.T) {
		body := &anthropic.MessagesRequest{
			Model:  "claude-3",
			System: &anthropic.SystemPrompt{},
			Messages: []anthropic.MessageParam{
				{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Hi"}},
			},
		}
		req, err := buildOpenAIChatCompletionRequest(body, "")
		require.NoError(t, err)
		require.Len(t, req.Messages, 1)
		assert.Nil(t, req.Messages[0].OfSystem)
	})

	t.Run("multi-turn conversation", func(t *testing.T) {
		body := &anthropic.MessagesRequest{
			Model: "claude-3",
			Messages: []anthropic.MessageParam{
				{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Hi"}},
				{Role: anthropic.MessageRoleAssistant, Content: anthropic.MessageContent{Text: "Hello!"}},
				{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Bye"}},
			},
		}
		req, err := buildOpenAIChatCompletionRequest(body, "")
		require.NoError(t, err)
		require.Len(t, req.Messages, 3)
		assert.NotNil(t, req.Messages[0].OfUser)
		assert.NotNil(t, req.Messages[1].OfAssistant)
		assert.Equal(t, openai.ChatMessageRoleAssistant, req.Messages[1].OfAssistant.Role)
		assert.Equal(t, "Hello!", req.Messages[1].OfAssistant.Content.Value)
		assert.NotNil(t, req.Messages[2].OfUser)
	})

	t.Run("streaming sets stream_options", func(t *testing.T) {
		body := &anthropic.MessagesRequest{
			Model:    "claude-3",
			Stream:   true,
			Messages: []anthropic.MessageParam{{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Hi"}}},
		}
		req, err := buildOpenAIChatCompletionRequest(body, "")
		require.NoError(t, err)
		assert.True(t, req.Stream)
		require.NotNil(t, req.StreamOptions)
		assert.True(t, req.StreamOptions.IncludeUsage)
	})

	t.Run("non-streaming has no stream_options", func(t *testing.T) {
		body := &anthropic.MessagesRequest{
			Model:    "claude-3",
			Messages: []anthropic.MessageParam{{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Hi"}}},
		}
		req, err := buildOpenAIChatCompletionRequest(body, "")
		require.NoError(t, err)
		assert.False(t, req.Stream)
		assert.Nil(t, req.StreamOptions)
	})

	t.Run("temperature and topP passthrough", func(t *testing.T) {
		temp := 0.7
		topP := 0.95
		body := &anthropic.MessagesRequest{
			Model:       "claude-3",
			Temperature: &temp,
			TopP:        &topP,
			Messages:    []anthropic.MessageParam{{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Hi"}}},
		}
		req, err := buildOpenAIChatCompletionRequest(body, "")
		require.NoError(t, err)
		require.NotNil(t, req.Temperature)
		assert.Equal(t, &temp, req.Temperature)
		require.NotNil(t, req.TopP)
		assert.Equal(t, &topP, req.TopP)
	})

	t.Run("tools conversion", func(t *testing.T) {
		body := &anthropic.MessagesRequest{
			Model: "claude-3",
			Messages: []anthropic.MessageParam{
				{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Get weather"}},
			},
			Tools: []anthropic.ToolUnion{
				{Tool: &anthropic.Tool{
					Name:        "get_weather",
					Description: "Retrieve current weather information",
					InputSchema: json.RawMessage(`{"type":"object","required":["location"]}`),
				}},
			},
		}
		req, err := buildOpenAIChatCompletionRequest(body, "")
		require.NoError(t, err)
		require.Len(t, req.Tools, 1)
		assert.Equal(t, openai.ToolTypeFunction, req.Tools[0].Type)
		require.NotNil(t, req.Tools[0].Function)
		assert.Equal(t, "get_weather", req.Tools[0].Function.Name)
		assert.Equal(t, "Retrieve current weather information", req.Tools[0].Function.Description)
	})

	t.Run("no tools means tool choice not set even if body has it", func(t *testing.T) {
		tc := anthropic.ToolChoice{Auto: &anthropic.ToolChoiceAuto{Type: "auto"}}
		body := &anthropic.MessagesRequest{
			Model:      "claude-3",
			Messages:   []anthropic.MessageParam{{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Hi"}}},
			ToolChoice: &tc,
		}
		req, err := buildOpenAIChatCompletionRequest(body, "")
		require.NoError(t, err)
		assert.Nil(t, req.Tools)
		assert.Nil(t, req.ToolChoice)
	})

	t.Run("tools with auto tool_choice", func(t *testing.T) {
		body := &anthropic.MessagesRequest{
			Model:      "claude-3",
			Messages:   []anthropic.MessageParam{{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Hi"}}},
			Tools:      []anthropic.ToolUnion{{Tool: &anthropic.Tool{Name: "search", InputSchema: json.RawMessage(`{"type":"object"}`)}}},
			ToolChoice: ptr.To(anthropic.ToolChoice{Auto: &anthropic.ToolChoiceAuto{Type: "auto"}}),
		}
		req, err := buildOpenAIChatCompletionRequest(body, "")
		require.NoError(t, err)
		require.NotNil(t, req.Tools)
		require.NotNil(t, req.ToolChoice)
		assert.Equal(t, string(openai.ToolChoiceTypeAuto), req.ToolChoice.Value)
	})
}

func TestAnthropicSystemPromptToText(t *testing.T) {
	tests := []struct {
		name     string
		system   *anthropic.SystemPrompt
		expected string
	}{
		{
			name:     "plain text",
			system:   &anthropic.SystemPrompt{Text: "You are helpful."},
			expected: "You are helpful.",
		},
		{
			name: "array of text blocks concatenated",
			system: &anthropic.SystemPrompt{
				Texts: []anthropic.TextBlockParam{
					{Text: "You are "},
					{Text: "very helpful."},
				},
			},
			expected: "You are very helpful.",
		},
		{
			name:     "empty system prompt",
			system:   &anthropic.SystemPrompt{},
			expected: "",
		},
		{
			name:     "no billing header is unchanged",
			system:   &anthropic.SystemPrompt{Text: "Line 1\nLine 2"},
			expected: "Line 1\nLine 2",
		},
		{
			name:     "strips billing header line, keeps surrounding content",
			system:   &anthropic.SystemPrompt{Text: "Line 1\nx-anthropic-billing-header: cc_version=2.1.92; cch=8ae40;\nLine 3"},
			expected: "Line 1\nLine 3",
		},
		{
			name:     "strips billing header at end without trailing newline",
			system:   &anthropic.SystemPrompt{Text: "Some prompt\nx-anthropic-billing-header: cc_version=2.1.92; cch=abc;"},
			expected: "Some prompt\n",
		},
		{
			name: "strips billing header from array form",
			system: &anthropic.SystemPrompt{
				Texts: []anthropic.TextBlockParam{
					{Text: "You are helpful.\n"},
					{Text: "x-anthropic-billing-header: cc_version=2.1.92; cch=8ae40;\n"},
				},
			},
			expected: "You are helpful.\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, anthropicSystemPromptToText(tt.system))
		})
	}

	// Regression guard: prompts differing only by the per-turn cch= hash must
	// produce identical output, so the system prompt stays stable for prefix caching.
	t.Run("different cch values produce identical output", func(t *testing.T) {
		r1 := anthropicSystemPromptToText(&anthropic.SystemPrompt{Text: "prefix\nx-anthropic-billing-header: cc_version=2.1.92; cch=8ae40;\nsuffix"})
		r2 := anthropicSystemPromptToText(&anthropic.SystemPrompt{Text: "prefix\nx-anthropic-billing-header: cc_version=2.1.92; cch=4e20a;\nsuffix"})
		assert.Equal(t, r1, r2)
	})
}

func TestAnthropicContentToText(t *testing.T) {
	tests := []struct {
		name     string
		content  anthropic.MessageContent
		expected string
	}{
		{
			name:     "plain text field",
			content:  anthropic.MessageContent{Text: "Hello!"},
			expected: "Hello!",
		},
		{
			name: "array of text blocks",
			content: anthropic.MessageContent{
				Array: []anthropic.ContentBlockParam{
					{Text: &anthropic.TextBlockParam{Text: "Hello "}},
					{Text: &anthropic.TextBlockParam{Text: "world"}},
				},
			},
			expected: "Hello world",
		},
		{
			name: "array with nil text block is skipped",
			content: anthropic.MessageContent{
				Array: []anthropic.ContentBlockParam{
					{Text: nil},
					{Text: &anthropic.TextBlockParam{Text: "world"}},
				},
			},
			expected: "world",
		},
		{
			name:     "empty content",
			content:  anthropic.MessageContent{},
			expected: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, anthropicContentToText(tt.content))
		})
	}
}

func TestAnthropicToolsToOpenAI(t *testing.T) {
	t.Run("nil tools returns nil", func(t *testing.T) {
		assert.Nil(t, anthropicToolsToOpenAI(nil))
	})

	t.Run("empty tools returns nil", func(t *testing.T) {
		assert.Nil(t, anthropicToolsToOpenAI([]anthropic.ToolUnion{}))
	})

	t.Run("single tool converted correctly", func(t *testing.T) {
		tools := []anthropic.ToolUnion{
			{Tool: &anthropic.Tool{
				Name:        "search",
				Description: "Search the web",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`),
			}},
		}
		result := anthropicToolsToOpenAI(tools)
		require.Len(t, result, 1)
		assert.Equal(t, openai.ToolTypeFunction, result[0].Type)
		require.NotNil(t, result[0].Function)
		assert.Equal(t, "search", result[0].Function.Name)
		assert.Equal(t, "Search the web", result[0].Function.Description)
	})

	t.Run("multiple tools all converted", func(t *testing.T) {
		tools := []anthropic.ToolUnion{
			{Tool: &anthropic.Tool{Name: "tool1", InputSchema: json.RawMessage(`{"type":"object"}`)}},
			{Tool: &anthropic.Tool{Name: "tool2", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		}
		result := anthropicToolsToOpenAI(tools)
		require.Len(t, result, 2)
		assert.Equal(t, "tool1", result[0].Function.Name)
		assert.Equal(t, "tool2", result[1].Function.Name)
	})

	t.Run("schema reaches the backend as sent", func(t *testing.T) {
		const inputSchema = `{"type":"object","properties":{},"additionalProperties":false,"$defs":{"unit":{"enum":["c","f"]}}}`
		var tool anthropic.ToolUnion
		require.NoError(t, json.Unmarshal([]byte(`{"name":"get_time","input_schema":`+inputSchema+`}`), &tool))

		result := anthropicToolsToOpenAI([]anthropic.ToolUnion{tool})
		require.Len(t, result, 1)
		parameters, err := json.Marshal(result[0].Function.Parameters)
		require.NoError(t, err)
		require.JSONEq(t, inputSchema, string(parameters))
	})

	t.Run("defer_loading reaches the backend on the function", func(t *testing.T) {
		var tool anthropic.ToolUnion
		require.NoError(t, json.Unmarshal([]byte(`{"name":"zebra_lookup","input_schema":{"type":"object"},"defer_loading":true}`), &tool))

		encoded, err := json.Marshal(anthropicToolsToOpenAI([]anthropic.ToolUnion{tool}))
		require.NoError(t, err)
		//nolint:testifylint // The wire bytes are the property under test.
		assert.Equal(t, `[{"type":"function","function":{"name":"zebra_lookup","defer_loading":true,"parameters":{"type":"object"}}}]`, string(encoded))
	})

	t.Run("a tool that is not deferred carries no defer_loading", func(t *testing.T) {
		for _, body := range []string{
			`{"name":"Bash","input_schema":{"type":"object"}}`,
			`{"name":"Bash","input_schema":{"type":"object"},"defer_loading":false}`,
		} {
			var tool anthropic.ToolUnion
			require.NoError(t, json.Unmarshal([]byte(body), &tool))

			encoded, err := json.Marshal(anthropicToolsToOpenAI([]anthropic.ToolUnion{tool}))
			require.NoError(t, err)
			//nolint:testifylint // The wire bytes are the property under test.
			assert.Equal(t, `[{"type":"function","function":{"name":"Bash","parameters":{"type":"object"}}}]`, string(encoded))
		}
	})
}

func TestAnthropicToolChoiceToOpenAI(t *testing.T) {
	tests := []struct {
		name      string
		tc        anthropic.ToolChoice
		hasTools  bool
		expectNil bool
		expectVal any
	}{
		{
			name:      "zero value tool choice returns nil",
			tc:        anthropic.ToolChoice{},
			hasTools:  true,
			expectNil: true,
		},
		{
			name:      "no tools returns nil even with valid choice",
			tc:        anthropic.ToolChoice{Auto: &anthropic.ToolChoiceAuto{Type: "auto"}},
			hasTools:  false,
			expectNil: true,
		},
		{
			name:      "auto maps to auto",
			tc:        anthropic.ToolChoice{Auto: &anthropic.ToolChoiceAuto{Type: "auto"}},
			hasTools:  true,
			expectVal: string(openai.ToolChoiceTypeAuto),
		},
		{
			name:      "none maps to none",
			tc:        anthropic.ToolChoice{None: &anthropic.ToolChoiceNone{Type: "none"}},
			hasTools:  true,
			expectVal: string(openai.ToolChoiceTypeNone),
		},
		{
			name:      "any maps to required",
			tc:        anthropic.ToolChoice{Any: &anthropic.ToolChoiceAny{Type: "any"}},
			hasTools:  true,
			expectVal: string(openai.ToolChoiceTypeRequired),
		},
		{
			name:     "tool type with name maps to named tool choice",
			tc:       anthropic.ToolChoice{Tool: &anthropic.ToolChoiceTool{Type: "tool", Name: "search"}},
			hasTools: true,
			expectVal: openai.ChatCompletionNamedToolChoice{
				Type:     openai.ToolTypeFunction,
				Function: openai.ChatCompletionNamedToolChoiceFunction{Name: "search"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := anthropicToolChoiceToOpenAI(tt.tc, tt.hasTools)
			if tt.expectNil {
				assert.Nil(t, result)
				return
			}
			require.NotNil(t, result)
			assert.Equal(t, tt.expectVal, result.Value)
		})
	}
}

func TestOpenAIResponseToAnthropic(t *testing.T) {
	t.Run("text content response", func(t *testing.T) {
		content := "Hello from the model!"
		resp := &openai.ChatCompletionResponse{
			ID:    "chatcmpl-123",
			Model: "gpt-4o",
			Choices: []openai.ChatCompletionResponseChoice{
				{
					FinishReason: openai.ChatCompletionChoicesFinishReasonStop,
					Message: openai.ChatCompletionResponseChoiceMessage{
						Content: &content,
						Role:    "assistant",
					},
				},
			},
			Usage: openai.Usage{PromptTokens: 10, CompletionTokens: 20},
		}
		result := openAIResponseToAnthropic(resp, "gpt-4o")
		assert.Equal(t, "chatcmpl-123", result.ID)
		assert.Equal(t, "gpt-4o", result.Model)
		require.Len(t, result.Content, 1)
		require.NotNil(t, result.Content[0].Text)
		assert.Equal(t, "Hello from the model!", result.Content[0].Text.Text)
		require.NotNil(t, result.StopReason)
		assert.Equal(t, anthropic.StopReasonEndTurn, *result.StopReason)
		require.NotNil(t, result.Usage)
		assert.Equal(t, float64(10), result.Usage.InputTokens)
		assert.Equal(t, float64(20), result.Usage.OutputTokens)
	})

	t.Run("empty string content not added to blocks", func(t *testing.T) {
		empty := ""
		resp := &openai.ChatCompletionResponse{
			Choices: []openai.ChatCompletionResponseChoice{
				{
					FinishReason: openai.ChatCompletionChoicesFinishReasonStop,
					Message:      openai.ChatCompletionResponseChoiceMessage{Content: &empty},
				},
			},
		}
		result := openAIResponseToAnthropic(resp, "test-model")
		require.NotNil(t, result.Content)
		assert.Empty(t, result.Content)
	})

	t.Run("nil content not added to blocks", func(t *testing.T) {
		resp := &openai.ChatCompletionResponse{
			Choices: []openai.ChatCompletionResponseChoice{
				{
					FinishReason: openai.ChatCompletionChoicesFinishReasonStop,
					Message:      openai.ChatCompletionResponseChoiceMessage{Content: nil},
				},
			},
		}
		result := openAIResponseToAnthropic(resp, "test-model")
		require.NotNil(t, result.Content)
		assert.Empty(t, result.Content)
	})

	t.Run("length-truncated response with no text serializes content as an empty array", func(t *testing.T) {
		// A response cut off at max_tokens before any text or tool call (a reasoning model
		// whose budget went to reasoning ends this way) carries no content blocks. Anthropic
		// clients iterate content unconditionally, so it must serialize as [], never null.
		resp := &openai.ChatCompletionResponse{
			ID:    "chatcmpl-length-no-text",
			Model: "z-ai/glm-5.3",
			Choices: []openai.ChatCompletionResponseChoice{
				{
					FinishReason: openai.ChatCompletionChoicesFinishReasonLength,
					Message:      openai.ChatCompletionResponseChoiceMessage{Role: "assistant"},
				},
			},
			Usage: openai.Usage{PromptTokens: 14, CompletionTokens: 64},
		}
		result := openAIResponseToAnthropic(resp, "z-ai/glm-5.3")
		require.NotNil(t, result.StopReason)
		assert.Equal(t, anthropic.StopReasonMaxTokens, *result.StopReason)
		body, err := json.Marshal(result)
		require.NoError(t, err)
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &fields))
		assert.Equal(t, "[]", string(fields["content"]))
	})

	t.Run("tool call response", func(t *testing.T) {
		callID := "call-abc"
		resp := &openai.ChatCompletionResponse{
			Choices: []openai.ChatCompletionResponseChoice{
				{
					FinishReason: openai.ChatCompletionChoicesFinishReasonToolCalls,
					Message: openai.ChatCompletionResponseChoiceMessage{
						ToolCalls: []openai.ChatCompletionMessageToolCallParam{
							{
								ID: &callID,
								Function: openai.ChatCompletionMessageToolCallFunctionParam{
									Name:      "get_weather",
									Arguments: `{"location":"NYC"}`,
								},
							},
						},
					},
				},
			},
		}
		result := openAIResponseToAnthropic(resp, "test-model")
		require.Len(t, result.Content, 1)
		require.NotNil(t, result.Content[0].Tool)
		assert.Equal(t, "call-abc", result.Content[0].Tool.ID)
		assert.Equal(t, "get_weather", result.Content[0].Tool.Name)
		assert.Equal(t, map[string]any{"location": "NYC"}, result.Content[0].Tool.Input)
		require.NotNil(t, result.StopReason)
		assert.Equal(t, anthropic.StopReasonToolUse, *result.StopReason)
	})

	t.Run("malformed tool call arguments becomes empty map", func(t *testing.T) {
		resp := &openai.ChatCompletionResponse{
			Choices: []openai.ChatCompletionResponseChoice{
				{
					FinishReason: openai.ChatCompletionChoicesFinishReasonToolCalls,
					Message: openai.ChatCompletionResponseChoiceMessage{
						ToolCalls: []openai.ChatCompletionMessageToolCallParam{
							{
								Function: openai.ChatCompletionMessageToolCallFunctionParam{
									Name:      "broken_tool",
									Arguments: `{invalid json`,
								},
							},
						},
					},
				},
			},
		}
		result := openAIResponseToAnthropic(resp, "test-model")
		require.Len(t, result.Content, 1)
		require.NotNil(t, result.Content[0].Tool)
		assert.Equal(t, map[string]any{}, result.Content[0].Tool.Input)
	})

	t.Run("missing tool call ID becomes empty string", func(t *testing.T) {
		resp := &openai.ChatCompletionResponse{
			Choices: []openai.ChatCompletionResponseChoice{
				{
					FinishReason: openai.ChatCompletionChoicesFinishReasonToolCalls,
					Message: openai.ChatCompletionResponseChoiceMessage{
						ToolCalls: []openai.ChatCompletionMessageToolCallParam{
							{
								ID: nil,
								Function: openai.ChatCompletionMessageToolCallFunctionParam{
									Name:      "my_tool",
									Arguments: `{}`,
								},
							},
						},
					},
				},
			},
		}
		result := openAIResponseToAnthropic(resp, "test-model")
		require.Len(t, result.Content, 1)
		assert.Empty(t, result.Content[0].Tool.ID)
	})

	t.Run("no choices produces empty content and no stop reason", func(t *testing.T) {
		resp := &openai.ChatCompletionResponse{
			ID:    "chatcmpl-empty",
			Model: "gpt-4o",
			Usage: openai.Usage{PromptTokens: 5},
		}
		result := openAIResponseToAnthropic(resp, "gpt-4o")
		require.NotNil(t, result.Content)
		assert.Empty(t, result.Content)
		assert.Nil(t, result.StopReason)
		assert.Equal(t, float64(5), result.Usage.InputTokens)
	})
}

func TestOpenAIFinishReasonToAnthropic(t *testing.T) {
	tests := []struct {
		reason   openai.ChatCompletionChoicesFinishReason
		expected anthropic.StopReason
	}{
		{openai.ChatCompletionChoicesFinishReasonStop, anthropic.StopReasonEndTurn},
		{openai.ChatCompletionChoicesFinishReasonLength, anthropic.StopReasonMaxTokens},
		{openai.ChatCompletionChoicesFinishReasonToolCalls, anthropic.StopReasonToolUse},
		{openai.ChatCompletionChoicesFinishReasonContentFilter, anthropic.StopReasonRefusal},
		{"function_call", anthropic.StopReasonEndTurn},
		{"", anthropic.StopReasonEndTurn},
	}
	for _, tt := range tests {
		t.Run(string(tt.reason), func(t *testing.T) {
			assert.Equal(t, tt.expected, openAIFinishReasonToAnthropic(tt.reason))
		})
	}
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_TextStreaming(t *testing.T) {
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "claude-3",
	}

	// OpenAI SSE input: text streaming with usage chunk and [DONE].
	// Chunk 1: first delta with text → emits message_start, content_block_start, content_block_delta
	// Chunk 2: finish_reason → stores stop reason
	// Chunk 3: usage-only → emits content_block_stop, message_delta, message_stop
	// [DONE]: skipped
	input := "data: {\"id\":\"chatcmpl-abc\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hello\"}}],\"model\":\"gpt-4o\"}\n\n" +
		"data: {\"id\":\"chatcmpl-abc\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" world\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"chatcmpl-abc\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"chatcmpl-abc\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n" +
		"data: [DONE]\n\n"

	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, true)
	require.NoError(t, err)

	events := parseSSEEventsFromBytes(out)
	// 7 events: message_start, content_block_start, content_block_delta x2, content_block_stop, message_delta, message_stop
	require.Len(t, events, 7)

	assert.Equal(t, "message_start", events[0].eventType)
	require.JSONEq(t, `{
		"type":"message_start",
		"message":{
			"id":"chatcmpl-abc",
			"type":"message",
			"role":"assistant",
			"content":[],
			"model":"gpt-4o",
			"stop_reason":null,
			"stop_sequence":null,
			"usage":{"input_tokens":0,"output_tokens":0}
		}
	}`, events[0].data)

	assert.Equal(t, "content_block_start", events[1].eventType)
	require.JSONEq(t, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`, events[1].data)

	assert.Equal(t, "content_block_delta", events[2].eventType)
	require.JSONEq(t, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`, events[2].data)

	assert.Equal(t, "content_block_delta", events[3].eventType)
	require.JSONEq(t, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}`, events[3].data)

	assert.Equal(t, "content_block_stop", events[4].eventType)
	require.JSONEq(t, `{"type":"content_block_stop","index":0}`, events[4].data)

	assert.Equal(t, "message_delta", events[5].eventType)
	require.JSONEq(t, `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":10,"output_tokens":5}}`, events[5].data)

	assert.Equal(t, "message_stop", events[6].eventType)
	require.JSONEq(t, `{"type":"message_stop"}`, events[6].data)
}

// TestOpenAIStreamToAnthropicState_ProcessBuffer_CachedTokens is a regression test guarding
// against double-counting OpenAI's cached_tokens/cache_write_tokens (a breakdown
// within prompt_tokens) as if they were additive, Anthropic-native cache usage fields.
func TestOpenAIStreamToAnthropicState_ProcessBuffer_CachedTokens(t *testing.T) {
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "claude-3",
	}

	const (
		promptTokens        = 190_000
		cachedTokens        = 185_000
		cacheCreationTokens = 3_000
		completionTokens    = 800
	)

	input := fmt.Sprintf(
		"data: {\"id\":\"chatcmpl-cache\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hi\"}}],\"model\":\"gpt-4o\"}\n\n"+
			"data: {\"id\":\"chatcmpl-cache\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: {\"id\":\"chatcmpl-cache\",\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"prompt_tokens_details\":{\"cached_tokens\":%d,\"cache_write_tokens\":%d}}}\n\n"+
			"data: [DONE]\n\n",
		promptTokens, completionTokens, cachedTokens, cacheCreationTokens,
	)

	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, true)
	require.NoError(t, err)

	msg := accumulateAnthropicMessage(t, out)

	totalReportedInputTokens := msg.Usage.InputTokens + msg.Usage.CacheReadInputTokens + msg.Usage.CacheCreationInputTokens
	assert.Equal(t, int64(promptTokens), totalReportedInputTokens,
		"total input tokens must equal the real prompt_tokens, not be inflated by double-counting the cached portion")
	assert.Equal(t, int64(completionTokens), msg.Usage.OutputTokens)

	total, ok := state.tokenUsage.InputTokens()
	require.True(t, ok)
	assert.LessOrEqual(t, total, uint32(promptTokens),
		"internal TokenUsage must not inflate the input token count beyond the real prompt size")
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_ToolCallStreaming(t *testing.T) {
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "claude-3",
	}

	// Chunk 1: new tool call start → emits message_start, content_block_start (tool_use)
	// Chunk 2: tool argument delta → emits content_block_delta (input_json_delta)
	// Chunk 3: finish_reason=tool_calls → stores stop reason
	// Chunk 4: usage → emits content_block_stop, message_delta (stop_reason=tool_use), message_stop
	input := "data: {\"id\":\"chatcmpl-def\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call-xyz\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"\"},\"type\":\"function\"}]}}],\"model\":\"gpt-4o\"}\n\n" +
		"data: {\"id\":\"chatcmpl-def\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":null,\"function\":{\"name\":\"\",\"arguments\":\"{\\\"city\\\":\\\"NYC\\\"}\"}}]}}]}\n\n" +
		"data: {\"id\":\"chatcmpl-def\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: {\"id\":\"chatcmpl-def\",\"choices\":[],\"usage\":{\"prompt_tokens\":15,\"completion_tokens\":10}}\n\n" +
		"data: [DONE]\n\n"

	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, true)
	require.NoError(t, err)

	events := parseSSEEventsFromBytes(out)
	// 6 events: message_start, content_block_start, content_block_delta, content_block_stop, message_delta, message_stop
	require.Len(t, events, 6)

	assert.Equal(t, "message_start", events[0].eventType)

	assert.Equal(t, "content_block_start", events[1].eventType)
	require.JSONEq(t, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call-xyz","name":"get_weather","input":{}}}`, events[1].data)

	assert.Equal(t, "content_block_delta", events[2].eventType)
	require.JSONEq(t, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"NYC\"}"}}`, events[2].data)

	assert.Equal(t, "content_block_stop", events[3].eventType)
	require.JSONEq(t, `{"type":"content_block_stop","index":0}`, events[3].data)

	assert.Equal(t, "message_delta", events[4].eventType)
	require.JSONEq(t, `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"input_tokens":15,"output_tokens":10}}`, events[4].data)

	assert.Equal(t, "message_stop", events[5].eventType)
	require.JSONEq(t, `{"type":"message_stop"}`, events[5].data)
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_EndOfStreamClosing(t *testing.T) {
	// Verify endOfStream triggers closing events when no usage chunk is present.
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "test-model",
	}

	input := "data: {\"id\":\"chatcmpl-eos\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hi\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"

	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, true)
	require.NoError(t, err)

	events := parseSSEEventsFromBytes(out)
	require.GreaterOrEqual(t, len(events), 4)

	// Last event must be message_stop.
	assert.Equal(t, "message_stop", events[len(events)-1].eventType)

	// Find message_delta and verify stop_reason defaults to end_turn.
	var msgDeltaData string
	for _, e := range events {
		if e.eventType == "message_delta" {
			msgDeltaData = e.data
			break
		}
	}
	require.NotEmpty(t, msgDeltaData)
	require.JSONEq(t, `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":0}}`, msgDeltaData)
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_EmptyInput(t *testing.T) {
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "test-model",
	}

	var out []byte
	_, err := state.processBuffer(&out, false)
	require.NoError(t, err)
	assert.Empty(t, out)
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_SkipsDoneMarker(t *testing.T) {
	// Ensure [DONE] marker does not cause errors or spurious events.
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "test-model",
	}

	input := "data: [DONE]\n\n"
	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, false)
	require.NoError(t, err)
	// No events should be emitted for just [DONE].
	assert.Empty(t, out)
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_MalformedChunkSkipped(t *testing.T) {
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "test-model",
	}

	// A malformed JSON chunk should be silently skipped, no error.
	input := "data: {not valid json}\n\n"
	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, false)
	require.NoError(t, err)
}

func TestOpenAIStreamToAnthropicState_handleToolCallDelta_OpenBlock(t *testing.T) {
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		hasOpenBlock: true,
		blockIndex:   0,
	}
	toolID := "test_id"
	toolCall := &openai.ChatCompletionChunkChoiceDeltaToolCall{
		Index: 5,
		ID:    &toolID,
		Function: openai.ChatCompletionMessageToolCallFunctionParam{
			Name:      "test",
			Arguments: "test_args",
		},
	}

	var out []byte
	err := state.handleToolCallDelta(toolCall, &out)
	require.NoError(t, err)
	require.Equal(t, 1, state.blockIndex)
}

func TestOpenAIStreamToAnthropicState_handleChunk_ZeroLen(t *testing.T) {
	state := &openAIStreamToAnthropicState{}

	chunk := &openai.ChatCompletionResponseChunk{
		Choices: []openai.ChatCompletionResponseChunkChoice{},
		Usage:   nil,
	}
	var out []byte
	err := state.handleChunk(chunk, &out)
	require.NoError(t, err)
}

// assistantWire converts one Anthropic assistant message and returns the JSON
// the OpenAI backend receives for it.
func assistantWire(t *testing.T, blocks ...anthropic.ContentBlockParam) string {
	t.Helper()
	msgs := appendAnthropicAssistantMessage(nil, anthropic.MessageParam{
		Role:    anthropic.MessageRoleAssistant,
		Content: anthropic.MessageContent{Array: blocks},
	})
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].OfAssistant)
	raw, err := json.Marshal(msgs[0].OfAssistant)
	require.NoError(t, err)
	return string(raw)
}

func TestAppendAnthropicAssistantMessage_ThinkingPlusText(t *testing.T) {
	// Thinking rides the message-level reasoning field; only the text is
	// content. A {"type":"thinking"} content part would reach the model as
	// part of its visible answer on vLLM. The signature does not survive
	// translation to an OpenAI backend.
	wire := assistantWire(t,
		anthropic.ContentBlockParam{Thinking: &anthropic.ThinkingBlockParam{Type: "thinking", Thinking: "I should write a simple example.", Signature: "sig_abc123"}},
		anthropic.ContentBlockParam{Text: &anthropic.TextBlockParam{Type: "text", Text: "Sure! Here is the code."}},
	)
	assert.JSONEq(t, `{"role":"assistant","content":"Sure! Here is the code.","reasoning":"I should write a simple example."}`, wire)
}

func TestAppendAnthropicAssistantMessage_ThinkingOnly(t *testing.T) {
	// A thinking-only message carries no content parts at all, so it cannot
	// trip vLLM's content-part validation (BLA-3379).
	wire := assistantWire(t,
		anthropic.ContentBlockParam{Thinking: &anthropic.ThinkingBlockParam{Type: "thinking", Thinking: "Just thinking...", Signature: "sig_xyz"}},
	)
	assert.JSONEq(t, `{"role":"assistant","content":null,"reasoning":"Just thinking..."}`, wire)
}

func TestAppendAnthropicAssistantMessage_ThinkingPlusToolUse(t *testing.T) {
	// The Claude Code agent-loop shape: thinking, then a tool call.
	wire := assistantWire(t,
		anthropic.ContentBlockParam{Thinking: &anthropic.ThinkingBlockParam{Type: "thinking", Thinking: "I need to call the calculator.", Signature: "sig_tool"}},
		anthropic.ContentBlockParam{ToolUse: &anthropic.ToolUseBlockParam{Type: "tool_use", ID: "call_001", Name: "calculator", Input: map[string]any{"expression": "2+2"}}},
	)
	assert.JSONEq(t, `{
		"role":"assistant",
		"content":null,
		"reasoning":"I need to call the calculator.",
		"tool_calls":[{"id":"call_001","type":"function","function":{"name":"calculator","arguments":"{\"expression\":\"2+2\"}"}}]
	}`, wire)
}

func TestAppendAnthropicAssistantMessage_MultipleThinkingBlocks(t *testing.T) {
	// Interleaved thinking blocks join, in order, into the one reasoning field.
	wire := assistantWire(t,
		anthropic.ContentBlockParam{Thinking: &anthropic.ThinkingBlockParam{Type: "thinking", Thinking: "First thought.", Signature: "s1"}},
		anthropic.ContentBlockParam{Text: &anthropic.TextBlockParam{Type: "text", Text: "Done."}},
		anthropic.ContentBlockParam{Thinking: &anthropic.ThinkingBlockParam{Type: "thinking", Thinking: "Second thought.", Signature: "s2"}},
	)
	assert.JSONEq(t, `{"role":"assistant","content":"Done.","reasoning":"First thought.\nSecond thought."}`, wire)
}

func TestAppendAnthropicAssistantMessage_RedactedThinking(t *testing.T) {
	// Redacted thinking has no OpenAI equivalent; its opaque data replays on
	// the reasoning field, after any plain thinking that precedes it.
	wire := assistantWire(t,
		anthropic.ContentBlockParam{Thinking: &anthropic.ThinkingBlockParam{Type: "thinking", Thinking: "Thinking...", Signature: "sig_think"}},
		anthropic.ContentBlockParam{RedactedThinking: &anthropic.RedactedThinkingBlockParam{Type: "redacted_thinking", Data: "BASE64_OPAQUE_DATA"}},
		anthropic.ContentBlockParam{Text: &anthropic.TextBlockParam{Type: "text", Text: "Hi!"}},
	)
	assert.JSONEq(t, `{"role":"assistant","content":"Hi!","reasoning":"Thinking...\nBASE64_OPAQUE_DATA"}`, wire)
}

func TestAppendAnthropicAssistantMessage_RedactedThinkingOnly(t *testing.T) {
	wire := assistantWire(t,
		anthropic.ContentBlockParam{RedactedThinking: &anthropic.RedactedThinkingBlockParam{Type: "redacted_thinking", Data: "OPAQUE"}},
	)
	assert.JSONEq(t, `{"role":"assistant","content":null,"reasoning":"OPAQUE"}`, wire)
}

func TestAppendAnthropicAssistantMessage_NoThinkingUnchanged(t *testing.T) {
	// text-only messages still use plain string content (backward compatibility)
	msg := anthropic.MessageParam{
		Role: anthropic.MessageRoleAssistant,
		Content: anthropic.MessageContent{
			Array: []anthropic.ContentBlockParam{
				{Text: &anthropic.TextBlockParam{Type: "text", Text: "Hello!"}},
			},
		},
	}
	msgs := appendAnthropicAssistantMessage(nil, msg)
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].OfAssistant)

	// Should still be a plain string, not a structured array
	strVal, ok := msgs[0].OfAssistant.Content.Value.(string)
	require.True(t, ok, "expected string content for text-only message, got %T", msgs[0].OfAssistant.Content.Value)
	assert.Equal(t, "Hello!", strVal)
}

func TestBuildOpenAIChatCompletionRequest_ThinkingConfig(t *testing.T) {
	enabled := func(budget float64) *anthropic.Thinking {
		return &anthropic.Thinking{Enabled: &anthropic.ThinkingEnabled{Type: "enabled", BudgetTokens: budget}}
	}
	disabled := &anthropic.Thinking{Disabled: &anthropic.ThinkingDisabled{Type: "disabled"}}
	adaptive := &anthropic.Thinking{Adaptive: &anthropic.ThinkingAdaptive{Type: "adaptive"}}
	effort := func(e anthropic.OutputConfigEffort) *anthropic.OutputConfig {
		return &anthropic.OutputConfig{Effort: e}
	}
	tests := []struct {
		name         string
		thinking     *anthropic.Thinking
		outputConfig *anthropic.OutputConfig
		effort       openai.ReasoningEffort
	}{
		{name: "no thinking config", thinking: nil, effort: ""},
		{name: "effort without thinking config", thinking: nil, outputConfig: effort("high"), effort: ""},
		{name: "disabled", thinking: disabled, effort: openai.ReasoningEffortNone},
		{name: "disabled ignores effort", thinking: disabled, outputConfig: effort("high"), effort: openai.ReasoningEffortNone},
		{name: "enabled budget 1023", thinking: enabled(1023), effort: openai.ReasoningEffortLow},
		{name: "enabled budget 1024", thinking: enabled(1024), effort: openai.ReasoningEffortLow},
		{name: "enabled budget 8191", thinking: enabled(8191), effort: openai.ReasoningEffortLow},
		{name: "enabled budget 8192", thinking: enabled(8192), effort: openai.ReasoningEffortMedium},
		{name: "enabled budget 16383", thinking: enabled(16383), effort: openai.ReasoningEffortMedium},
		{name: "enabled budget 16384", thinking: enabled(16384), effort: openai.ReasoningEffortHigh},
		{name: "enabled budget 31999", thinking: enabled(31999), effort: openai.ReasoningEffortHigh},
		{name: "enabled budget decides over effort", thinking: enabled(1024), outputConfig: effort("max"), effort: openai.ReasoningEffortLow},
		{name: "adaptive without effort leaves the model to decide", thinking: adaptive, effort: ""},
		{name: "adaptive with empty output_config", thinking: adaptive, outputConfig: &anthropic.OutputConfig{}, effort: ""},
		{name: "adaptive effort low", thinking: adaptive, outputConfig: effort("low"), effort: openai.ReasoningEffortLow},
		{name: "adaptive effort medium", thinking: adaptive, outputConfig: effort("medium"), effort: openai.ReasoningEffortMedium},
		{name: "adaptive effort high", thinking: adaptive, outputConfig: effort("high"), effort: openai.ReasoningEffortHigh},
		{name: "adaptive effort xhigh", thinking: adaptive, outputConfig: effort("xhigh"), effort: openai.ReasoningEffortXhigh},
		{name: "adaptive effort max", thinking: adaptive, outputConfig: effort("max"), effort: openai.ReasoningEffortMax},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := &anthropic.MessagesRequest{
				Model:        "claude-3",
				MaxTokens:    32000,
				Messages:     []anthropic.MessageParam{{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Think hard"}}},
				Thinking:     tt.thinking,
				OutputConfig: tt.outputConfig,
			}
			req, err := buildOpenAIChatCompletionRequest(body, "")
			require.NoError(t, err)
			assert.Equal(t, tt.effort, req.ReasoningEffort)
			assert.Nil(t, req.Thinking, "the vLLM request carries reasoning_effort only")
		})
	}

	t.Run("adaptive with an unknown effort is an invalid request", func(t *testing.T) {
		body := &anthropic.MessagesRequest{
			Model:        "claude-3",
			MaxTokens:    32000,
			Messages:     []anthropic.MessageParam{{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: "Think hard"}}},
			Thinking:     adaptive,
			OutputConfig: effort("minimal"),
		}
		_, err := buildOpenAIChatCompletionRequest(body, "")
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
		assert.Contains(t, err.Error(), `"minimal"`)
	})
}

func TestAppendAnthropicUserMessage_Base64Image(t *testing.T) {
	// base64 image → image_url with data URI
	msg := anthropic.MessageParam{
		Role: anthropic.MessageRoleUser,
		Content: anthropic.MessageContent{
			Array: []anthropic.ContentBlockParam{
				{Text: &anthropic.TextBlockParam{Type: "text", Text: "Describe this image"}},
				{Image: &anthropic.ImageBlockParam{
					Type: "image",
					Source: anthropic.ImageSource{
						Base64: &anthropic.Base64ImageSource{Type: "base64", MediaType: "image/jpeg", Data: "iVBORw0KGgo="},
					},
				}},
			},
		},
	}
	msgs := appendAnthropicUserMessage(nil, msg, "", nil)
	// Should have 1 user message (no tool results)
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].OfUser)

	// Content should be a structured array with text + image_url parts
	parts, ok := msgs[0].OfUser.Content.Value.([]openai.ChatCompletionContentPartUserUnionParam)
	require.True(t, ok, "expected structured content parts, got %T", msgs[0].OfUser.Content.Value)
	require.Len(t, parts, 2)

	// First part: text
	require.NotNil(t, parts[0].OfText)
	assert.Equal(t, "Describe this image", parts[0].OfText.Text)

	// Second part: image_url
	require.NotNil(t, parts[1].OfImageURL)
	assert.Equal(t, "data:image/jpeg;base64,iVBORw0KGgo=", parts[1].OfImageURL.ImageURL.URL)
}

func TestAppendAnthropicUserMessage_URLImage(t *testing.T) {
	// URL image → image_url with URL passthrough
	msg := anthropic.MessageParam{
		Role: anthropic.MessageRoleUser,
		Content: anthropic.MessageContent{
			Array: []anthropic.ContentBlockParam{
				{Text: &anthropic.TextBlockParam{Type: "text", Text: "What is this?"}},
				{Image: &anthropic.ImageBlockParam{
					Type: "image",
					Source: anthropic.ImageSource{
						URL: &anthropic.URLImageSource{Type: "url", URL: "https://example.com/cat.png"},
					},
				}},
			},
		},
	}
	msgs := appendAnthropicUserMessage(nil, msg, "", nil)
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].OfUser)

	parts, ok := msgs[0].OfUser.Content.Value.([]openai.ChatCompletionContentPartUserUnionParam)
	require.True(t, ok)
	require.Len(t, parts, 2)
	require.NotNil(t, parts[1].OfImageURL)
	assert.Equal(t, "https://example.com/cat.png", parts[1].OfImageURL.ImageURL.URL)
}

func TestAppendAnthropicUserMessage_TextOnly(t *testing.T) {
	// text-only user message still uses plain string content (backward compat)
	msg := anthropic.MessageParam{
		Role:    anthropic.MessageRoleUser,
		Content: anthropic.MessageContent{Text: "Hello"},
	}
	msgs := appendAnthropicUserMessage(nil, msg, "", nil)
	require.Len(t, msgs, 1)
	require.NotNil(t, msgs[0].OfUser)
	assert.Equal(t, "Hello", msgs[0].OfUser.Content.Value)
}

func TestOpenAIResponseToAnthropic_ThinkingBlocks(t *testing.T) {
	content := "Here is the answer."
	resp := &openai.ChatCompletionResponse{
		ID:    "chatcmpl-think",
		Model: "gpt-4o",
		Choices: []openai.ChatCompletionResponseChoice{
			{
				FinishReason: openai.ChatCompletionChoicesFinishReasonStop,
				Message: openai.ChatCompletionResponseChoiceMessage{
					Content: &content,
					Role:    "assistant",
					ThinkingBlocks: []openai.ThinkingBlock{
						{Type: "thinking", Thinking: "Let me reason about this...", Signature: "sig_123"},
					},
				},
			},
		},
		Usage: openai.Usage{PromptTokens: 10, CompletionTokens: 20},
	}
	result := openAIResponseToAnthropic(resp, "gpt-4o")

	// Should have 2 content blocks: thinking first, then text
	require.Len(t, result.Content, 2)
	require.NotNil(t, result.Content[0].Thinking)
	assert.Equal(t, "thinking", result.Content[0].Thinking.Type)
	assert.Equal(t, "Let me reason about this...", result.Content[0].Thinking.Thinking)
	assert.Equal(t, "sig_123", result.Content[0].Thinking.Signature)

	require.NotNil(t, result.Content[1].Text)
	assert.Equal(t, "Here is the answer.", result.Content[1].Text.Text)
}

func TestOpenAIResponseToAnthropic_RedactedThinkingBlocks(t *testing.T) {
	content := "Answer."
	resp := &openai.ChatCompletionResponse{
		Choices: []openai.ChatCompletionResponseChoice{
			{
				FinishReason: openai.ChatCompletionChoicesFinishReasonStop,
				Message: openai.ChatCompletionResponseChoiceMessage{
					Content: &content,
					Role:    "assistant",
					ThinkingBlocks: []openai.ThinkingBlock{
						{Type: "redacted_thinking", Data: "REDACTED_DATA"},
					},
				},
			},
		},
	}
	result := openAIResponseToAnthropic(resp, "test-model")

	// Should have redacted_thinking block before text
	require.Len(t, result.Content, 2)
	require.NotNil(t, result.Content[0].RedactedThinking)
	assert.Equal(t, "redacted_thinking", result.Content[0].RedactedThinking.Type)
	assert.Equal(t, "REDACTED_DATA", result.Content[0].RedactedThinking.Data)

	require.NotNil(t, result.Content[1].Text)
	assert.Equal(t, "Answer.", result.Content[1].Text.Text)
}

func TestOpenAIResponseToAnthropic_ThinkingBeforeText(t *testing.T) {
	// Verify thinking blocks appear before text in the content array
	content := "Result text"
	resp := &openai.ChatCompletionResponse{
		Choices: []openai.ChatCompletionResponseChoice{
			{
				Message: openai.ChatCompletionResponseChoiceMessage{
					Content: &content,
					ThinkingBlocks: []openai.ThinkingBlock{
						{Type: "thinking", Thinking: "step 1", Signature: "s1"},
						{Type: "thinking", Thinking: "step 2", Signature: "s2"},
					},
				},
			},
		},
	}
	result := openAIResponseToAnthropic(resp, "model")

	require.Len(t, result.Content, 3)
	// First two should be thinking blocks
	require.NotNil(t, result.Content[0].Thinking)
	require.NotNil(t, result.Content[1].Thinking)
	// Last should be text
	require.NotNil(t, result.Content[2].Text)
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_ThinkingStreaming(t *testing.T) {
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "claude-3",
	}

	// Chunk 1: reasoning content delta → emits message_start, thinking content_block_start, thinking content_block_delta
	// Chunk 2: finish_reason → stores stop reason
	// Chunk 3: usage-only → emits content_block_stop, message_delta, message_stop
	input := `data: {"id":"chatcmpl-think","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":{"text":"Let me think..."}}}],"model":"gpt-4o"}` + "\n\n" +
		`data: {"id":"chatcmpl-think","choices":[{"index":0,"delta":{"reasoning_content":{"text":" More thinking."}},"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"chatcmpl-think","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"id":"chatcmpl-think","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}` + "\n\n" +
		"data: [DONE]\n\n"

	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, true)
	require.NoError(t, err)

	events := parseSSEEventsFromBytes(out)
	// Should have: message_start, content_block_start (thinking), content_block_delta x2 (thinking_delta),
	// content_block_stop, message_delta, message_stop
	require.GreaterOrEqual(t, len(events), 6)

	assert.Equal(t, "message_start", events[0].eventType)
	assert.Equal(t, "content_block_start", events[1].eventType)
	assert.Contains(t, events[1].data, `"thinking"`)
	assert.Equal(t, "content_block_delta", events[2].eventType)
	assert.Contains(t, events[2].data, `"thinking_delta"`)
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_ThinkingThenText(t *testing.T) {
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "claude-3",
	}

	// Chunk 1: reasoning content → thinking block
	// Chunk 2: text content → should close thinking block, open text block
	// Chunk 3: usage
	input := `data: {"id":"chatcmpl-tt","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":{"text":"thinking..."}}}],"model":"gpt-4o"}` + "\n\n" +
		`data: {"id":"chatcmpl-tt","choices":[{"index":0,"delta":{"content":"Hello world"}}]}` + "\n\n" +
		`data: {"id":"chatcmpl-tt","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"id":"chatcmpl-tt","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}` + "\n\n" +
		"data: [DONE]\n\n"

	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, true)
	require.NoError(t, err)

	events := parseSSEEventsFromBytes(out)

	// Find block types in content_block_start events
	var blockStartTypes []string
	for _, e := range events {
		if e.eventType == "content_block_start" {
			if assert.Contains(t, e.data, "content_block") {
				if assert.Contains(t, e.data, `"type"`) {
					// Extract the content block type
					if bytes.Contains([]byte(e.data), []byte(`"thinking"`)) {
						blockStartTypes = append(blockStartTypes, "thinking")
					} else if bytes.Contains([]byte(e.data), []byte(`"text"`)) {
						blockStartTypes = append(blockStartTypes, "text")
					}
				}
			}
		}
	}
	// Should have two content blocks: thinking first, then text
	require.Equal(t, []string{"thinking", "text"}, blockStartTypes)
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_ThinkingThenToolCall(t *testing.T) {
	// Verify that a thinking block is properly closed when a tool call arrives,
	// and that hasThinkingBlock is reset so subsequent text doesn't corrupt state.
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "claude-3",
	}

	input := `data: {"id":"chatcmpl-ttc","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":{"text":"thinking..."}}}],"model":"gpt-4o"}` + "\n\n" +
		`data: {"id":"chatcmpl-ttc","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-1","function":{"name":"get_weather","arguments":""},"type":"function"}]}}]}` + "\n\n" +
		`data: {"id":"chatcmpl-ttc","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":null,"function":{"name":"","arguments":"{\"city\":\"NYC\"}"}}]}}]}` + "\n\n" +
		`data: {"id":"chatcmpl-ttc","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
		`data: {"id":"chatcmpl-ttc","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}` + "\n\n" +
		"data: [DONE]\n\n"

	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, true)
	require.NoError(t, err)

	events := parseSSEEventsFromBytes(out)

	// Should have: message_start, thinking content_block_start, thinking_delta,
	// thinking content_block_stop, tool content_block_start, tool input_json_delta,
	// tool content_block_stop, message_delta, message_stop
	var blockStartTypes []string
	var blockStopCount int
	for _, e := range events {
		if e.eventType == "content_block_start" {
			if bytes.Contains([]byte(e.data), []byte(`"thinking"`)) {
				blockStartTypes = append(blockStartTypes, "thinking")
			} else if bytes.Contains([]byte(e.data), []byte(`"tool_use"`)) {
				blockStartTypes = append(blockStartTypes, "tool_use")
			}
		}
		if e.eventType == "content_block_stop" {
			blockStopCount++
		}
	}
	assert.Equal(t, []string{"thinking", "tool_use"}, blockStartTypes)
	assert.Equal(t, 2, blockStopCount, "should have exactly 2 content_block_stop events (thinking + tool)")
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_TextThenReasoning(t *testing.T) {
	// Edge case: text arrives before reasoning (unlikely but should not corrupt state).
	// The text block must be properly closed before the thinking block opens.
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "claude-3",
	}

	input := `data: {"id":"chatcmpl-tr","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello"}}],"model":"gpt-4o"}` + "\n\n" +
		`data: {"id":"chatcmpl-tr","choices":[{"index":0,"delta":{"reasoning_content":{"text":"thinking after text"}}}]}` + "\n\n" +
		`data: {"id":"chatcmpl-tr","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"id":"chatcmpl-tr","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}` + "\n\n" +
		"data: [DONE]\n\n"

	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, true)
	require.NoError(t, err)

	events := parseSSEEventsFromBytes(out)

	// Verify we get two separate content blocks: text first, then thinking.
	var blockStartTypes []string
	var blockStopCount int
	for _, e := range events {
		if e.eventType == "content_block_start" {
			if bytes.Contains([]byte(e.data), []byte(`"text"`)) {
				blockStartTypes = append(blockStartTypes, "text")
			} else if bytes.Contains([]byte(e.data), []byte(`"thinking"`)) {
				blockStartTypes = append(blockStartTypes, "thinking")
			}
		}
		if e.eventType == "content_block_stop" {
			blockStopCount++
		}
	}
	assert.Equal(t, []string{"text", "thinking"}, blockStartTypes)
	assert.Equal(t, 2, blockStopCount, "both text and thinking blocks should be properly closed")
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_SignatureOnlyChunk(t *testing.T) {
	// Verify that a signature-only chunk (no text) properly opens a thinking block first.
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "claude-3",
	}

	input := `data: {"id":"chatcmpl-so","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":{"signature":"sig_only"}}}],"model":"gpt-4o"}` + "\n\n" +
		`data: {"id":"chatcmpl-so","choices":[{"index":0,"delta":{"content":"Answer"}}]}` + "\n\n" +
		`data: {"id":"chatcmpl-so","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"id":"chatcmpl-so","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}` + "\n\n" +
		"data: [DONE]\n\n"

	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, true)
	require.NoError(t, err)

	events := parseSSEEventsFromBytes(out)

	// Should have a thinking content_block_start before the signature_delta
	var blockStartTypes []string
	for _, e := range events {
		if e.eventType == "content_block_start" {
			if bytes.Contains([]byte(e.data), []byte(`"thinking"`)) {
				blockStartTypes = append(blockStartTypes, "thinking")
			} else if bytes.Contains([]byte(e.data), []byte(`"text"`)) {
				blockStartTypes = append(blockStartTypes, "text")
			}
		}
	}
	assert.Equal(t, []string{"thinking", "text"}, blockStartTypes)
}

func TestOpenAIResponseToAnthropic_ReasoningContentString(t *testing.T) {
	// Some models (Qwen, DeepSeek) return reasoning_content as a plain string.
	content := "The answer is 4."
	resp := &openai.ChatCompletionResponse{
		Choices: []openai.ChatCompletionResponseChoice{
			{
				FinishReason: openai.ChatCompletionChoicesFinishReasonStop,
				Message: openai.ChatCompletionResponseChoiceMessage{
					Content: &content,
					Role:    "assistant",
					ReasoningContent: &openai.ReasoningContentUnion{
						Value: "Let me think step by step...",
					},
				},
			},
		},
	}
	result := openAIResponseToAnthropic(resp, "test-model")

	require.Len(t, result.Content, 2)
	require.NotNil(t, result.Content[0].Thinking)
	assert.Equal(t, "Let me think step by step...", result.Content[0].Thinking.Thinking)
	require.NotNil(t, result.Content[1].Text)
	assert.Equal(t, "The answer is 4.", result.Content[1].Text.Text)
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_SignatureDelta(t *testing.T) {
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "claude-3",
	}

	// Chunk 1: reasoning text → starts thinking block
	// Chunk 2: reasoning signature → emits signature_delta
	// Chunk 3: text content → closes thinking, opens text
	// Chunk 4: usage
	input := `data: {"id":"chatcmpl-sig","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":{"text":"deep thought"}}}],"model":"gpt-4o"}` + "\n\n" +
		`data: {"id":"chatcmpl-sig","choices":[{"index":0,"delta":{"reasoning_content":{"signature":"sig_abc"}}}]}` + "\n\n" +
		`data: {"id":"chatcmpl-sig","choices":[{"index":0,"delta":{"content":"Answer"}}]}` + "\n\n" +
		`data: {"id":"chatcmpl-sig","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"id":"chatcmpl-sig","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}` + "\n\n" +
		"data: [DONE]\n\n"

	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, true)
	require.NoError(t, err)

	events := parseSSEEventsFromBytes(out)

	// Should contain a signature_delta event
	var hasSignatureDelta bool
	for _, e := range events {
		if e.eventType == "content_block_delta" && bytes.Contains([]byte(e.data), []byte(`"signature_delta"`)) {
			hasSignatureDelta = true
			assert.Contains(t, e.data, `"sig_abc"`)
		}
	}
	assert.True(t, hasSignatureDelta, "expected a signature_delta event")
}

func TestOpenAIStreamToAnthropicState_ProcessBuffer_ThinkingBlocks(t *testing.T) {
	// Signatures now ride on delta.thinking_blocks (reasoning_content is a plain
	// string), so a chunk carrying thinking_blocks must round-trip both the thinking
	// text and its signature to the Anthropic protocol.
	state := &openAIStreamToAnthropicState{
		activeTools:  make(map[int64]*streamToolCall),
		requestModel: "claude-3",
	}

	input := `data: {"id":"chatcmpl-tb","choices":[{"index":0,"delta":{"role":"assistant","thinking_blocks":[{"type":"thinking","thinking":"deep thought","signature":"sig_tb"}]}}],"model":"gpt-4o"}` + "\n\n" +
		`data: {"id":"chatcmpl-tb","choices":[{"index":0,"delta":{"content":"Answer"}}]}` + "\n\n" +
		`data: {"id":"chatcmpl-tb","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"id":"chatcmpl-tb","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}` + "\n\n" +
		"data: [DONE]\n\n"

	state.buffer.WriteString(input)

	var out []byte
	_, err := state.processBuffer(&out, true)
	require.NoError(t, err)

	events := parseSSEEventsFromBytes(out)

	var hasThinkingBlock, hasThinkingDelta, hasSignatureDelta bool
	for _, e := range events {
		switch {
		case e.eventType == "content_block_start" && bytes.Contains([]byte(e.data), []byte(`"thinking"`)):
			hasThinkingBlock = true
		case e.eventType == "content_block_delta" && bytes.Contains([]byte(e.data), []byte(`"thinking_delta"`)):
			hasThinkingDelta = true
			assert.Contains(t, e.data, `"deep thought"`)
		case e.eventType == "content_block_delta" && bytes.Contains([]byte(e.data), []byte(`"signature_delta"`)):
			hasSignatureDelta = true
			assert.Contains(t, e.data, `"sig_tb"`)
		}
	}
	assert.True(t, hasThinkingBlock, "expected a thinking content_block_start")
	assert.True(t, hasThinkingDelta, "expected a thinking_delta event")
	assert.True(t, hasSignatureDelta, "expected a signature_delta event")
}

// TestAppendAnthropicAssistantMessage_ToolUseArgumentsAreByteStable pins the
// serialisation of a replayed tool_use block.
//
// A conversation replays every historical tool call on every turn. If the
// arguments JSON is re-ordered between requests the rendered prompt diverges at
// the first tool call and never re-converges, so the backend re-prefills the
// whole conversation body instead of reusing its prefix cache.
//
// Assert on the raw string, not with JSONEq or Contains: both are order
// insensitive and would pass over the exact bug this guards.
func TestAppendAnthropicAssistantMessage_ToolUseArgumentsAreByteStable(t *testing.T) {
	msg := anthropic.MessageParam{
		Role: anthropic.MessageRoleAssistant,
		Content: anthropic.MessageContent{
			Array: []anthropic.ContentBlockParam{
				{ToolUse: &anthropic.ToolUseBlockParam{
					Type: "tool_use", ID: "tool-1", Name: "Write",
					Input: map[string]any{
						"file_path": "/tmp/a.txt",
						"content":   "hello",
						"offset":    float64(1),
						"limit":     float64(2),
						"replace":   true,
					},
				}},
			},
		},
	}

	const want = `{"content":"hello","file_path":"/tmp/a.txt","limit":2,"offset":1,"replace":true}`
	// Map order is randomised per range, so a single call can match by luck.
	// Repeat enough that a regression is caught with near certainty.
	for i := 0; i < 200; i++ {
		msgs := appendAnthropicAssistantMessage(nil, msg)
		require.Len(t, msgs, 1)
		require.NotNil(t, msgs[0].OfAssistant)
		require.Len(t, msgs[0].OfAssistant.ToolCalls, 1)
		//nolint:testifylint // JSONEq is order-insensitive; byte equality is the property under test.
		require.Equal(t, want, msgs[0].OfAssistant.ToolCalls[0].Function.Arguments,
			"tool call arguments must be byte-stable (iteration %d)", i)
	}
}

// TestAnthropicToolsToOpenAI_PreservesGivenOrder makes "someone sorted the tools
// array" a red build.
//
// Chat templates render the tools ahead of the conversation, in the order given,
// so a reordered array moves every byte after the first tool that changed place
// and the backend prefix cache has nothing left to reuse.
func TestAnthropicToolsToOpenAI_PreservesGivenOrder(t *testing.T) {
	in := []anthropic.ToolUnion{
		{Tool: &anthropic.Tool{Type: "custom", Name: "Write"}},
		{Tool: &anthropic.Tool{Type: "custom", Name: "Bash"}},
		{Tool: &anthropic.Tool{Type: "custom", Name: "Read"}},
		{Tool: &anthropic.Tool{Type: "custom", Name: "Edit"}},
	}

	got := anthropicToolsToOpenAI(in)
	require.Len(t, got, 4)
	names := make([]string, 0, len(got))
	for _, tool := range got {
		names = append(names, tool.Function.Name)
	}
	assert.Equal(t, []string{"Write", "Bash", "Read", "Edit"}, names)
}

// TestAnthropicToolsToOpenAI_SchemaBytesVerbatim asserts the input schema reaches
// the backend byte-for-byte.
//
// anthropic.Tool.InputSchema is a json.RawMessage aliased to sonic's
// NoCopyRawMessage, so it is a sub-slice of the original request body and is
// spliced back out unchanged. The existing "schema reaches the backend as sent"
// case uses JSONEq, which is order insensitive and would still pass if the
// schema were round-tripped through a map. This one would not.
func TestAnthropicToolsToOpenAI_SchemaBytesVerbatim(t *testing.T) {
	// Deliberately non-canonical: unsorted keys and interior whitespace.
	const schema = `{"required":["b"],"type":"object","properties":{"b": {"type":"string"},"a":{"type":"number"}},"additionalProperties":false}`

	var tool anthropic.ToolUnion
	require.NoError(t, json.Unmarshal([]byte(`{"type":"custom","name":"t","input_schema":`+schema+`}`), &tool))
	require.NotNil(t, tool.Tool)

	got := anthropicToolsToOpenAI([]anthropic.ToolUnion{tool})
	require.Len(t, got, 1)

	encoded, err := json.Marshal(got[0].Function.Parameters)
	require.NoError(t, err)
	//nolint:testifylint // JSONEq is order-insensitive; byte equality is the property under test.
	assert.Equal(t, schema, string(encoded))
}

// midConversationSystem builds a role "system" entry inside messages, the shape
// Claude Code sends its deferred-tool list, MCP instructions and date in.
func midConversationSystem(text string) anthropic.MessageParam {
	return anthropic.MessageParam{
		Role: "system",
		Content: anthropic.MessageContent{Array: []anthropic.ContentBlockParam{
			{Text: &anthropic.TextBlockParam{Type: "text", Text: text}},
		}},
	}
}

func searchToolUse() anthropic.MessageParam {
	return anthropic.MessageParam{
		Role: anthropic.MessageRoleAssistant,
		Content: anthropic.MessageContent{Array: []anthropic.ContentBlockParam{
			{ToolUse: &anthropic.ToolUseBlockParam{Type: "tool_use", ID: "tu_search", Name: "ToolSearch", Input: map[string]any{"query": "select:zebra_lookup"}}},
		}},
	}
}

func searchToolResult() anthropic.MessageParam {
	return anthropic.MessageParam{
		Role: anthropic.MessageRoleUser,
		Content: anthropic.MessageContent{Array: []anthropic.ContentBlockParam{
			{ToolResult: &anthropic.ToolResultBlockParam{
				Type:      "tool_result",
				ToolUseID: "tu_search",
				Content: &anthropic.ToolResultContent{Array: []anthropic.ToolResultContentItem{
					{ToolReference: &anthropic.ToolReferenceBlockParam{Type: "tool_reference", ToolName: "zebra_lookup"}},
				}},
			}},
		}},
	}
}

func userText(text string) anthropic.MessageParam {
	return anthropic.MessageParam{Role: anthropic.MessageRoleUser, Content: anthropic.MessageContent{Text: text}}
}

func TestAnthropicMessagesToOpenAI_MidConversationSystem(t *testing.T) {
	const reminder = "<system-reminder>\nCTX\n</system-reminder>"

	t.Run("prepended to the next user message", func(t *testing.T) {
		msgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{Messages: []anthropic.MessageParam{
			userText("Hi"), midConversationSystem("CTX"), userText("Next"),
		}})
		require.Len(t, msgs, 2)
		require.NotNil(t, msgs[1].OfUser)
		assert.Equal(t, reminder+"\n\nNext", msgs[1].OfUser.Content.Value)
	})

	t.Run("follows the tool messages of a tool-result-only user message", func(t *testing.T) {
		msgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{Messages: []anthropic.MessageParam{
			userText("Hi"), searchToolUse(), midConversationSystem("CTX"), searchToolResult(),
		}})
		require.Len(t, msgs, 4)
		require.NotNil(t, msgs[2].OfTool)
		require.NotNil(t, msgs[3].OfUser)
		assert.Equal(t, reminder, msgs[3].OfUser.Content.Value)
	})

	t.Run("leads the text of a user message with images", func(t *testing.T) {
		withImage := anthropic.MessageParam{
			Role: anthropic.MessageRoleUser,
			Content: anthropic.MessageContent{Array: []anthropic.ContentBlockParam{
				{Text: &anthropic.TextBlockParam{Type: "text", Text: "Describe"}},
				{Image: &anthropic.ImageBlockParam{Type: "image", Source: anthropic.ImageSource{
					URL: &anthropic.URLImageSource{Type: "url", URL: "https://example.com/cat.png"},
				}}},
			}},
		}
		msgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{Messages: []anthropic.MessageParam{
			midConversationSystem("CTX"), withImage,
		}})
		require.Len(t, msgs, 1)
		parts, ok := msgs[0].OfUser.Content.Value.([]openai.ChatCompletionContentPartUserUnionParam)
		require.True(t, ok, "expected structured content parts, got %T", msgs[0].OfUser.Content.Value)
		require.Len(t, parts, 3)
		assert.Equal(t, reminder, parts[0].OfText.Text)
		assert.Equal(t, "Describe", parts[1].OfText.Text)
		require.NotNil(t, parts[2].OfImageURL)
	})

	t.Run("appended to the preceding user message before an assistant message", func(t *testing.T) {
		msgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{Messages: []anthropic.MessageParam{
			userText("Hi"), midConversationSystem("CTX"), searchToolUse(),
		}})
		require.Len(t, msgs, 2)
		require.NotNil(t, msgs[0].OfUser)
		assert.Equal(t, "Hi\n\n"+reminder, msgs[0].OfUser.Content.Value)
		require.NotNil(t, msgs[1].OfAssistant)
	})

	t.Run("appended to the preceding user message at the end", func(t *testing.T) {
		msgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{Messages: []anthropic.MessageParam{
			userText("Hi"), {Role: "system", Content: anthropic.MessageContent{Text: "CTX"}},
		}})
		require.Len(t, msgs, 1)
		require.NotNil(t, msgs[0].OfUser)
		assert.Equal(t, "Hi\n\n"+reminder, msgs[0].OfUser.Content.Value)
	})

	t.Run("appended as a text part to a preceding user message with images", func(t *testing.T) {
		withImage := anthropic.MessageParam{
			Role: anthropic.MessageRoleUser,
			Content: anthropic.MessageContent{Array: []anthropic.ContentBlockParam{
				{Text: &anthropic.TextBlockParam{Type: "text", Text: "Describe"}},
				{Image: &anthropic.ImageBlockParam{Type: "image", Source: anthropic.ImageSource{
					URL: &anthropic.URLImageSource{Type: "url", URL: "https://example.com/cat.png"},
				}}},
			}},
		}
		msgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{Messages: []anthropic.MessageParam{
			withImage, midConversationSystem("CTX"),
		}})
		require.Len(t, msgs, 1)
		parts, ok := msgs[0].OfUser.Content.Value.([]openai.ChatCompletionContentPartUserUnionParam)
		require.True(t, ok, "expected structured content parts, got %T", msgs[0].OfUser.Content.Value)
		require.Len(t, parts, 3)
		assert.Equal(t, "Describe", parts[0].OfText.Text)
		require.NotNil(t, parts[1].OfImageURL)
		assert.Equal(t, reminder, parts[2].OfText.Text)
	})

	t.Run("its own user message after tool messages", func(t *testing.T) {
		msgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{Messages: []anthropic.MessageParam{
			userText("Hi"), searchToolUse(), searchToolResult(), midConversationSystem("CTX"),
		}})
		require.Len(t, msgs, 4)
		require.NotNil(t, msgs[2].OfTool)
		require.NotNil(t, msgs[3].OfUser)
		assert.Equal(t, reminder, msgs[3].OfUser.Content.Value)
	})

	t.Run("its own user message when nothing precedes it", func(t *testing.T) {
		msgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{
			System:   &anthropic.SystemPrompt{Text: "You are a test agent."},
			Messages: []anthropic.MessageParam{midConversationSystem("CTX"), searchToolUse()},
		})
		require.Len(t, msgs, 3)
		require.NotNil(t, msgs[0].OfSystem)
		require.NotNil(t, msgs[1].OfUser)
		assert.Equal(t, reminder, msgs[1].OfUser.Content.Value)
		require.NotNil(t, msgs[2].OfAssistant)
	})

	t.Run("consecutive system messages each keep their reminder", func(t *testing.T) {
		msgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{Messages: []anthropic.MessageParam{
			midConversationSystem("CTX"), midConversationSystem("MORE"), userText("Next"),
		}})
		require.Len(t, msgs, 1)
		assert.Equal(t,
			reminder+"\n<system-reminder>\nMORE\n</system-reminder>\n\nNext",
			msgs[0].OfUser.Content.Value)
	})

	t.Run("leaves every earlier message unchanged", func(t *testing.T) {
		system := &anthropic.SystemPrompt{Text: "You are a test agent."}
		base := []anthropic.MessageParam{userText("Hi"), searchToolUse(), searchToolResult()}
		extended := append(append([]anthropic.MessageParam{}, base...), midConversationSystem("CTX"), userText("Next"))

		baseMsgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{System: system, Messages: base})
		extendedMsgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{System: system, Messages: extended})
		require.Greater(t, len(extendedMsgs), len(baseMsgs))

		baseJSON, err := json.Marshal(baseMsgs)
		require.NoError(t, err)
		prefixJSON, err := json.Marshal(extendedMsgs[:len(baseMsgs)])
		require.NoError(t, err)
		assert.JSONEq(t, string(baseJSON), string(prefixJSON))
	})

	// Claude Code's own shape: the system entry follows the first user message on every
	// request, as a text block carrying cache_control on the first request and as a
	// plain string on every later one.
	t.Run("Claude Code turns keep their prefix and alternate", func(t *testing.T) {
		system := &anthropic.SystemPrompt{Text: "You are a test agent."}
		ask := anthropic.MessageParam{
			Role: anthropic.MessageRoleUser,
			Content: anthropic.MessageContent{Array: []anthropic.ContentBlockParam{
				{Text: &anthropic.TextBlockParam{Type: "text", Text: "<system-reminder>\nATTRIBUTION\n</system-reminder>"}},
				{Text: &anthropic.TextBlockParam{Type: "text", Text: "Look up the kimi deployment."}},
			}},
		}
		firstSystem := anthropic.MessageParam{
			Role: "system",
			Content: anthropic.MessageContent{Array: []anthropic.ContentBlockParam{
				{Text: &anthropic.TextBlockParam{Type: "text", Text: "CTX", CacheControl: &anthropic.CacheControl{Ephemeral: &anthropic.CacheControlEphemeral{Type: "ephemeral"}}}},
			}},
		}
		laterSystem := anthropic.MessageParam{Role: "system", Content: anthropic.MessageContent{Text: "CTX"}}

		firstMsgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{System: system, Messages: []anthropic.MessageParam{ask, firstSystem}})
		nextMsgs := anthropicMessagesToOpenAI(&anthropic.MessagesRequest{System: system, Messages: []anthropic.MessageParam{
			ask, laterSystem, searchToolUse(), searchToolResult(),
		}})
		require.Greater(t, len(nextMsgs), len(firstMsgs))

		firstJSON, err := json.Marshal(firstMsgs)
		require.NoError(t, err)
		prefixJSON, err := json.Marshal(nextMsgs[:len(firstMsgs)])
		require.NoError(t, err)
		assert.JSONEq(t, string(firstJSON), string(prefixJSON))

		for _, msgs := range [][]openai.ChatCompletionMessageParamUnion{firstMsgs, nextMsgs} {
			for i := 1; i < len(msgs); i++ {
				assert.False(t, msgs[i-1].OfUser != nil && msgs[i].OfUser != nil,
					"user messages %d and %d are consecutive", i-1, i)
			}
		}
	})
}

func TestToolResultToText(t *testing.T) {
	text := func(s string) anthropic.ToolResultContentItem {
		return anthropic.ToolResultContentItem{Text: &anthropic.TextBlockParam{Type: "text", Text: s}}
	}
	ref := func(name string) anthropic.ToolResultContentItem {
		return anthropic.ToolResultContentItem{ToolReference: &anthropic.ToolReferenceBlockParam{Type: "tool_reference", ToolName: name}}
	}
	// The zebra schema is deliberately non-canonical: its bytes must come out as sent.
	deferred := map[string]*anthropic.Tool{
		"zebra_lookup": {
			Name: "zebra_lookup", Description: "Look up a <zebra>.", DeferLoading: ptr.To(true),
			InputSchema: json.RawMessage(`{"required":["q"],"type":"object","properties":{"q": {"type":"string"}}}`),
		},
		"yak_count": {Name: "yak_count", DeferLoading: ptr.To(true), InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	const (
		zebraLine = `{"name":"zebra_lookup","description":"Look up a <zebra>.","parameters":{"required":["q"],"type":"object","properties":{"q": {"type":"string"}}}}`
		yakLine   = `{"name":"yak_count","parameters":{"type":"object"}}`
	)
	tests := []struct {
		name     string
		deferred map[string]*anthropic.Tool
		items    []anthropic.ToolResultContentItem
		want     string
	}{
		{name: "tool_reference names the loaded tool", items: []anthropic.ToolResultContentItem{ref("zebra_lookup")}, want: "Tool loaded: zebra_lookup"},
		{name: "one line per tool_reference", items: []anthropic.ToolResultContentItem{ref("a"), ref("b")}, want: "Tool loaded: a\nTool loaded: b"},
		{name: "tool_reference after text", items: []anthropic.ToolResultContentItem{text("found"), ref("zebra_lookup")}, want: "found\nTool loaded: zebra_lookup"},
		{name: "text items keep their bytes", items: []anthropic.ToolResultContentItem{text("a"), text("b")}, want: "ab"},
		{
			name: "deferred tool_reference carries the tool definition", deferred: deferred,
			items: []anthropic.ToolResultContentItem{ref("zebra_lookup")},
			want:  "<tools>\n" + zebraLine + "\n</tools>",
		},
		{
			name: "deferred tool_references share one block in the given order", deferred: deferred,
			items: []anthropic.ToolResultContentItem{ref("yak_count"), ref("zebra_lookup")},
			want:  "<tools>\n" + yakLine + "\n" + zebraLine + "\n</tools>",
		},
		{
			name: "deferred tool_reference after text", deferred: deferred,
			items: []anthropic.ToolResultContentItem{text("found"), ref("yak_count")},
			want:  "found\n<tools>\n" + yakLine + "\n</tools>",
		},
		{
			name: "tool_reference to a tool that is not deferred keeps its name line", deferred: deferred,
			items: []anthropic.ToolResultContentItem{ref("Bash")},
			want:  "Tool loaded: Bash",
		},
		{
			name: "name lines come before the definitions", deferred: deferred,
			items: []anthropic.ToolResultContentItem{ref("zebra_lookup"), ref("Bash")},
			want:  "Tool loaded: Bash\n<tools>\n" + zebraLine + "\n</tools>",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toolResultToText(&anthropic.ToolResultBlockParam{
				Type: "tool_result", ToolUseID: "tu_1",
				Content: &anthropic.ToolResultContent{Array: tt.items},
			}, tt.deferred)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDeferredAnthropicTools(t *testing.T) {
	var tools []anthropic.ToolUnion
	require.NoError(t, json.Unmarshal([]byte(`[
		{"name":"Bash","input_schema":{"type":"object"}},
		{"name":"Read","input_schema":{"type":"object"},"defer_loading":false},
		{"type":"bash_20250124","name":"bash"},
		{"name":"zebra_lookup","input_schema":{"type":"object"},"defer_loading":true}
	]`), &tools))

	got := deferredAnthropicTools(tools)
	require.Len(t, got, 1)
	require.Contains(t, got, "zebra_lookup")
	assert.Same(t, tools[3].Tool, got["zebra_lookup"])

	assert.Empty(t, deferredAnthropicTools(tools[:3]))
}

// TestBuildOpenAIChatCompletionRequest_ToolLoadKeepsPrefix replays the three requests
// Claude Code sends around two tool searches. On each load it adds the loaded tool to
// tools with defer_loading, re-sorts the deferred tools and moves the non-deferred
// ones ahead of them, and leaves system and every earlier message as they were.
//
// A chat template that honours defer_loading renders only the tools without it ahead
// of the conversation. Those, and every message already sent, must therefore reach
// the backend with the same bytes on each request, or the backend prefix cache has to
// recompute the whole conversation on every tool load.
func TestBuildOpenAIChatCompletionRequest_ToolLoadKeepsPrefix(t *testing.T) {
	const (
		bash        = `{"name":"Bash","description":"Run a command.","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}`
		toolSearch  = `{"name":"ToolSearch","description":"Load deferred tools.","input_schema":{"type":"object","properties":{"query":{"type":"string"}}}}`
		write       = `{"name":"Write","description":"Write a file.","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}`
		placeholder = `{"name":"DeferredToolPlaceholder","description":"Never call this tool.","input_schema":{"type":"object","properties":{}},"defer_loading":true}`
		zebra       = `{"name":"mcp__zoo__zebra_lookup","description":"Look up a zebra.","input_schema":{"type":"object","properties":{"q":{"type":"string"}}},"defer_loading":true}`
		yak         = `{"name":"mcp__zoo__yak_count","description":"Count the yaks.","input_schema":{"type":"object","properties":{"herd":{"type":"string"}}},"defer_loading":true}`

		firstUser    = `{"role":"user","content":[{"type":"text","text":"Look up marty, then count the yaks."}]}`
		context      = `{"role":"system","content":"Deferred tools: mcp__zoo__zebra_lookup, mcp__zoo__yak_count"}`
		searchZebra  = `{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"ToolSearch","input":{"query":"select:mcp__zoo__zebra_lookup"}}]}`
		zebraLoaded  = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":[{"type":"tool_reference","tool_name":"mcp__zoo__zebra_lookup"}]}]}`
		callZebra    = `{"role":"assistant","content":[{"type":"tool_use","id":"tu_2","name":"mcp__zoo__zebra_lookup","input":{"q":"marty"}}]}`
		zebraResult  = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_2","content":[{"type":"text","text":"stripes: 42"}]}]}`
		searchYak    = `{"role":"assistant","content":[{"type":"tool_use","id":"tu_3","name":"ToolSearch","input":{"query":"select:mcp__zoo__yak_count"}}]}`
		yakLoaded    = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_3","content":[{"type":"tool_reference","tool_name":"mcp__zoo__yak_count"}]}]}`
		zebraDefLine = `{"name":"mcp__zoo__zebra_lookup","description":"Look up a zebra.","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}`
	)
	request := func(tools, messages []string) *openai.ChatCompletionRequest {
		t.Helper()
		raw := `{"model":"m","max_tokens":16,"system":"You are a coding agent.","tools":[` + strings.Join(tools, ",") + `],"messages":[` + strings.Join(messages, ",") + `]}`
		var body anthropic.MessagesRequest
		require.NoError(t, json.Unmarshal([]byte(raw), &body))
		req, err := buildOpenAIChatCompletionRequest(&body, "")
		require.NoError(t, err)
		return req
	}
	requests := []*openai.ChatCompletionRequest{
		request(
			[]string{bash, toolSearch, placeholder, write},
			[]string{firstUser, context},
		),
		request(
			[]string{bash, toolSearch, write, placeholder, zebra},
			[]string{firstUser, context, searchZebra, zebraLoaded},
		),
		request(
			[]string{bash, toolSearch, write, yak, placeholder, zebra},
			[]string{firstUser, context, searchZebra, zebraLoaded, callZebra, zebraResult, searchYak, yakLoaded},
		),
	}

	// What a template that honours defer_loading renders ahead of the conversation.
	promptHead := func(req *openai.ChatCompletionRequest) string {
		var shown []openai.Tool
		for _, tool := range req.Tools {
			if tool.Function.DeferLoading == nil {
				shown = append(shown, tool)
			}
		}
		return string(mustMarshal(t, shown))
	}
	deferredNames := func(req *openai.ChatCompletionRequest) []string {
		var names []string
		for _, tool := range req.Tools {
			if tool.Function.DeferLoading != nil {
				require.True(t, *tool.Function.DeferLoading)
				names = append(names, tool.Function.Name)
			}
		}
		return names
	}

	assert.Equal(t, []string{"DeferredToolPlaceholder"}, deferredNames(requests[0]))
	assert.Equal(t, []string{"DeferredToolPlaceholder", "mcp__zoo__zebra_lookup"}, deferredNames(requests[1]))
	assert.Equal(t, []string{"mcp__zoo__yak_count", "DeferredToolPlaceholder", "mcp__zoo__zebra_lookup"}, deferredNames(requests[2]))

	for i := 1; i < len(requests); i++ {
		prev, next := requests[i-1], requests[i]
		//nolint:testifylint // The wire bytes are the property under test.
		assert.Equal(t, promptHead(prev), promptHead(next), "request %d: tools shown ahead of the conversation changed", i)
		require.Greater(t, len(next.Messages), len(prev.Messages))
		for j := range prev.Messages {
			//nolint:testifylint // The wire bytes are the property under test.
			assert.Equal(t, string(mustMarshal(t, prev.Messages[j])), string(mustMarshal(t, next.Messages[j])),
				"request %d: message %d changed", i, j)
		}
	}

	// The definition of a loaded tool stands where the search result loaded it.
	loaded := requests[1].Messages[len(requests[1].Messages)-1]
	require.NotNil(t, loaded.OfTool)
	assert.Equal(t, "<tools>\n"+zebraDefLine+"\n</tools>", loaded.OfTool.Content.Value)
}
