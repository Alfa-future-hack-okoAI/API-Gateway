package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

const (
	accountPrefix        = "/api/account-service"
	businessImpactPrefix = "/api/business-impact-service"
	insightPrefix        = "/api/insight-service"
	maxOpenAPISpecBytes  = 8 << 20
)

type serviceName string

const (
	serviceAccount        serviceName = "account-service"
	serviceBusinessImpact serviceName = "business-impact-service"
	serviceInsight        serviceName = "insight-service"
)

type upstream struct {
	target        *url.URL
	timeout       time.Duration
	readinessPath string
	transport     *http.Transport
	client        *http.Client
	proxy         *httputil.ReverseProxy
}

type routeInfo struct {
	service         serviceName
	logRoute        string
	upstreamPath    string
	upstreamRawPath string
	rewriteOpenAPI  bool
}

type gatewayContextKey uint8

const (
	routeContextKey gatewayContextKey = iota
	requestIDContextKey
	bodyLimitContextKey
)

type bodyLimitState struct {
	exceeded atomic.Bool
}

var errRequestBodyTooLarge = errors.New("request body exceeds configured limit")

type Gateway struct {
	cfg            Config
	logger         *slog.Logger
	upstreams      map[serviceName]*upstream
	allowedOrigins map[string]struct{}
}

func NewGateway(cfg Config, logger *slog.Logger) (*Gateway, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = defaultMaxBodyBytes
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 5 * time.Second
	}
	if cfg.AccountTimeout <= 0 {
		cfg.AccountTimeout = 60 * time.Second
	}
	if cfg.BusinessImpactTimeout <= 0 {
		cfg.BusinessImpactTimeout = 60 * time.Second
	}
	if cfg.InsightTimeout <= 0 {
		cfg.InsightTimeout = 210 * time.Second
	}

	g := &Gateway{
		cfg:            cfg,
		logger:         logger,
		upstreams:      make(map[serviceName]*upstream, 3),
		allowedOrigins: make(map[string]struct{}, len(cfg.AllowedOrigins)),
	}
	for _, rawOrigin := range cfg.AllowedOrigins {
		origin, err := parseOrigin(strings.TrimSpace(rawOrigin))
		if err != nil {
			return nil, fmt.Errorf("invalid CORS origin")
		}
		g.allowedOrigins[origin] = struct{}{}
	}

	definitions := []struct {
		name          serviceName
		rawURL        string
		timeout       time.Duration
		readinessPath string
	}{
		{serviceAccount, cfg.AccountURL, cfg.AccountTimeout, "/api/account-service/ready"},
		{serviceBusinessImpact, cfg.BusinessImpactURL, cfg.BusinessImpactTimeout, "/ready"},
		{serviceInsight, cfg.InsightURL, cfg.InsightTimeout, "/readyz"},
	}
	for _, definition := range definitions {
		target, err := parseUpstreamURL(definition.rawURL)
		if err != nil {
			return nil, fmt.Errorf("invalid %s upstream URL", definition.name)
		}
		service := &upstream{
			target:        target,
			timeout:       definition.timeout,
			readinessPath: definition.readinessPath,
		}
		service.transport = &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: cfg.ConnectTimeout, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   cfg.ConnectTimeout,
			ResponseHeaderTimeout: definition.timeout,
			ExpectContinueTimeout: 1 * time.Second,
		}
		service.client = &http.Client{Transport: service.transport}
		service.proxy = g.newReverseProxy(definition.name, service)
		g.upstreams[definition.name] = service
	}
	return g, nil
}

func (g *Gateway) Close() {
	for _, service := range g.upstreams {
		service.transport.CloseIdleConnections()
	}
}

