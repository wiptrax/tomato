package support

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type GroqConfig struct {
	APIKey  string
	Model   string
	BaseURL string
	Timeout time.Duration
}

type GroqClient struct {
	apiKey string
	model  string
	url    string
	client *http.Client
}

func NewGroqClient(cfg GroqConfig) *GroqClient {
	if cfg.Model == "" {
		cfg.Model = "openai/gpt-oss-20b"
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.groq.com/openai/v1"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 12 * time.Second
	}

	return &GroqClient{
		apiKey: cfg.APIKey,
		model:  cfg.Model,
		url:    strings.TrimRight(cfg.BaseURL, "/") + "/chat/completions",
		client: &http.Client{Timeout: cfg.Timeout},
	}
}

type chatMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
}

type toolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type toolDefinition struct {
	Type     string             `json:"type"`
	Function toolSchemaFunction `json:"function"`
}

type toolSchemaFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type groqRequest struct {
	Model       string           `json:"model"`
	Messages    []chatMessage    `json:"messages"`
	Tools       []toolDefinition `json:"tools,omitempty"`
	ToolChoice  string           `json:"tool_choice,omitempty"`
	Temperature float64          `json:"temperature"`
	MaxTokens   int              `json:"max_completion_tokens"`
	Stream      bool             `json:"stream"`
}

type groqResponse struct {
	Choices []struct {
		Message struct {
			Role      string     `json:"role"`
			Content   *string    `json:"content"`
			ToolCalls []toolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

func supportTools() []toolDefinition {
	emptyObject := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{},
		"required":             []string{},
		"additionalProperties": false,
	}

	return []toolDefinition{
		{
			Type: "function",
			Function: toolSchemaFunction{
				Name:        "get_order_status",
				Description: "Retrieve verified current order status, payment status, rider assignment and timestamps.",
				Parameters:  emptyObject,
			},
		},
		{
			Type: "function",
			Function: toolSchemaFunction{
				Name:        "get_rider_location",
				Description: "Retrieve the latest persisted rider coordinates and location freshness.",
				Parameters:  emptyObject,
			},
		},
		{
			Type: "function",
			Function: toolSchemaFunction{
				Name:        "classify_delivery_delay",
				Description: "Classify the operational delay using actual order lifecycle and dispatch data.",
				Parameters:  emptyObject,
			},
		},
		{
			Type: "function",
			Function: toolSchemaFunction{
				Name:        "get_delivery_eta",
				Description: "Calculate a heuristic delivery ETA from the verified rider location, delivery destination coordinates, order status, and location freshness. Returns an unavailable reason when a reliable estimate cannot be calculated.",
				Parameters:  emptyObject,
			},
		},
	}
}

func (g *GroqClient) Complete(
	ctx context.Context,
	messages []chatMessage,
	tools []toolDefinition,
	toolChoice string,
) (*groqResponse, error) {
	if g.apiKey == "" {
		return nil, fmt.Errorf("Groq API key is not configured")
	}

	body := groqRequest{
		Model:       g.model,
		Messages:    messages,
		Tools:       tools,
		ToolChoice:  toolChoice,
		Temperature: 0.2,
		MaxTokens:   700,
		Stream:      false,
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode Groq request: %w", err)
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		g.url,
		bytes.NewReader(encoded),
	)
	if err != nil {
		return nil, fmt.Errorf("create Groq request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.apiKey)

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call Groq API: %w", err)
	}
	defer resp.Body.Close()

	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read Groq response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The response body contains the provider's error details.
		detail := strings.TrimSpace(string(responseBody))
		if len(detail) > 1000 {
			detail = detail[:1000]
		}
		return nil, fmt.Errorf("Groq API returned HTTP %d: %s", resp.StatusCode, detail)
	}

	var result groqResponse
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return nil, fmt.Errorf("decode Groq response: %w", err)
	}

	if len(result.Choices) == 0 {
		return nil, fmt.Errorf("Groq returned no completion choices")
	}

	return &result, nil
}
