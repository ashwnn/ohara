package dream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

type client struct {
	url     string
	model   string
	timeout time.Duration
	http    *http.Client
}

var errMalformed = errors.New("malformed model response")

func newClient(baseURL, model string, timeout time.Duration) *client {
	return &client{
		url: strings.TrimRight(baseURL, "/") + "/chat/completions", model: model, timeout: timeout,
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (c *client) complete(ctx context.Context, system, prompt string, decode func([]byte) error) (usage, error) {
	messages := []message{{Role: "system", Content: system}, {Role: "user", Content: prompt}}
	var total usage
	for attempt := 0; attempt < 2; attempt++ {
		content, u, err := c.request(ctx, messages)
		total.PromptTokens += u.PromptTokens
		total.CompletionTokens += u.CompletionTokens
		if err == nil {
			if decodeErr := decode([]byte(content)); decodeErr == nil {
				return total, nil
			} else {
				err = fmt.Errorf("%w: invalid JSON object or fields: %v", errMalformed, decodeErr)
			}
		}
		if !errors.Is(err, errMalformed) || attempt == 1 {
			return total, err
		}
		messages = append(messages, message{Role: "assistant", Content: content},
			message{Role: "user", Content: "Return a corrected JSON object matching the requested structure. No markdown."})
	}
	return total, errMalformed
}

func (c *client) request(ctx context.Context, messages []message) (string, usage, error) {
	body, err := json.Marshal(struct {
		Model          string    `json:"model"`
		Messages       []message `json:"messages"`
		Temperature    float64   `json:"temperature"`
		MaxTokens      int       `json:"max_tokens"`
		ResponseFormat struct {
			Type string `json:"type"`
		} `json:"response_format"`
	}{Model: c.model, Messages: messages, Temperature: 0, MaxTokens: 1024,
		ResponseFormat: struct {
			Type string `json:"type"`
		}{Type: "json_object"}})
	if err != nil {
		return "", usage{}, fmt.Errorf("encode chat request: %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return "", usage{}, fmt.Errorf("create chat request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", usage{}, fmt.Errorf("chat request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", usage{}, fmt.Errorf("chat request: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", usage{}, fmt.Errorf("read chat response: %w", err)
	}
	var decoded struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage usage `json:"usage"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return "", usage{}, fmt.Errorf("%w: invalid chat envelope", errMalformed)
	}
	if len(decoded.Choices) == 0 {
		return "", decoded.Usage, fmt.Errorf("%w: no chat choice", errMalformed)
	}
	return decoded.Choices[0].Message.Content, decoded.Usage, nil
}