func (g *Gateway) newReverseProxy(name serviceName, service *upstream) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport:     service.transport,
		FlushInterval: -1,
		Rewrite: func(proxyRequest *httputil.ProxyRequest) {
			route, _ := proxyRequest.In.Context().Value(routeContextKey).(routeInfo)
			if name != serviceAccount {
				proxyRequest.Out.URL.Path = route.upstreamPath
				proxyRequest.Out.URL.RawPath = route.upstreamRawPath
			}
			if route.rewriteOpenAPI {
				proxyRequest.Out.Header.Set("Accept-Encoding", "identity")
			}
			removeUntrustedForwardingHeaders(proxyRequest.Out.Header)
			removeUntrustedForwardingHeaders(proxyRequest.Out.Trailer)
			proxyRequest.SetURL(service.target)
			proxyRequest.Out.URL.RawQuery = proxyRequest.In.URL.RawQuery
			proxyRequest.Out.Host = service.target.Host
			proxyRequest.SetXForwarded()
			if requestID, ok := proxyRequest.In.Context().Value(requestIDContextKey).(string); ok {
				proxyRequest.Out.Header.Set("X-Request-ID", requestID)
			}
			// Incoming Server requests have no GetBody. Keep that invariant so the
			// standard Transport cannot replay a keyed mutation after a disconnect.
			proxyRequest.Out.GetBody = nil
			if hasIdempotencyKey(proxyRequest.Out.Header) && isMutationMethod(proxyRequest.Out.Method) &&
				(proxyRequest.Out.Body == nil || proxyRequest.Out.Body == http.NoBody) {
				proxyRequest.Out.Body = io.NopCloser(strings.NewReader(""))
				proxyRequest.Out.ContentLength = 0
			}
		},
		ModifyResponse: func(response *http.Response) error {
			removeAccessControlHeaders(response.Header)
			if response.Request == nil {
				return nil
			}
			route, ok := response.Request.Context().Value(routeContextKey).(routeInfo)
			if !ok {
				return nil
			}
			if location := response.Header.Get("Location"); location != "" {
				if rewritten, ok := rewriteLocation(location, service.target, route.service); ok {
					response.Header.Set("Location", rewritten)
				}
			}
			if route.rewriteOpenAPI && response.Request.Method != http.MethodHead && response.StatusCode >= 200 && response.StatusCode < 300 {
				return rewriteOpenAPIServers(response, route.service)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if state, ok := r.Context().Value(bodyLimitContextKey).(*bodyLimitState); ok && state.exceeded.Load() {
				writeJSON(w, r, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body exceeds configured limit"})
				return
			}
			if errors.Is(err, context.Canceled) {
				return
			}
			status := http.StatusBadGateway
			var networkError net.Error
			if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkError) && networkError.Timeout()) {
				status = http.StatusGatewayTimeout
			}
			writeJSON(w, r, status, map[string]string{"error": http.StatusText(status)})
		},
	}
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	requestID := requestIDFrom(r.Header)
	if requestID == "" {
		requestID = newRequestID()
	}
	w.Header().Set("X-Request-ID", requestID)
	statusWriter := &responseStatusWriter{ResponseWriter: w, beforeWrite: func() { g.applyCORS(w.Header(), r) }}
	serviceForLog, routeForLog := "gateway", normalizedGatewayRoute(r.URL)
	defer func() {
		status := statusWriter.status
		if status == 0 {
			status = http.StatusOK
		}
		g.logger.Info("gateway request",
			"request_id", requestID,
			"service", serviceForLog,
			"method", r.Method,
			"route", routeForLog,
			"status", status,
			"duration_ms", time.Since(started).Milliseconds(),
		)
	}()

	if err := validateRequestPath(r); err != nil {
		writeJSON(statusWriter, r, http.StatusBadRequest, map[string]string{"error": "invalid request target"})
		return
	}
	if authorizationCount(r.Header) > 1 {
		writeJSON(statusWriter, r, http.StatusBadRequest, map[string]string{"error": "multiple Authorization headers are not allowed"})
		return
	}

	if r.URL.Path == "/healthz" {
		serviceForLog, routeForLog = "gateway", "healthz"
		if !methodIsRead(r.Method) {
			writeJSON(statusWriter, r, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		writeJSON(statusWriter, r, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	if r.URL.Path == "/readyz" {
		serviceForLog, routeForLog = "gateway", "readyz"
		if !methodIsRead(r.Method) {
			writeJSON(statusWriter, r, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		g.readiness(statusWriter, r)
		return
	}
	if r.URL.Path == "/docs" {
		serviceForLog, routeForLog = "gateway", "docs"
		if !methodIsRead(r.Method) {
			writeJSON(statusWriter, r, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		serveCatalogue(statusWriter, r)
		return
	}

	route, ok := g.routeFor(r.URL)
	if !ok {
		serviceForLog, routeForLog = "gateway", "unmatched"
		writeJSON(statusWriter, r, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	serviceForLog, routeForLog = string(route.service), route.logRoute
	if g.handlePreflight(statusWriter, r) {
		return
	}
	if isServiceDocsPath(route.service, r.URL.Path) && methodIsRead(r.Method) {
		serveServiceDocs(statusWriter, r, route.service, r.URL.Path)
		return
	}
	if r.ContentLength > g.cfg.MaxBodyBytes {
		writeJSON(statusWriter, r, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body exceeds configured limit"})
		return
	}

	limitState := &bodyLimitState{}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = &limitedRequestBody{source: r.Body, max: g.cfg.MaxBodyBytes, state: limitState}
	}
	ctx, cancel := context.WithTimeout(r.Context(), g.upstreams[route.service].timeout)
	defer cancel()
	ctx = context.WithValue(ctx, routeContextKey, route)
	ctx = context.WithValue(ctx, requestIDContextKey, requestID)
	ctx = context.WithValue(ctx, bodyLimitContextKey, limitState)
	r = r.WithContext(ctx)
	g.upstreams[route.service].proxy.ServeHTTP(statusWriter, r)
}

func (g *Gateway) routeFor(requestURL *url.URL) (routeInfo, bool) {
	escapedPath := requestURL.EscapedPath()
	for _, candidate := range []struct {
		prefix  string
		service serviceName
	}{
		{accountPrefix, serviceAccount},
		{businessImpactPrefix, serviceBusinessImpact},
		{insightPrefix, serviceInsight},
	} {
		if escapedPath != candidate.prefix && !strings.HasPrefix(escapedPath, candidate.prefix+"/") {
			continue
		}
		path := requestURL.Path
		rawPath := escapedPath
		if candidate.service != serviceAccount {
			path = strings.TrimPrefix(path, candidate.prefix)
			rawPath = strings.TrimPrefix(rawPath, candidate.prefix)
			if path == "" {
				path, rawPath = "/", "/"
			}
		}
		logRoute := candidate.prefix + "/*"
		if escapedPath == candidate.prefix {
			logRoute = candidate.prefix
		}
		return routeInfo{
			service:         candidate.service,
			logRoute:        logRoute,
			upstreamPath:    path,
			upstreamRawPath: rawPath,
			rewriteOpenAPI:  (candidate.service == serviceBusinessImpact || candidate.service == serviceInsight) && path == "/openapi.json",
		}, true
	}
	return routeInfo{}, false
}

func (g *Gateway) handlePreflight(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodOptions || r.Header.Get("Origin") == "" || r.Header.Get("Access-Control-Request-Method") == "" {
		return false
	}
	origin := r.Header.Get("Origin")
	if _, allowed := g.allowedOrigins[origin]; !allowed || !isAllowedCORSMethod(r.Header.Get("Access-Control-Request-Method")) ||
		!areAllowedCORSHeaders(r.Header.Values("Access-Control-Request-Headers")) {
		writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "CORS preflight denied"})
		return true
	}
	w.WriteHeader(http.StatusNoContent)
	return true
}

func (g *Gateway) applyCORS(headers http.Header, r *http.Request) {
	removeAccessControlHeaders(headers)
	ensureVaryOrigin(headers)
	origin := r.Header.Get("Origin")
	if _, ok := g.allowedOrigins[origin]; !ok || origin == "" {
		return
	}
	headers.Set("Access-Control-Allow-Origin", origin)
	headers.Set("Access-Control-Expose-Headers", "Content-Disposition, ETag, X-Request-ID, X-Conversation-ID")
	if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" &&
		isAllowedCORSMethod(r.Header.Get("Access-Control-Request-Method")) && areAllowedCORSHeaders(r.Header.Values("Access-Control-Request-Headers")) {
		headers.Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
		headers.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-Request-ID")
		headers.Set("Access-Control-Max-Age", "600")
	}
}

func removeAccessControlHeaders(headers http.Header) {
	for name := range headers {
		if strings.HasPrefix(strings.ToLower(name), "access-control-") {
			delete(headers, name)
		}
	}
}

func ensureVaryOrigin(headers http.Header) {
	var values []string
	seenOrigin := false
	for _, value := range headers.Values("Vary") {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token == "" {
				continue
			}
			if token == "*" {
				headers.Set("Vary", "*")
				return
			}
			if strings.EqualFold(token, "Origin") {
				if seenOrigin {
					continue
				}
				seenOrigin = true
			}
			values = append(values, token)
		}
	}
	if !seenOrigin {
		values = append(values, "Origin")
	}
	headers.Set("Vary", strings.Join(values, ", "))
}

func (g *Gateway) readiness(w http.ResponseWriter, r *http.Request) {
	checks := make(map[string]string, len(g.upstreams))
	ready := true
	for name, service := range g.upstreams {
		ctx, cancel := context.WithTimeout(r.Context(), min(service.timeout, 2*time.Second))
		checkURL := *service.target
		joinTargetPath(&checkURL, service.readinessPath, "")
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, checkURL.String(), nil)
		if err != nil {
			checks[string(name)] = "unavailable"
			ready = false
			cancel()
			continue
		}
		response, err := service.client.Do(request)
		if err != nil {
			checks[string(name)] = "unavailable"
			ready = false
			cancel()
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 512))
		_ = response.Body.Close()
		cancel()
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			checks[string(name)] = "unavailable"
			ready = false
			continue
		}
		checks[string(name)] = "ready"
	}
	status := http.StatusOK
	if !ready {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, r, status, map[string]any{"status": map[bool]string{true: "ready", false: "not_ready"}[ready], "upstreams": checks})
}

func validateRequestPath(r *http.Request) error {
	if r.URL == nil || r.URL.IsAbs() || r.URL.Host != "" || r.URL.Opaque != "" {
		return fmt.Errorf("absolute request target")
	}
	rawTarget := r.RequestURI
	if rawTarget == "" {
		rawTarget = r.URL.EscapedPath()
	}
	if !strings.HasPrefix(rawTarget, "/") || strings.HasPrefix(rawTarget, "//") {
		return fmt.Errorf("request target must be origin-form")
	}
	rawPath, _, _ := strings.Cut(rawTarget, "?")
	if rawPath == "" || strings.Contains(rawPath, "//") {
		return fmt.Errorf("ambiguous slash")
	}
	decoded := rawPath
	for i := 0; i < 5; i++ {
		lower := strings.ToLower(decoded)
		if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
			return fmt.Errorf("encoded path separator")
		}
		unescaped, err := url.PathUnescape(decoded)
		if err != nil {
			return fmt.Errorf("invalid path escape")
		}
		if strings.Contains(unescaped, "//") || strings.Contains(unescaped, "\\") {
			return fmt.Errorf("ambiguous path")
		}
		for _, segment := range strings.Split(unescaped, "/") {
			if segment == "." || segment == ".." {
				return fmt.Errorf("dot segment")
			}
		}
		if unescaped == decoded {
			break
		}
		decoded = unescaped
	}
	return nil
}

func authorizationCount(header http.Header) int {
	count := 0
	for name, values := range header {
		if strings.EqualFold(name, "Authorization") {
			count += len(values)
		}
	}
	return count
}

func removeUntrustedForwardingHeaders(header http.Header) {
	for name := range header {
		lower := strings.ToLower(name)
		if lower == "forwarded" || strings.HasPrefix(lower, "x-forwarded-") ||
			lower == "x-service-key" || lower == "x-user-id" || lower == "x-role" {
			delete(header, name)
		}
	}
}

func requestIDFrom(header http.Header) string {
	values := header.Values("X-Request-ID")
	if len(values) != 1 {
		return ""
	}
	value := strings.TrimSpace(values[0])
	if len(value) == 0 || len(value) > 64 {
		return ""
	}
	for _, char := range value {
		if !(char >= 'a' && char <= 'z') && !(char >= 'A' && char <= 'Z') &&
			!(char >= '0' && char <= '9') && char != '-' && char != '_' && char != '.' {
			return ""
		}
	}
	return value
}

func newRequestID() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(value[:])
}

func normalizedGatewayRoute(requestURL *url.URL) string {
	if requestURL == nil {
		return "unknown"
	}
	switch {
	case requestURL.Path == "/healthz":
		return "healthz"
	case requestURL.Path == "/readyz":
		return "readyz"
	case requestURL.Path == "/docs":
		return "docs"
	case requestURL.Path == accountPrefix || strings.HasPrefix(requestURL.Path, accountPrefix+"/"):
		return accountPrefix + "/*"
	case requestURL.Path == businessImpactPrefix || strings.HasPrefix(requestURL.Path, businessImpactPrefix+"/"):
		return businessImpactPrefix + "/*"
	case requestURL.Path == insightPrefix || strings.HasPrefix(requestURL.Path, insightPrefix+"/"):
		return insightPrefix + "/*"
	default:
		return "unmatched"
	}
}

func methodIsRead(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

func isMutationMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return false
	default:
		return true
	}
}

