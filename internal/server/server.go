package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"kiro-anthropic-proxy/internal/auth"
	"kiro-anthropic-proxy/internal/kiro"
)

const maxRequestBodyBytes = 32 << 20 // 32 MiB

type Server struct {
	authMgr *auth.Manager
	client  *kiro.Client
	apiKey  string
	mux     *http.ServeMux
}

func New(authMgr *auth.Manager, client *kiro.Client, apiKey string) *Server {
	s := &Server{
		authMgr: authMgr,
		client:  client,
		apiKey:  strings.TrimSpace(apiKey),
		mux:     http.NewServeMux(),
	}
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /v1/models", s.withAuth(s.handleModels))
	s.mux.HandleFunc("GET /models", s.withAuth(s.handleModels))
	s.mux.HandleFunc("POST /v1/messages", s.withAuth(s.handleMessages))
	s.mux.HandleFunc("POST /messages", s.withAuth(s.handleMessages))
	s.mux.HandleFunc("POST /v1/messages/count_tokens", s.withAuth(s.handleCountTokens))
	s.mux.HandleFunc("POST /messages/count_tokens", s.withAuth(s.handleCountTokens))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("[panic] %s %s: %v", r.Method, r.URL.Path, rec)
			writeAnthropicError(w, http.StatusInternalServerError, "api_error", "internal proxy error")
		}
	}()
	s.mux.ServeHTTP(w, r)
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.apiKey != "" {
			got := strings.TrimSpace(r.Header.Get("x-api-key"))
			if got == "" {
				if authHdr := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
					got = strings.TrimSpace(authHdr[7:])
				}
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.apiKey)) != 1 {
				writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "invalid api key")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	_, err := s.authMgr.Get(r.Context())
	resp := map[string]any{
		"ok":   err == nil,
		"auth": s.authMgr.Metadata(),
	}
	if err != nil {
		resp["error"] = err.Error()
		writeJSON(w, http.StatusServiceUnavailable, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("refresh") == "1"
	models, err := s.client.ListModels(r.Context(), force)
	if err != nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", err.Error())
		return
	}
	now := time.Now().Unix()
	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		item := map[string]any{
			"id":           m.ModelID,
			"type":         "model",
			"object":       "model",
			"display_name": m.ModelName,
			"created":      now,
			"owned_by":     "kiro",
		}
		if m.TokenLimits != nil && m.TokenLimits.MaxInputTokens > 0 {
			item["context_window"] = m.TokenLimits.MaxInputTokens
		}
		data = append(data, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "failed to read body")
		return
	}
	req, err := kiro.ParseAnthropicRequest(raw)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"input_tokens": kiro.EstimateRequestTokens(req),
	})
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}
	inbound, err := kiro.ParseAnthropicRequest(raw)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	conv, err := kiro.ConvertRequest(inbound)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	translator := kiro.NewStreamTranslator(inbound.Model, conv.EstInputTokens, conv.ThinkingEnabled, conv.ToolNameReverse)

	if inbound.Stream {
		s.serveStreaming(w, r, inbound.Model, conv, translator, start)
		return
	}

	upstreamResp, err := s.client.OpenStream(r.Context(), conv.Request)
	if err != nil {
		var uerr *kiro.UpstreamError
		if errors.As(err, &uerr) {
			status := uerr.StatusCode
			if status < 400 || status > 599 {
				status = http.StatusBadGateway
			}
			writeAnthropicError(w, status, anthropicErrorType(status), uerr.Error())
			return
		}
		writeAnthropicError(w, http.StatusBadGateway, "api_error", err.Error())
		return
	}
	defer upstreamResp.Body.Close()

	reader := kiro.NewFrameReader(upstreamResp.Body)
	events := append([]kiro.SSEEvent{}, translator.StartEvents()...)
	for {
		frame, ferr := reader.Next()
		if errors.Is(ferr, io.EOF) {
			break
		}
		if ferr != nil {
			writeAnthropicError(w, http.StatusBadGateway, "api_error", "upstream stream decode error: "+ferr.Error())
			return
		}
		evs, perr := translator.ProcessFrame(frame)
		if perr != nil {
			writeAnthropicError(w, http.StatusBadGateway, "api_error", perr.Error())
			return
		}
		events = append(events, evs...)
	}
	events = append(events, translator.FinishEvents()...)
	msg := kiro.AssembleMessage(events)
	log.Printf("[messages] stream=false model=%s mapped=%s dur=%s", inbound.Model, conv.MappedModel, time.Since(start).Round(time.Millisecond))
	writeJSON(w, http.StatusOK, msg)
}

