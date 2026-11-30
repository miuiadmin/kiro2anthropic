package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kiro-anthropic-proxy/internal/auth"
	"kiro-anthropic-proxy/internal/kiro"
)

const (
	maxRequestBodyBytes = 32 << 20 // 32 MiB

	defaultMaxConcurrency = 8
	maxConcurrencyWait    = 30 * time.Second
	defaultVersion        = "dev"
	unknownLabel          = "unknown"
)

// Options configures optional Server behavior.
type Options struct {
	// Version is reported by /statusz and used in logs. Empty means "dev".
	Version string
	// MaxConcurrency caps concurrent upstream requests. Zero resolves
	// MAX_CONCURRENCY from the environment, falling back to 8.
	MaxConcurrency int
	// ModelsCached seeds the /statusz models_cached value with the number of
	// models discovered at startup.
	ModelsCached int
}

// upstreamClient is the subset of *kiro.Client the HTTP layer depends on.
// Keeping it as an interface lets tests inject a fake upstream and assert on
// /v1/messages protocol behavior without a live Kiro account.
type upstreamClient interface {
	ListModels(ctx context.Context, force bool) ([]kiro.ModelCatalogItem, error)
	OpenStream(ctx context.Context, req kiro.UpstreamRequest) (*http.Response, error)
}

// Server is the HTTP front end that exposes Kiro through the Anthropic
// Messages API and records request-level observability.
type Server struct {
	authMgr *auth.Manager
	client  upstreamClient
	apiKey  string
	mux     *http.ServeMux

	version    string
	startedAt  time.Time
	sem        chan struct{}
	inflight   atomic.Int64
	modelsSeen atomic.Int64
	metrics    *metricsRegistry
}

// New builds a Server with default options. It preserves the original
// constructor signature so existing callers keep working.
func New(authMgr *auth.Manager, client *kiro.Client, apiKey string) *Server {
	return NewWithOptions(authMgr, client, apiKey, Options{})
}

// NewWithOptions builds a Server with explicit options. Zero-valued options
// fall back to the environment or built-in defaults.
func NewWithOptions(authMgr *auth.Manager, client *kiro.Client, apiKey string, opts Options) *Server {
	return newServer(authMgr, client, apiKey, opts)
}

// NewWithUpstream builds a Server around an injectable upstream client. It is
// the test seam for /v1/messages, /v1/models and the concurrency gate.
func NewWithUpstream(authMgr *auth.Manager, upstream upstreamClient, apiKey string, opts Options) *Server {
	return newServer(authMgr, upstream, apiKey, opts)
}

// newServer is the shared constructor behind New, NewWithOptions and
// NewWithUpstream.
func newServer(authMgr *auth.Manager, client upstreamClient, apiKey string, opts Options) *Server {
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = defaultVersion
	}
	limit := opts.MaxConcurrency
	if limit <= 0 {
		limit = maxConcurrencyFromEnv()
	}

	s := &Server{
		authMgr:   authMgr,
		client:    client,
		apiKey:    strings.TrimSpace(apiKey),
		mux:       http.NewServeMux(),
		version:   version,
		startedAt: time.Now(),
		sem:       make(chan struct{}, limit),
		metrics:   newMetricsRegistry(),
	}
	if opts.ModelsCached > 0 {
		s.modelsSeen.Store(int64(opts.ModelsCached))
	}

	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /statusz", s.handleStatusz)
	s.mux.HandleFunc("GET /metrics", s.withAuth(s.handleMetrics))
	s.mux.HandleFunc("GET /v1/models", s.withAuth(s.handleModels))
	s.mux.HandleFunc("GET /models", s.withAuth(s.handleModels))
	s.mux.HandleFunc("POST /v1/messages", s.withAuth(s.handleMessages))
	s.mux.HandleFunc("POST /messages", s.withAuth(s.handleMessages))
	s.mux.HandleFunc("POST /v1/messages/count_tokens", s.withAuth(s.handleCountTokens))
	s.mux.HandleFunc("POST /messages/count_tokens", s.withAuth(s.handleCountTokens))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqID := newRequestID()
	w.Header().Set("X-Request-Id", reqID)
	r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, reqID))

	defer func() {
		if rec := recover(); rec != nil {
			logLine(map[string]any{
				"lvl":    "error",
				"msg":    "panic",
				"req_id": reqID,
				"method": r.Method,
				"path":   r.URL.Path,
				"error":  fmt.Sprint(rec),
			})
			writeAnthropicError(w, http.StatusInternalServerError, "api_error", "internal proxy error")
		}
	}()
	s.mux.ServeHTTP(w, r)
}