func hasIdempotencyKey(header http.Header) bool {
	for name, values := range header {
		if strings.EqualFold(name, "Idempotency-Key") && len(values) > 0 {
			return true
		}
	}
	return false
}

func isAllowedCORSMethod(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return true
	default:
		return false
	}
}

func areAllowedCORSHeaders(values []string) bool {
	allowed := map[string]struct{}{
		"authorization":   {},
		"content-type":    {},
		"idempotency-key": {},
		"x-request-id":    {},
	}
	for _, value := range values {
		for _, name := range strings.Split(value, ",") {
			name = strings.ToLower(strings.TrimSpace(name))
			if name == "" {
				continue
			}
			if _, ok := allowed[name]; !ok {
				return false
			}
		}
	}
	return true
}

func rewriteLocation(raw string, target *url.URL, service serviceName) (string, bool) {
	location, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	knownUpstream := location.Host != "" && strings.EqualFold(location.Host, target.Host) &&
		(location.Scheme == "" || strings.EqualFold(location.Scheme, target.Scheme))
	if knownUpstream {
		location.Scheme, location.Host, location.User = "", "", nil
		location.Opaque = ""
	} else if location.IsAbs() || location.Host != "" {
		return "", false
	}
	if !knownUpstream && !strings.HasPrefix(location.Path, "/") {
		return "", false
	}
	if service != serviceAccount && strings.HasPrefix(location.Path, "/") {
		prefix := businessImpactPrefix
		if service == serviceInsight {
			prefix = insightPrefix
		}
		if location.Path != prefix && !strings.HasPrefix(location.Path, prefix+"/") {
			location.Path = prefix + location.Path
			if location.RawPath != "" {
				location.RawPath = prefix + location.RawPath
			}
		}
	}
	return location.String(), true
}

