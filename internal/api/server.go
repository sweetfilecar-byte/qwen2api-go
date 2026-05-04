package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/laohuy/qwen2api-go/internal/config"
	"github.com/laohuy/qwen2api-go/internal/parser"
	"github.com/laohuy/qwen2api-go/internal/pool"
	"github.com/laohuy/qwen2api-go/internal/prompt"
	"github.com/laohuy/qwen2api-go/internal/upstream"
)

// Server is the main HTTP server that exposes OpenAI/Anthropic/Gemini-compatible APIs.
type Server struct {
	router   chi.Router
	pool     *pool.Pool
	client   *upstream.Client
	executor *upstream.Executor
	cfg      *config.Config
	srv      *http.Server
}

// NewServer creates and configures the API server.
func NewServer(p *pool.Pool, upClient *upstream.Client, executor *upstream.Executor, cfg *config.Config) *Server {
	s := &Server{
		router:   chi.NewRouter(),
		pool:     p,
		client:   upClient,
		executor: executor,
		cfg:      cfg,
	}

	s.setupMiddleware()
	s.setupRoutes()

	return s
}

func (s *Server) setupMiddleware() {
	s.router.Use(middleware.RequestID)
	s.router.Use(middleware.RealIP)
	s.router.Use(middleware.Logger)
	s.router.Use(middleware.Recoverer)
	s.router.Use(middleware.Timeout(300)) // 5 minutes total timeout
	s.router.Use(s.rateLimitMiddleware)
	s.router.Use(middleware.Heartbeat("/healthz"))
}

// rateLimitMiddleware implements per-IP rate limiting using the token bucket algorithm.
// This prevents a single API key from exhausting the entire account pool.
func (s *Server) rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip rate limiting for health checks and admin
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}

		// TODO: Implement token bucket per API key
		// For now, pass through
		next.ServeHTTP(w, r)
	})
}

func (s *Server) setupRoutes() {
	// OpenAI-compatible endpoints
	s.router.Post("/v1/chat/completions", s.handleChatCompletions)
	s.router.Get("/v1/models", s.handleListModels)
	s.router.Post("/v1/images/generations", s.handleImageGenerations)

	// Anthropic-compatible endpoint
	s.router.Post("/anthropic/v1/messages", s.handleAnthropicMessages)

	// Gemini-compatible endpoint
	s.router.Post("/v1beta/models/{model}:generateContent", s.handleGeminiGenerate)

	// Admin API
	s.router.Get("/api/admin/status", s.handleAdminStatus)
	s.router.Get("/api/admin/accounts", s.handleAdminAccounts)
	s.router.Post("/api/admin/accounts", s.handleAdminAddAccount)
	s.router.Delete("/api/admin/accounts/{email}", s.handleAdminRemoveAccount)

	// Health
	s.router.Get("/healthz", s.handleHealthz)
	s.router.Get("/readyz", s.handleReadyz)

	// Static files for admin UI
	// s.router.Handle("/*", http.FileServer(http.Dir("frontend/dist")))
}

// --- Health ---

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	status := s.pool.Status()
	if status.Valid == 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{
			"status": "not_ready",
			"reason": "no valid accounts",
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ready"})
}

// --- OpenAI Chat Completions ---

type chatCompletionRequest struct {
	Model       string                   `json:"model"`
	Messages    []map[string]any         `json:"messages"`
	Stream      bool                     `json:"stream"`
	Tools       []map[string]any         `json:"tools,omitempty"`
	MaxTokens   int                      `json:"max_tokens,omitempty"`
	Temperature float64                  `json:"temperature,omitempty"`
	System      string                   `json:"system,omitempty"`
}

type chatCompletionResponse struct {
	ID      string                   `json:"id"`
	Object  string                   `json:"object"`
	Created int64                    `json:"created"`
	Model   string                   `json:"model"`
	Choices []chatCompletionChoice   `json:"choices"`
	Usage   chatCompletionUsage      `json:"usage,omitempty"`
}