type requestIDKey struct{}

func requestID(ctx context.Context) string {
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		return id
	}
	return ""
}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%016x", uint64(time.Now().UnixNano()))
	}
	return hex.EncodeToString(b[:])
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
				logLine(map[string]any{
					"lvl":    "warn",
					"msg":    "auth_failed",
					"req_id": requestID(r.Context()),
					"method": r.Method,
					"path":   r.URL.Path,
				})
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

// handleStatusz reports process health and cache sizes without exposing any
// credential material. It is intentionally unauthenticated for local probes.
func (s *Server) handleStatusz(w http.ResponseWriter, r *http.Request) {
	// auth is nil-safe: Metadata() is only metadata, never a credential.
	var authInfo map[string]any
	if s.authMgr != nil {
		authInfo = s.authMgr.Metadata()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"version":        s.version,
		"uptime_seconds": int64(time.Since(s.startedAt).Seconds()),
		"auth":           authInfo,
		"models_cached":  s.modelsSeen.Load(),
		"inflight":       s.inflight.Load(),
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	body := s.metrics.render(s.inflight.Load())
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("refresh") == "1"
	models, err := s.client.ListModels(r.Context(), force)
	if err != nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", err.Error())
		return
	}
	s.modelsSeen.Store(int64(len(models)))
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

// messageResult carries the observation fields for a single /v1/messages call.
type messageResult struct {
	model        string
	mapped       string
	stream       bool
	status       int
	stopReason   string
	inputTokens  int
	outputTokens int
	level        string
	errMsg       string
	upstreamCode string

	// Conversion diagnostics: parameters the Anthropic surface accepts but Kiro
	// cannot honour. Logged so a client can see why behavior differs.
	ignoredParams            []string
	stopSequencesUnsupported []string
	droppedImages            int
	repeatTruncated          bool
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := requestID(r.Context())
	res := &messageResult{
		model:  unknownLabel,
		status: http.StatusOK,
		level:  "info",
	}
	defer func() {
		s.observeMessages(reqID, res, time.Since(start))
	}()

	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes))
	if err != nil {
		res.status, res.level, res.errMsg = http.StatusBadRequest, "warn", "failed to read request body"
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", res.errMsg)
		return
	}
	inbound, err := kiro.ParseAnthropicRequest(raw)
	if err != nil {
		res.status, res.level, res.errMsg = http.StatusBadRequest, "warn", err.Error()
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	res.model = inbound.Model
	res.stream = inbound.Stream

	conv, err := kiro.ConvertRequest(inbound)
	if err != nil {
		res.status, res.level, res.errMsg = http.StatusBadRequest, "warn", err.Error()
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	res.mapped = conv.MappedModel
	res.ignoredParams = conv.IgnoredParams
	res.stopSequencesUnsupported = conv.StopSequencesUnsupported
	res.droppedImages = conv.DroppedImages

	translator := kiro.NewStreamTranslator(inbound.Model, conv.EstInputTokens, conv.ThinkingEnabled, conv.ToolNameReverse)

	// Hold a concurrency permit for the whole upstream call. Waiting happens
	// before any response bytes so a rejection can still be a clean 429.
	if !s.acquire(r.Context()) {
		res.status, res.level, res.errMsg = http.StatusTooManyRequests, "warn", "concurrency limit reached"
		w.Header().Set("Retry-After", "1")
		writeAnthropicError(w, http.StatusTooManyRequests, "rate_limit_error", "too many concurrent requests; retry in a moment")
		return
	}
	defer s.release()

	if inbound.Stream {
		s.serveStreaming(w, r, res, conv, translator)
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
			res.status = status
			res.level = levelForStatus(status)
			res.errMsg = uerr.Error()
			res.upstreamCode = strconv.Itoa(uerr.StatusCode)
			writeAnthropicError(w, status, anthropicErrorType(status), uerr.Error())
			return
		}
		res.status, res.level, res.errMsg, res.upstreamCode = http.StatusBadGateway, "error", err.Error(), "other"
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
			res.status, res.level = http.StatusBadGateway, "warn"
			res.errMsg = "upstream stream decode error: " + ferr.Error()
			res.upstreamCode = "decode"
			writeAnthropicError(w, http.StatusBadGateway, "api_error", res.errMsg)
			return
		}
		evs, perr := translator.ProcessFrame(frame)
		if perr != nil {
			res.status, res.level, res.errMsg, res.upstreamCode = http.StatusBadGateway, "warn", perr.Error(), "translate"
			writeAnthropicError(w, http.StatusBadGateway, "api_error", perr.Error())
			return
		}
		events = append(events, evs...)
	}
	events = append(events, translator.FinishEvents()...)
	res.repeatTruncated = translator.RepeatTruncated
	msg := kiro.AssembleMessage(events)
	res.stopReason, _ = msg["stop_reason"].(string)
	if usage, ok := msg["usage"].(map[string]any); ok {
		res.inputTokens = intValue(usage["input_tokens"])
		res.outputTokens = intValue(usage["output_tokens"])
	}
	writeJSON(w, http.StatusOK, msg)
}

