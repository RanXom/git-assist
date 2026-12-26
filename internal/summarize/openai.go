// Package summarize turns a redacted diff + verification report into an
// UpdateDraft using a local llama.cpp llama-server (OpenAI-compatible API,
// JSON-schema constrained decoding) or a deterministic heuristic fallback.
package summarize

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"git-assist/internal/schema"
)

// ChatMessage is one OpenAI-compatible chat message.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatClient calls an OpenAI-compatible /chat/completions endpoint with a
// JSON-schema response_format. It works with llama-server, llamafile, LM
// Studio, vLLM or any compatible local server.
type ChatClient struct {
	HTTP        *http.Client
	MaxTokens   int
	Temperature float64
}

// NewChatClient returns a client with conservative generation settings.
func NewChatClient(maxTokens int) *ChatClient {
	if maxTokens <= 0 {
		maxTokens = 400
	}
	return &ChatClient{HTTP: &http.Client{}, MaxTokens: maxTokens, Temperature: 0.2}
}

type responseFormat struct {
	Type       string          `json:"type"`
	JSONSchema *jsonSchemaSpec `json:"json_schema,omitempty"`
}

type jsonSchemaSpec struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
}

type chatRequest struct {
	Model          string          `json:"model"`
	Messages       []ChatMessage   `json:"messages"`
	Temperature    float64         `json:"temperature"`
	MaxTokens      int             `json:"max_tokens"`
	Stream         bool            `json:"stream"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// ChatDraft performs one chat completion request constrained to the
// UpdateDraft schema.
func (c *ChatClient) ChatDraft(ctx context.Context, baseURL, model string, messages []ChatMessage) (string, error) {
	return c.ChatJSON(ctx, baseURL, model, messages, "update_draft", schema.DraftJSONSchema)
}

// ChatJSON performs one chat completion request with a JSON-schema
// response_format and returns the assistant message content.
func (c *ChatClient) ChatJSON(ctx context.Context, baseURL, model string, messages []ChatMessage, schemaName, schemaJSON string) (string, error) {
	url := strings.TrimRight(baseURL, "/") + "/chat/completions"
	body := chatRequest{
		Model:       model,
		Messages:    messages,
		Temperature: c.Temperature,
		MaxTokens:   c.MaxTokens,
		Stream:      false,
		ResponseFormat: &responseFormat{
			Type: "json_schema",
			JSONSchema: &jsonSchemaSpec{
				Name:   schemaName,
				Schema: json.RawMessage(schemaJSON),
			},
		},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("encode summarizer request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return "", fmt.Errorf("build summarizer request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("request summarizer at %s: %w", url, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", fmt.Errorf("read summarizer response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("summarizer HTTP %d: %s", resp.StatusCode, snippet(string(respBody), 400))
	}
	var cr chatResponse
	if err := json.Unmarshal(respBody, &cr); err != nil {
		return "", fmt.Errorf("decode summarizer response: %w", err)
	}
	if cr.Error != nil && cr.Error.Message != "" {
		return "", fmt.Errorf("summarizer error: %s", cr.Error.Message)
	}
	if len(cr.Choices) == 0 {
		return "", fmt.Errorf("summarizer returned no choices")
	}
	content := cr.Choices[0].Message.Content
	if strings.TrimSpace(content) == "" {
		return "", fmt.Errorf("summarizer returned empty content")
	}
	return content, nil
}

func snippet(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}