// serveStreaming emits the Anthropic SSE envelope immediately and keeps the
// connection warm with ping events while the upstream is still preparing its
// first byte. Without this, slow first-token models (Opus 5.5 with high effort)
// make clients time out and report a bare "connection error".
func (s *Server) serveStreaming(
	w http.ResponseWriter,
	r *http.Request,
	reqModel string,
	conv *kiro.ConversionResult,
	translator *kiro.StreamTranslator,
	start time.Time,
) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	writeEvents := func(events []kiro.SSEEvent) bool {
		for _, ev := range events {
			if _, err := w.Write(ev.Bytes()); err != nil {
				return false
			}
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	writeRaw := func(chunk string) bool {
		if _, err := io.WriteString(w, chunk); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	const pingChunk = "event: ping\ndata: {\"type\":\"ping\"}\n\n"
	const sendError = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":%q}}\n\n"

	if !writeEvents(translator.StartEvents()) {
		return
	}

	// Open the upstream while pinging the client so idle timeouts never fire.
	type openResult struct {
		resp *http.Response
		err  error
	}
	openCh := make(chan openResult, 1)
	go func() {
		resp, err := s.client.OpenStream(r.Context(), conv.Request)
		openCh <- openResult{resp: resp, err: err}
	}()

	var upstream *http.Response
	ping := time.NewTicker(10 * time.Second)
	defer ping.Stop()
waitOpen:
	for {
		select {
		case res := <-openCh:
			if res.err != nil {
				var uerr *kiro.UpstreamError
				if errors.As(res.err, &uerr) {
					log.Printf("[messages] stream=true model=%s upstream_http=%d dur=%s", reqModel, uerr.StatusCode, time.Since(start).Round(time.Millisecond))
					writeRaw(fmt.Sprintf(sendError, uerr.Error()))
					return
				}
				log.Printf("[messages] stream=true model=%s upstream_err=%v dur=%s", reqModel, res.err, time.Since(start).Round(time.Millisecond))
				writeRaw(fmt.Sprintf(sendError, res.err.Error()))
				return
			}
			upstream = res.resp
			break waitOpen
		case <-ping.C:
			if !writeRaw(pingChunk) {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
	defer upstream.Body.Close()

	reader := kiro.NewFrameReader(upstream.Body)
	for {
		frame, ferr := reader.Next()
		if errors.Is(ferr, io.EOF) {
			break
		}
		if ferr != nil {
			if r.Context().Err() == nil {
				writeRaw(fmt.Sprintf(sendError, ferr.Error()))
			}
			log.Printf("[messages] stream=true model=%s mapped=%s err=%v dur=%s", reqModel, conv.MappedModel, ferr, time.Since(start).Round(time.Millisecond))
			return
		}
		evs, perr := translator.ProcessFrame(frame)
		if perr != nil {
			writeRaw(fmt.Sprintf(sendError, perr.Error()))
			log.Printf("[messages] stream=true model=%s mapped=%s upstream_err=%v dur=%s", reqModel, conv.MappedModel, perr, time.Since(start).Round(time.Millisecond))
			return
		}
		if len(evs) > 0 && !writeEvents(evs) {
			return
		}
	}

	writeEvents(translator.FinishEvents())
	log.Printf("[messages] stream=true model=%s mapped=%s ok dur=%s", reqModel, conv.MappedModel, time.Since(start).Round(time.Millisecond))
}

func anthropicErrorType(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	default:
		return "api_error"
	}
}

func writeAnthropicError(w http.ResponseWriter, status int, errType, msg string) {
	writeJSON(w, status, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": msg,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