func rewriteOpenAPIServers(response *http.Response, service serviceName) error {
	if response.Body == nil {
		return nil
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxOpenAPISpecBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxOpenAPISpecBytes {
		return fmt.Errorf("OpenAPI document exceeds configured limit")
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("invalid upstream OpenAPI document")
	}
	if document == nil {
		return fmt.Errorf("upstream OpenAPI document must be an object")
	}
	prefix := businessImpactPrefix
	if service == serviceInsight {
		prefix = insightPrefix
	}
	servers, _ := json.Marshal([]map[string]string{{"url": prefix}})
	document["servers"] = servers
	modified, err := json.Marshal(document)
	if err != nil {
		return fmt.Errorf("cannot update upstream OpenAPI servers")
	}
	response.Body = io.NopCloser(bytes.NewReader(modified))
	response.ContentLength = int64(len(modified))
	response.Header.Del("Content-Length")
	response.Header.Set("Content-Length", fmt.Sprint(len(modified)))
	response.Header.Del("Content-Encoding")
	return nil
}

func joinTargetPath(target *url.URL, path, rawPath string) {
	basePath := target.Path
	baseRawPath := target.RawPath
	basePath = strings.TrimSuffix(basePath, "/")
	if basePath == "" {
		basePath = "/"
	}
	if path == "" {
		path = "/"
	}
	if basePath == "/" {
		target.Path = path
		target.RawPath = rawPath
		return
	}
	target.Path = basePath + path
	if baseRawPath != "" {
		baseRawPath = strings.TrimSuffix(baseRawPath, "/")
	}
	if rawPath != "" || baseRawPath != "" {
		if rawPath == "" {
			rawPath = (&url.URL{Path: path}).EscapedPath()
		}
		target.RawPath = baseRawPath + rawPath
	} else {
		target.RawPath = ""
	}
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(value)
}

type limitedRequestBody struct {
	source io.ReadCloser
	max    int64
	read   int64
	state  *bodyLimitState
}

func (body *limitedRequestBody) Read(buffer []byte) (int, error) {
	if body.state.exceeded.Load() {
		return 0, errRequestBodyTooLarge
	}
	remaining := body.max - body.read
	if remaining < 0 {
		body.state.exceeded.Store(true)
		return 0, errRequestBodyTooLarge
	}
	if remaining == 0 {
		var probe [1]byte
		n, err := body.source.Read(probe[:])
		if n > 0 {
			body.state.exceeded.Store(true)
			return 0, errRequestBodyTooLarge
		}
		return n, err
	}
	if int64(len(buffer)) > remaining+1 {
		buffer = buffer[:remaining+1]
	}
	n, err := body.source.Read(buffer)
	body.read += int64(n)
	if body.read > body.max {
		body.state.exceeded.Store(true)
		return 0, errRequestBodyTooLarge
	}
	return n, err
}

func (body *limitedRequestBody) Close() error { return body.source.Close() }

type responseStatusWriter struct {
	http.ResponseWriter
	status      int
	beforeWrite func()
}

func (writer *responseStatusWriter) WriteHeader(status int) {
	if writer.status != 0 {
		return
	}
	if writer.beforeWrite != nil {
		writer.beforeWrite()
	}
	writer.status = status
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *responseStatusWriter) Write(data []byte) (int, error) {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	return writer.ResponseWriter.Write(data)
}

func (writer *responseStatusWriter) Flush() {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	if flusher, ok := writer.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (writer *responseStatusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := writer.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking is not supported")
	}
	return hijacker.Hijack()
}

func (writer *responseStatusWriter) Push(target string, options *http.PushOptions) error {
	if pusher, ok := writer.ResponseWriter.(http.Pusher); ok {
		return pusher.Push(target, options)
	}
	return http.ErrNotSupported
}

func (writer *responseStatusWriter) ReadFrom(reader io.Reader) (int64, error) {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	if readerFrom, ok := writer.ResponseWriter.(io.ReaderFrom); ok {
		return readerFrom.ReadFrom(reader)
	}
	return io.Copy(writer.ResponseWriter, reader)
}

func (writer *responseStatusWriter) Unwrap() http.ResponseWriter { return writer.ResponseWriter }