// serveStreaming emits the Anthropic SSE envelope immediately and keeps the
// connection warm with ping events while the upstream is still preparing its
// first byte. Without this, slow first-token models (Opus 5.5 with high effort)
// make clients time out and report a bare "connection error".
func (s *Server) serveStreaming(
	w http.ResponseWriter,
	r *http.Request,
	res *messageResult,
	conv *kiro.ConversionResult,
	translator *kiro.StreamTranslator,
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
		res.level, res.errMsg = "warn", "client disconnected"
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
		case opened := <-openCh:
			if opened.err != nil {
				var uerr *kiro.UpstreamError
				if errors.As(opened.err, &uerr) {
					res.level = levelForStatus(uerr.StatusCode)
					res.errMsg = uerr.Error()
					res.upstreamCode = strconv.Itoa(uerr.StatusCode)
					writeRaw(fmt.Sprintf(sendError, uerr.Error()))
					return
				}
				res.level, res.errMsg, res.upstreamCode = "error", opened.err.Error(), "other"
				writeRaw(fmt.Sprintf(sendError, opened.err.Error()))
				return
			}
			upstream = opened.resp
			break waitOpen
		case <-ping.C:
			if !writeRaw(pingChunk) {
				res.level, res.errMsg = "warn", "client disconnected"
				return
			}
		case <-r.Context().Done():
			res.level, res.errMsg = "warn", "client disconnected"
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
			res.level, res.errMsg, res.upstreamCode = "warn", ferr.Error(), "decode"
			return
		}
		evs, perr := translator.ProcessFrame(frame)
		if perr != nil {
			writeRaw(fmt.Sprintf(sendError, perr.Error()))
			res.level, res.errMsg, res.upstreamCode = "warn", perr.Error(), "translate"
			return
		}
		if len(evs) > 0 && !writeEvents(evs) {
			res.level, res.errMsg = "warn", "client disconnected"
			return
		}
	}

	finish := translator.FinishEvents()
	res.repeatTruncated = translator.RepeatTruncated
	for _, ev := range finish {
		if ev.Event != "message_delta" {
			continue
		}
		if delta, ok := ev.Data["delta"].(map[string]any); ok {
			res.stopReason, _ = delta["stop_reason"].(string)
		}
		if usage, ok := ev.Data["usage"].(map[string]any); ok {
			res.inputTokens = intValue(usage["input_tokens"])
			res.outputTokens = intValue(usage["output_tokens"])
		}
	}
	writeEvents(finish)
}