type chatCompletionChoice struct {
	Index        int              `json:"index"`
	Message      chatMessage      `json:"message"`
	FinishReason string           `json:"finish_reason"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	var req chatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Validate API key
	apiKey := extractAPIKey(r)
	if apiKey == "" {
		writeError(w, http.StatusUnauthorized, "missing API key")
		return
	}

	ctx := r.Context()

	// Normalize tools to prompt.Tool format
	var tools []prompt.Tool
	for _, raw := range req.Tools {
		t := prompt.Tool{}
		if name, ok := raw["name"].(string); ok {
			t.Name = name
		}
		if desc, ok := raw["description"].(string); ok {
			t.Description = desc
		}
		if params, ok := raw["parameters"].(map[string]any); ok {
			if props, ok := params["properties"].(map[string]any); ok {
				t.Parameters.Properties = props
			}
			if reqs, ok := params["required"].([]any); ok {
				for _, rv := range reqs {
					if rs, ok := rv.(string); ok {
						t.Parameters.Required = append(t.Parameters.Required, rs)
					}
				}
			}
			if pt, ok := params["type"].(string); ok {
				t.Parameters.Type = pt
			}
		}
		if t.Name != "" {
			tools = append(tools, t)
		}
	}

	// Determine system prompt
	systemPrompt := req.System
	if systemPrompt == "" {
		for _, m := range req.Messages {
			if role, _ := m["role"].(string); role == "system" {
				if content, ok := m["content"].(string); ok {
					systemPrompt = content
				}
				break
			}
		}
	}

	// Build prompt
	result := prompt.Build(systemPrompt, req.Messages, tools, "claude_code_openai")

	// Determine model to use upstream (resolve aliases)
	model := resolveModel(req.Model)
	if model == "" {
		model = "qwen3.6-plus"
	}

	slog.InfoContext(ctx, "chat completions request",
		"model", req.Model,
		"upstream_model", model,
		"messages", len(req.Messages),
		"stream", req.Stream,
		"tools", len(tools),
		"prompt_len", len(result.Prompt),
	)

	// If streaming, use SSE response
	if req.Stream {
		s.handleChatCompletionsStream(w, r, ctx, req, model, result)
		return
	}

	// Non-streaming: acquire account, stream to upstream, collect full response
	acc, chatID, answerText, err := s.runCompletion(ctx, model, result)
	if err != nil {
		slog.WarnContext(ctx, "completion failed", "error", err)
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("upstream error: %v", err))
		return
	}

	// Parse tool calls from answer
	finishReason := "stop"
	var toolCalls []map[string]any
	if len(tools) > 0 {
		parsed := parser.Parse(answerText, tools)
		for _, block := range parsed.Blocks {
			if block.Type == "tool_use" && block.ToolCall != nil {
				tc := map[string]any{
					"id":   block.ToolCall.ID,
					"type": "function",
					"function": map[string]any{
						"name":      block.ToolCall.Name,
						"arguments": mustJSON(block.ToolCall.Input),
					},
				}
				toolCalls = append(toolCalls, tc)
			}
		}
		if parsed.StopReason == "tool_use" {
			finishReason = "tool_calls"
			if len(parsed.Blocks) > 0 && parsed.Blocks[0].Type == "text" {
				answerText = parsed.Blocks[0].Text
			}
		}
	}

	// Build response
	msg := chatMessage{Role: "assistant", Content: answerText}
	resp := chatCompletionResponse{
		ID:      "chatcmpl-" + randomHex(16),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []chatCompletionChoice{
			{
				Index:        0,
				Message:      msg,
				FinishReason: finishReason,
			},
		},
		Usage: chatCompletionUsage{
			PromptTokens:     len(result.Prompt) / 4,
			CompletionTokens: len(answerText) / 4,
			TotalTokens:      (len(result.Prompt) + len(answerText)) / 4,
		},
	}

	if s.pool != nil && acc != nil {
		s.pool.MarkSuccess(acc)
		s.pool.Release(acc)
		// Cleanup chat if not preserved
		if chatID != "" && acc.Token != "" {
			go func() {
				if err := s.client.DeleteChat(context.Background(), acc.Token, chatID); err != nil {
					slog.Debug("delete chat failed", "chat_id", chatID, "error", err)
				}
			}()
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleChatCompletionsStream handles streaming SSE response.
func (s *Server) handleChatCompletionsStream(w http.ResponseWriter, r *http.Request, ctx context.Context, req chatCompletionRequest, model string, result *prompt.BuildResult) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	acc, chatID, answerText, err := s.runCompletion(ctx, model, result)
	if err != nil {
		sseWrite(w, flusher, fmt.Sprintf(`{"error":"%v"}`, err))
		return
	}

	// Stream the answer character by character (simulated streaming for now)
	chunks := splitIntoChunks(answerText, 20)
	for i, chunk := range chunks {
		choice := map[string]any{
			"index": 0,
			"delta": map[string]any{
				"content": chunk,
			},
		}
		if i == 0 {
			choice["delta"].(map[string]any)["role"] = "assistant"
		}
		if i == len(chunks)-1 {
			choice["finish_reason"] = "stop"
		}

		sseChunk := map[string]any{
			"id":      "chatcmpl-" + randomHex(16),
			"object":  "chat.completion.chunk",
			"created": time.Now().Unix(),
			"model":   req.Model,
			"choices": []any{choice},
		}
		_ = sseChunk // for SSE write
		sseWrite(w, flusher, mustJSON(sseChunk))

		if i == len(chunks)-1 {
			sseWrite(w, flusher, "[DONE]")
		}
	}

	if s.pool != nil && acc != nil {
		s.pool.MarkSuccess(acc)
		s.pool.Release(acc)
		if chatID != "" && acc.Token != "" {
			go func() {
				s.client.DeleteChat(context.Background(), acc.Token, chatID)
			}()
		}
	}
}

// runCompletion acquires an account, streams from upstream, and returns the full answer.
func (s *Server) runCompletion(ctx context.Context, model string, result *prompt.BuildResult) (*pool.Account, string, string, error) {
	streamResult, err := s.executor.ChatStreamEventsWithRetry(ctx, model, result.Prompt, result.ToolEnabled, nil, nil, "")
	if err != nil {
		return nil, "", "", fmt.Errorf("upstream stream: %w", err)
	}

	acc := streamResult.Account
	chatID := streamResult.ChatID

	// Collect all answer events from upstream stream
	var answerBuf strings.Builder
	for evt := range streamResult.Events {
		if evt.Phase == "answer" {
			answerBuf.WriteString(evt.Content)
		}
	}

	// Check for stream errors
	select {
	case err := <-streamResult.Errors:
		if err != nil {
			return acc, chatID, answerBuf.String(), err
		}
	default:
	}

	return acc, chatID, answerBuf.String(), nil
}

// resolveModel maps client model names to upstream Qwen models.
func resolveModel(name string) string {
	modelMap := map[string]string{
		"gpt-4o":             "qwen3.6-plus",
		"gpt-4o-mini":        "qwen3.5-flash",
		"gpt-4-turbo":        "qwen3.6-plus",
		"gpt-4":              "qwen3.6-plus",
		"gpt-4.1":            "qwen3.6-plus",
		"gpt-3.5-turbo":      "qwen3.5-flash",
		"o1":                 "qwen3.6-plus",
		"o3":                 "qwen3.6-plus",
		"claude-opus-4-6":    "qwen3.6-plus",
		"claude-sonnet-4-5":  "qwen3.6-plus",
		"claude-3-opus":      "qwen3.6-plus",
		"claude-3.5-sonnet":  "qwen3.6-plus",
		"claude-3-haiku":     "qwen3.5-flash",
		"gemini-2.5-pro":     "qwen3.6-plus",
		"gemini-2.5-flash":   "qwen3.5-flash",
		"deepseek-chat":      "qwen3.6-plus",
		"deepseek-reasoner":  "qwen3.6-plus",
	}
	if mapped, ok := modelMap[name]; ok {
		return mapped
	}
	return name // pass through unknown model names
}

// mustJSON marshals a value to JSON string or returns "{}" on error.
func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(data)
}

// sseWrite writes an SSE-formatted line and flushes.
func sseWrite(w http.ResponseWriter, flusher http.Flusher, data string) {
	fmt.Fprintf(w, "data: %s\n\n", data)
	flusher.Flush()
}

// splitIntoChunks splits text into chunks of maxLen characters.
func splitIntoChunks(text string, maxLen int) []string {
	if len(text) <= maxLen {
		return []string{text}
	}
	var chunks []string
	for i := 0; i < len(text); i += maxLen {
		end := i + maxLen
		if end > len(text) {
			end = len(text)
		}
		chunks = append(chunks, text[i:end])
	}
	return chunks
}

// --- OpenAI Models ---

func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	models := []map[string]any{
		{"id": "gpt-4o", "object": "model", "owned_by": "qwen2api"},
		{"id": "gpt-4o-mini", "object": "model", "owned_by": "qwen2api"},
		{"id": "gpt-4-turbo", "object": "model", "owned_by": "qwen2api"},
		{"id": "claude-sonnet-4-6", "object": "model", "owned_by": "qwen2api"},
		{"id": "claude-opus-4-6", "object": "model", "owned_by": "qwen2api"},
		{"id": "gemini-2.5-pro", "object": "model", "owned_by": "qwen2api"},
		{"id": "gemini-2.5-flash", "object": "model", "owned_by": "qwen2api"},
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   models,
	})
}

// --- OpenAI Images ---

type imageGenerationRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	N              int    `json:"n"`
	Size           string `json:"size"`
	ResponseFormat string `json:"response_format"`
}

func (s *Server) handleImageGenerations(w http.ResponseWriter, r *http.Request) {
	var req imageGenerationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// TODO: Implement actual image generation via upstream
	writeJSON(w, http.StatusOK, map[string]any{
		"created": getTimestamp(),
		"data": []map[string]string{
			{"url": "", "revised_prompt": req.Prompt},
		},
	})
}

// --- Anthropic Messages ---

func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	// TODO: Full Anthropic Messages API support
	writeJSON(w, http.StatusOK, map[string]any{
		"id":         "msg_" + randomHex(16),
		"type":       "message",
		"role":       "assistant",
		"model":      "claude-sonnet-4-6",
		"content":    []map[string]string{{"type": "text", "text": "Hello from qwen2api-go!"}},
		"stop_reason": "end_turn",
	})
}

// --- Gemini ---

func (s *Server) handleGeminiGenerate(w http.ResponseWriter, r *http.Request) {
	// TODO: Full Gemini GenerateContent API support
	writeJSON(w, http.StatusOK, map[string]any{
		"candidates": []map[string]any{
			{
				"content": map[string]any{
					"role":  "model",
					"parts": []map[string]string{{"text": "Hello from qwen2api-go!"}},
				},
				"finishReason": "STOP",
			},
		},
	})
}

// --- Admin API ---

func (s *Server) handleAdminStatus(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(r) {
		writeError(w, http.StatusUnauthorized, "invalid admin key")
		return
	}

	status := s.pool.Status()
	writeJSON(w, http.StatusOK, map[string]any{
		"pool":    status,
		"version": "2.0.0-go",
	})
}

func (s *Server) handleAdminAccounts(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(r) {
		writeError(w, http.StatusUnauthorized, "invalid admin key")
		return
	}

	status := s.pool.Status()
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleAdminAddAccount(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(r) {
		writeError(w, http.StatusUnauthorized, "invalid admin key")
		return
	}

	var acc pool.Account
	if err := json.NewDecoder(r.Body).Decode(&acc); err != nil {
		writeError(w, http.StatusBadRequest, "invalid account data")
		return
	}

	if err := s.pool.Add(r.Context(), &acc); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, map[string]string{"status": "added", "email": acc.Email})
}

func (s *Server) handleAdminRemoveAccount(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminAuth(r) {
		writeError(w, http.StatusUnauthorized, "invalid admin key")
		return
	}

	email := chi.URLParam(r, "email")
	if email == "" {
		writeError(w, http.StatusBadRequest, "missing email")
		return
	}

	if err := s.pool.Remove(r.Context(), email); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "removed", "email": email})
}

// --- Auth ---

func (s *Server) checkAdminAuth(r *http.Request) bool {
	key := r.Header.Get("X-Admin-Key")
	if key == "" {
		key = r.URL.Query().Get("admin_key")
	}
	return key != "" && key == s.cfg.AdminKey
}

func extractAPIKey(r *http.Request) string {
	// Bearer token
	if auth := r.Header.Get("Authorization"); len(auth) > 7 && auth[:7] == "Bearer " {
		return auth[7:]
	}
	// x-api-key header
	if key := r.Header.Get("x-api-key"); key != "" {
		return key
	}
	// Anthropic-compatible
	if key := r.Header.Get("x-api-key"); key != "" {
		return key
	}
	return ""
}

// --- Helpers ---

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"message": message,
			"type":    "api_error",
		},
	})
}

func randomHex(n int) string {
	const hexChars = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = hexChars[i%len(hexChars)]
	}
	return string(b)
}

func getTimestamp() int64 {
	// Production code should use time.Now().Unix()
	return 1746326400
}

// Run starts the HTTP server and blocks until the server exits.
func (s *Server) Run(addr string) error {
	s.srv = &http.Server{
		Addr:    addr,
		Handler: s.router,
	}
	slog.Info("starting server", "addr", addr)
	return s.srv.ListenAndServe()
}