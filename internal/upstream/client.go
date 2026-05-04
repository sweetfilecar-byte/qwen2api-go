package upstream

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const BaseURL = "https://chat.qwen.ai"

// Client handles HTTP communication with the upstream chat.qwen.ai API.
// Uses Go's stdlib net/http with connection pooling built in.
type Client struct {
	http *http.Client
}

// NewClient creates an upstream HTTP client with sensible timeouts.
func NewClient() *Client {
	return &Client{
		http: &http.Client{
			Timeout: 5 * time.Minute, // total request timeout (covers long streaming)
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 20,
				IdleConnTimeout:     30 * time.Second,
			},
		},
	}
}

// CreateChat creates a new Qwen chat session and returns the chat ID.
func (c *Client) CreateChat(ctx context.Context, token, model string) (string, error) {
	ts := time.Now().Unix()
	body := map[string]any{
		"title":     fmt.Sprintf("api_%d", ts),
		"models":    []string{model},
		"chat_mode": "normal",
		"chat_type": "t2t",
		"timestamp": ts,
	}

	resp, err := c.doJSON(ctx, "POST", "/api/v2/chats/new", token, body)
	if err != nil {
		return "", fmt.Errorf("create_chat request: %w", err)
	}

	var data struct {
		Success bool `json:"success"`
		Data    struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(resp), &data); err != nil {
		// Check for auth errors in the body
		lower := strings.ToLower(resp)
		if strings.Contains(lower, "unauthorized") || strings.Contains(lower, "login") {
			return "", fmt.Errorf("unauthorized: %s", resp[:min(200, len(resp))])
		}
		return "", fmt.Errorf("parse create_chat response: %w, body=%s", err, resp[:min(200, len(resp))])
	}

	if !data.Success || data.Data.ID == "" {
		return "", fmt.Errorf("create_chat failed: success=%v, body=%s", data.Success, resp[:min(200, len(resp))])
	}

	return data.Data.ID, nil
}

// DeleteChat removes a chat session upstream.
func (c *Client) DeleteChat(ctx context.Context, token, chatID string) error {
	_, err := c.doJSON(ctx, "DELETE", "/api/v2/chats/"+chatID, token, nil)
	return err
}

// VerifyToken checks whether a Qwen token is valid.
// Returns true only if the auth endpoint confirms the token belongs to a "user" role.
func (c *Client) VerifyToken(ctx context.Context, token string) bool {
	if token == "" {
		return false
	}

	req, err := http.NewRequestWithContext(ctx, "GET", BaseURL+"/api/v1/auths/", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		slog.WarnContext(ctx, "verify_token HTTP error", "error", err)
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return false
	}

	var data struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return false
	}
	return data.Role == "user"
}

func (c *Client) buildHeaders(token string) http.Header {
	return http.Header{
		"Authorization":   {"Bearer " + token},
		"User-Agent":      {"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"},
		"Accept":          {"application/json, text/plain, */*"},
		"Accept-Language": {"zh-CN,zh;q=0.9,en;q=0.8"},
		"Referer":         {BaseURL + "/"},
		"Origin":          {BaseURL},
		"Connection":      {"keep-alive"},
		"Content-Type":    {"application/json"},
	}
}

func (c *Client) doJSON(ctx context.Context, method, path, token string, body any) (string, error) {
	url := BaseURL + path

	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return "", fmt.Errorf("marshal body: %w", err)
		}
		bodyReader = strings.NewReader(string(data))
	}

	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header = c.buildHeaders(token)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("http do: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1MB max
	if err != nil {
		return "", fmt.Errorf("read body: %w", err)
	}

	if resp.StatusCode == 429 {
		return "", fmt.Errorf("429 Too Many Requests: %s", string(respBody)[:min(200, len(respBody))])
	}

	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(respBody)[:min(200, len(respBody))])
	}

	return string(respBody), nil
}

// ChatPayload is the request body for the stream endpoint.
type ChatPayload struct {
	Messages []ChatMessage `json:"messages"`
}

// ChatMessage is a single message in the payload.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// StreamEvent represents a single SSE event from the upstream streaming response.
type StreamEvent struct {
	Phase   string `json:"phase"`
	Content string `json:"content"`
	Type    string `json:"type"`
}

// StreamResponse connects to the upstream streaming endpoint and returns an event channel.
func (c *Client) Stream(ctx context.Context, token, chatID string, payload ChatPayload) (<-chan StreamEvent, <-chan error) {
	eventCh := make(chan StreamEvent, 64)
	errCh := make(chan error, 1)

	go func() {
		defer close(eventCh)
		defer close(errCh)

		body, err := json.Marshal(payload)
		if err != nil {
			errCh <- fmt.Errorf("marshal payload: %w", err)
			return
		}

		url := fmt.Sprintf("%s/api/v2/chat/completions?chat_id=%s", BaseURL, chatID)
		req, err := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(string(body)))
		if err != nil {
			errCh <- fmt.Errorf("create stream request: %w", err)
			return
		}
		req.Header = c.buildHeaders(token)

		resp, err := c.http.Do(req)
		if err != nil {
			errCh <- fmt.Errorf("stream connect: %w", err)
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != 200 {
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			errCh <- fmt.Errorf("stream HTTP %d: %s", resp.StatusCode, string(respBody)[:min(200, len(respBody))])
			return
		}

		// Parse SSE stream using bufio.Scanner
		scanner := bufio.NewScanner(resp.Body)
		// Increase buffer for large SSE events
		scanner.Buffer(make([]byte, 64<<10), 1<<20) // 64KB initial, 1MB max

		var buffer strings.Builder
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				// Empty line = event boundary
				if buffer.Len() > 0 {
					if evt := parseSSEEvent(buffer.String()); evt != nil {
						select {
						case eventCh <- *evt:
						case <-ctx.Done():
							return
						}
					}
					buffer.Reset()
				}
				continue
			}
			buffer.WriteString(line)
		}

		if err := scanner.Err(); err != nil {
			errCh <- fmt.Errorf("stream read: %w", err)
			return
		}

		// Flush remaining buffer
		if buffer.Len() > 0 {
			if evt := parseSSEEvent(buffer.String()); evt != nil {
				select {
				case eventCh <- *evt:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	return eventCh, errCh
}

// parseSSEEvent parses an SSE "data: ..." line into a StreamEvent.
func parseSSEEvent(line string) *StreamEvent {
	if !strings.HasPrefix(line, "data: ") {
		return nil
	}
	jsonStr := strings.TrimPrefix(line, "data: ")
	if jsonStr == "[DONE]" {
		return nil
	}

	var evt StreamEvent
	if err := json.Unmarshal([]byte(jsonStr), &evt); err != nil {
		slog.Debug("failed to parse SSE event", "line", jsonStr[:min(100, len(jsonStr))], "error", err)
		return nil
	}
	return &evt
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}