func (s *Server) acquire(ctx context.Context) bool {
	select {
	case s.sem <- struct{}{}:
		s.inflight.Add(1)
		return true
	default:
	}

	timer := time.NewTimer(maxConcurrencyWait)
	defer timer.Stop()
	select {
	case s.sem <- struct{}{}:
		s.inflight.Add(1)
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (s *Server) release() {
	<-s.sem
	s.inflight.Add(-1)
}

// observeMessages records metrics and emits one structured log line per call.
func (s *Server) observeMessages(reqID string, res *messageResult, dur time.Duration) {
	status := res.status
	if status == 0 {
		status = http.StatusOK
	}
	model := res.model
	if model == "" {
		model = unknownLabel
	}
	s.metrics.observe(model, res.stream, status, dur.Seconds())
	if res.upstreamCode != "" {
		s.metrics.upstreamError(res.upstreamCode)
	}

	level := res.level
	if level == "" {
		level = "info"
	}
	fields := map[string]any{
		"lvl":    level,
		"msg":    "messages",
		"req_id": reqID,
		"model":  model,
		"mapped": res.mapped,
		"stream": res.stream,
		"dur_ms": dur.Milliseconds(),
		"status": status,
	}
	if res.stopReason != "" {
		fields["stop_reason"] = res.stopReason
	}
	if res.inputTokens > 0 {
		fields["input_tokens"] = res.inputTokens
	}
	if res.outputTokens > 0 {
		fields["output_tokens"] = res.outputTokens
	}
	if res.errMsg != "" {
		fields["error"] = res.errMsg
	}
	if len(res.ignoredParams) > 0 {
		fields["ignored_params"] = res.ignoredParams
	}
	if len(res.stopSequencesUnsupported) > 0 {
		fields["stop_sequences_unsupported"] = res.stopSequencesUnsupported
	}
	if res.droppedImages > 0 {
		fields["dropped_images"] = res.droppedImages
	}
	if res.repeatTruncated {
		fields["repeat_truncated"] = true
	}
	logLine(fields)
}

func levelForStatus(status int) string {
	if status >= 500 {
		return "error"
	}
	return "warn"
}

func intValue(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	}
	return 0
}

func maxConcurrencyFromEnv() int {
	raw := strings.TrimSpace(os.Getenv("MAX_CONCURRENCY"))
	if raw == "" {
		return defaultMaxConcurrency
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		logLine(map[string]any{
			"lvl":   "warn",
			"msg":   "config",
			"field": "MAX_CONCURRENCY",
			"value": raw,
			"error": fmt.Sprintf("invalid value, using default %d", defaultMaxConcurrency),
		})
		return defaultMaxConcurrency
	}
	return n
}

// LogLine writes one structured JSON log line to the process logger output.
// Callers must not include credential material in fields.
func LogLine(fields map[string]any) {
	logLine(fields)
}

var logLineMu sync.Mutex

func logLine(fields map[string]any) {
	entry := make(map[string]any, len(fields)+3)
	for k, v := range fields {
		entry[k] = v
	}
	if _, ok := entry["ts"]; !ok {
		entry["ts"] = time.Now().Format(time.RFC3339)
	}
	if _, ok := entry["lvl"]; !ok {
		entry["lvl"] = "info"
	}
	if _, ok := entry["msg"]; !ok {
		entry["msg"] = "log"
	}

	line, err := json.Marshal(entry)
	if err != nil {
		log.Printf("logLine marshal failed: %v", err)
		return
	}
	line = append(line, '\n')

	logLineMu.Lock()
	defer logLineMu.Unlock()
	_, _ = log.Writer().Write(line)
}

type requestMetricKey struct {
	model  string
	stream string
	status string
}

type durationMetricKey struct {
	model  string
	stream string
}

type durationMetric struct {
	sum   float64
	count uint64
}

type metricsRegistry struct {
	mu             sync.Mutex
	requests       map[requestMetricKey]uint64
	durations      map[durationMetricKey]*durationMetric
	upstreamErrors map[string]uint64
}

func newMetricsRegistry() *metricsRegistry {
	return &metricsRegistry{
		requests:       map[requestMetricKey]uint64{},
		durations:      map[durationMetricKey]*durationMetric{},
		upstreamErrors: map[string]uint64{},
	}
}

func (m *metricsRegistry) observe(model string, stream bool, status int, seconds float64) {
	streamLabel := strconv.FormatBool(stream)
	key := requestMetricKey{model: model, stream: streamLabel, status: strconv.Itoa(status)}
	durKey := durationMetricKey{model: model, stream: streamLabel}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests[key]++
	d := m.durations[durKey]
	if d == nil {
		d = &durationMetric{}
		m.durations[durKey] = d
	}
	d.sum += seconds
	d.count++
}

func (m *metricsRegistry) upstreamError(code string) {
	if code == "" {
		code = unknownLabel
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.upstreamErrors[code]++
}

// render produces the Prometheus text exposition format. Metrics are written
// by hand so the proxy keeps its zero third-party dependency posture.
func (m *metricsRegistry) render(inflight int64) string {
	m.mu.Lock()
	requests := make(map[requestMetricKey]uint64, len(m.requests))
	for k, v := range m.requests {
		requests[k] = v
	}
	durations := make(map[durationMetricKey]durationMetric, len(m.durations))
	for k, v := range m.durations {
		durations[k] = *v
	}
	upstreamErrors := make(map[string]uint64, len(m.upstreamErrors))
	for k, v := range m.upstreamErrors {
		upstreamErrors[k] = v
	}
	m.mu.Unlock()

	var b strings.Builder

	b.WriteString("# HELP kiro_proxy_requests_total Total /v1/messages requests.\n")
	b.WriteString("# TYPE kiro_proxy_requests_total counter\n")
	requestKeys := make([]requestMetricKey, 0, len(requests))
	for k := range requests {
		requestKeys = append(requestKeys, k)
	}
	sort.Slice(requestKeys, func(i, j int) bool {
		if requestKeys[i].model != requestKeys[j].model {
			return requestKeys[i].model < requestKeys[j].model
		}
		if requestKeys[i].stream != requestKeys[j].stream {
			return requestKeys[i].stream < requestKeys[j].stream
		}
		return requestKeys[i].status < requestKeys[j].status
	})
	for _, k := range requestKeys {
		fmt.Fprintf(&b, "kiro_proxy_requests_total{model=\"%s\",stream=\"%s\",status=\"%s\"} %d\n",
			promLabelValue(k.model), k.stream, k.status, requests[k])
	}

	b.WriteString("# HELP kiro_proxy_request_duration_seconds /v1/messages request duration in seconds.\n")
	b.WriteString("# TYPE kiro_proxy_request_duration_seconds summary\n")
	durationKeys := make([]durationMetricKey, 0, len(durations))
	for k := range durations {
		durationKeys = append(durationKeys, k)
	}
	sort.Slice(durationKeys, func(i, j int) bool {
		if durationKeys[i].model != durationKeys[j].model {
			return durationKeys[i].model < durationKeys[j].model
		}
		return durationKeys[i].stream < durationKeys[j].stream
	})
	for _, k := range durationKeys {
		d := durations[k]
		fmt.Fprintf(&b, "kiro_proxy_request_duration_seconds_sum{model=\"%s\",stream=\"%s\"} %s\n",
			promLabelValue(k.model), k.stream, strconv.FormatFloat(d.sum, 'g', -1, 64))
		fmt.Fprintf(&b, "kiro_proxy_request_duration_seconds_count{model=\"%s\",stream=\"%s\"} %d\n",
			promLabelValue(k.model), k.stream, d.count)
	}

	b.WriteString("# HELP kiro_proxy_inflight_requests Current in-flight upstream requests.\n")
	b.WriteString("# TYPE kiro_proxy_inflight_requests gauge\n")
	fmt.Fprintf(&b, "kiro_proxy_inflight_requests %d\n", inflight)

	b.WriteString("# HELP kiro_proxy_upstream_errors_total Upstream errors grouped by code.\n")
	b.WriteString("# TYPE kiro_proxy_upstream_errors_total counter\n")
	errorKeys := make([]string, 0, len(upstreamErrors))
	for k := range upstreamErrors {
		errorKeys = append(errorKeys, k)
	}
	sort.Strings(errorKeys)
	for _, code := range errorKeys {
		fmt.Fprintf(&b, "kiro_proxy_upstream_errors_total{code=\"%s\"} %d\n",
			promLabelValue(code), upstreamErrors[code])
	}

	return b.String()
}

func promLabelValue(v string) string {
	if !strings.ContainsAny(v, "\\\"\n") {
		return v
	}
	var b strings.Builder
	for _, r := range v {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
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
